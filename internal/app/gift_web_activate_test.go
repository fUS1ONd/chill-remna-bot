package app

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
)

// Сценарная проверка тикета 08 по одобренному образцу
// mockups/05-06-08-10-11.html: подтверждённый веб-аккаунт активирует подарок
// без Telegram, получает одну подарочную подписку с параметрами 05, повтор
// ведёт к той же подписке, другой человек её не получает, а отказ по истории,
// истечение во время просмотра, подтверждённый сбой и ожидание сверки не
// расходуют подарок и не начисляют срок дважды.

const (
	gwaNow      = "2026-12-15T15:00:00Z"
	gwaDeadline = "2027-01-14T15:00:00Z"
	gwaUntil    = "14 января 2027, 18:00 МСК"
)

func giftWebActivateNow(t *testing.T) time.Time {
	t.Helper()
	now, err := time.Parse(time.RFC3339, gwaNow)
	if err != nil {
		t.Fatal(err)
	}
	return now
}

func giftWebActivateSetup(t *testing.T) (*App, *fakeMsg, storage.Storage, *giftActivationPanel, *smtpCapture, *syncLog) {
	t.Helper()
	ctx := context.Background()
	a, fm, _, mail, logs := giftWebScenarioApp(t)
	st, err := storage.Open(model.DBSQLite, filepath.Join(t.TempDir(), "gift-web.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a.store = st
	panel := newGiftActivationPanel()
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.botCfg.Trial.Enabled = true
	a.botCfg.Trial.Days = 3
	a.botCfg.Trial.TrafficGB = 5
	a.botCfg.Plan.ActiveInternalSquads = []string{acWLSquadUUID}
	a.botCfg.Plan.ExternalSquadUUID = "ext-wl"
	a.mu.Unlock()
	a.now = func() time.Time { return giftWebActivateNow(t) }
	return a, fm, st, panel, mail, logs
}

func giftWebActivateCreate(t *testing.T, st storage.Storage, code string) {
	t.Helper()
	ctx := context.Background()
	now := giftWebActivateNow(t)
	deadline, err := time.Parse(time.RFC3339, gwaDeadline)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInvite(ctx, &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339), Grant: model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
}

func giftWebActivateRegister(t *testing.T, base, email, code string) string {
	t.Helper()
	body := fmt.Sprintf(`{"email":%q,"password":"password1","start":"inv_%s"}`, email, code)
	_, resp := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/auth/register", "", body, http.StatusOK)
	token, _ := resp["token"].(string)
	if token == "" {
		t.Fatalf("регистрация %s не дала пропуск: %v", email, resp)
	}
	return token
}

func giftWebActivateVerify(t *testing.T, a *App, mail *smtpCapture, base, email string) {
	t.Helper()
	a.waitMail()
	tok := verifyTokenFromMail(t, latestMailFor(t, mail, email))
	giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/email/verify", "", fmt.Sprintf(`{"token":%q}`, tok), http.StatusOK)
}

func giftWebActivateHTTP(t *testing.T, base, token, code string) map[string]any {
	t.Helper()
	_, resp := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/gift/activate", token,
		fmt.Sprintf(`{"code":%q}`, code), http.StatusOK)
	if s := fmt.Sprint(resp); strings.Contains(s, code) {
		t.Fatalf("ответ активации раскрыл код подарка: %s", s)
	}
	return resp
}

func giftWebPreview(t *testing.T, base, token, code string) map[string]any {
	t.Helper()
	_, resp := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/gift?inv="+code, token, "", http.StatusOK)
	if s := fmt.Sprint(resp); strings.Contains(s, code) {
		t.Fatalf("ответ предпросмотра раскрыл код подарка: %s", s)
	}
	return resp
}

// Веб первым: подтверждённый почтовый аккаунт получает подписку с параметрами
// 05, видит дату, остаток трафика и ссылку подключения; в панели одна
// подписка, а платежей, чеков и автосписаний нет.
func TestGiftWebActivate_WebFirstMockupAndComposition(t *testing.T) {
	ctx := context.Background()
	a, _, st, panel, mail, logs := giftWebActivateSetup(t)
	const code = "webactgiftone"
	const email = "buyer@example.com"
	giftWebActivateCreate(t, st, code)
	base := startGiftWebServer(t, a, a.log)

	token := giftWebActivateRegister(t, base, email, code)
	// До подтверждения почты полный кабинет закрыт, а прямой запрос
	// активации отвергается сервером и не расходует подарок.
	_, me := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/me", token, "", http.StatusForbidden)
	if me["access_denied"] != true {
		t.Fatalf("полный кабинет открыт до подтверждения почты: %v", me)
	}
	status, actErr := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/gift/activate", token,
		fmt.Sprintf(`{"code":%q}`, code), http.StatusForbidden)
	if status != http.StatusForbidden || !strings.Contains(fmt.Sprint(actErr["error"]), "почт") {
		t.Fatalf("активация без подтверждения почты: код %d ответ %v", status, actErr)
	}
	if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.Used != 0 || inv.GiftRecipient != 0 {
		t.Fatalf("подарок изменён до подтверждения почты: %+v err=%v", inv, err)
	}

	giftWebActivateVerify(t, a, mail, base, email)
	_, preview := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/gift?inv="+code, "", "", http.StatusOK)
	if preview["state"] != model.GiftStatusAvailable || preview["deadline"] != gwaUntil {
		t.Fatalf("предпросмотр до активации: %v", preview)
	}

	resp := giftWebActivateHTTP(t, base, token, code)
	if resp["state"] != model.GiftStatusActivated || resp["outcome"] != GiftOutcomeActivated {
		t.Fatalf("ответ успешной активации: %v, ждали state=activated outcome=%s", resp, GiftOutcomeActivated)
	}
	if resp["until"] != gwaUntil || resp["verified"] != true {
		t.Fatalf("ответ успеха без даты/подтверждения: %v", resp)
	}
	if s := fmt.Sprint(resp); strings.Contains(s, email) {
		t.Fatalf("ответ активации раскрыл личные данные: %s", s)
	}

	wu, err := st.GetWebUserByEmail(ctx, email)
	if err != nil || wu == nil {
		t.Fatalf("почтовый аккаунт не найден: %+v err=%v", wu, err)
	}
	id := wu.TgID
	if id >= 0 {
		t.Fatalf("почтовый аккаунт получил не отрицательный id: %d", id)
	}
	pu := panel.userByUsername(fmt.Sprintf("tg_%d", id))
	if pu == nil {
		t.Fatalf("в панели нет подписки почтового аккаунта tg_%d", id)
	}
	const wantExpire = "2027-01-14T15:00:00Z"
	if pu.ExpireAt != wantExpire {
		t.Fatalf("срок подписки в панели %q, ждали %q", pu.ExpireAt, wantExpire)
	}
	if pu.Traffic != int64(256)<<30 {
		t.Fatalf("трафик подписки %d, ждали 256 ГБ", pu.Traffic)
	}
	if pu.Strategy != "NO_RESET" {
		t.Fatalf("стратегия трафика %q, ждали NO_RESET", pu.Strategy)
	}
	if pu.HWID == nil || *pu.HWID != 2 {
		t.Fatalf("лимит устройств %v, ждали 2", pu.HWID)
	}
	if len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
		t.Fatalf("сквады подписки %v, ждали только users_squad %q", pu.Squads, acUsersSquadUUID)
	}
	if pu.External != "" {
		t.Fatalf("у подписки остался внешний сквад: %q", pu.External)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("панель после веб-активации: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	inv, err := st.GetInvite(ctx, code)
	if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
		inv.GiftRecipient != id || inv.Used == 0 || inv.GiftActivatedAt == "" {
		t.Fatalf("подарок после веб-активации: %+v err=%v", inv, err)
	}
	u, err := st.GetUser(ctx, id)
	if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire ||
		u.TrialUsedAt == "" || u.GiftEntry || u.Balance != 0 {
		t.Fatalf("пользователь после веб-активации: %+v err=%v", u, err)
	}
	if _, total, err := st.ListUserPayments(ctx, id, 10, 0); err != nil || total != 0 {
		t.Fatalf("веб-активация создала платёж: total=%d err=%v", total, err)
	}
	if paid, err := st.PaidPayments(ctx); err != nil || len(paid) != 0 {
		t.Fatalf("веб-активация создала оплату: %+v err=%v", paid, err)
	}
	if ap, err := st.GetAutoPay(ctx, id); err != nil || ap != nil {
		t.Fatalf("веб-активация создала автосписание: %+v err=%v", ap, err)
	}

	// После успеха полный кабинет открыт, видны срок, остаток и подключение.
	_, me = giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/me", token, "", http.StatusOK)
	if me["tg_id"] == nil {
		t.Fatalf("после активации профиль не открылся: %v", me)
	}
	_, sub := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", token, "", http.StatusOK)
	if sub["active"] != true || sub["traffic_ok"] != true ||
		numberInt64(sub["traffic_limit"]) != int64(256)<<30 || numberInt64(sub["traffic_used"]) != 0 ||
		numberInt64(sub["device_limit"]) != 2 ||
		numberInt64(sub["expire_ts"]) != time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC).Unix() ||
		!strings.Contains(fmt.Sprint(sub["sub_url"]), fmt.Sprintf("tg_%d", id)) {
		t.Fatalf("подписка в кабинете после успеха: %v", sub)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Порядок каналов: веб первым и Telegram первым. Повтор тем же аккаунтом
// показывает ту же подписку без второго начисления, другой человек её не
// получает, личные данные не раскрываются.
func TestGiftWebActivate_RepeatOtherAndOrder(t *testing.T) {
	t.Run("веб первым", func(t *testing.T) {
		ctx := context.Background()
		a, fm, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactgiftorder1"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)

		tokenA := giftWebActivateRegister(t, base, "winner@example.com", code)
		tokenB := giftWebActivateRegister(t, base, "stranger@example.com", code)
		tokenU := giftWebActivateRegister(t, base, "unverified@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "winner@example.com")
		giftWebActivateVerify(t, a, mail, base, "stranger@example.com")

		resp := giftWebActivateHTTP(t, base, tokenA, code)
		if resp["outcome"] != GiftOutcomeActivated || resp["until"] != gwaUntil {
			t.Fatalf("первая веб-активация: %v", resp)
		}
		repeat := giftWebActivateHTTP(t, base, tokenA, code)
		if repeat["outcome"] != GiftOutcomeAlreadyOwn || repeat["until"] != gwaUntil ||
			repeat["state"] != model.GiftStatusActivated {
			t.Fatalf("повтор победителя: %v", repeat)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("повтор веб-активации затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		other := giftWebActivateHTTP(t, base, tokenB, code)
		if other["state"] != model.GiftStatusActivated || other["until"] != nil {
			t.Fatalf("другой человек после веб-активации: %v", other)
		}
		idA := mustWebID(t, st, "winner@example.com")
		if s := fmt.Sprint(other); strings.Contains(s, "winner@example.com") ||
			strings.Contains(s, fmt.Sprintf("tg_%d", idA)) {
			t.Fatalf("чужой ответ раскрыл победителя: %s", s)
		}
		wuB, err := st.GetWebUserByEmail(ctx, "stranger@example.com")
		if err != nil || wuB == nil {
			t.Fatalf("аккаунт второго человека не найден: %+v err=%v", wuB, err)
		}
		if u, _ := st.GetUser(ctx, wuB.TgID); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("другой человек получил Доступ/подписку: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("чужой запрос затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		// Повторное открытие ссылки: победитель видит свой исход и дату, а
		// чужие и неподтверждённые аккаунты — только обычное состояние без 403
		// и без чужих данных.
		previewA := giftWebPreview(t, base, tokenA, code)
		if previewA["state"] != model.GiftStatusActivated ||
			previewA["outcome"] != GiftOutcomeAlreadyOwn || previewA["until"] != gwaUntil {
			t.Fatalf("предпросмотр победителя: %v", previewA)
		}
		for name, tok := range map[string]string{"чужой": tokenB, "неподтверждённый": tokenU} {
			preview := giftWebPreview(t, base, tok, code)
			if preview["state"] != model.GiftStatusActivated ||
				preview["outcome"] != nil || preview["until"] != nil {
				t.Fatalf("предпросмотр (%s): %v", name, preview)
			}
			if s := fmt.Sprint(preview); strings.Contains(s, "winner@example.com") ||
				strings.Contains(s, "stranger@example.com") {
				t.Fatalf("предпросмотр (%s) раскрыл личные данные: %s", name, s)
			}
		}

		// Другой человек в Telegram по той же паре ссылок тоже не получает VPN.
		const otherTG = int64(1000006101)
		before := len(fm.texts)
		a.handleCallback(ctx, cb(otherTG, cbGift+":act:"+code))
		got := strings.Join(fm.texts[before:], "\n")
		requireGiftScreenText(t, got, "Подарок уже активирован")
		if u, _ := st.GetUser(ctx, otherTG); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("Telegram-получатель получил VPN после веб-активации: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("Telegram-повтор после веб-активации затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		// После привязки Telegram аккаунт переезжает на новый номер, но
		// победитель по-прежнему узнаёт свой подарок и его срок.
		const boundTG = int64(1000006199)
		if err := st.MoveAccount(ctx, idA, boundTG); err != nil {
			t.Fatalf("перенос аккаунта после привязки: %v", err)
		}
		linked := a.GiftPreviewFor(ctx, boundTG, code)
		if linked.State != model.GiftStatusActivated || linked.Outcome != GiftOutcomeAlreadyOwn ||
			linked.Until != gwaUntil {
			t.Fatalf("предпросмотр связанного аккаунта: %+v", linked)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("Telegram первым", func(t *testing.T) {
		ctx := context.Background()
		a, fm, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactgiftorder2"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, "late@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "late@example.com")

		const winner = int64(1000006110)
		got := pressGiftActivate(t, a, fm, winner, code)
		requireGiftScreenText(t, got, "🎁 Подарок активирован", "Подписка до "+gwaUntil+".")
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("Telegram-активация: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		repeat := openGiftScreenFor(t, a, fm, winner, code)
		requireGiftScreenText(t, repeat, "Вы уже получили подарок", "Подписка до "+gwaUntil+".")

		resp := giftWebActivateHTTP(t, base, token, code)
		if resp["state"] != model.GiftStatusActivated || resp["until"] != nil {
			t.Fatalf("веб после Telegram-активации: %v", resp)
		}
		previewLate := giftWebPreview(t, base, token, code)
		if previewLate["state"] != model.GiftStatusActivated ||
			previewLate["outcome"] != nil || previewLate["until"] != nil {
			t.Fatalf("предпросмотр чужого после Telegram-активации: %v", previewLate)
		}
		winnerPreview := a.GiftPreviewFor(ctx, winner, code)
		if winnerPreview.State != model.GiftStatusActivated ||
			winnerPreview.Outcome != GiftOutcomeAlreadyOwn || winnerPreview.Until != gwaUntil {
			t.Fatalf("предпросмотр победителя из Telegram: %+v", winnerPreview)
		}
		wu, err := st.GetWebUserByEmail(ctx, "late@example.com")
		if err != nil || wu == nil {
			t.Fatalf("веб-аккаунт не найден: %+v err=%v", wu, err)
		}
		if u, _ := st.GetUser(ctx, wu.TgID); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("веб-аккаунт получил VPN после Telegram-победителя: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("веб после Telegram-активации затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if s := fmt.Sprint(resp); strings.Contains(s, "late@example.com") {
			t.Fatalf("ответ веб-активации раскрыл личные данные: %s", s)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}

func mustWebID(t *testing.T, st storage.Storage, email string) int64 {
	t.Helper()
	wu, err := st.GetWebUserByEmail(context.Background(), email)
	if err != nil || wu == nil {
		t.Fatalf("аккаунт %s не найден: %+v err=%v", email, wu, err)
	}
	return wu.TgID
}

// Отказ по истории, истечение за время просмотра, подтверждённый сбой панели,
// недоступный сквад и ожидание сверки: подарок не расходуется, повтор не
// начисляет срок второй раз, а подходящий получатель может забрать подарок.
func TestGiftWebActivate_RefusalsFailureAndChecking(t *testing.T) {
	ctx := context.Background()
	deadline, err := time.Parse(time.RFC3339, gwaDeadline)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("отказ по истории не расходует подарок", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			prepare func(t *testing.T, st storage.Storage, id int64)
			want    string
		}{
			{
				name: "был триал",
				prepare: func(t *testing.T, st storage.Storage, id int64) {
					t.Helper()
					if err := st.SetTrialUsed(ctx, id, "2025-01-01T00:00:00Z"); err != nil {
						t.Fatal(err)
					}
				},
				want: GiftCheckTrial,
			},
			{
				name: "была подписка",
				prepare: func(t *testing.T, st storage.Storage, id int64) {
					t.Helper()
					if err := st.SetSubExpiry(ctx, id, "2025-01-01T00:00:00Z", "paid"); err != nil {
						t.Fatal(err)
					}
				},
				want: GiftCheckSubscribed,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, _, st, panel, mail, logs := giftWebActivateSetup(t)
				const code = "webactrefusal"
				giftWebActivateCreate(t, st, code)
				base := startGiftWebServer(t, a, a.log)
				token := giftWebActivateRegister(t, base, "history@example.com", code)
				giftWebActivateVerify(t, a, mail, base, "history@example.com")
				id := mustWebID(t, st, "history@example.com")
				tc.prepare(t, st, id)
				beforeUser, _ := st.GetUser(ctx, id)

				resp := giftWebActivateHTTP(t, base, token, code)
				if resp["outcome"] != tc.want || resp["state"] != model.GiftStatusAvailable {
					t.Fatalf("отказ по истории: %v, ждали outcome=%s", resp, tc.want)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
					t.Fatalf("отказ по истории тронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
					t.Fatalf("отказ по истории изменил подарок: %+v err=%v", inv, err)
				}
				if att, err := st.GiftAttempt(ctx, code); err != nil || att != nil {
					t.Fatalf("отказ по истории оставил попытку: %+v err=%v", att, err)
				}
				afterUser, _ := st.GetUser(ctx, id)
				if afterUser == nil || beforeUser == nil ||
					afterUser.Whitelisted != beforeUser.Whitelisted ||
					afterUser.SubExpireAt != beforeUser.SubExpireAt ||
					afterUser.TrialUsedAt != beforeUser.TrialUsedAt ||
					afterUser.Balance != beforeUser.Balance {
					t.Fatalf("отказ по истории изменил пользователя: было %+v, стало %+v", beforeUser, afterUser)
				}

				// Подходящий получатель после отказа забирает тот же подарок.
				token2 := giftWebActivateRegister(t, base, "suitable@example.com", code)
				giftWebActivateVerify(t, a, mail, base, "suitable@example.com")
				ok := giftWebActivateHTTP(t, base, token2, code)
				if ok["outcome"] != GiftOutcomeActivated || ok["until"] != gwaUntil {
					t.Fatalf("подходящий получатель после отказа: %v", ok)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("выдача после отказа: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				if strings.Contains(logs.String(), code) {
					t.Fatalf("код подарка попал в лог:\n%s", logs.String())
				}
			})
		}
	})

	t.Run("истечение за время просмотра", func(t *testing.T) {
		a, _, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactexpire"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, "expire@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "expire@example.com")
		_, preview := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/gift?inv="+code, "", "", http.StatusOK)
		if preview["state"] != model.GiftStatusAvailable {
			t.Fatalf("предпросмотр до истечения: %v", preview)
		}
		a.now = func() time.Time { return deadline }
		resp := giftWebActivateHTTP(t, base, token, code)
		if resp["state"] != model.GiftStatusExpired || resp["outcome"] != model.GiftStatusExpired {
			t.Fatalf("активация на границе срока: %v", resp)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
			t.Fatalf("истёкший подарок тронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("истёкший подарок изменился: %+v err=%v", inv, err)
		}
		id := mustWebID(t, st, "expire@example.com")
		if u, _ := st.GetUser(ctx, id); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("истёкший подарок выдал Доступ: %+v", u)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("подтверждённый отказ панели освобождает подарок", func(t *testing.T) {
		a, _, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactrefused"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, "refused@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "refused@example.com")
		panel.setWriteStatus(http.StatusInternalServerError)

		resp := giftWebActivateHTTP(t, base, token, code)
		if resp["outcome"] != GiftOutcomeRefused || resp["state"] != model.GiftStatusAvailable {
			t.Fatalf("подтверждённый отказ панели: %v", resp)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
			t.Fatalf("отказ панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("отказ панели изменил подарок: %+v err=%v", inv, err)
		}
		if att, err := st.GiftAttempt(ctx, code); err != nil || att != nil {
			t.Fatalf("отказ панели оставил попытку: %+v err=%v", att, err)
		}

		panel.setWriteStatus(0)
		ok := giftWebActivateHTTP(t, base, token, code)
		if ok["outcome"] != GiftOutcomeActivated || ok["until"] != gwaUntil {
			t.Fatalf("повтор после отказа панели: %v", ok)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 2 || writes != 1 || users != 1 {
			t.Fatalf("повтор после отказа: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("нужный сквад недоступен", func(t *testing.T) {
		a, _, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactsquads"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, "squads@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "squads@example.com")
		panel.setSquads(giftPanelSquad{UUID: acWLSquadUUID, Name: "WL servers"})

		resp := giftWebActivateHTTP(t, base, token, code)
		if resp["outcome"] != GiftOutcomeSquadUnavailable || resp["state"] != model.GiftStatusAvailable {
			t.Fatalf("недоступный сквад: %v", resp)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
			t.Fatalf("недоступный сквад тронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("недоступный сквад изменил подарок: %+v err=%v", inv, err)
		}
		panel.setSquads(giftPanelSquad{UUID: acUsersSquadUUID, Name: acUsersSquadName}, giftPanelSquad{UUID: acWLSquadUUID, Name: "WL servers"})
		ok := giftWebActivateHTTP(t, base, token, code)
		if ok["outcome"] != GiftOutcomeActivated {
			t.Fatalf("повтор после возврата сквада: %v", ok)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("ожидание сверки без повторного начисления", func(t *testing.T) {
		a, _, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "webactchecking"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		tokenA := giftWebActivateRegister(t, base, "first@example.com", code)
		tokenB := giftWebActivateRegister(t, base, "second@example.com", code)
		giftWebActivateVerify(t, a, mail, base, "first@example.com")
		giftWebActivateVerify(t, a, mail, base, "second@example.com")
		panel.setWriteMode("drop")

		resp := giftWebActivateHTTP(t, base, tokenA, code)
		if resp["state"] != model.GiftStatusChecking || resp["outcome"] != GiftOutcomeChecking {
			t.Fatalf("потеря ответа панели: %v", resp)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("потеря ответа: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if att, err := st.GiftAttempt(ctx, code); err != nil || att == nil || att.State != model.GiftAttemptUncertain {
			t.Fatalf("попытка после потери ответа: %+v err=%v", att, err)
		}
		if inv, err := st.GetInvite(ctx, code); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("подарок после потери ответа: %+v err=%v", inv, err)
		}
		_, preview := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/gift?inv="+code, "", "", http.StatusOK)
		if preview["state"] != model.GiftStatusChecking {
			t.Fatalf("предпросмотр во время сверки: %v", preview)
		}

		// Пока панель недоступна, кнопка «Проверить статус» и чужой запрос
		// оставляют статус checking и не пишут в панель второй раз.
		panel.setDown(true)
		checkDown := giftWebActivateHTTP(t, base, tokenA, code)
		if checkDown["state"] != model.GiftStatusChecking {
			t.Fatalf("проверка статуса при недоступной панели: %v", checkDown)
		}
		other := giftWebActivateHTTP(t, base, tokenB, code)
		if other["state"] != model.GiftStatusChecking || other["until"] != nil {
			t.Fatalf("чужой запрос во время сверки: %v", other)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("во время сверки панель изменилась: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		wuB, err := st.GetWebUserByEmail(ctx, "second@example.com")
		if err != nil || wuB == nil {
			t.Fatalf("второй аккаунт не найден: %+v err=%v", wuB, err)
		}
		if u, _ := st.GetUser(ctx, wuB.TgID); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("чужой во время сверки получил Доступ: %+v", u)
		}

		// Когда панель снова отвечает, кнопка «Проверить статус» в вебе
		// (CabinetGiftActivate) без ручного recoverGiftAttempts сама сверяется
		// с панелью и возвращает already_owned с исходным сроком, а чужому
		// показывает activated без срока.
		panel.setDown(false)
		checkUp := giftWebActivateHTTP(t, base, tokenA, code)
		if checkUp["state"] != model.GiftStatusActivated || checkUp["outcome"] != GiftOutcomeAlreadyOwn || checkUp["until"] != gwaUntil {
			t.Fatalf("проверка статуса после возврата панели: %v", checkUp)
		}
		otherAfter := giftWebActivateHTTP(t, base, tokenB, code)
		if otherAfter["state"] != model.GiftStatusActivated || otherAfter["until"] != nil {
			t.Fatalf("чужой запрос после сверки: %v", otherAfter)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("сверка создала повторную выдачу: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}
