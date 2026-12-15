package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Сценарная проверка тикета 14 по одобренному образцу
// mockups/12-14-upgrade.html: активный подарок, окончание 30 суток без оплаты,
// сохранение Доступа и витрины, закрытые повторный триал/другой подарок/новые
// приглашения, поздняя покупка с началом срока с момента покупки и возвратом
// права приглашать по обычным правилам. Часы управления — a.now.

const (
	giftExpiryActivateAt = "2026-12-15T15:00:00Z" // 15 декабря 2026, 18:00 МСК
	giftExpiryActiveAt   = "2026-12-17T15:00:00Z" // 17 декабря 2026, 18:00 МСК
	giftExpiryExpiredAt  = "2027-01-17T15:00:00Z" // 17 января 2027, 18:00 МСК
	giftExpiryGiftEnds   = "2027-01-14T15:00:00Z" // +30 суток подарка
	giftExpiryLateFinal  = "2027-02-17T15:00:00Z" // +1 месяц от покупки 17 января
	giftExpiryKeepTerms  = "Сохраним все 28 дней подарка и добавим месяц. Обход белых списков включится сразу."
	giftExpiryLateTerms  = "Сразу после оплаты заработает VPN с обходом белых списков."
)

func giftExpirySeedAccount(t *testing.T, a *App, fs *fakeStore, panel *giftActivationPanel, uid int64, code string, number int, balance int64) {
	t.Helper()
	ctx := context.Background()
	activateAt, _ := time.Parse(time.RFC3339, giftExpiryActivateAt)
	a.now = func() time.Time { return activateAt }
	createGift(t, fs, code, activateAt.Add(giftDuration), func(inv *model.Invite) {
		inv.GiftNumber = number
		inv.CreatedAt = activateAt.Format(time.RFC3339)
	})
	if res := a.ActivateGift(ctx, uid, code); res.Outcome != GiftOutcomeActivated {
		t.Fatalf("активация подарка %s: %+v", code, res)
	}
	panel.setUsed(uid, int64(43)<<30)
	if balance > 0 {
		if err := fs.AddBalance(ctx, uid, balance); err != nil {
			t.Fatal(err)
		}
	}
}

func mapField(t *testing.T, m map[string]any, key, where string) map[string]any {
	t.Helper()
	v, _ := m[key].(map[string]any)
	if v == nil {
		t.Fatalf("%s: в ответе нет объекта %q: %v", where, key, m)
	}
	return v
}

func structMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGiftExpiry_MockupTelegramWebAndLatePurchase(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	a.mu.Lock()
	a.botCfg.UserInvites = true
	a.mu.Unlock()

	const uid = int64(1000008001)
	const code = "giftexpiryone"
	oldExpires := time.Date(2027, 2, 1, 15, 0, 0, 0, time.UTC)
	for _, old := range []string{"oldkeep", "oldrevoke"} {
		if err := fs.CreateInvite(ctx, &model.Invite{
			Code:      old,
			MaxUses:   1,
			CreatedBy: uid,
			ExpiresAt: oldExpires.Format(time.RFC3339),
			CreatedAt: giftExpiryActivateAt,
			Grant:     model.InviteGrantAccess,
		}); err != nil {
			t.Fatal(err)
		}
	}
	giftExpirySeedAccount(t, a, fs, panel, uid, code, 1, 10000) // 100 ₽ на балансе

	activeAt, _ := time.Parse(time.RFC3339, giftExpiryActiveAt)
	a.now = func() time.Time { return activeAt }

	// До окончания 30 суток: Telegram и витрина показывают активный подарок.
	a.handleCallback(ctx, cb(uid, "menu:mysubs"))
	activeText := fm.last()
	requireTexts(t, activeText, "экран активного подарка",
		"🎁 Подарок",
		"Активен",
		"28 дней осталось",
		"До 14 января 2027 г.",
		"43 из 256 ГБ",
		"из 2",
		"Обычные серверы без обхода белых списков.",
		"Приглашать друзей можно после первой покупки подписки.",
	)
	activeButtons := strings.Join(giftKeyboardLabels(fm.lastKB), "\n")
	requireTexts(t, activeButtons, "кнопки активного подарка", "Подключить VPN", "Выбрать тариф")

	a.handleCallback(ctx, cb(uid, "menu:buy"))
	requireTexts(t, fm.last(), "витрина активного подарка",
		"Выберите тариф",
		giftExpiryKeepTerms,
		"После оплаты вы получите полный пакет трафика.",
	)

	base := startGiftWebServer(t, a, a.log)
	tok := miniHTTPToken(t, a, base, uid)
	_, plans := giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", tok, "", 200)
	activeGift := mapField(t, plans, "gift", "plans активного подарка")
	if activeGift["active"] != true || int(activeGift["remaining_days"].(float64)) != 28 ||
		activeGift["terms"] != giftExpiryKeepTerms || activeGift["until_date"] != "14 января 2027 г." {
		t.Fatalf("активный подарок в планах: %v", activeGift)
	}
	d := jsonPlanDuration(t, plans, "family", 1)
	if d["gift_final_expire_at"] != "2027-02-14T15:00:00Z" ||
		d["gift_final_date"] != "14 февраля 2027" || d["gift_terms"] != giftExpiryKeepTerms {
		t.Fatalf("условия активного подарка в сроке «Семейного»: %v", d)
	}
	_, sub := giftHTTPJSON(t, "GET", base+"/api/miniapp/subscription", tok, "", 200)
	subGift := mapField(t, sub, "gift", "subscription активного подарка")
	if subGift["active"] != true || subGift["expired"] == true || subGift["remaining_days"] == nil {
		t.Fatalf("карточка активного подарка в подписке: %v", subGift)
	}

	// После окончания 30 суток без оплаты: VPN отключён, автосписаний нет,
	// Доступ и витрина сохранены.
	expiredAt, _ := time.Parse(time.RFC3339, giftExpiryExpiredAt)
	a.now = func() time.Time { return expiredAt }
	if len(fs.autopays) != 0 || len(fs.pays) != 0 || len(fs.receipts) != 0 {
		t.Fatalf("после окончания подарка появились автосписания/платежи/чеки: autopays=%d pays=%d receipts=%d",
			len(fs.autopays), len(fs.pays), len(fs.receipts))
	}
	if ap := a.MiniAutoPay(ctx, uid); ap.On {
		t.Fatalf("у истёкшего подарка включено автопродление: %+v", ap)
	}
	if !a.accessGranted(ctx, uid) {
		t.Fatal("после окончания подарка пропал Доступ")
	}
	giftHTTPJSON(t, "GET", base+"/api/miniapp/me", tok, "", 200)

	a.handleCallback(ctx, cb(uid, "menu:mysubs"))
	expiredText := fm.last()
	requireTexts(t, expiredText, "экран истёкшего подарка",
		"🎁 Подарок",
		"Завершён",
		"30 дней подарка прошли",
		"VPN отключён с 14 января 2027 г. Выберите тариф, чтобы снова подключиться.",
		"Вход в аккаунт сохранён.",
		"Приглашать друзей можно после первой покупки подписки.",
	)
	expiredButtons := strings.Join(giftKeyboardLabels(fm.lastKB), "\n")
	if !strings.Contains(expiredButtons, "Выбрать тариф") {
		t.Fatalf("на экране истёкшего подарка нет «Выбрать тариф»: %v", fm.lastKB)
	}
	if strings.Contains(expiredButtons, "Подключить VPN") {
		t.Fatalf("на экране истёкшего подарка предлагается подключить VPN: %v", fm.lastKB)
	}

	// Витрина после окончания подарка открыта и подписана условиями макета.
	a.handleCallback(ctx, cb(uid, "menu:buy"))
	lateStore := fm.last()
	requireTexts(t, lateStore, "витрина истёкшего подарка",
		"Выберите тариф",
		giftExpiryLateTerms,
		"После оплаты вы получите полный пакет трафика.",
	)
	if strings.Contains(lateStore, "Сохраним все") {
		t.Fatalf("витрина после окончания обещает сохранить дни подарка:\n%s", lateStore)
	}

	_, plans = giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", tok, "", 200)
	lateGift := mapField(t, plans, "gift", "plans истёкшего подарка")
	if lateGift["active"] == true || lateGift["expired"] != true ||
		lateGift["terms"] != giftExpiryLateTerms || lateGift["until_date"] != "14 января 2027 г." {
		t.Fatalf("истёкший подарок в планах: %v", lateGift)
	}
	d = jsonPlanDuration(t, plans, "family", 1)
	if d["gift_final_expire_at"] != giftExpiryLateFinal ||
		d["gift_final_date"] != "17 февраля 2027" || d["gift_terms"] != giftExpiryLateTerms {
		t.Fatalf("условия поздней покупки в сроке «Семейного»: %v", d)
	}
	_, sub = giftHTTPJSON(t, "GET", base+"/api/miniapp/subscription", tok, "", 200)
	subGift = mapField(t, sub, "gift", "subscription истёкшего подарка")
	if subGift["active"] == true || subGift["expired"] != true || subGift["until_date"] != "14 января 2027 г." {
		t.Fatalf("карточка истёкшего подарка в подписке: %v", subGift)
	}

	// Повторный триал, другой подарок и создание новых приглашений закрыты;
	// старые ссылки сохраняют срок, отзыв работает; подарок в истории активирован.
	if a.trialAvailable(ctx, uid) {
		t.Fatal("после окончания подарка открылся обычный триал")
	}
	if r := a.MiniTrial(ctx, uid); r.OK {
		t.Fatalf("MiniTrial выдал триал после подарка: %+v", r)
	}
	a.handleCallback(ctx, cb(uid, "menu:trial"))
	if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != giftExpiryGiftEnds || panel.resetCount(uid) != 0 {
		t.Fatalf("старая кнопка триала изменила подписку: %+v resets=%d", pu, panel.resetCount(uid))
	}
	createGift(t, fs, "giftother", expiredAt.Add(72*time.Hour), func(inv *model.Invite) {
		inv.GiftNumber = 2
		inv.CreatedAt = expiredAt.Format(time.RFC3339)
	})
	if res := a.ActivateGift(ctx, uid, "giftother"); res.Outcome != GiftCheckSubscribed {
		t.Fatalf("другой подарок после истёкшего: %+v, ждали отказ по истории", res)
	}
	if inv, _ := fs.GetInvite(ctx, "giftother"); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 || inv.Used != 0 {
		t.Fatalf("отказ по другому подарку израсходовал его: %+v", inv)
	}

	oldBefore, _ := fs.GetInvite(ctx, "oldkeep")
	oldExpireBefore := oldBefore.ExpiresAt
	locked := a.MiniInvites(ctx, uid)
	lockedJSON := miniInvitesJSON(t, locked)
	if lockedJSON["allowed"] != true || lockedJSON["locked"] != true ||
		!strings.Contains(fmt.Sprint(lockedJSON["lock_message"]), giftInviteLockText) {
		t.Fatalf("приглашения после окончания подарка: %v", lockedJSON)
	}
	if created := a.MiniInviteCreate(ctx, uid); created.OK || !created.NotCreated {
		t.Fatalf("создание приглашения прошло после окончания подарка: %+v", created)
	}
	a.handleCallback(ctx, cb(uid, "menu:uinv"))
	requireTexts(t, fm.last(), "экран приглашений после окончания подарка", giftInviteLockText, "oldkeep")
	a.handleCallback(ctx, cb(uid, "uinv:new"))
	requireTexts(t, fm.last(), "отказ старой кнопки приглашения", "Приглашение не создано", giftInviteLockText)
	if oldAfter, _ := fs.GetInvite(ctx, "oldkeep"); oldAfter == nil || !oldAfter.Active(expiredAt) || oldAfter.ExpiresAt != oldExpireBefore {
		t.Fatalf("старая ссылка потеряла срок/доступность: было %q стало %+v", oldExpireBefore, oldAfter)
	}
	if rev := a.MiniInviteRevoke(ctx, uid, "oldrevoke"); !rev.OK {
		t.Fatalf("старое приглашение не отзывается: %+v", rev)
	}
	if inv, _ := fs.GetInvite(ctx, "oldrevoke"); inv == nil || !inv.Revoked {
		t.Fatalf("старое приглашение не отозвано: %+v", inv)
	}

	giftInv, _ := fs.GetInvite(ctx, code)
	if giftInv == nil || giftInv.GiftState != model.GiftStateActivated || giftInv.GiftRecipient != uid {
		t.Fatalf("подарок в истории после окончания: %+v", giftInv)
	}
	a.showGiftCardByNumber(ctx, a.cfg.AdminID, 1)
	requireTexts(t, fm.last(), "карточка подарка в истории", "🎁 Подарок № 001", "Активирован")

	// Нехватка баланса, отказ панели и успешная поздняя покупка в Telegram.
	a.handleCallback(ctx, cb(uid, "menu:buy"))
	a.handleCallback(ctx, cb(uid, "plo:family"))
	a.handleCallback(ctx, cb(uid, "plb:family:1"))
	confirm := fm.last()
	requireTexts(t, confirm, "подтверждение поздней покупки",
		"Проверьте покупку",
		"«Семейный»",
		"1 месяц",
		"Действует до: 17 февраля 2027",
		"650 ₽",
		"1024 ГБ нового трафика · до 8 устройств",
		"На балансе 100 ₽",
		giftExpiryLateTerms,
	)
	if strings.Contains(confirm, "Сохраним все") {
		t.Fatalf("подтверждение после окончания сохраняет дни подарка:\n%s", confirm)
	}
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "Оплатить с баланса · 650 ₽") {
		t.Fatalf("нет кнопки оплаты с баланса: %v", fm.lastKB)
	}

	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, "method:bal"))
	poor := strings.Join(fm.texts[before:], "\n")
	requireTexts(t, poor, "нехватка баланса после окончания",
		"Проверяем оплату…",
		"Повторно платить не нужно.",
		"Не хватает 550 ₽",
		"На балансе 100 ₽. Тариф «Семейный» стоит 650 ₽.",
		"Пополнение само по себе не подключает тариф.",
	)
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "Назад к тарифам") {
		t.Fatalf("в нехватке баланса нет возврата к тарифам: %v", fm.lastKB)
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.Balance != 10000 || u.NotifyKind != "gift" ||
		u.SubExpireAt != giftExpiryGiftEnds || u.Snapshot != nil {
		t.Fatalf("состояние после нехватки баланса: %+v", u)
	}
	if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != giftExpiryGiftEnds || panel.resetCount(uid) != 0 {
		t.Fatalf("панель после нехватки баланса: %+v resets=%d", pu, panel.resetCount(uid))
	}

	if err := fs.AddBalance(ctx, uid, 60000); err != nil { // всего 700 ₽
		t.Fatal(err)
	}
	panel.setWriteStatus(500)
	before = len(fm.texts)
	a.handleCallback(ctx, cb(uid, "method:bal"))
	failed := strings.Join(fm.texts[before:], "\n")
	requireTexts(t, failed, "отказ панели после окончания",
		"Проверяем оплату…",
		"Оплата не прошла",
		"Деньги не списаны. Можно попробовать ещё раз.",
	)
	if strings.Contains(failed, "Подарок продолжает действовать") {
		t.Fatalf("отказ после окончания обещает действие подарка:\n%s", failed)
	}
	panel.setWriteStatus(0)
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.Balance != 70000 || u.NotifyKind != "gift" || u.SubExpireAt != giftExpiryGiftEnds {
		t.Fatalf("состояние после отказа панели: %+v", u)
	}

	a.handleCallback(ctx, cb(uid, "plb:family:1"))
	before = len(fm.texts)
	a.handleCallback(ctx, cb(uid, "method:bal"))
	success := strings.Join(fm.texts[before:], "\n")
	requireTexts(t, success, "успех поздней покупки",
		"Проверяем оплату…",
		"Повторно платить не нужно.",
		"✅ Тариф подключён",
		"«Семейный» действует до 17 февраля 2027.",
		"Обход белых списков уже доступен.",
		"С баланса списано 650 ₽. Осталось 50 ₽.",
	)
	if strings.Contains(success, "подарка сохранены") {
		t.Fatalf("успех после окончания обещает сохранение дней подарка:\n%s", success)
	}
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "Подключить VPN") {
		t.Fatalf("на успехе нет кнопки «Подключить VPN»: %v", fm.lastKB)
	}

	// Поздняя покупка: срок с момента покупки (не от старой даты), БС и полные
	// лимиты тарифа, сброс подарочного трафика.
	pu := panel.userByTelegram(uid)
	if pu == nil || pu.ExpireAt != giftExpiryLateFinal ||
		pu.Traffic != int64(1024)<<30 ||
		pu.HWID == nil || *pu.HWID != 8 ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID+",sq-family" ||
		panel.usage(uid) != 0 || panel.resetCount(uid) != 1 {
		t.Fatalf("панель после поздней покупки «Семейного»: %+v used=%d resets=%d", pu, panel.usage(uid), panel.resetCount(uid))
	}
	u, _ := fs.GetUser(ctx, uid)
	if u == nil || u.Balance != 5000 || u.NotifyKind != "paid" ||
		u.Snapshot == nil || u.Snapshot.Code != "family" || u.SubExpireAt != giftExpiryLateFinal {
		t.Fatalf("пользователь после поздней покупки: %+v", u)
	}
	paid := 0
	for _, p := range fs.pays {
		if p != nil && p.TelegramID == uid && p.Status == model.PaymentPaid &&
			p.Method == model.PayMethodBalance && p.Months == 1 {
			paid++
		}
	}
	if paid != 1 {
		t.Fatalf("оплаченных платежей после поздней покупки: %d, ждали 1", paid)
	}

	// После покупки подарок больше не показывается, а право приглашать
	// вернулось по обычным правилам (тумблер включён).
	_, plans = giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", tok, "", 200)
	if plans["gift"] != nil {
		t.Fatalf("после поздней покупки витрина снова показывает подарок: %v", plans)
	}
	late := jsonPlanDuration(t, plans, "family", 1)
	if _, ok := late["gift_terms"]; ok {
		t.Fatalf("после поздней покупки в сроке остались условия подарка: %v", late)
	}
	_, sub = giftHTTPJSON(t, "GET", base+"/api/miniapp/subscription", tok, "", 200)
	if sub["gift"] != nil {
		t.Fatalf("после поздней покупки подписка показывает подарок: %v", sub)
	}
	unlocked := a.MiniInvites(ctx, uid)
	unlockedJSON := miniInvitesJSON(t, unlocked)
	if unlockedJSON["locked"] == true || unlockedJSON["allowed"] != true {
		t.Fatalf("покупка не вернула право приглашать: %v", unlockedJSON)
	}
	if created := a.MiniInviteCreate(ctx, uid); !created.OK {
		t.Fatalf("создание приглашения после покупки: %+v", created)
	}
	if oldAfter, _ := fs.GetInvite(ctx, "oldkeep"); oldAfter == nil || oldAfter.Revoked || oldAfter.ExpiresAt != oldExpireBefore {
		t.Fatalf("старая ссылка изменилась после покупки: %+v", oldAfter)
	}
	if strings.Contains(logs.String(), code) || strings.Contains(logs.String(), "giftother") {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

func TestGiftExpiry_LatePurchaseInWebMatchesMockup(t *testing.T) {
	panel := newGiftActivationPanel()
	a, _, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000008011)
	const code = "giftexpiryweb"
	giftExpirySeedAccount(t, a, fs, panel, uid, code, 1, 70000)
	expiredAt, _ := time.Parse(time.RFC3339, giftExpiryExpiredAt)
	a.now = func() time.Time { return expiredAt }
	base := startGiftWebServer(t, a, a.log)
	tok := miniHTTPToken(t, a, base, uid)

	_, plans := giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", tok, "", 200)
	lateGift := mapField(t, plans, "gift", "plans истёкшего подарка")
	if lateGift["expired"] != true || lateGift["terms"] != giftExpiryLateTerms {
		t.Fatalf("истёкший подарок в кабинете: %v", lateGift)
	}
	d := jsonPlanDuration(t, plans, model.PlanCodeBase, 1)
	if d["gift_final_expire_at"] != giftExpiryLateFinal || d["gift_final_date"] != "17 февраля 2027" ||
		d["gift_terms"] != giftExpiryLateTerms {
		t.Fatalf("условия поздней покупки «Базового» в кабинете: %v", d)
	}

	_, out := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", tok,
		`{"plan":"base","months":1,"method":"balance","price":"400"}`, 200)
	if out["ok"] != true || out["done"] != true {
		t.Fatalf("поздняя покупка в кабинете не прошла: %v", out)
	}
	up, _ := out["upgrade"].(map[string]any)
	if up == nil || up["ok"] != true || up["gift_expired"] != true ||
		up["plan_name"] != "Базовый" || up["final_date"] != "17 февраля 2027" ||
		int(up["traffic_gb"].(float64)) != 512 || int(up["devices"].(float64)) != 5 ||
		int64(up["cost_kopecks"].(float64)) != 40000 || int64(up["balance_kopecks"].(float64)) != 30000 {
		t.Fatalf("ответ кабинета на позднюю покупку: %v", up)
	}
	if days, ok := up["gift_days"]; ok && days != float64(0) {
		t.Fatalf("поздняя покупка показала остаток подарочных дней: %v", days)
	}
	pu := panel.userByTelegram(uid)
	if pu == nil || pu.ExpireAt != giftExpiryLateFinal || pu.Traffic != int64(512)<<30 ||
		pu.HWID == nil || *pu.HWID != 5 ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID ||
		panel.usage(uid) != 0 || panel.resetCount(uid) != 1 {
		t.Fatalf("панель после поздней покупки в кабинете: %+v used=%d resets=%d", pu, panel.usage(uid), panel.resetCount(uid))
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.Balance != 30000 || u.NotifyKind != "paid" ||
		u.Snapshot == nil || u.Snapshot.Code != model.PlanCodeBase {
		t.Fatalf("пользователь после поздней покупки в кабинете: %+v", u)
	}
}

// Регрессия: обычная истёкшая подписка и Бессрочная не выдаются за
// истёкший подарок и не получают его условий/карточку.
func TestGiftExpiry_NormalAndPerpetualUnchanged(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	expiredAt, _ := time.Parse(time.RFC3339, giftExpiryExpiredAt)
	a.now = func() time.Time { return expiredAt }

	const normalUID = int64(1000008021)
	const perpetualUID = int64(1000008022)
	seed := func(uid int64, expire string) {
		panel.mu.Lock()
		panel.users[fmt.Sprintf("tg_%d", uid)] = &giftPanelUser{
			UUID: fmt.Sprintf("uuid-%d", uid), ID: uid, Username: fmt.Sprintf("tg_%d", uid),
			TelegramID: uid, Tag: "CHILLBOT", Status: "ACTIVE", ExpireAt: expire,
			Traffic: int64(512) << 30, Strategy: "NO_RESET", CreatedAt: giftExpiryActivateAt,
			SubURL: fmt.Sprintf("https://sub.example/tg_%d", uid),
		}
		panel.mu.Unlock()
		if err := fs.UpsertUser(ctx, uid); err != nil {
			t.Fatal(err)
		}
		if err := fs.SetSubExpiry(ctx, uid, expire, "paid"); err != nil {
			t.Fatal(err)
		}
		if err := fs.SetWhitelisted(ctx, uid, true); err != nil {
			t.Fatal(err)
		}
		if err := fs.SetUserSnapshot(ctx, uid, &model.PlanSnapshot{Code: "family", Name: "Семейный", Currency: "₽"}); err != nil {
			t.Fatal(err)
		}
	}
	seed(normalUID, time.Now().UTC().Add(-48*time.Hour).Format(time.RFC3339))
	seed(perpetualUID, "2099-01-01T00:00:00Z")

	// Обычная истёкшая подписка: прежний экран, без карточки подарка.
	a.handleCallback(ctx, cb(normalUID, "menu:mysubs"))
	normalText := fm.last()
	if !strings.Contains(normalText, "Срок подписки закончился") {
		t.Fatalf("обычная истёкшая подписка потеряла прежний экран:\n%s", normalText)
	}
	for _, bad := range []string{"30 дней подарка прошли", "🎁 Подарок", "Завершён"} {
		if strings.Contains(normalText, bad) {
			t.Fatalf("обычная истёкшая подписка показала %q:\n%s", bad, normalText)
		}
	}
	a.handleCallback(ctx, cb(normalUID, "menu:buy"))
	if strings.Contains(fm.last(), giftExpiryLateTerms) || strings.Contains(fm.last(), giftExpiryKeepTerms) {
		t.Fatalf("обычная истёкшая подписка получила условия подарка:\n%s", fm.last())
	}
	if s := structMap(t, a.MiniSubscription(ctx, normalUID)); s["gift"] != nil {
		t.Fatalf("обычная подписка получила карточку подарка: %+v", s["gift"])
	}
	if p := structMap(t, a.MiniPlans(ctx, normalUID)); p["gift"] != nil {
		t.Fatalf("обычная витрина получила подарок: %+v", p["gift"])
	}

	// Бессрочная подписка: прежний экран и бессрочная DTO.
	a.handleCallback(ctx, cb(perpetualUID, "menu:mysubs"))
	perpetualText := fm.last()
	if !strings.Contains(perpetualText, "Бессрочная") || strings.Contains(perpetualText, "30 дней подарка прошли") {
		t.Fatalf("бессрочная подписка изменилась:\n%s", perpetualText)
	}
	ps := a.MiniSubscription(ctx, perpetualUID)
	if psMap := structMap(t, ps); !ps.Perpetual || psMap["gift"] != nil {
		t.Fatalf("DTO бессрочной подписки изменилось: %+v", ps)
	}
	p := a.MiniPlans(ctx, perpetualUID)
	if pMap := structMap(t, p); len(p.Plans) != 0 || pMap["gift"] != nil {
		t.Fatalf("бессрочному показана витрина/подарок: %+v", p)
	}
}

func TestGiftExpiry_DisabledSubscriptionHidesGiftCard(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	now, _ := time.Parse(time.RFC3339, giftExpiryActivateAt)
	a.now = func() time.Time { return now.Add(5 * 24 * time.Hour) }

	const disabledUID = int64(1000008023)
	expire := now.Add(30 * 24 * time.Hour).Format(time.RFC3339)
	panel.mu.Lock()
	panel.users[fmt.Sprintf("tg_%d", disabledUID)] = &giftPanelUser{
		UUID: fmt.Sprintf("uuid-%d", disabledUID), ID: disabledUID, Username: fmt.Sprintf("tg_%d", disabledUID),
		TelegramID: disabledUID, Tag: "CHILLBOT", Status: "DISABLED", ExpireAt: expire,
		Traffic: int64(100) << 30, Strategy: "NO_RESET", CreatedAt: giftExpiryActivateAt,
		SubURL: fmt.Sprintf("https://sub.example/tg_%d", disabledUID),
	}
	panel.mu.Unlock()
	if err := fs.UpsertUser(ctx, disabledUID); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetSubExpiry(ctx, disabledUID, expire, "gift"); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetWhitelisted(ctx, disabledUID, true); err != nil {
		t.Fatal(err)
	}

	sub := a.MiniSubscription(ctx, disabledUID)
	if !strings.EqualFold(sub.Status, "DISABLED") {
		t.Fatalf("ожидался статус DISABLED, получили %q", sub.Status)
	}
	if subMap := structMap(t, sub); subMap["gift"] != nil {
		t.Fatalf("заблокированная подарочная подписка не должна возвращать карточку gift: %+v", subMap["gift"])
	}

	a.handleCallback(ctx, cb(disabledUID, "menu:mysubs"))
	if strings.Contains(fm.last(), "🎁 Подарок") {
		t.Fatalf("в Telegram для DISABLED не должна показываться карточка подарка:\n%s", fm.last())
	}
}
