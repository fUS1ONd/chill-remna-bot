package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"remnabot/internal/config"
	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
	"remnabot/internal/yookassa"
)

// Сценарная проверка тикета 13: внешняя оплата во время активного подарка
// даёт тот же переход, что и оплата с баланса из тикета 12; повтор
// подтверждения провайдера (в том числе после перезапуска) ничего не
// добавляет; отмена и неуспех не трогают подарок; в гонке с активацией
// подтверждённая покупка не теряется. Используются только имитаторы
// провайдера, панели и налогового сервиса.

type fakeYKPayment struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Paid   bool   `json:"paid"`
	Amount struct {
		Value    string `json:"value"`
		Currency string `json:"currency"`
	} `json:"amount"`
	Confirmation struct {
		ConfirmationURL string `json:"confirmation_url"`
	} `json:"confirmation"`
	Metadata            map[string]string `json:"metadata"`
	CapturedAt          string            `json:"captured_at,omitempty"`
	CancellationDetails struct {
		Party  string `json:"party,omitempty"`
		Reason string `json:"reason,omitempty"`
	} `json:"cancellation_details"`
}

// fakeYooKassaProvider — имитатор API ЮKassa: создаёт платежи по запросу
// бота и отдаёт их статус по GET /payments/{id}. Состояние меняет тест.
type fakeYooKassaProvider struct {
	mu       sync.Mutex
	seq      int
	order    []string
	payments map[string]*fakeYKPayment
	onGet    func(id string)
	srv      *httptest.Server
}

func newFakeYooKassaProvider(t *testing.T) *fakeYooKassaProvider {
	t.Helper()
	p := &fakeYooKassaProvider{payments: map[string]*fakeYKPayment{}}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/payments"):
			var body struct {
				Amount struct {
					Value    string `json:"value"`
					Currency string `json:"currency"`
				} `json:"amount"`
				Metadata map[string]string `json:"metadata"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			p.mu.Lock()
			p.seq++
			id := fmt.Sprintf("yk-gift-%d", p.seq)
			pay := &fakeYKPayment{ID: id, Status: "pending", Metadata: body.Metadata}
			pay.Amount.Value = body.Amount.Value
			pay.Amount.Currency = body.Amount.Currency
			pay.Confirmation.ConfirmationURL = "https://yookassa.example/pay/" + id
			p.payments[id] = pay
			p.order = append(p.order, id)
			cp := *pay
			p.mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/payments/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			p.mu.Lock()
			pay := p.payments[id]
			onGet := p.onGet
			var cp fakeYKPayment
			if pay != nil {
				cp = *pay
			}
			p.mu.Unlock()
			if onGet != nil {
				onGet(id)
			}
			if pay == nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"description":"not found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(cp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.srv.Close)
	old := yookassa.BaseURL
	yookassa.BaseURL = p.srv.URL
	t.Cleanup(func() { yookassa.BaseURL = old })
	return p
}

func (p *fakeYooKassaProvider) set(id, status string, paid bool, capturedAt, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pay := p.payments[id]
	if pay == nil {
		return
	}
	pay.Status = status
	pay.Paid = paid
	pay.CapturedAt = capturedAt
	pay.CancellationDetails.Reason = reason
	if status == "canceled" {
		pay.CancellationDetails.Party = "issuer"
	}
}

func (p *fakeYooKassaProvider) confirm(id, capturedAt string) {
	p.set(id, "succeeded", true, capturedAt, "")
}

func (p *fakeYooKassaProvider) cancel(id, reason string) {
	p.set(id, "canceled", false, "", reason)
}

func (p *fakeYooKassaProvider) setOnGet(fn func(id string)) {
	p.mu.Lock()
	p.onGet = fn
	p.mu.Unlock()
}

func (p *fakeYooKassaProvider) paymentIDFor(t *testing.T, uid int64, plan string) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	tg := strconv.FormatInt(uid, 10)
	for i := len(p.order) - 1; i >= 0; i-- {
		id := p.order[i]
		pay := p.payments[id]
		if pay != nil && pay.Metadata["telegram_id"] == tg && pay.Metadata["plan"] == plan {
			return id
		}
	}
	t.Fatalf("платёж ЮKassa для %d/%s не создан", uid, plan)
	return ""
}

func giftExternalEachDB(t *testing.T, fn func(t *testing.T, open func() storage.Storage)) {
	t.Helper()
	run := func(t *testing.T, kind, dsn string) {
		t.Helper()
		open := func() storage.Storage {
			st, err := storage.Open(kind, dsn, nil)
			if err != nil {
				t.Fatalf("открытие БД %s: %v", kind, err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if err := st.Migrate(context.Background()); err != nil {
				t.Fatalf("миграции %s: %v", kind, err)
			}
			return st
		}
		fn(t, open)
	}
	t.Run("sqlite", func(t *testing.T) {
		run(t, model.DBSQLite, filepath.Join(t.TempDir(), "gift-external.db"))
	})
	if dsn := os.Getenv("TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			run(t, model.DBPostgres, giftRecoveryPGSchema(t, dsn))
		})
	}
}

func newGiftExternalPanel(t *testing.T) (*giftActivationPanel, string) {
	t.Helper()
	panel := newGiftActivationPanel()
	panel.mu.Lock()
	panel.squads = append(panel.squads, giftPanelSquad{UUID: "sq-family", Name: "Family"})
	panel.mu.Unlock()
	srv := panel.serve(t)
	return panel, srv.URL
}

func newGiftExternalApp(t *testing.T, st storage.Storage, panelURL string, fns *fakeFNS, now func() time.Time) (*App, *fakeMsg) {
	t.Helper()
	fm := &fakeMsg{}
	a := &App{
		cfg:    &config.Config{AdminID: 100, DataDir: t.TempDir(), BotToken: "123456:TESTTOKEN"},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		msg:    fm,
		store:  st,
		bootAt: time.Now(),
		now:    now,
	}
	a.botCfg = &model.BotConfig{Installed: true, Language: "ru"}
	a.botCfg.NormalizeCabinet()
	a.botCfg.Cabinet.Enabled = true
	a.botCfg.Cabinet.Path = "/cabinet/"
	a.botCfg.Webhook.PublicBaseURL = "https://vpn.example"
	a.botCfg.MiniApp.Enabled = true
	a.botCfg.Trial.Enabled = true
	a.botCfg.Trial.Days = 3
	a.botCfg.Trial.AllowBuy = false
	a.botCfg.YooKassa = model.YooKassaConfig{Enabled: true, ShopID: "shop", SecretKey: "sec"}
	a.botCfg.MoyNalog = model.MoyNalogConfig{
		Enabled: true, Login: "79990000000", Password: "secret", ServiceName: "VPN",
	}
	a.botCfg.Pricing = model.Pricing{
		Currency:        "₽",
		Base:            map[int]string{1: "400"},
		Traffic:         map[int]int{1: 512},
		Devices:         map[int]int{1: 5},
		DeviceLimit:     5,
		TrafficStrategy: "NO_RESET",
	}
	a.botCfg.NormalizePricing()
	a.botCfg.Plan.ActiveInternalSquads = []string{acUsersSquadUUID, acWLSquadUUID}
	a.botCfg.AccessMode = model.AccessInvite
	a.botCfg.WhitelistMode = true
	a.botCfg.NormalizeAccess()
	a.panel = remnawave.New(model.PanelConfig{BaseURL: panelURL})
	a.panel.SetEmailResolver(a.panelEmailFor)
	a.panel.SetAccountEmail(a.accountEmailFor)
	a.mnNew = func(login, pass string) moyNalogAPI { return fns }
	ctx := context.Background()
	if err := a.syncBasePlan(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*model.Plan{
		{
			Code: "personal", Name: "Личный", Enabled: true, Availability: model.PlanAvailAll,
			Currency: "₽", Strategy: "NO_RESET", TrafficGB: 256, DeviceLimit: 2,
			IntSquads: []string{acUsersSquadUUID, acWLSquadUUID},
			Durations: []model.PlanDuration{{Months: 1, Base: "250"}},
		},
		{
			Code: "family", Name: "Семейный", Enabled: true, Availability: model.PlanAvailAll,
			Currency: "₽", Strategy: "NO_RESET", TrafficGB: 1024, DeviceLimit: 8,
			IntSquads: []string{acUsersSquadUUID, acWLSquadUUID, "sq-family"},
			Durations: []model.PlanDuration{{Months: 1, Base: "650"}},
		},
	} {
		if err := st.SavePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	return a, fm
}

func giftExternalInvite(t *testing.T, st storage.Storage, code string, created time.Time) {
	t.Helper()
	if err := st.CreateInvite(context.Background(), &model.Invite{
		Code:      code,
		MaxUses:   1,
		ExpiresAt: created.Add(giftDuration).Format(time.RFC3339),
		CreatedAt: created.Format(time.RFC3339),
		Grant:     model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
}

func activateGiftExternal(t *testing.T, a *App, fm *fakeMsg, panel *giftActivationPanel, st storage.Storage, uid int64, code string, at time.Time) {
	t.Helper()
	giftExternalInvite(t, st, code, at)
	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, "🎁 30 дней VPN в подарок")
	got := pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	requireGiftScreenText(t, got, "🎁 Подарок активирован")
	panel.setUsed(uid, int64(43)<<30)
	if u, _ := st.GetUser(context.Background(), uid); u == nil || u.NotifyKind != "gift" ||
		u.SubExpireAt != at.Add(giftDuration).Format(time.RFC3339) {
		t.Fatalf("после выдачи подарка пользователь: %+v", u)
	}
}

// startGiftExternalPayment проходит витрину Telegram до счёта ЮKassa и
// возвращает id платежа у имитатора провайдера и экран подтверждения.
func startGiftExternalPayment(t *testing.T, a *App, fm *fakeMsg, prov *fakeYooKassaProvider, uid int64, plan string, months int) (string, string) {
	t.Helper()
	ctx := context.Background()
	a.handleCallback(ctx, cb(uid, "menu:buy"))
	a.handleCallback(ctx, cb(uid, "plo:"+plan))
	beforeMethods := len(fm.texts)
	a.handleCallback(ctx, cb(uid, "plb:"+plan+":"+strconv.Itoa(months)))
	methods := strings.Join(fm.texts[beforeMethods:], "\n")
	beforeYK := len(fm.texts)
	a.handleCallback(ctx, cb(uid, "method:yk"))
	after := strings.Join(fm.texts[beforeYK:], "\n")
	if strings.Contains(after, "Тарифы пока не настроены") || strings.Contains(after, "не настроена") {
		t.Fatalf("счёт ЮKassa не выставлен:\n%s", after)
	}
	return prov.paymentIDFor(t, uid, plan), methods
}

func sendYKWebhook(t *testing.T, a *App, event, id string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"type":   "notification",
		"event":  event,
		"object": map[string]any{"id": id, "status": "succeeded", "paid": true},
	})
	handled, err := a.HandleYooKassaWebhook(context.Background(), body)
	if err != nil || !handled {
		t.Fatalf("вебхук ЮKassa %s (%s): handled=%v err=%v", event, id, handled, err)
	}
	a.moneyWG.Wait()
}

func requireGiftExternalPaymentCount(t *testing.T, st storage.Storage, uid int64, want int) []model.Payment {
	t.Helper()
	pays, n, err := st.ListUserPayments(context.Background(), uid, 20, 0)
	if err != nil || n != want || len(pays) != want {
		t.Fatalf("платежи %d: n=%d len=%d err=%v (%+v)", uid, n, len(pays), err, pays)
	}
	return pays
}

// Проверка успешного перехода по каждому из трёх тарифов с остатком 28
// суток: условия и дата совпадают с расчётом тикета 12, включаются БС,
// полное число устройств и новый полный пакет трафика без вычета расхода
// подарка, вид подписки перестаёт быть подарочным.
func TestGiftExternalPayment_UpgradeForThreePlans(t *testing.T) {
	giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
		st := open()
		panel, panelURL := newGiftExternalPanel(t)
		prov := newFakeYooKassaProvider(t)
		fns := &fakeFNS{}

		activateAt, _ := time.Parse(time.RFC3339, acGiftUpgradeActivate)
		today, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
		now := today
		a, fm := newGiftExternalApp(t, st, panelURL, fns, func() time.Time { return now })

		type planCase struct {
			code     string
			name     string
			uid      int64
			giftCode string
			gb       int
			devices  int
			priceK   int64
			squads   string
		}
		cases := []planCase{
			{
				code: "personal", name: "Личный", uid: 1000007301, giftCode: "giftpaypersonal",
				gb: 256, devices: 2, priceK: 25000,
				squads: acUsersSquadUUID + "," + acWLSquadUUID,
			},
			{
				code: model.PlanCodeBase, name: "Базовый", uid: 1000007302, giftCode: "giftpaybase",
				gb: 512, devices: 5, priceK: 40000,
				squads: acUsersSquadUUID + "," + acWLSquadUUID,
			},
			{
				code: "family", name: "Семейный", uid: 1000007303, giftCode: "giftpayfamily",
				gb: 1024, devices: 8, priceK: 65000,
				squads: acUsersSquadUUID + "," + acWLSquadUUID + ",sq-family",
			},
		}
		for i, tc := range cases {
			now = activateAt
			callsBefore := len(fns.calls())
			activateGiftExternal(t, a, fm, panel, st, tc.uid, tc.giftCode, activateAt)
			// Бесплатная выдача подарка не создаёт платёж и чек.
			requireGiftExternalPaymentCount(t, st, tc.uid, 0)
			if calls := len(fns.calls()); calls != callsBefore {
				t.Fatalf("бесплатный подарок создал чек: вызовов ФНС %d", calls)
			}

			now = today
			extID, methods := startGiftExternalPayment(t, a, fm, prov, tc.uid, tc.code, 1)
			requireTexts(t, methods, "подтверждение оплаты "+tc.name,
				"Проверьте покупку",
				"«"+tc.name+"»",
				"1 месяц",
				"Действует до",
				"14 февраля 2027",
			)
			requireTexts(t, methods, "условия сохранения подарка "+tc.name,
				"Сохраним все 28 дней подарка и добавим месяц. Обход белых списков включится сразу.",
				fmt.Sprintf("%d ГБ нового трафика", tc.gb),
			)
			if tc.devices != 1 && !strings.Contains(methods, fmt.Sprintf("до %d устройств", tc.devices)) {
				t.Fatalf("в подтверждении %s нет лимита устройств %d:\n%s", tc.name, tc.devices, methods)
			}

			prov.confirm(extID, acGiftUpgradeToday)
			sendYKWebhook(t, a, "payment.succeeded", extID)

			pu := panel.userByTelegram(tc.uid)
			if pu == nil || pu.ExpireAt != acGiftUpgradeFinal ||
				pu.Traffic != int64(tc.gb)<<30 ||
				pu.HWID == nil || *pu.HWID != tc.devices ||
				strings.Join(pu.Squads, ",") != tc.squads {
				t.Fatalf("панель после внешней оплаты %s: %+v", tc.name, pu)
			}
			if panel.usage(tc.uid) != 0 || panel.resetCount(tc.uid) != 1 {
				t.Fatalf("%s: подарочный расход не сброшен: used=%d resets=%d",
					tc.name, panel.usage(tc.uid), panel.resetCount(tc.uid))
			}
			u, _ := st.GetUser(context.Background(), tc.uid)
			if u == nil || u.NotifyKind != "paid" || u.SubExpireAt != acGiftUpgradeFinal ||
				u.Snapshot == nil || u.Snapshot.Code != tc.code || u.Balance != 0 {
				t.Fatalf("пользователь после внешней оплаты %s: %+v", tc.name, u)
			}
			pays := requireGiftExternalPaymentCount(t, st, tc.uid, 1)
			if pays[0].Method != model.PayMethodYooKassa || pays[0].Status != model.PaymentPaid ||
				pays[0].ExtID != extID || pays[0].Months != 1 {
				t.Fatalf("запись платежа %s: %+v", tc.name, pays[0])
			}
			rc, err := st.GetReceipt(context.Background(), model.PayMethodYooKassa, extID)
			if err != nil || rc == nil || rc.State != model.ReceiptCreated ||
				rc.AmountKopecks != tc.priceK || rc.UUID == "" {
				t.Fatalf("чек %s: %+v err=%v", tc.name, rc, err)
			}
			calls := fns.calls()
			if len(calls) != i+1 {
				t.Fatalf("%s: вызовов ФНС %d, ждали %d", tc.name, len(calls), i+1)
			}
			if got := int64(calls[i].Amount*100 + 0.5); got != tc.priceK {
				t.Fatalf("%s: сумма чека %d коп., ждали %d", tc.name, got, tc.priceK)
			}
		}
	})
}

// Повтор одного подтверждения провайдера (сразу и после перезапуска с новым
// App на той же БД) не добавляет срок, списание, платёж, вознаграждение или
// чек.
func TestGiftExternalPayment_DuplicateAfterRestartIsIdempotent(t *testing.T) {
	giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
		st := open()
		panel, panelURL := newGiftExternalPanel(t)
		prov := newFakeYooKassaProvider(t)
		fns := &fakeFNS{}
		activateAt, _ := time.Parse(time.RFC3339, acGiftUpgradeActivate)
		today, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
		now := today

		const (
			uid      = int64(1000007311)
			code     = "giftpayduplicate"
			referrer = int64(1000007312)
		)
		enableRef := func(app *App) {
			app.botCfg.NormalizeReferral()
			app.botCfg.Referral.Enabled = true
			app.botCfg.Referral.BonusKind = model.ReferralBonusBalance
			app.botCfg.Referral.BonusValue = 50
			app.botCfg.Referral.Percent = 10
			app.botCfg.Referral.OnFirstPay = true
		}
		a, fm := newGiftExternalApp(t, st, panelURL, fns, func() time.Time { return now })
		enableRef(a)
		ctx := context.Background()
		if err := st.UpsertUser(ctx, referrer); err != nil {
			t.Fatal(err)
		}

		now = activateAt
		activateGiftExternal(t, a, fm, panel, st, uid, code, activateAt)
		if err := st.SetReferredBy(ctx, uid, referrer); err != nil {
			t.Fatal(err)
		}
		requireGiftExternalPaymentCount(t, st, uid, 0)
		if len(fns.calls()) != 0 {
			t.Fatal("бесплатный подарок создал чек")
		}
		if ref, _ := st.GetUser(ctx, referrer); ref == nil || ref.Balance != 0 {
			t.Fatalf("реферер до покупки: %+v", ref)
		}

		now = today
		extID, _ := startGiftExternalPayment(t, a, fm, prov, uid, "personal", 1)
		prov.confirm(extID, acGiftUpgradeToday)
		sendYKWebhook(t, a, "payment.succeeded", extID)

		puAfter := panel.userByTelegram(uid)
		if puAfter == nil || puAfter.ExpireAt != acGiftUpgradeFinal {
			t.Fatalf("после первой оплаты: %+v", puAfter)
		}
		requireGiftExternalPaymentCount(t, st, uid, 1)
		rcBefore, _ := st.GetReceipt(ctx, model.PayMethodYooKassa, extID)
		refBefore, _ := st.GetUser(ctx, referrer)
		callsBefore := len(fns.calls())
		if rcBefore == nil || rcBefore.State != model.ReceiptCreated || callsBefore != 1 ||
			refBefore == nil || refBefore.Balance == 0 {
			t.Fatalf("после первой оплаты: чек=%+v ФНС=%d реферер=%+v", rcBefore, callsBefore, refBefore)
		}

		// Повтор на том же экземпляре приложения.
		sendYKWebhook(t, a, "payment.succeeded", extID)
		if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != acGiftUpgradeFinal ||
			panel.resetCount(uid) != 1 {
			t.Fatalf("повтор изменил панель: %+v resets=%d", pu, panel.resetCount(uid))
		}
		if rc, _ := st.GetReceipt(ctx, model.PayMethodYooKassa, extID); rc == nil ||
			rc.State != model.ReceiptCreated || rc.UUID != rcBefore.UUID {
			t.Fatalf("повтор изменил чек: %+v", rc)
		}
		if len(fns.calls()) != callsBefore {
			t.Fatalf("повтор отправил ещё чек: вызовов %d", len(fns.calls()))
		}
		refRepeat, _ := st.GetUser(ctx, referrer)
		if refRepeat == nil || refRepeat.Balance != refBefore.Balance || refRepeat.RefEarned != refBefore.RefEarned {
			t.Fatalf("повтор изменил вознаграждение: было %+v стало %+v", refBefore, refRepeat)
		}

		// Перезапуск: закрываем БД и создаём новый App на той же базе с
		// новыми замками и новым клиентом ФНС-имитатора.
		_ = st.Close()
		st2 := open()
		now = today
		a2, _ := newGiftExternalApp(t, st2, panelURL, fns, func() time.Time { return now })
		enableRef(a2)
		sendYKWebhook(t, a2, "payment.succeeded", extID)
		// Кнопка «Проверить оплату» после перезапуска — тот же уже
		// обработанный платёж и не должна выдавать второй срок.
		a2.handleCallback(ctx, cb(uid, "ykc:"+extID))
		a2.moneyWG.Wait()

		if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != acGiftUpgradeFinal ||
			panel.resetCount(uid) != 1 || panel.usage(uid) != 0 {
			t.Fatalf("повтор после перезапуска изменил панель: %+v resets=%d used=%d",
				pu, panel.resetCount(uid), panel.usage(uid))
		}
		u, _ := st2.GetUser(ctx, uid)
		if u == nil || u.NotifyKind != "paid" || u.SubExpireAt != acGiftUpgradeFinal || u.Balance != 0 {
			t.Fatalf("повтор после перезапуска изменил пользователя: %+v", u)
		}
		requireGiftExternalPaymentCount(t, st2, uid, 1)
		if rc, _ := st2.GetReceipt(ctx, model.PayMethodYooKassa, extID); rc == nil ||
			rc.State != model.ReceiptCreated || rc.UUID != rcBefore.UUID {
			t.Fatalf("повтор после перезапуска изменил чек: %+v", rc)
		}
		if len(fns.calls()) != callsBefore {
			t.Fatalf("повтор после перезапуска отправил ещё чек: вызовов %d", len(fns.calls()))
		}
		refAfter, _ := st2.GetUser(ctx, referrer)
		if refAfter == nil || refAfter.Balance != refBefore.Balance || refAfter.RefEarned != refBefore.RefEarned {
			t.Fatalf("повтор после перезапуска изменил вознаграждение: было %+v стало %+v", refBefore, refAfter)
		}
	})
}

// Отмена и неуспех внешней оплаты не меняют активный подарок: срок, сквады,
// трафик, баланс, история платежей и чеки остаются прежними.
func TestGiftExternalPayment_CancelAndFailureKeepGift(t *testing.T) {
	giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
		st := open()
		panel, panelURL := newGiftExternalPanel(t)
		prov := newFakeYooKassaProvider(t)
		fns := &fakeFNS{}
		activateAt, _ := time.Parse(time.RFC3339, acGiftUpgradeActivate)
		today, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
		now := today

		const (
			uid  = int64(1000007321)
			code = "giftpaycancel"
		)
		a, fm := newGiftExternalApp(t, st, panelURL, fns, func() time.Time { return now })
		now = activateAt
		activateGiftExternal(t, a, fm, panel, st, uid, code, activateAt)
		now = today
		wantExpire := activateAt.Add(giftDuration).Format(time.RFC3339)
		wantSquads := acUsersSquadUUID

		// Отмена: событие payment.canceled подтверждено ответом API.
		extCancel, _ := startGiftExternalPayment(t, a, fm, prov, uid, "personal", 1)
		prov.cancel(extCancel, "insufficient_funds")
		sendYKWebhook(t, a, "payment.canceled", extCancel)

		pu := panel.userByTelegram(uid)
		if pu == nil || pu.ExpireAt != wantExpire || pu.Traffic != giftTrafficBytes ||
			pu.HWID == nil || *pu.HWID != giftDeviceLimit ||
			strings.Join(pu.Squads, ",") != wantSquads ||
			panel.usage(uid) != int64(43)<<30 || panel.resetCount(uid) != 0 {
			t.Fatalf("отмена изменила подарок в панели: %+v used=%d resets=%d",
				pu, panel.usage(uid), panel.resetCount(uid))
		}
		u, _ := st.GetUser(context.Background(), uid)
		if u == nil || u.NotifyKind != "gift" || u.SubExpireAt != wantExpire || u.Balance != 0 ||
			u.Snapshot != nil {
			t.Fatalf("отмена изменила пользователя: %+v", u)
		}
		requireGiftExternalPaymentCount(t, st, uid, 0)
		if len(fns.calls()) != 0 {
			t.Fatal("отмена создала чек")
		}

		// Неуспех: вебхук об успехе, но API провайдера платёж не подтверждает.
		extFail, _ := startGiftExternalPayment(t, a, fm, prov, uid, "personal", 1)
		prov.set(extFail, "pending", false, "", "")
		sendYKWebhook(t, a, "payment.succeeded", extFail)

		pu = panel.userByTelegram(uid)
		if pu == nil || pu.ExpireAt != wantExpire || pu.Traffic != giftTrafficBytes ||
			pu.HWID == nil || *pu.HWID != giftDeviceLimit ||
			strings.Join(pu.Squads, ",") != wantSquads ||
			panel.usage(uid) != int64(43)<<30 || panel.resetCount(uid) != 0 {
			t.Fatalf("неуспех изменил подарок в панели: %+v used=%d resets=%d",
				pu, panel.usage(uid), panel.resetCount(uid))
		}
		u, _ = st.GetUser(context.Background(), uid)
		if u == nil || u.NotifyKind != "gift" || u.SubExpireAt != wantExpire || u.Balance != 0 ||
			u.Snapshot != nil {
			t.Fatalf("неуспех изменил пользователя: %+v", u)
		}
		requireGiftExternalPaymentCount(t, st, uid, 0)
		if len(fns.calls()) != 0 {
			t.Fatal("неуспех создал чек")
		}
	})
}

// Гонка внешней оплаты с активацией подарка в обоих порядках. Подарок
// выдаётся первым — остаток учитывается один раз при применении оплаты.
// Покупка первая — подарок не расходуется и не перезаписывает платный доступ.
func TestGiftExternalPayment_RaceWithGiftActivation(t *testing.T) {
	t.Run("gift_first", func(t *testing.T) {
		giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
			st := open()
			panel, panelURL := newGiftExternalPanel(t)
			prov := newFakeYooKassaProvider(t)
			fns := &fakeFNS{}
			now, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
			const (
				uid  = int64(1000007331)
				code = "giftpayracegiftfirst"
			)
			a, fm := newGiftExternalApp(t, st, panelURL, fns, func() time.Time { return now })
			ctx := context.Background()
			// Пользователь с Доступом без подписки может открыть витрину и
			// заказать счёт, пока идёт выдача подарка.
			if err := st.UpsertUser(ctx, uid); err != nil {
				t.Fatal(err)
			}
			if err := st.SetWhitelisted(ctx, uid, true); err != nil {
				t.Fatal(err)
			}
			giftExternalInvite(t, st, code, now)

			// Счёт провайдера выставлен до гонки, а подтверждение приходит,
			// пока выдача подарка уже пишет в панель.
			extID, _ := startGiftExternalPayment(t, a, fm, prov, uid, "personal", 1)
			prov.confirm(extID, acGiftUpgradeToday)

			writeStarted := make(chan struct{})
			releaseWrite := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
			t.Cleanup(release)
			var once sync.Once
			panel.setBeforeWrite(func() {
				once.Do(func() {
					close(writeStarted)
					<-releaseWrite
				})
			})
			activateDone := make(chan GiftActivationResult, 1)
			go func() {
				activateDone <- a.ActivateGift(ctx, uid, code)
			}()
			select {
			case <-writeStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("активация подарка не дошла до записи в панель")
			}

			ykChecked := make(chan struct{})
			var ykOnce sync.Once
			prov.setOnGet(func(id string) {
				if id == extID {
					ykOnce.Do(func() { close(ykChecked) })
				}
			})
			webhookDone := make(chan error, 1)
			go func() {
				body, _ := json.Marshal(map[string]any{
					"type":   "notification",
					"event":  "payment.succeeded",
					"object": map[string]any{"id": extID, "status": "succeeded", "paid": true},
				})
				_, err := a.HandleYooKassaWebhook(ctx, body)
				webhookDone <- err
			}()
			select {
			case <-ykChecked:
			case <-time.After(5 * time.Second):
				t.Fatal("вебхук не проверил статус платежа у провайдера")
			}
			// Даём вебхуку дойти до lockDeal сразу после проверки у провайдера.
			time.Sleep(50 * time.Millisecond)
			release()
			select {
			case res := <-activateDone:
				if res.Outcome != GiftOutcomeActivated {
					t.Fatalf("активация подарка в гонке: %+v", res)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("активация подарка не завершилась")
			}
			select {
			case err := <-webhookDone:
				if err != nil {
					t.Fatalf("вебхук в гонке: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("вебхук не завершился")
			}
			a.moneyWG.Wait()

			wantGiftExpire := now.Add(giftDuration)
			wantFinal := wantGiftExpire.AddDate(0, 1, 0).Format(time.RFC3339)
			pu := panel.userByTelegram(uid)
			if pu == nil || pu.ExpireAt != wantFinal ||
				pu.Traffic != int64(256)<<30 ||
				pu.HWID == nil || *pu.HWID != 2 ||
				strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID ||
				panel.usage(uid) != 0 || panel.resetCount(uid) != 1 {
				t.Fatalf("подарок первым: панель %+v used=%d resets=%d, ждали %s",
					pu, panel.usage(uid), panel.resetCount(uid), wantFinal)
			}
			u, _ := st.GetUser(ctx, uid)
			if u == nil || u.NotifyKind != "paid" || u.SubExpireAt != wantFinal || u.Balance != 0 {
				t.Fatalf("подарок первым: пользователь %+v", u)
			}
			requireGiftExternalPaymentCount(t, st, uid, 1)
			if rc, _ := st.GetReceipt(ctx, model.PayMethodYooKassa, extID); rc == nil ||
				rc.State != model.ReceiptCreated {
				t.Fatalf("подарок первым: чек %+v", rc)
			}
			inv, _ := st.GetInvite(ctx, code)
			if inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
				t.Fatalf("подарок первым: приглашение %+v", inv)
			}
		})
	})

	t.Run("purchase_first", func(t *testing.T) {
		giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
			st := open()
			panel, panelURL := newGiftExternalPanel(t)
			prov := newFakeYooKassaProvider(t)
			fns := &fakeFNS{}
			now, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
			const (
				uid  = int64(1000007332)
				code = "giftpayracepurchasefirst"
			)
			a, fm := newGiftExternalApp(t, st, panelURL, fns, func() time.Time { return now })
			ctx := context.Background()
			if err := st.UpsertUser(ctx, uid); err != nil {
				t.Fatal(err)
			}
			if err := st.SetWhitelisted(ctx, uid, true); err != nil {
				t.Fatal(err)
			}
			giftExternalInvite(t, st, code, now)

			extID, _ := startGiftExternalPayment(t, a, fm, prov, uid, "personal", 1)
			prov.confirm(extID, acGiftUpgradeToday)
			writeStarted := make(chan struct{})
			releaseWrite := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
			t.Cleanup(release)
			var once sync.Once
			panel.setBeforeWrite(func() {
				once.Do(func() {
					close(writeStarted)
					<-releaseWrite
				})
			})
			beforePay := time.Now().UTC()
			webhookDone := make(chan error, 1)
			go func() {
				body, _ := json.Marshal(map[string]any{
					"type":   "notification",
					"event":  "payment.succeeded",
					"object": map[string]any{"id": extID, "status": "succeeded", "paid": true},
				})
				_, err := a.HandleYooKassaWebhook(ctx, body)
				webhookDone <- err
			}()
			select {
			case <-writeStarted:
			case err := <-webhookDone:
				t.Fatalf("вебхук завершился до записи в панель: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("внешняя оплата не дошла до записи в панель")
			}
			activateDone := make(chan GiftActivationResult, 1)
			go func() {
				activateDone <- a.ActivateGift(ctx, uid, code)
			}()
			time.Sleep(50 * time.Millisecond)
			release()

			select {
			case err := <-webhookDone:
				if err != nil {
					t.Fatalf("вебхук в гонке: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("вебхук не завершился")
			}
			afterPay := time.Now().UTC()
			a.moneyWG.Wait()
			select {
			case res := <-activateDone:
				if res.Outcome != GiftCheckSubscribed {
					t.Fatalf("активация после покупки: %+v, ждали отказ по истории", res)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("активация подарка не завершилась")
			}

			u, _ := st.GetUser(ctx, uid)
			if u == nil {
				t.Fatalf("покупка первой: пользователь не создан")
			}
			wantPaidExpire := u.SubExpireAt
			pu := panel.userByTelegram(uid)
			if pu == nil || pu.ExpireAt != wantPaidExpire ||
				pu.Traffic != int64(256)<<30 ||
				pu.HWID == nil || *pu.HWID != 2 ||
				strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID {
				t.Fatalf("покупка первой: панель %+v, ждали срок %s", pu, wantPaidExpire)
			}
			if _, writes, _, _ := panel.snapshot(); writes != 1 {
				t.Fatalf("покупка первой: записей в панель %d, ждали только оплату", writes)
			}
			if u == nil || u.NotifyKind != "paid" || u.SubExpireAt != wantPaidExpire || u.Balance != 0 {
				t.Fatalf("покупка первой: пользователь %+v", u)
			}
			paidUntil, err := time.Parse(time.RFC3339, wantPaidExpire)
			minPaid := beforePay.AddDate(0, 1, 0).Truncate(time.Second)
			maxPaid := afterPay.AddDate(0, 1, 0).Add(time.Second)
			if err != nil || paidUntil.Before(minPaid) || paidUntil.After(maxPaid) {
				t.Fatalf("покупка первой дала не обычный оплаченный месяц: %s (окно %s..%s)",
					wantPaidExpire, minPaid.Format(time.RFC3339), maxPaid.Format(time.RFC3339))
			}
			inv, err := st.GetInvite(ctx, code)
			if err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable ||
				inv.GiftRecipient != 0 || inv.Used != 0 {
				t.Fatalf("покупка первой израсходовала подарок: %+v err=%v", inv, err)
			}
			if att, err := st.GiftAttempt(ctx, code); err != nil || att != nil {
				t.Fatalf("покупка первой оставила попытку подарка: %+v err=%v", att, err)
			}
			requireGiftExternalPaymentCount(t, st, uid, 1)
			if rc, _ := st.GetReceipt(ctx, model.PayMethodYooKassa, extID); rc == nil ||
				rc.State != model.ReceiptCreated {
				t.Fatalf("покупка первой: чек %+v", rc)
			}
		})
	})
}
