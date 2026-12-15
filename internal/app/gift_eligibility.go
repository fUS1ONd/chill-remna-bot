package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Состояния общей проверки допуска к подарку (сверх состояний самого
// подарка из model.GiftStatus*).
const (
	// GiftCheckEligible — человек может идти к подтверждению выдачи.
	GiftCheckEligible = "eligible"
	// GiftCheckTrial — у него уже был пробный период.
	GiftCheckTrial = "trial_used"
	// GiftCheckSubscribed — была подписка, подарок или учётка в панели.
	GiftCheckSubscribed = "subscribed"
	// GiftCheckBlocked — аккаунт заблокирован или веб-доступ отклонён.
	GiftCheckBlocked = "blocked"
	// GiftCheckRetry — источник данных недоступен; проверку можно повторить
	// без активации подарка.
	GiftCheckRetry = "check_failed"
)

// GiftEligibilityResult — итог общей проверки права на подарок. Status —
// одно из значений GiftCheck* либо состояние подарка из model.GiftStatus*.
type GiftEligibilityResult struct {
	Status   string
	Deadline string
	// Recipient — получатель уже активированного подарка (для повтора
	// победителя и безопасного показа чужого повтора).
	Recipient int64
}

// serverNow — серверное время для проверок срока активации. Поле a.now
// позволяет тестам зафиксировать границу; в бою это обычное time.Now.
func (a *App) serverNow() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

// CheckGiftEligibility — общая проверка допуска к подарку по коду для
// текущей учётной записи. Ничего не списывает, не резервирует и не выдаёт:
// её же вызывают подтверждение выдачи и веб-кабинет.
//
// Проверяются серверное время активации, отзыв/расход подарка, блокировка,
// история текущей и всех известных связанных учётных записей. Недоступность
// базы или панели возвращает GiftCheckRetry, а не «истории нет».
func (a *App) CheckGiftEligibility(ctx context.Context, tgID int64, code string) GiftEligibilityResult {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return GiftEligibilityResult{Status: model.GiftStatusNoCode}
	}
	if len(code) > 64 {
		return GiftEligibilityResult{Status: model.GiftStatusInvalid}
	}
	if a.store == nil {
		a.log.Warn("gift check: хранилище недоступно")
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		// Код ссылки — секрет, в журнал не пишется.
		a.log.Warn("gift check: чтение приглашения", "err", err)
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	if inv == nil || !inv.Gift() {
		return GiftEligibilityResult{Status: model.GiftStatusInvalid}
	}
	deadline := formatGiftDeadline(inv.ExpiresAt)
	status := inv.GiftStatus(a.serverNow())
	// Незавершённая попытка важнее истечения срока: выдача могла начаться до
	// expires_at, а ответ панели потеряться. До установления исхода человек
	// должен видеть ожидание сверки, а не «срок истёк».
	if status == model.GiftStatusAvailable || status == model.GiftStatusExpired {
		att, err := a.store.GiftAttempt(ctx, code)
		if err != nil {
			a.log.Warn("gift check: попытка активации", "err", err)
			return GiftEligibilityResult{Status: GiftCheckRetry}
		}
		if att != nil && (att.State == model.GiftAttemptReserved || att.State == model.GiftAttemptUncertain) {
			return GiftEligibilityResult{Status: model.GiftStatusChecking, Deadline: deadline}
		}
	}
	switch status {
	case model.GiftStatusRevoked:
		return GiftEligibilityResult{Status: model.GiftStatusRevoked, Deadline: deadline}
	case model.GiftStatusActivated:
		return GiftEligibilityResult{Status: model.GiftStatusActivated, Deadline: deadline, Recipient: inv.GiftRecipient}
	case model.GiftStatusExpired:
		return GiftEligibilityResult{Status: model.GiftStatusExpired, Deadline: deadline}
	case model.GiftStatusAvailable:
	default:
		return GiftEligibilityResult{Status: model.GiftStatusInvalid}
	}
	if tgID == 0 {
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	hist, err := a.store.GiftHistory(ctx, tgID)
	if err != nil {
		a.log.Warn("gift check: история аккаунта", "err", err)
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	if hist.Blocked {
		return GiftEligibilityResult{Status: GiftCheckBlocked}
	}
	panel := a.panelClient()
	if panel == nil {
		a.log.Warn("gift check: панель недоступна")
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	ids := hist.IDs
	if len(ids) == 0 {
		ids = []int64{tgID}
	}
	found, err := a.giftPanelHasAccount(remnawave.WithLookupMemo(ctx), panel, ids)
	if err != nil {
		a.log.Warn("gift check: проверка в панели", "err", err)
		return GiftEligibilityResult{Status: GiftCheckRetry}
	}
	if hist.Subscribed || hist.GiftUsed {
		return GiftEligibilityResult{Status: GiftCheckSubscribed}
	}
	if hist.TrialUsed {
		return GiftEligibilityResult{Status: GiftCheckTrial}
	}
	if found {
		return GiftEligibilityResult{Status: GiftCheckSubscribed}
	}
	return GiftEligibilityResult{Status: GiftCheckEligible, Deadline: deadline}
}

// giftPanelHasAccount ищет в панели существующую учётку любого из связанных
// идентификаторов: по telegramId, имени бота (tg_/rs_) или подтверждённой
// почте аккаунта кабинета (для отрицательных id). Любая найденная учётка,
// даже с истёкшим сроком, означает прежнюю подписку.
func (a *App) giftPanelHasAccount(ctx context.Context, panel *remnawave.Client, ids []int64) (bool, error) {
	for _, id := range ids {
		pu, err := panel.FindByTelegramID(ctx, id)
		if err != nil {
			return false, err
		}
		if pu != nil {
			return true, nil
		}
		for _, prefix := range []string{"tg_", "rs_"} {
			pu, err := panel.FindByUsername(ctx, fmt.Sprintf("%s%d", prefix, id))
			if err != nil {
				return false, err
			}
			if pu != nil {
				return true, nil
			}
		}
	}
	return false, nil
}
