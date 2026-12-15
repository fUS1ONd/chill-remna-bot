package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Параметры фоновой сверки сохранённых попыток активации подарков.
const (
	giftRecoveryInterval = 2 * time.Minute
	giftRecoveryBatch    = 50
)

// Исходы сверки сохранённой попытки с панелью Remnawave.
const (
	// GiftRecoveryActivated — выдача подтверждена и зафиксирована локально.
	GiftRecoveryActivated = "activated"
	// GiftRecoveryReleased — выдачи нет, срок активации ещё не истёк:
	// попытка освобождена, подарок снова доступен.
	GiftRecoveryReleased = "released"
	// GiftRecoveryExpired — выдачи нет, срок активации уже истёк: попытка
	// освобождена, подарок остаётся просроченным и заново не выдаётся.
	GiftRecoveryExpired = "expired"
	// GiftRecoveryPending — исход установить нельзя (панель недоступна,
	// запрос ещё выполняется или состав подписки не подтверждён).
	GiftRecoveryPending = "pending"
	// GiftRecoveryNone — попытки в ожидании сверки по подарку нет.
	GiftRecoveryNone = "none"
)

// GiftRecoveryResult — наблюдаемый итог сверки попытки активации подарка.
type GiftRecoveryResult struct {
	Outcome      string
	RecoveredNow bool
	Recipient    int64
	ExpireAt     string
	Deadline     string
}

// beginGiftActive отмечает идущую выдачу по коду подарка. Пока выдача в
// процессе, фоновая сверка и проверка статуса не вправе принять отсутствие
// записи в панели за подтверждённый отказ и освободить подарок.
func (a *App) beginGiftActive(code string) func() {
	a.giftOpMu.Lock()
	if a.giftActive == nil {
		a.giftActive = map[string]int{}
	}
	a.giftActive[code]++
	a.giftOpMu.Unlock()
	return func() {
		a.giftOpMu.Lock()
		if n := a.giftActive[code]; n > 1 {
			a.giftActive[code] = n - 1
		} else {
			delete(a.giftActive, code)
		}
		a.giftOpMu.Unlock()
	}
}

func (a *App) giftIsActive(code string) bool {
	a.giftOpMu.Lock()
	defer a.giftOpMu.Unlock()
	return a.giftActive[code] > 0
}

// claimGiftReconcile не даёт двум сверкам одной попытки одновременно ходить
// в панель и освобождать подарок.
func (a *App) claimGiftReconcile(code string) (bool, func()) {
	a.giftOpMu.Lock()
	defer a.giftOpMu.Unlock()
	if a.giftReconciling == nil {
		a.giftReconciling = map[string]bool{}
	}
	if a.giftReconciling[code] {
		return false, func() {}
	}
	a.giftReconciling[code] = true
	return true, func() {
		a.giftOpMu.Lock()
		delete(a.giftReconciling, code)
		a.giftOpMu.Unlock()
	}
}

// RunGiftRecovery запускает сверку сохранённых попыток при старте и дальше
// периодически. Ожидание при недоступной панели переживает перезапуск:
// попытка остаётся в базе и сверяется снова.
func (a *App) RunGiftRecovery(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	a.recoverGiftAttempts(ctx)
	everyTick(ctx, giftRecoveryInterval, func() {
		a.recoverGiftAttempts(ctx)
	})
}

// recoverGiftAttempts — один проход фоновой сверки всех ожидающих попыток.
func (a *App) recoverGiftAttempts(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	st := a.storeRef()
	if st == nil {
		return
	}
	list, err := st.PendingGiftAttempts(ctx, giftRecoveryBatch)
	if err != nil {
		// Коды подарков в журнал не пишутся: это секреты ссылок.
		a.log.Warn("подарок: список попыток для сверки", "err", err)
		return
	}
	for i := range list {
		if ctx.Err() != nil {
			return
		}
		att := &list[i]
		res := a.reconcileGiftAttempt(ctx, att.Code)
		if res.Outcome == GiftRecoveryActivated && res.RecoveredNow && att.TelegramID > 0 {
			// Уведомление победителя не влияет на срок и при неудаче не
			// запускает повторную выдачу: попытка уже активирована.
			a.sendGiftRecoveredScreen(ctx, att.TelegramID, res.ExpireAt)
		}
	}
}

// giftDeadlinePassed сообщает, что срок активации подарка уже наступил.
func giftDeadlinePassed(inv *model.Invite, now time.Time) bool {
	if inv == nil || inv.ExpiresAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, inv.ExpiresAt)
	return err == nil && !t.After(now)
}

// findGiftRecoveryUser ищет учётку получателя в панели теми же способами,
// что и проверка допуска: по telegramId и по именам бота. Ошибка панели не
// означает «учётки нет».
func (a *App) findGiftRecoveryUser(ctx context.Context, panel *remnawave.Client, tgID int64) (*remnawave.PanelUser, bool, error) {
	pu, err := panel.FindByTelegramID(ctx, tgID)
	if err != nil {
		return nil, false, err
	}
	if pu != nil {
		return pu, true, nil
	}
	for _, prefix := range []string{"tg_", "rs_"} {
		pu, err := panel.FindByUsername(ctx, fmt.Sprintf("%s%d", prefix, tgID))
		if err != nil {
			return nil, false, err
		}
		if pu != nil {
			return pu, true, nil
		}
	}
	return nil, false, nil
}

// reconcileGiftAttempt — единая сверка сохранённой попытки (reserved или
// uncertain) с панелью Remnawave. При подтверждённом успехе фиксирует его с
// исходным сроком из попытки (без повторной записи и удвоения), при
// подтверждённом отсутствии выдачи освобождает попытку с учётом срока
// активации. Неопределённый исход оставляет попытку ждать сверки.
func (a *App) reconcileGiftAttempt(ctx context.Context, code string) (res GiftRecoveryResult) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" || len(code) > 64 {
		return GiftRecoveryResult{Outcome: GiftRecoveryNone}
	}
	st := a.storeRef()
	if st == nil {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending}
	}
	inv, err := st.GetInvite(ctx, code)
	if err != nil {
		a.log.Warn("подарок: сверка, чтение приглашения", "err", err)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending}
	}
	if inv == nil || !inv.Gift() {
		return GiftRecoveryResult{Outcome: GiftRecoveryNone}
	}
	deadline := formatGiftDeadline(inv.ExpiresAt)
	att, err := st.GiftAttempt(ctx, code)
	if err != nil {
		a.log.Warn("подарок: сверка, чтение попытки", "err", err)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Deadline: deadline}
	}
	if att == nil {
		return GiftRecoveryResult{Outcome: GiftRecoveryNone, Deadline: deadline}
	}
	if att.State == model.GiftAttemptActivated {
		exp := att.PlannedExpire
		if exp == "" {
			exp = giftActivatedExpireWith(ctx, st, code, inv)
		}
		return GiftRecoveryResult{
			Outcome:   GiftRecoveryActivated,
			Recipient: att.TelegramID,
			ExpireAt:  exp,
			Deadline:  deadline,
		}
	}
	if att.State != model.GiftAttemptReserved && att.State != model.GiftAttemptUncertain {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Deadline: deadline}
	}
	if a.giftIsActive(code) {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	ok, done := a.claimGiftReconcile(code)
	if !ok {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	defer done()
	// При неопределённом исходе сдвигаем updated_at, чтобы застрявшие попытки
	// уходили в конец очереди PendingGiftAttempts и не задерживали свежие.
	defer func() {
		if res.Outcome == GiftRecoveryPending {
			dbCtx, cancel := finalizeDBContext(ctx)
			_ = st.TouchGiftAttempt(dbCtx, code, a.serverNow())
			cancel()
		}
	}()

	// Перечитываем попытку под защитой от параллельной сверки: пока ждали
	// очередь, исход мог уже зафиксироваться или подарок освободиться.
	att, err = st.GiftAttempt(ctx, code)
	if err != nil {
		a.log.Warn("подарок: сверка, чтение попытки", "err", err)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Deadline: deadline}
	}
	if att == nil {
		return GiftRecoveryResult{Outcome: GiftRecoveryNone, Deadline: deadline}
	}
	if att.State == model.GiftAttemptActivated {
		exp := att.PlannedExpire
		if exp == "" {
			exp = giftActivatedExpireWith(ctx, st, code, inv)
		}
		return GiftRecoveryResult{
			Outcome:   GiftRecoveryActivated,
			Recipient: att.TelegramID,
			ExpireAt:  exp,
			Deadline:  deadline,
		}
	}
	if att.State != model.GiftAttemptReserved && att.State != model.GiftAttemptUncertain {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Deadline: deadline}
	}
	if a.giftIsActive(code) {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}

	panel := a.panelClient()
	if panel == nil {
		a.log.Warn("подарок: сверка, панель недоступна")
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	pu, found, err := a.findGiftRecoveryUser(ctx, panel, att.TelegramID)
	if err != nil {
		a.log.Warn("подарок: сверка, поиск учётки в панели", "tg_id", att.TelegramID, "err", err)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	if !found {
		// Учётки в панели нет — выдачи не было. Освобождаем попытку; при
		// истёкшем сроке подарок остаётся просроченным.
		now := a.serverNow()
		expired := giftDeadlinePassed(inv, now)
		dbCtx, cancel := finalizeDBContext(ctx)
		releaseErr := st.ReleaseGiftAttempt(dbCtx, code, att.TelegramID)
		if releaseErr == nil {
			cancel()
			if expired {
				return GiftRecoveryResult{Outcome: GiftRecoveryExpired, RecoveredNow: true, Deadline: deadline}
			}
			return GiftRecoveryResult{Outcome: GiftRecoveryReleased, RecoveredNow: true, Deadline: deadline}
		}
		a.log.Warn("подарок: сверка не освободила попытку", "tg_id", att.TelegramID, "err", releaseErr)
		cur, _ := st.GiftAttempt(dbCtx, code)
		if cur != nil && cur.State == model.GiftAttemptActivated && cur.TelegramID == att.TelegramID {
			exp := cur.PlannedExpire
			if exp == "" {
				exp = giftActivatedExpireWith(dbCtx, st, code, inv)
			}
			cancel()
			return GiftRecoveryResult{Outcome: GiftRecoveryActivated, Recipient: cur.TelegramID, ExpireAt: exp, Deadline: deadline}
		}
		cancel()
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}

	// Учётка есть: подтверждаем, что это именно наша подарочная подписка с
	// исходным сроком и полным составом условий. Иначе исход не установлен.
	squadUUID, ok := a.giftUsersSquad(ctx, panel)
	if !ok {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	expectedExpire := strings.TrimSpace(att.PlannedExpire)
	if expectedExpire == "" {
		expectedExpire = strings.TrimSpace(pu.ExpireAt)
	}
	if expectedExpire == "" {
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	match, verr := a.giftCompositionMatches(ctx, panel, pu, att.TelegramID, squadUUID, expectedExpire)
	if verr != nil {
		a.log.Warn("подарок: сверка, проверка состава подписки", "tg_id", att.TelegramID, "err", verr)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}
	if !match {
		a.log.Warn("подарок: сверка, состав подписки не совпал с условиями", "tg_id", att.TelegramID)
		return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
	}

	activatedAt := strings.TrimSpace(att.StartedAt)
	if activatedAt == "" {
		activatedAt = a.serverNow().UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	dbCtx, cancel := finalizeDBContext(ctx)
	_, completeErr := st.CompleteGiftActivation(dbCtx, code, att.TelegramID, activatedAt, expectedExpire)
	if completeErr == nil {
		cancel()
		a.invalidateSubCache(att.TelegramID)
		return GiftRecoveryResult{
			Outcome:      GiftRecoveryActivated,
			RecoveredNow: true,
			Recipient:    att.TelegramID,
			ExpireAt:     expectedExpire,
			Deadline:     deadline,
		}
	}
	a.log.Warn("подарок: сверка не зафиксировала успех", "tg_id", att.TelegramID, "err", completeErr)
	cur, _ := st.GiftAttempt(dbCtx, code)
	if cur != nil && cur.State == model.GiftAttemptActivated && cur.TelegramID == att.TelegramID {
		exp := cur.PlannedExpire
		if exp == "" {
			exp = expectedExpire
		}
		cancel()
		return GiftRecoveryResult{Outcome: GiftRecoveryActivated, Recipient: cur.TelegramID, ExpireAt: exp, Deadline: deadline}
	}
	cancel()
	return GiftRecoveryResult{Outcome: GiftRecoveryPending, Recipient: att.TelegramID, Deadline: deadline}
}

// sendGiftRecoveredScreen — экран «Нашли подписку» по образцу 06.
func (a *App) sendGiftRecoveredScreen(ctx context.Context, chatID int64, expireAt string) {
	lang := a.lang(chatID)
	var text string
	if formatted := formatGiftDeadline(expireAt); formatted != "" {
		text = i18n.T(lang, "gift.recovered_activated", formatted)
	} else {
		text = i18n.T(lang, "gift.recovered_nodate")
	}
	rows := [][]models.InlineKeyboardButton{{
		btn(i18n.T(lang, "gift.btn_connect"), cbGift+":sub"),
	}}
	a.sendKB(ctx, chatID, text, rows)
}

// sendGiftRecoveryResult рисует итог проверки статуса по образцу 06.
func (a *App) sendGiftRecoveryResult(ctx context.Context, chatID int64, code string, res GiftRecoveryResult) {
	lang := a.lang(chatID)
	switch res.Outcome {
	case GiftRecoveryActivated:
		if res.Recipient == chatID && chatID != 0 {
			a.sendGiftRecoveredScreen(ctx, chatID, res.ExpireAt)
			return
		}
		a.sendGiftScreen(ctx, chatID, model.GiftStatusActivated, code, res.Deadline)
	case GiftRecoveryReleased:
		rows := [][]models.InlineKeyboardButton{{
			btn(i18n.T(lang, "gift.btn_back_to_gift"), cbGift+":open:"+code),
		}}
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.recovered_not_used"), rows)
	case GiftRecoveryExpired:
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.recovery_expired"), nil)
	case GiftRecoveryPending:
		a.sendGiftScreen(ctx, chatID, model.GiftStatusChecking, code, res.Deadline)
	default:
		a.sendGiftStatusScreen(ctx, chatID, code)
	}
}

// showGiftByCode открывает экран подарка по коду из callback (например,
// «Вернуться к подарку» после подтверждённого отказа).
func (a *App) showGiftByCode(ctx context.Context, chatID int64, code string) {
	st := a.storeRef()
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusNoCode, "", "")
		return
	}
	if st == nil || len(code) > 64 {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return
	}
	inv, err := st.GetInvite(ctx, code)
	if err != nil {
		a.log.Warn("gift open: чтение приглашения", "err", err)
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return
	}
	if inv == nil || !inv.Gift() {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return
	}
	a.sendGiftCurrentScreen(ctx, chatID, code, inv)
}

// sendGiftCurrentScreen показывает текущее состояние подарка для получателя.
func (a *App) sendGiftCurrentScreen(ctx context.Context, chatID int64, code string, inv *model.Invite) {
	deadline := formatGiftDeadline(inv.ExpiresAt)
	status := a.giftDisplayStatus(ctx, inv)
	if status == model.GiftStatusActivated && a.giftOwnerMatches(ctx, chatID, inv.GiftRecipient) {
		a.sendGiftRepeatScreen(ctx, chatID, a.giftActivatedExpire(ctx, code, inv))
		return
	}
	a.sendGiftScreen(ctx, chatID, status, code, deadline)
}
