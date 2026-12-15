package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/storage"
)

// giftBindFailMoveStore — настоящее хранилище, у которого падает только
// перенос аккаунта: проверяем откат панели после записи.
type giftBindFailMoveStore struct{ storage.Storage }

func (giftBindFailMoveStore) MoveAccount(context.Context, int64, int64) error {
	return errors.New("move failed")
}

// telegramWidgetSign подписывает данные виджета Telegram тем же способом, что
// и настоящий Telegram: secret=SHA256(botToken), hash=HMAC-SHA256(secret,
// отсортированные key=value через перевод строки).
func telegramWidgetSign(botToken string, fields map[string]string) string {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k + "=" + fields[k])
	}
	secret := sha256.Sum256([]byte(botToken))
	mac := hmac.New(sha256.New, secret[:])
	_, _ = mac.Write([]byte(b.String()))
	return hex.EncodeToString(mac.Sum(nil))
}

func giftBindHTTP(t *testing.T, base, token string, tgID int64) map[string]any {
	t.Helper()
	now := time.Now().Unix()
	fields := map[string]string{
		"id":        strconv.FormatInt(tgID, 10),
		"auth_date": strconv.FormatInt(now, 10),
	}
	fields["hash"] = telegramWidgetSign("123456:TESTTOKEN", fields)
	body := fmt.Sprintf(`{"id":%d,"auth_date":%d,"hash":%q}`, tgID, now, fields["hash"])
	_, resp := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/tg/bind", token, body, http.StatusOK)
	return resp
}

func giftBindHTTPStatus(t *testing.T, base, token string, tgID int64) int {
	t.Helper()
	now := time.Now().Unix()
	fields := map[string]string{
		"id":        strconv.FormatInt(tgID, 10),
		"auth_date": strconv.FormatInt(now, 10),
	}
	fields["hash"] = telegramWidgetSign("123456:TESTTOKEN", fields)
	body := fmt.Sprintf(`{"id":%d,"auth_date":%d,"hash":%q}`, tgID, now, fields["hash"])
	status, _ := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/tg/bind", token, body, 0)
	return status
}

func giftBindPanelState(t *testing.T, p *giftActivationPanel, username string) giftPanelUser {
	t.Helper()
	u := p.userByUsername(username)
	if u == nil {
		t.Fatalf("в панели нет учётки %s", username)
	}
	return *u
}

// Сценарная проверка тикета 11 по одобренному образцу
// mockups/05-06-08-10-11.html: получатель с почтой активирует подарок в вебе,
// расходует часть трафика, привязывает Telegram существующим механизмом.
// В панели остаётся один пользователь и одна подписка с прежними сроком,
// расходом, устройствами и сквадами; в боте, мини-аппе и кабинете видны
// согласованные срок, остаток и подключение; повтор ссылки не выдаёт второй
// подарок; история, запреты триала и приглашений сохраняются, а чужие
// аккаунты не объединяются.
func TestGiftBind_WebGiftThenTelegramBindMockup(t *testing.T) {
	ctx := context.Background()
	a, fm, st, panel, mail, logs := giftWebActivateSetup(t)
	a.mu.Lock()
	a.botCfg.UserInvites = true
	a.mu.Unlock()
	const code = "bindgiftone"
	const email = "bind-buyer@example.com"
	const otherCode = "bindgifttwo"
	giftWebActivateCreate(t, st, code)
	base := startGiftWebServer(t, a, a.log)

	token := giftWebActivateRegister(t, base, email, code)
	giftWebActivateVerify(t, a, mail, base, email)
	act := giftWebActivateHTTP(t, base, token, code)
	if act["outcome"] != GiftOutcomeActivated || act["until"] != gwaUntil {
		t.Fatalf("веб-активация подарка: %v", act)
	}
	idBefore := mustWebID(t, st, email)
	if idBefore >= 0 {
		t.Fatalf("почтовый аккаунт не отрицательный: %d", idBefore)
	}
	oldUsername := fmt.Sprintf("tg_%d", idBefore)
	const usedBytes = int64(43) << 30
	const limitBytes = int64(256) << 30
	panel.setUsage(oldUsername, usedBytes, 1)
	_, subBefore := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", token, "", http.StatusOK)
	if subBefore["active"] != true || numberInt64(subBefore["traffic_used"]) != usedBytes ||
		numberInt64(subBefore["devices_used"]) != 1 {
		t.Fatalf("подписка до привязки: %v", subBefore)
	}

	const boundTG = int64(1000001101)
	bindResp := giftBindHTTP(t, base, token, boundTG)
	newToken, _ := bindResp["token"].(string)
	if newToken == "" {
		t.Fatalf("привязка не выдала новый пропуск: %v", bindResp)
	}
	if status, _ := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/account", token, "", 0); status == http.StatusOK {
		t.Fatal("прежний пропуск почтового аккаунта обязан перестать работать после привязки")
	}
	_, acct := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/account", newToken, "", http.StatusOK)
	if acct["tg_linked"] != true || acct["email"] != email || acct["email_verified"] != true {
		t.Fatalf("аккаунт после привязки: %v", acct)
	}

	// В панели — ровно один пользователь и одна подписка, все условия прежние.
	if attempts, writes, users, _ := panel.snapshot(); users != 1 {
		t.Fatalf("в панели после привязки пользователей %d, попыток %d, записей %d", users, attempts, writes)
	}
	pu := giftBindPanelState(t, panel, oldUsername)
	if pu.TelegramID != boundTG || pu.UUID != "uuid-"+oldUsername ||
		pu.ExpireAt != "2027-01-14T15:00:00Z" || pu.Traffic != limitBytes ||
		pu.TrafficUsed != usedBytes || pu.Devices != 1 || pu.Strategy != "NO_RESET" ||
		pu.HWID == nil || *pu.HWID != 2 ||
		len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID || pu.External != "" {
		t.Fatalf("подписка в панели изменилась после привязки: %+v", pu)
	}

	// Подписка в веб-кабинете и мини-аппе остаётся той же и показывает
	// подарочные условия, срок, остаток, устройства и подключение.
	_, subAfter := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", newToken, "", http.StatusOK)
	wantExpireTS := int64(time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC).Unix())
	wantURL := "https://sub.example/" + oldUsername
	giftAfter, _ := subAfter["gift"].(map[string]any)
	if subAfter["active"] != true || giftAfter == nil || giftAfter["active"] != true ||
		subAfter["gift_until"] != gwaUntil ||
		numberInt64(subAfter["traffic_used"]) != usedBytes ||
		numberInt64(subAfter["traffic_limit"]) != limitBytes ||
		numberInt64(subAfter["devices_used"]) != 1 || numberInt64(subAfter["device_limit"]) != 2 ||
		subAfter["devices_ok"] != true || numberInt64(subAfter["expire_ts"]) != wantExpireTS ||
		subAfter["sub_url"] != wantURL {
		t.Fatalf("подписка в кабинете/мини-аппе после привязки: %v", subAfter)
	}

	// Пользователь, подарок и попытка переехали вместе с аккаунтом.
	u, err := st.GetUser(ctx, boundTG)
	if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != "2027-01-14T15:00:00Z" ||
		u.TrialUsedAt == "" || u.NotifyKind != "gift" || u.Balance != 0 {
		t.Fatalf("пользователь после привязки: %+v err=%v", u, err)
	}
	if old, _ := st.GetUser(ctx, idBefore); old != nil {
		t.Fatalf("прежний почтовый аккаунт остался в базе: %+v", old)
	}
	wu, _ := st.GetWebUserByEmail(ctx, email)
	if wu == nil || wu.TgID != boundTG || wu.VerifiedAt == "" {
		t.Fatalf("вход по почте после привязки: %+v", wu)
	}
	if prevID, err := st.WebUserByPrevID(ctx, idBefore); err != nil || prevID != boundTG {
		t.Fatalf("прежний номер не ведёт на привязанный аккаунт: id=%d err=%v", prevID, err)
	}
	inv, err := st.GetInvite(ctx, code)
	if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
		inv.GiftRecipient != boundTG || inv.GiftActivatedAt == "" || inv.Used == 0 {
		t.Fatalf("подарок после привязки: %+v err=%v", inv, err)
	}
	att, err := st.GiftAttempt(ctx, code)
	if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
		att.TelegramID != boundTG || att.PlannedExpire != "2027-01-14T15:00:00Z" {
		t.Fatalf("попытка активации после привязки: %+v err=%v", att, err)
	}
	for _, id := range []int64{boundTG, idBefore} {
		h, err := st.GiftHistory(ctx, id)
		if err != nil || !h.Subscribed || !h.GiftUsed || !h.TrialUsed {
			t.Fatalf("история подарка связанного аккаунта %d: %+v err=%v", id, h, err)
		}
		hasBound, hasOld := false, false
		for _, linked := range h.IDs {
			if linked == boundTG {
				hasBound = true
			}
			if linked == idBefore {
				hasOld = true
			}
		}
		if !hasBound || !hasOld {
			t.Fatalf("история %d потеряла связь аккаунтов: %v", id, h.IDs)
		}
	}
	if locked, err := st.InviteGiftHold(ctx, boundTG); err != nil || !locked {
		t.Fatalf("запрет приглашений после привязки: locked=%v err=%v", locked, err)
	}

	// Повтор перехода по ссылке подарка и старая кнопка не выдают второй срок
	// и показывают ту же подписку победителя.
	checks := a.CabinetGiftActivate(ctx, boundTG, code)
	if checks.State != model.GiftStatusActivated || checks.Outcome != GiftOutcomeAlreadyOwn ||
		checks.Until != gwaUntil {
		t.Fatalf("повтор веб-активации после привязки: %+v", checks)
	}
	if _, writesBefore, usersBefore, _ := panel.snapshot(); usersBefore != 1 {
		t.Fatalf("перед повтором в панели пользователей %d", usersBefore)
	} else {
		before := len(fm.texts)
		a.handleCallback(ctx, cb(boundTG, cbGift+":act:"+code))
		got := strings.Join(fm.texts[before:], "\n")
		requireGiftScreenText(t, got, "Вы уже получили подарок", "Подписка до "+gwaUntil)
		if _, writesAfter, usersAfter, _ := panel.snapshot(); writesAfter != writesBefore || usersAfter != 1 {
			t.Fatalf("повтор кнопки активации создал вторую выдачу: записей %d→%d, пользователей %d",
				writesBefore, writesAfter, usersAfter)
		}
	}

	// В боте видны согласованные с образцом срок, трафик, устройства, состав
	// и подключение.
	before := len(fm.texts)
	a.handleCallback(ctx, cb(boundTG, cbGift+":sub"))
	botText := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, botText,
		"🎁 Подарок",
		"43 из 256 ГБ",
		"1 из 2",
		"Обычные серверы без обхода белых списков.",
		wantURL,
	)

	// Триал и создание приглашений закрыты до первой покупки (тикет 10).
	_, menu := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/menu", newToken, "", http.StatusOK)
	if menu["trial_available"] != false || menu["user_invites"] != true {
		t.Fatalf("меню после привязки: %v", menu)
	}
	if dto := a.MiniTrial(ctx, boundTG); dto.OK {
		t.Fatalf("после подарка выдан обычный триал: %+v", dto)
	}
	invitesBefore, _ := st.ListInvitesBy(ctx, boundTG)
	created := a.MiniInviteCreate(ctx, boundTG)
	if created.OK || !created.NotCreated || !created.Locked || created.Error == "" {
		t.Fatalf("создание приглашения до оплаты после привязки: %+v", created)
	}
	invitesAfter, _ := st.ListInvitesBy(ctx, boundTG)
	if len(invitesAfter) != len(invitesBefore) {
		t.Fatalf("приглашение создано несмотря на запрет: %d→%d", len(invitesBefore), len(invitesAfter))
	}

	// Связанные аккаунты учитываются при проверке другой подарочной ссылки;
	// несвязанный человек не объединяется с получателем и забирает второй
	// подарок сам.
	giftWebActivateCreate(t, st, otherCode)
	otherAct := a.CabinetGiftActivate(ctx, boundTG, otherCode)
	if otherAct.State != model.GiftStatusAvailable || otherAct.Outcome != GiftCheckSubscribed {
		t.Fatalf("второй подарок связанному получателю: %+v", otherAct)
	}
	if oldElig := a.CheckGiftEligibility(ctx, idBefore, otherCode); oldElig.Status != GiftCheckSubscribed {
		t.Fatalf("второй подарок прежнему связанному аккаунту: %+v", oldElig)
	}
	if inv2, _ := st.GetInvite(ctx, otherCode); inv2 == nil || inv2.GiftRecipient != 0 {
		t.Fatalf("отказ по истории изменил второй подарок: %+v", inv2)
	}
	const otherEmail = "unrelated-buyer@example.com"
	otherToken := giftWebActivateRegister(t, base, otherEmail, otherCode)
	giftWebActivateVerify(t, a, mail, base, otherEmail)
	otherResp := giftWebActivateHTTP(t, base, otherToken, otherCode)
	if otherResp["outcome"] != GiftOutcomeActivated {
		t.Fatalf("несвязанный получатель второго подарка: %v", otherResp)
	}
	otherID := mustWebID(t, st, otherEmail)
	if otherID == boundTG || otherID == idBefore || otherID >= 0 {
		t.Fatalf("второй получатель получил несвязанный идентификатор: %d", otherID)
	}
	inv2, _ := st.GetInvite(ctx, otherCode)
	if inv2 == nil || inv2.GiftRecipient != otherID {
		t.Fatalf("второй подарок закреплён не за своим получателем: %+v", inv2)
	}
	if _, _, users, _ := panel.snapshot(); users != 2 {
		t.Fatalf("после второго независимого подарка пользователей в панели %d, ждали 2", users)
	}
	otherHistory, _ := st.GiftHistory(ctx, otherID)
	for _, linked := range otherHistory.IDs {
		if linked == boundTG || linked == idBefore {
			t.Fatalf("несвязанный аккаунт объединён с получателем: %v", otherHistory.IDs)
		}
	}
	if strings.Contains(logs.String(), code) || strings.Contains(logs.String(), otherCode) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Отклонение привязки (панель недоступна, Telegram уже занят) не теряет
// исходную подписку и подарок. После восстановления привязка проходит и
// переносит ту же единственную подписку.
func TestGiftBind_RefusalKeepsSubscription(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, p *giftActivationPanel, target int64)
	}{
		{
			name: "панель отказала в привязке",
			prepare: func(t *testing.T, p *giftActivationPanel, _ int64) {
				p.setWriteStatus(http.StatusInternalServerError)
			},
		},
		{
			name: "у Telegram уже есть аккаунт",
			prepare: func(t *testing.T, p *giftActivationPanel, target int64) {
				p.seedUser(giftPanelUser{
					UUID: "uuid-busy", ID: 777, Username: "busy",
					TelegramID: target, Tag: "CHILLBOT", Status: "ACTIVE",
					ExpireAt: "2030-01-01T00:00:00Z", Traffic: 10 << 30,
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fm, st, panel, mail, logs := giftWebActivateSetup(t)
			const code = "bindgiftrefuse"
			const email = "refuse@example.com"
			giftWebActivateCreate(t, st, code)
			base := startGiftWebServer(t, a, a.log)
			token := giftWebActivateRegister(t, base, email, code)
			giftWebActivateVerify(t, a, mail, base, email)
			if resp := giftWebActivateHTTP(t, base, token, code); resp["outcome"] != GiftOutcomeActivated {
				t.Fatalf("активация до привязки: %v", resp)
			}
			id := mustWebID(t, st, email)
			username := fmt.Sprintf("tg_%d", id)
			const usedBytes = int64(43) << 30
			panel.setUsage(username, usedBytes, 1)
			beforePanel := giftBindPanelState(t, panel, username)
			beforeInv, _ := st.GetInvite(ctx, code)
			beforeAtt, _ := st.GiftAttempt(ctx, code)

			const target = int64(1000001201)
			tc.prepare(t, panel, target)
			if status := giftBindHTTPStatus(t, base, token, target); status != http.StatusBadRequest {
				t.Fatalf("отклонённая привязка вернула HTTP %d", status)
			}
			if old, _ := st.GetUser(ctx, id); old == nil {
				t.Fatal("отклонённая привязка потеряла почтовый аккаунт")
			}
			if got, _ := st.GetUser(ctx, target); got != nil {
				t.Fatalf("отклонённая привязка завела Telegram-аккаунт: %+v", got)
			}
			afterPanel := giftBindPanelState(t, panel, username)
			if afterPanel.TelegramID != beforePanel.TelegramID ||
				afterPanel.ExpireAt != beforePanel.ExpireAt ||
				afterPanel.Traffic != beforePanel.Traffic ||
				afterPanel.TrafficUsed != beforePanel.TrafficUsed ||
				afterPanel.Devices != beforePanel.Devices ||
				afterPanel.Strategy != beforePanel.Strategy ||
				(afterPanel.HWID == nil) != (beforePanel.HWID == nil) ||
				(afterPanel.HWID != nil && *afterPanel.HWID != *beforePanel.HWID) ||
				strings.Join(afterPanel.Squads, ",") != strings.Join(beforePanel.Squads, ",") ||
				afterPanel.External != beforePanel.External {
				t.Fatalf("отклонённая привязка изменила подписку: было %+v, стало %+v", beforePanel, afterPanel)
			}
			if inv, _ := st.GetInvite(ctx, code); inv == nil ||
				inv.GiftRecipient != beforeInv.GiftRecipient ||
				inv.GiftActivatedAt != beforeInv.GiftActivatedAt ||
				inv.GiftState != beforeInv.GiftState || inv.Used != beforeInv.Used {
				t.Fatalf("отклонённая привязка изменила подарок: было %+v, стало %+v", beforeInv, inv)
			}
			if att, _ := st.GiftAttempt(ctx, code); att == nil ||
				att.TelegramID != beforeAtt.TelegramID || att.State != beforeAtt.State ||
				att.PlannedExpire != beforeAtt.PlannedExpire {
				t.Fatalf("отклонённая привязка изменила попытку: было %+v, стало %+v", beforeAtt, att)
			}
			_, sub := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", token, "", http.StatusOK)
			if sub["active"] != true || numberInt64(sub["traffic_used"]) != usedBytes ||
				numberInt64(sub["devices_used"]) != 1 ||
				sub["sub_url"] != "https://sub.example/"+username {
				t.Fatalf("исходная подписка потеряна после отказа привязки: %v", sub)
			}

			// После устранения причины привязка проходит и переносит ту же
			// подписку без второго пользователя панели.
			if tc.name == "панель отказала в привязке" {
				panel.setWriteStatus(0)
			} else {
				// Занятый Telegram освободился (аккаунт удалён).
				panel.mu.Lock()
				delete(panel.users, "busy")
				panel.mu.Unlock()
			}
			bound := giftBindHTTP(t, base, token, target)
			newToken, _ := bound["token"].(string)
			if newToken == "" {
				t.Fatalf("повтор привязки не дал пропуск: %v", bound)
			}
			after := giftBindPanelState(t, panel, username)
			if after.TelegramID != target || after.ExpireAt != beforePanel.ExpireAt ||
				after.TrafficUsed != usedBytes || after.Devices != 1 ||
				strings.Join(after.Squads, ",") != strings.Join(beforePanel.Squads, ",") {
				t.Fatalf("подписка после успешной привязки: %+v", after)
			}
			if att, _ := st.GiftAttempt(ctx, code); att == nil || att.TelegramID != target {
				t.Fatalf("попытка не переехала после успешной привязки: %+v", att)
			}
			_, subAfter := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", newToken, "", http.StatusOK)
			if subAfter["active"] != true || numberInt64(subAfter["traffic_used"]) != usedBytes {
				t.Fatalf("подписка после восстановления привязки: %v", subAfter)
			}
			_ = fm
			if strings.Contains(logs.String(), code) {
				t.Fatalf("код подарка попал в лог:\n%s", logs.String())
			}
		})
	}

	t.Run("сбой переноса после записи в панели", func(t *testing.T) {
		a, _, st, panel, mail, logs := giftWebActivateSetup(t)
		const code = "bindgiftmovefail"
		const email = "movefail@example.com"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, email, code)
		giftWebActivateVerify(t, a, mail, base, email)
		if resp := giftWebActivateHTTP(t, base, token, code); resp["outcome"] != GiftOutcomeActivated {
			t.Fatalf("активация до привязки: %v", resp)
		}
		id := mustWebID(t, st, email)
		username := fmt.Sprintf("tg_%d", id)
		panel.setUsage(username, 43<<30, 1)
		before := giftBindPanelState(t, panel, username)

		const target = int64(1000001301)
		a.store = giftBindFailMoveStore{Storage: st}
		if status := giftBindHTTPStatus(t, base, token, target); status != http.StatusBadRequest {
			t.Fatalf("сбой переноса вернул HTTP %d", status)
		}
		if old, _ := st.GetUser(context.Background(), id); old == nil {
			t.Fatal("сбой переноса потерял почтовый аккаунт")
		}
		if got, _ := st.GetUser(context.Background(), target); got != nil {
			t.Fatalf("сбой переноса завёл Telegram-аккаунт: %+v", got)
		}
		after := giftBindPanelState(t, panel, username)
		if after.TelegramID != before.TelegramID ||
			after.ExpireAt != before.ExpireAt ||
			after.TrafficUsed != before.TrafficUsed ||
			after.Devices != before.Devices ||
			strings.Join(after.Squads, ",") != strings.Join(before.Squads, ",") {
			t.Fatalf("откат панели не восстановил подписку: было %+v, стало %+v", before, after)
		}
		// Исходная подписка доступна владельцу после отменённой привязки.
		_, sub := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", token, "", http.StatusOK)
		if sub["active"] != true || sub["sub_url"] != "https://sub.example/"+username ||
			numberInt64(sub["traffic_used"]) != 43<<30 {
			t.Fatalf("подписка после сбоя переноса: %v", sub)
		}
		// После восстановления хранилища привязка проходит.
		a.store = st
		bound := giftBindHTTP(t, base, token, target)
		newToken, _ := bound["token"].(string)
		if newToken == "" {
			t.Fatalf("привязка после сбоя не дала пропуск: %v", bound)
		}
		_, subAfter := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/subscription", newToken, "", http.StatusOK)
		if subAfter["active"] != true || subAfter["sub_url"] != "https://sub.example/"+username {
			t.Fatalf("подписка после восстановления: %v", subAfter)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("активная попытка подарка блокирует привязку Telegram", func(t *testing.T) {
		ctx := context.Background()
		a, _, st, panel, mail, _ := giftWebActivateSetup(t)
		const code = "bindgiftactive"
		const email = "bind-active@example.com"
		giftWebActivateCreate(t, st, code)
		base := startGiftWebServer(t, a, a.log)
		token := giftWebActivateRegister(t, base, email, code)
		giftWebActivateVerify(t, a, mail, base, email)

		// Потеря ответа оставляет попытку в состоянии uncertain.
		panel.setWriteMode("drop")
		resp := giftWebActivateHTTP(t, base, token, code)
		if resp["outcome"] != GiftOutcomeChecking {
			t.Fatalf("ожидали checking, получили: %v", resp)
		}
		id := mustWebID(t, st, email)
		const target = int64(1000001401)
		if _, err := a.CabinetBindTelegram(ctx, id, target); !errors.Is(err, errBindGiftActive) {
			t.Fatalf("ожидали отказ %v при активной попытке подарка, получили: %v", errBindGiftActive, err)
		}
		if old, _ := st.GetUser(ctx, id); old == nil {
			t.Fatal("веб-аккаунт не должен был переехать")
		}
		if moved, _ := st.GetUser(ctx, target); moved != nil {
			t.Fatalf("целевой Telegram не должен был получить аккаунт: %+v", moved)
		}
	})
}
