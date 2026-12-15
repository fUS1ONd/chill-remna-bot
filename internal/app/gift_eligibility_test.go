package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
)

// Сценарная проверка тикета 04 по одобренному образцу mockups/04-07-check.html:
// общий допуск к подарку, все причины отказа, сбой источника данных с
// повторной проверкой, граница срока и нерасходование кода при отказе.

// fakeGiftPanel — изолированная панель Remnawave для сценариев проверки
// допуска. Знает только seeded учётки по telegram id/имени, умеет отвечать
// сбоем и считать записи: проверка допуска ничего в панели не меняет.
type fakeGiftPanel struct {
	mu     sync.Mutex
	down   bool
	users  map[int64]string
	writes int
}

func newFakeGiftPanel() *fakeGiftPanel {
	return &fakeGiftPanel{users: map[int64]string{}}
}

func (p *fakeGiftPanel) seed(id int64, expireAt string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.users[id] = expireAt
}

func (p *fakeGiftPanel) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
}

func (p *fakeGiftPanel) writeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes
}

func giftPanelUserJSON(id int64, expireAt string) map[string]any {
	return map[string]any{
		"uuid":            fmt.Sprintf("uuid-%d", id),
		"username":        fmt.Sprintf("tg_%d", id),
		"telegramId":      id,
		"email":           "",
		"expireAt":        expireAt,
		"subscriptionUrl": fmt.Sprintf("https://sub/%d", id),
		"status":          "ACTIVE",
	}
}

func (p *fakeGiftPanel) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if p.down {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "panel down"})
			return
		}
		if r.Method != http.MethodGet {
			p.writes++
			_, _ = w.Write([]byte(`{"response":{"uuid":"u","subscriptionUrl":"https://sub/x","expireAt":"2030-01-01T00:00:00Z"}}`))
			return
		}
		path := r.URL.Path
		if rest, ok := strings.CutPrefix(path, "/api/users/by-telegram-id/"); ok {
			id, _ := strconv.ParseInt(rest, 10, 64)
			if exp, found := p.users[id]; found {
				_ = json.NewEncoder(w).Encode(map[string]any{"response": []any{giftPanelUserJSON(id, exp)}})
				return
			}
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		if rest, ok := strings.CutPrefix(path, "/api/users/by-username/"); ok {
			for _, prefix := range []string{"tg_", "rs_"} {
				if idStr, cut := strings.CutPrefix(rest, prefix); cut {
					if id, err := strconv.ParseInt(idStr, 10, 64); err == nil {
						if exp, found := p.users[id]; found {
							_ = json.NewEncoder(w).Encode(map[string]any{"response": giftPanelUserJSON(id, exp)})
							return
						}
					}
				}
			}
			_, _ = w.Write([]byte(`{"response":{}}`))
			return
		}
		if strings.HasPrefix(path, "/api/users/by-email/") {
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func giftCheckTestApp(t *testing.T, panel *fakeGiftPanel) (*App, *fakeMsg, *fakeStore, *bytes.Buffer) {
	t.Helper()
	a, fm, fs, logs := giftOpenTestApp(t)
	if panel == nil {
		panel = newFakeGiftPanel()
	}
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.mu.Unlock()
	return a, fm, fs, logs
}

func openGiftScreenFor(t *testing.T, a *App, fm *fakeMsg, uid int64, code string) string {
	t.Helper()
	before := len(fm.texts)
	a.handleMessage(context.Background(), msgText(uid, "/start inv_"+code))
	got := strings.Join(fm.texts[before:], "\n")
	if got == "" {
		t.Fatalf("экран подарка не отправлен")
	}
	return got
}

func pressGiftButtonFor(t *testing.T, a *App, fm *fakeMsg, uid int64, label string) string {
	t.Helper()
	data := ""
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.Text == label {
				data = b.CallbackData
			}
		}
	}
	if data == "" {
		t.Fatalf("кнопка %q не найдена; последние кнопки: %v", label, fm.lastKB)
	}
	before := len(fm.texts)
	a.handleCallback(context.Background(), cb(uid, data))
	return strings.Join(fm.texts[before:], "\n")
}

func requireGiftScreenText(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("в ответе нет %q:\n%s", want, got)
		}
	}
}

func assertGiftNotConsumed(t *testing.T, fs *fakeStore, code string) {
	t.Helper()
	inv, err := fs.GetInvite(context.Background(), code)
	if err != nil || inv == nil {
		t.Fatalf("подарок не читается: inv=%+v err=%v", inv, err)
	}
	if inv.Used != 0 || inv.Revoked || inv.GiftState != model.GiftStateAvailable ||
		inv.GiftRecipient != 0 || inv.GiftActivatedAt != "" {
		t.Fatalf("проверка потратила или изменила подарок: %+v", inv)
	}
}

func assertGiftNoAccessGranted(t *testing.T, a *App, fs *fakeStore, uid int64) {
	t.Helper()
	if a.accessGranted(context.Background(), uid) {
		t.Fatalf("проверка выдала Доступ %d", uid)
	}
	if u := fs.users[uid]; u != nil && u.Whitelisted {
		t.Fatalf("у пользователя %d появился Доступ: %+v", uid, u)
	}
}

func giftDeadlineSoon() time.Time {
	return time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
}

const (
	giftTerms      = "256 ГБ на два устройства. Без карты и автосписаний. Обход белых списков не входит."
	giftEligible   = "Подарок доступен, если у вас ещё не было подписки или пробного периода. Он заменяет обычный пробный период."
	giftTitle      = "🎁 30 дней VPN в подарок"
	giftNotUsedRef = "Подарок не использован. Можете передать ссылку другу."
)

// Отказы по истории и блокировке показывают точные тексты и кнопки образца,
// не расходуют код и не выдают Доступ или VPN.
func TestGiftCheck_RefusalScreensMatchMockupAndDoNotConsume(t *testing.T) {
	ctx := context.Background()
	const code = "giftcheckrefuse"
	deadline := giftDeadlineSoon()

	cases := []struct {
		name   string
		seed   func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64)
		title  string
		body   string
		extra  string
		noMore bool
	}{
		{
			name: "был триал",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetTrialUsed(ctx, uid, "2026-01-01T00:00:00Z")
			},
			title: "У вас уже был пробный период",
			body:  "Подарок доступен только тем, у кого ещё не было подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "реальный прошлый триал с учёткой в панели",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetTrialUsed(ctx, uid, "2026-01-01T00:00:00Z")
				_ = fs.SetSubExpiry(ctx, uid, "2026-01-04T00:00:00Z", "trial")
				_ = fs.AddPayment(ctx, &model.Payment{
					TelegramID: uid, Method: model.PayMethodTrial, Months: 0,
					Amount: "—", Status: model.PaymentPaid, CreatedAt: "2026-01-01T00:00:00Z",
				})
				panel.seed(uid, "2026-01-04T00:00:00Z")
			},
			title: "У вас уже был пробный период",
			body:  "Подарок доступен только тем, у кого ещё не было подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "истёкшая подписка в локальной истории",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetSubExpiry(ctx, uid, "2025-01-01T00:00:00Z", "paid")
			},
			title: "У вас уже была подписка",
			body:  "Подарок можно получить только до первой подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "платёж за подписку без срока",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.AddPayment(ctx, &model.Payment{
					TelegramID: uid, Method: model.PayMethodYooKassa, Months: 1,
					Amount: "250", Status: model.PaymentPaid, CreatedAt: "2025-01-01T00:00:00Z",
				})
			},
			title: "У вас уже была подписка",
			body:  "Подарок можно получить только до первой подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "истёкшая подписка в панели",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				panel.seed(uid, "2025-01-01T00:00:00Z")
			},
			title: "У вас уже была подписка",
			body:  "Подарок можно получить только до первой подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "прошлый подарок",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				createGift(t, fs, "pastgift04", deadline, func(inv *model.Invite) {
					inv.GiftState = model.GiftStateActivated
					inv.GiftRecipient = uid
					inv.GiftActivatedAt = "2026-01-01T00:00:00Z"
				})
			},
			title: "У вас уже была подписка",
			body:  "Подарок можно получить только до первой подписки или пробного периода.",
			extra: giftNotUsedRef,
		},
		{
			name: "блокировка",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetBlocked(ctx, uid, true)
			},
			title:  "Активация недоступна",
			body:   "Для этого аккаунта доступ ограничен. Если это ошибка, обратитесь в поддержку.",
			noMore: true,
		},
		{
			name: "отклонённый веб-доступ",
			seed: func(t *testing.T, a *App, fm *fakeMsg, fs *fakeStore, panel *fakeGiftPanel, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetWebDenied(ctx, uid, true)
			},
			title:  "Активация недоступна",
			body:   "Для этого аккаунта доступ ограничен. Если это ошибка, обратитесь в поддержку.",
			noMore: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			panel := newFakeGiftPanel()
			a, fm, fs, logs := giftCheckTestApp(t, panel)
			const uid = int64(1000002001)
			createGift(t, fs, code, deadline, nil)
			c.seed(t, a, fm, fs, panel, uid)

			openGiftScreenFor(t, a, fm, uid, code)
			got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
			requireGiftScreenText(t, got, c.title, c.body)
			if c.extra != "" {
				requireGiftScreenText(t, got, c.extra)
			}
			if c.noMore && strings.Contains(got, "Можете передать ссылку другу") {
				t.Fatalf("на экране блокировки лишняя строка про передачу ссылки:\n%s", got)
			}
			if len(fm.lastKB) != 0 {
				t.Fatalf("на отказе не должно быть кнопок: %v", fm.lastKB)
			}
			assertGiftNotConsumed(t, fs, code)
			assertGiftNoAccessGranted(t, a, fs, uid)
			if panel.writeCount() != 0 {
				t.Fatalf("проверка писала в панель: %d", panel.writeCount())
			}
			if strings.Contains(logs.String(), code) {
				t.Fatalf("код подарка попал в лог:\n%s", logs.String())
			}
		})
	}
}

const i18nRuBtnActivate = "🎁 Активировать"
const i18nRuBtnRetry = "Проверить ещё раз"

// Новичок и пользователь с Доступом без подписок допускаются; чужая история
// не связанного аккаунта не мешает. Условия и срок — как в образце 01.
func TestGiftCheck_EligibleNewcomerAndAccessWithoutSubscription(t *testing.T) {
	ctx := context.Background()
	const code = "giftcheckeligible"
	deadline := giftDeadlineSoon()
	wantDeadline := formatGiftTestDeadline(deadline)

	for _, c := range []struct {
		name   string
		hasAcc bool
		seed   func(t *testing.T, fs *fakeStore, uid int64)
	}{
		{
			name: "новичок",
			seed: func(t *testing.T, fs *fakeStore, uid int64) {},
		},
		{
			name:   "Доступ без подписок",
			hasAcc: true,
			seed: func(t *testing.T, fs *fakeStore, uid int64) {
				_ = fs.UpsertUser(ctx, uid)
				_ = fs.SetWhitelisted(ctx, uid, true)
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			panel := newFakeGiftPanel()
			a, fm, fs, logs := giftCheckTestApp(t, panel)
			const uid = int64(1000002002)
			createGift(t, fs, code, deadline, nil)
			c.seed(t, fs, uid)
			// Чужой аккаунт с триалом и подпиской не связан с получателем.
			const stranger = int64(1000002099)
			_ = fs.UpsertUser(ctx, stranger)
			_ = fs.SetTrialUsed(ctx, stranger, "2026-01-01T00:00:00Z")
			_ = fs.SetSubExpiry(ctx, stranger, "2025-01-01T00:00:00Z", "paid")
			_ = fs.AddPayment(ctx, &model.Payment{
				TelegramID: stranger, Method: model.PayMethodYooKassa, Months: 1,
				Amount: "250", Status: model.PaymentPaid, CreatedAt: "2025-01-01T00:00:00Z",
			})

			opened := openGiftScreenFor(t, a, fm, uid, code)
			requireGiftScreenText(t, opened, giftTitle, giftTerms, giftEligible, wantDeadline)
			if !strings.Contains(strings.Join(fm.buttonLabels(), "\n"), i18nRuBtnActivate) {
				t.Fatalf("на экране подходящего человека нет кнопки активации: %v", fm.lastKB)
			}
			// Одно нажатие запускает выдачу; при недоступном скваде в имитаторе
			// панели выдачи нет, но и отказа по истории нет.
			got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
			requireGiftScreenText(t, got, "Активируем подарок…", "Обычные серверы временно недоступны",
				"Подарок не использован. Попробуйте позже по той же ссылке.")
			for _, refused := range []string{"У вас уже был пробный период", "У вас уже была подписка", "Активация недоступна", "Не удалось проверить аккаунт"} {
				if strings.Contains(got, refused) {
					t.Fatalf("подходящему получателю показан отказ %q:\n%s", refused, got)
				}
			}
			assertGiftNotConsumed(t, fs, code)
			if c.hasAcc {
				if u := fs.users[uid]; u == nil || !u.Whitelisted {
					t.Fatalf("существующий Доступ потерян: %+v", u)
				}
			} else {
				assertGiftNoAccessGranted(t, a, fs, uid)
			}
			if panel.writeCount() != 0 {
				t.Fatalf("проверка выдала что-то в панели: %d", panel.writeCount())
			}
			if u := fs.users[uid]; u != nil && (u.SubExpireAt != "" || u.TrialUsedAt != "") {
				t.Fatalf("проверка записала подписку/триал: %+v", u)
			}
			if strings.Contains(logs.String(), code) {
				t.Fatalf("код подарка попал в лог:\n%s", logs.String())
			}
		})
	}
}

// Отказ по истории связанного аккаунта (связка Telegram ↔ web_users /
// перенесённый аккаунт) исключает выдачу, но не раскрывает чужие данные.
func TestGiftCheck_LinkedAccountHistoryAndNoDataLeak(t *testing.T) {
	ctx := context.Background()
	const code = "giftchecklinked"
	deadline := giftDeadlineSoon()
	panel := newFakeGiftPanel()
	a, fm, fs, logs := giftCheckTestApp(t, panel)
	const uid = int64(1000002003)
	const oldID = int64(-1000002003)
	createGift(t, fs, code, deadline, nil)

	// Аккаунт кабинета переехал на Telegram: старый номер остался связанным.
	if err := fs.CreateWebUser(ctx, &model.WebUser{
		TgID: uid, Email: "old-owner@example.com", PassHash: "x",
		CreatedAt: "2026-01-01T00:00:00Z", VerifiedAt: "2026-01-01T00:00:00Z", PrevTgID: oldID,
	}); err != nil {
		t.Fatal(err)
	}
	_ = fs.UpsertUser(ctx, oldID)
	fs.users[oldID].FirstName = "ЧужоеИмя"
	fs.users[oldID].Username = "otherperson"
	fs.users[oldID].SubExpireAt = "2025-01-01T00:00:00Z"
	_ = fs.SetTrialUsed(ctx, oldID, "2025-01-01T00:00:00Z")

	openGiftScreenFor(t, a, fm, uid, code)
	got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "У вас уже была подписка",
		"Подарок можно получить только до первой подписки или пробного периода.", giftNotUsedRef)
	for _, secret := range []string{"ЧужоеИмя", "otherperson", "old-owner@example.com", strconv.FormatInt(oldID, 10)} {
		if strings.Contains(got, secret) {
			t.Fatalf("в ответе раскрыты данные связанного аккаунта %q:\n%s", secret, got)
		}
	}
	assertGiftNotConsumed(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)
	if panel.writeCount() != 0 {
		t.Fatalf("проверка писала в панель: %d", panel.writeCount())
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Сбой панели не принимается за отсутствие истории: отказ повторяемый, с
// кнопкой «Проверить ещё раз», которая перепроверяет и ничего не активирует.
func TestGiftCheck_SourceFailureAndRetryWithoutActivation(t *testing.T) {
	ctx := context.Background()
	const code = "giftcheckretry"
	deadline := giftDeadlineSoon()
	wantDeadline := formatGiftTestDeadline(deadline)
	panel := newFakeGiftPanel()
	a, fm, fs, logs := giftCheckTestApp(t, panel)
	const uid = int64(1000002004)
	createGift(t, fs, code, deadline, nil)
	panel.setDown(true)

	openGiftScreenFor(t, a, fm, uid, code)
	got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "Не удалось проверить аккаунт",
		"Подарок не использован. Попробуйте ещё раз через несколько минут.")
	if !containsString(giftKeyboardLabels(fm.lastKB), i18nRuBtnRetry) {
		t.Fatalf("на сбое нет кнопки «Проверить ещё раз»: %v", fm.lastKB)
	}
	assertGiftNotConsumed(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)

	panel.setDown(false)
	got = pressGiftButtonFor(t, a, fm, uid, i18nRuBtnRetry)
	requireGiftScreenText(t, got, "Проверяем аккаунт…", giftTitle, giftTerms, giftEligible, wantDeadline)
	assertGiftNotConsumed(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)
	if panel.writeCount() != 0 {
		t.Fatalf("повторная проверка писала в панель: %d", panel.writeCount())
	}
	if u := fs.users[uid]; u != nil && (u.SubExpireAt != "" || u.TrialUsedAt != "") {
		t.Fatalf("повторная проверка записала подписку/триал: %+v", u)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
	_ = ctx
}

// Ошибка БД при чтении истории — тот же повторяемый отказ с кнопкой проверки,
// а не «истории нет».
func TestGiftCheck_DatabaseFailureIsRetryable(t *testing.T) {
	ctx := context.Background()
	const code = "giftcheckdb"
	deadline := giftDeadlineSoon()
	panel := newFakeGiftPanel()
	a, fm, _, _ := giftCheckTestApp(t, panel)
	path := filepath.Join(t.TempDir(), "gift.db")
	st, err := storage.Open(model.DBSQLite, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a.store = st
	inv := &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		Grant: model.InviteGrantGift, GiftBatch: "b", GiftNumber: 1,
	}
	if err := st.CreateInvite(ctx, inv); err != nil {
		t.Fatal(err)
	}
	const uid = int64(1000002005)
	openGiftScreenFor(t, a, fm, uid, code)

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, "DROP TABLE payments"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "Не удалось проверить аккаунт",
		"Подарок не использован. Попробуйте ещё раз через несколько минут.")
	if len(fm.lastKB) == 0 || len(fm.lastKB[0]) == 0 || fm.lastKB[0][0].Text != i18nRuBtnRetry {
		t.Fatalf("на сбое БД нет кнопки «Проверить ещё раз»: %v", fm.lastKB)
	}
	gotInv, err := st.GetInvite(ctx, code)
	if err != nil || gotInv == nil || gotInv.Used != 0 || gotInv.GiftState != model.GiftStateAvailable ||
		gotInv.GiftRecipient != 0 || gotInv.GiftActivatedAt != "" {
		t.Fatalf("сбой БД потратил или изменил подарок: %+v err=%v", gotInv, err)
	}
}

// Граница срока проверяется на сервере: до окончания активация допустима,
// в момент окончания и после — просрочена; отзыв и расход тоже исключают.
// Отказ по истории не расходует код: следующий подходящий человек проходит
// проверку по тому же подарку.
func TestGiftCheck_TimeBoundaryAndNextEligibleAfterRefusal(t *testing.T) {
	ctx := context.Background()
	panel := newFakeGiftPanel()
	a, fm, fs, logs := giftCheckTestApp(t, panel)

	// За секунду до конца (с запасом больше секунды, чтобы не зависеть от
	// миллисекунд тестового прогона).
	const codeSoon = "giftchecksoon"
	soon := time.Now().UTC().Truncate(time.Second).Add(2 * time.Second)
	createGift(t, fs, codeSoon, soon, nil)
	const uid = int64(1000002006)
	opened := openGiftScreenFor(t, a, fm, uid, codeSoon)
	requireGiftScreenText(t, opened, giftTitle, giftTerms, giftEligible, formatGiftTestDeadline(soon))
	got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "Активируем подарок…", "Обычные серверы временно недоступны")
	if strings.Contains(got, "Срок активации истёк") {
		t.Fatalf("за секунду до окончания подарок уже просрочен:\n%s", got)
	}
	assertGiftNotConsumed(t, fs, codeSoon)

	// Ровно в момент окончания (начало текущей секунды уже наступило).
	const codeEnd = "giftcheckend"
	atEnd := time.Now().UTC().Truncate(time.Second)
	createGift(t, fs, codeEnd, atEnd, nil)
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":act:"+codeEnd))
	got = strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, got, "Срок активации истёк", "Забрать подарок можно было до "+formatGiftTestDeadline(atEnd)+".")
	assertGiftNotConsumedForGift(t, fs, codeEnd)
	assertGiftNoAccessGranted(t, a, fs, uid)

	// Отозванный и уже активированный подарок отклоняются.
	const codeRevoked = "giftcheckrevoked"
	revokedAt := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	createGift(t, fs, codeRevoked, revokedAt, func(inv *model.Invite) { inv.Revoked = true })
	before = len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":act:"+codeRevoked))
	got = strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, got, "Подарок отозван", "Эта ссылка больше не действует. Свяжитесь с тем, кто отправил подарок.")

	const codeTaken = "giftchecktaken"
	createGift(t, fs, codeTaken, revokedAt, func(inv *model.Invite) {
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = 777
		inv.GiftActivatedAt = "2026-01-01T00:00:00Z"
	})
	before = len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":act:"+codeTaken))
	got = strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, got, "Подарок уже активирован", "Второй раз забрать его нельзя. Если это были вы, откройте подписку в том же аккаунте.")

	// Отказ по истории не расходует код: следующий подходящий человек
	// проходит проверку по тому же подарку.
	const codeReusable = "giftcheckreuse"
	reusableUntil := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	createGift(t, fs, codeReusable, reusableUntil, nil)
	const refused = int64(1000002007)
	_ = fs.UpsertUser(ctx, refused)
	_ = fs.SetTrialUsed(ctx, refused, "2025-01-01T00:00:00Z")
	openGiftScreenFor(t, a, fm, refused, codeReusable)
	got = pressGiftButtonFor(t, a, fm, refused, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "У вас уже был пробный период", giftNotUsedRef)
	assertGiftNotConsumed(t, fs, codeReusable)

	const suitable = int64(1000002008)
	opened = openGiftScreenFor(t, a, fm, suitable, codeReusable)
	requireGiftScreenText(t, opened, giftTitle, giftTerms, giftEligible, formatGiftTestDeadline(reusableUntil))
	got = pressGiftButtonFor(t, a, fm, suitable, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "Обычные серверы временно недоступны")
	assertGiftNotConsumed(t, fs, codeReusable)
	assertGiftNoAccessGranted(t, a, fs, suitable)
	if panel.writeCount() != 0 {
		t.Fatalf("проверка писала в панель: %d", panel.writeCount())
	}
	for _, secret := range []string{codeSoon, codeEnd, codeRevoked, codeTaken, codeReusable} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("код подарка %q попал в лог:\n%s", secret, logs.String())
		}
	}
}

func assertGiftNotConsumedForGift(t *testing.T, fs *fakeStore, code string) {
	t.Helper()
	inv, err := fs.GetInvite(context.Background(), code)
	if err != nil || inv == nil {
		t.Fatalf("подарок не читается: inv=%+v err=%v", inv, err)
	}
	if inv.Used != 0 || inv.GiftState == model.GiftStateActivated || inv.GiftRecipient != 0 || inv.GiftActivatedAt != "" {
		t.Fatalf("проверка потратила подарок: %+v", inv)
	}
}

// Точная граница срока на серверных часах: за секунду до окончания ещё
// допустимо, ровно в момент окончания — уже просрочено.
func TestGiftCheck_ServerTimeExactBoundary(t *testing.T) {
	ctx := context.Background()
	panel := newFakeGiftPanel()
	a, fm, fs, _ := giftCheckTestApp(t, panel)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const code = "giftcheckexact"
	createGift(t, fs, code, deadline, nil)
	const uid = int64(1000002010)

	now := deadline.Add(-time.Second)
	a.now = func() time.Time { return now }
	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, giftTitle, giftTerms, giftEligible, formatGiftTestDeadline(deadline))
	got := pressGiftButtonFor(t, a, fm, uid, i18nRuBtnActivate)
	requireGiftScreenText(t, got, "Обычные серверы временно недоступны")
	if strings.Contains(got, "Срок активации истёк") {
		t.Fatalf("за секунду до окончания подарок уже просрочен:\n%s", got)
	}
	assertGiftNotConsumed(t, fs, code)

	now = deadline
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":act:"+code))
	got = strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, got, "Срок активации истёк", "Забрать подарок можно было до "+formatGiftTestDeadline(deadline)+".")
	assertGiftNotConsumedForGift(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)
}
