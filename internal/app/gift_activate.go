package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
)

// Условия подарочной подписки по спецификации и ADR 0006.
const (
	giftDuration        = 30 * 24 * time.Hour
	giftUsersSquadName  = "users_squad"
	giftDeviceLimit     = 2
	giftTrafficStrategy = "NO_RESET"
	giftTrafficBytes    = int64(256) << 30
	giftFinalizeTimeout = 10 * time.Second
)

// Исходы общей операции активации подарка сверх состояний подарка и проверки
// допуска (model.GiftStatus*, GiftCheck*).
const (
	// GiftOutcomeActivated — первая успешная выдача.
	GiftOutcomeActivated = "gift_activated"
	// GiftOutcomeAlreadyOwn — подарок уже активирован этим же получателем.
	GiftOutcomeAlreadyOwn = "already_owned"
	// GiftOutcomeChecking — попытка сохранена и ждёт сверки с панелью.
	GiftOutcomeChecking = "checking"
	// GiftOutcomeSquadUnavailable — нужный сквад недоступен; выдачи нет.
	GiftOutcomeSquadUnavailable = "squad_unavailable"
	// GiftOutcomeRefused — доказанный отказ до записи в панель.
	GiftOutcomeRefused = "refused"
)

// GiftActivationResult — наблюдаемый итог общей операции активации подарка.
// Его используют Telegram-подтверждение, веб-активация и сверка.
type GiftActivationResult struct {
	Outcome  string
	Deadline string
	ExpireAt string
}

// giftDisplayStatus — состояние подарка для экранов и предпросмотра с учётом
// сохранённой попытки: во время резервирования и сверки подарок не выглядит
// свободным для другого получателя.
func (a *App) giftDisplayStatus(ctx context.Context, inv *model.Invite) string {
	if inv == nil {
		return model.GiftStatusInvalid
	}
	if st := a.storeRef(); st != nil {
		if att, err := st.GiftAttempt(ctx, inv.Code); err == nil && att != nil &&
			(att.State == model.GiftAttemptReserved || att.State == model.GiftAttemptUncertain) {
			return model.GiftStatusChecking
		}
	}
	return inv.GiftStatus(a.serverNow())
}

// giftActivatedExpire — срок уже выданной подарочной подписки: из сохранённой
// попытки, а для старых данных — 30 суток от момента активации.
func (a *App) giftActivatedExpire(ctx context.Context, code string, inv *model.Invite) string {
	return giftActivatedExpireWith(ctx, a.storeRef(), code, inv)
}

// giftActivatedExpireWith — тот же срок по уже взятому хранилищу: сверка
// держит собственный снимок хранилища и не читает a.store напрямую.
func giftActivatedExpireWith(ctx context.Context, st storage.Storage, code string, inv *model.Invite) string {
	if st != nil {
		if att, err := st.GiftAttempt(ctx, code); err == nil && att != nil && att.PlannedExpire != "" {
			return att.PlannedExpire
		}
	}
	if inv != nil && inv.GiftActivatedAt != "" {
		if t, err := time.Parse(time.RFC3339, inv.GiftActivatedAt); err == nil {
			return t.UTC().Add(giftDuration).Format(time.RFC3339)
		}
	}
	return ""
}

// lockGiftAccounts сериализует операции по всем известным аккаунтам
// получателя (текущему и связанным) теми же шардовыми замками, что триал и
// покупка. Шарды захватываются в возрастающем порядке — без взаимных
// блокировок.
func (a *App) lockGiftAccounts(ids []int64) func() {
	seen := map[int]bool{}
	var idxs []int
	for _, id := range ids {
		if id == 0 {
			continue
		}
		idx := extLockIndex(strconv.FormatInt(id, 10))
		if !seen[idx] {
			seen[idx] = true
			idxs = append(idxs, idx)
		}
	}
	sort.Ints(idxs)
	for _, idx := range idxs {
		a.finalizeUserLk[idx].Lock()
	}
	return func() {
		for i := len(idxs) - 1; i >= 0; i-- {
			a.finalizeUserLk[idxs[i]].Unlock()
		}
	}
}

// finalizeDBContext — контекст для финализирующих записей в БД: отмена
// запроса пользователя или таймаут панели не должны оставлять попытку
// незавершённой или подарок неосвобождённым.
func finalizeDBContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), giftFinalizeTimeout)
}

// ActivateGift — общая операция активации подарка для Telegram и будущей
// веб-активации: повторно проверяет срок, права и историю, до запроса в
// панель атомарно резервирует попытку по подарку и аккаунту, выдаёт ровно
// 30 суток с 256 ГБ на два устройства без сброса и БС только в users_squad,
// сверяет итоговый состав подписки и фиксирует результат однократно.
func (a *App) ActivateGift(ctx context.Context, tgID int64, code string) GiftActivationResult {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return GiftActivationResult{Outcome: model.GiftStatusNoCode}
	}
	if len(code) > 64 {
		return GiftActivationResult{Outcome: model.GiftStatusInvalid}
	}
	if a.store == nil {
		a.log.Warn("подарок: хранилище недоступно")
		return GiftActivationResult{Outcome: GiftCheckRetry}
	}
	now := a.serverNow().UTC().Truncate(time.Second)
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		// Код ссылки — секрет, в журнал не пишется.
		a.log.Warn("подарок: чтение приглашения", "err", err)
		return GiftActivationResult{Outcome: GiftCheckRetry}
	}
	if inv == nil || !inv.Gift() {
		return GiftActivationResult{Outcome: model.GiftStatusInvalid}
	}
	deadline := formatGiftDeadline(inv.ExpiresAt)
	// Незавершённая попытка важнее срока: если активация уже началась до
	// expires_at и ответ потерялся, после срока человек должен видеть
	// ожидание сверки, а не «срок истёк».
	earlyAttempt, err := a.store.GiftAttempt(ctx, code)
	if err != nil {
		a.log.Warn("подарок: чтение попытки", "err", err)
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}
	if earlyAttempt != nil {
		if earlyAttempt.State == model.GiftAttemptActivated {
			if a.giftOwnerMatches(ctx, tgID, earlyAttempt.TelegramID) {
				exp := earlyAttempt.PlannedExpire
				if exp == "" {
					exp = a.giftActivatedExpire(ctx, code, inv)
				}
				return GiftActivationResult{Outcome: GiftOutcomeAlreadyOwn, Deadline: deadline, ExpireAt: exp}
			}
			return GiftActivationResult{Outcome: model.GiftStatusActivated, Deadline: deadline}
		}
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	}
	status := inv.GiftStatus(now)
	if status == model.GiftStatusActivated {
		if a.giftOwnerMatches(ctx, tgID, inv.GiftRecipient) {
			return GiftActivationResult{
				Outcome:  GiftOutcomeAlreadyOwn,
				Deadline: deadline,
				ExpireAt: a.giftActivatedExpire(ctx, code, inv),
			}
		}
		return GiftActivationResult{Outcome: model.GiftStatusActivated, Deadline: deadline}
	}
	if status != model.GiftStatusAvailable {
		return GiftActivationResult{Outcome: status, Deadline: deadline}
	}
	if tgID == 0 {
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}

	hist, err := a.store.GiftHistory(ctx, tgID)
	if err != nil {
		a.log.Warn("подарок: история аккаунта", "err", err)
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}
	ids := hist.IDs
	if len(ids) == 0 {
		ids = []int64{tgID}
	}
	unlock := a.lockGiftAccounts(ids)
	defer unlock()

	// Повторная проверка под замком: пока шла проверка допуска, попытка могла
	// уже появиться или завершиться.
	att, err := a.store.GiftAttempt(ctx, code)
	if err != nil {
		a.log.Warn("подарок: чтение попытки", "err", err)
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}
	if att != nil {
		switch att.State {
		case model.GiftAttemptActivated:
			if a.giftOwnerMatches(ctx, tgID, att.TelegramID) {
				exp := att.PlannedExpire
				if exp == "" {
					exp = a.giftActivatedExpire(ctx, code, inv)
				}
				return GiftActivationResult{Outcome: GiftOutcomeAlreadyOwn, Deadline: deadline, ExpireAt: exp}
			}
			return GiftActivationResult{Outcome: model.GiftStatusActivated, Deadline: deadline}
		default:
			return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
		}
	}

	elig := a.CheckGiftEligibility(ctx, tgID, code)
	if elig.Status != GiftCheckEligible {
		if elig.Status == model.GiftStatusActivated {
			if a.giftOwnerMatches(ctx, tgID, elig.Recipient) {
				return GiftActivationResult{
					Outcome:  GiftOutcomeAlreadyOwn,
					Deadline: elig.Deadline,
					ExpireAt: a.giftActivatedExpire(ctx, code, inv),
				}
			}
			return GiftActivationResult{Outcome: model.GiftStatusActivated, Deadline: elig.Deadline}
		}
		return GiftActivationResult{Outcome: elig.Status, Deadline: elig.Deadline}
	}
	if elig.Deadline != "" {
		deadline = elig.Deadline
	}

	panel := a.panelClient()
	if panel == nil {
		a.log.Warn("подарок: панель недоступна")
		return GiftActivationResult{Outcome: GiftOutcomeSquadUnavailable, Deadline: deadline}
	}
	squadUUID, ok := a.giftUsersSquad(ctx, panel)
	if !ok {
		return GiftActivationResult{Outcome: GiftOutcomeSquadUnavailable, Deadline: deadline}
	}

	// Время успешной выдачи фиксируется непосредственно перед резервированием:
	// пока захватывались замки и читался список сквадов, граница срока могла
	// наступить.
	releaseActive := a.beginGiftActive(code)
	defer releaseActive()
	now = a.serverNow().UTC().Truncate(time.Second)
	expireAt := now.Add(giftDuration).Format(time.RFC3339)
	reserved, err := a.store.ReserveGiftAttempt(ctx, code, tgID, now, expireAt)
	if err != nil {
		a.log.Warn("подарок: резервирование попытки", "tg_id", tgID, "err", err)
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}
	if reserved.Invite != nil {
		deadline = formatGiftDeadline(reserved.Invite.ExpiresAt)
	}
	switch reserved.Status {
	case storage.GiftReserveOK:
	case storage.GiftReserveChecking:
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	case storage.GiftReserveActivated:
		if reserved.Invite != nil && a.giftOwnerMatches(ctx, tgID, reserved.Invite.GiftRecipient) {
			return GiftActivationResult{
				Outcome:  GiftOutcomeAlreadyOwn,
				Deadline: deadline,
				ExpireAt: a.giftActivatedExpire(ctx, code, reserved.Invite),
			}
		}
		return GiftActivationResult{Outcome: model.GiftStatusActivated, Deadline: deadline}
	case storage.GiftReserveExpired:
		return GiftActivationResult{Outcome: model.GiftStatusExpired, Deadline: deadline}
	case storage.GiftReserveRevoked:
		return GiftActivationResult{Outcome: model.GiftStatusRevoked, Deadline: deadline}
	case storage.GiftReserveInvalid:
		return GiftActivationResult{Outcome: model.GiftStatusInvalid, Deadline: deadline}
	case storage.GiftReserveBusy:
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	case storage.GiftReserveBlocked:
		return GiftActivationResult{Outcome: GiftCheckBlocked, Deadline: deadline}
	case storage.GiftReserveTrial:
		return GiftActivationResult{Outcome: GiftCheckTrial, Deadline: deadline}
	case storage.GiftReserveSubscribed:
		return GiftActivationResult{Outcome: GiftCheckSubscribed, Deadline: deadline}
	default:
		return GiftActivationResult{Outcome: GiftCheckRetry, Deadline: deadline}
	}

	limits := remnawave.UserLimits{
		TrafficBytes:   giftTrafficBytes,
		TrafficSet:     true,
		DeviceLimit:    giftDeviceLimit,
		InternalSquads: []string{squadUUID},
		Strategy:       giftTrafficStrategy,
	}
	_, _, grantErr := panel.GrantGift(ctx, tgID, expireAt, limits)
	if grantErr != nil {
		if errors.Is(grantErr, remnawave.ErrGiftWriteUncertain) {
			a.log.Warn("подарок: исход выдачи в панели неизвестен", "tg_id", tgID, "err", grantErr)
			a.markGiftAttemptUncertain(ctx, code, tgID, now)
			return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
		}
		a.log.Warn("подарок: панель отказала до записи", "tg_id", tgID, "err", grantErr)
		dbCtx, cancel := finalizeDBContext(ctx)
		releaseErr := a.store.ReleaseGiftAttempt(dbCtx, code, tgID)
		cancel()
		if releaseErr != nil {
			a.log.Warn("подарок: резервирование не снято", "tg_id", tgID, "err", releaseErr)
			a.markGiftAttemptUncertain(ctx, code, tgID, now)
			return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
		}
		return GiftActivationResult{Outcome: GiftOutcomeRefused, Deadline: deadline}
	}

	verified, verifyErr := a.verifyGiftSubscription(ctx, panel, tgID, squadUUID, expireAt)
	if verifyErr != nil {
		a.log.Warn("подарок: проверка состава подписки не удалась", "tg_id", tgID, "err", verifyErr)
		a.markGiftAttemptUncertain(ctx, code, tgID, now)
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	}
	if !verified {
		a.log.Warn("подарок: итоговый состав подписки не совпал с условиями", "tg_id", tgID)
		a.markGiftAttemptUncertain(ctx, code, tgID, now)
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	}

	dbCtx, cancel := finalizeDBContext(ctx)
	_, completeErr := a.store.CompleteGiftActivation(dbCtx, code, tgID, now.Format(time.RFC3339), expireAt)
	cancel()
	if completeErr != nil {
		a.log.Error("подарок: выдача в панели не зафиксирована", "tg_id", tgID, "err", completeErr)
		a.markGiftAttemptUncertain(ctx, code, tgID, now)
		return GiftActivationResult{Outcome: GiftOutcomeChecking, Deadline: deadline}
	}
	a.invalidateSubCache(tgID)
	return GiftActivationResult{Outcome: GiftOutcomeActivated, Deadline: deadline, ExpireAt: expireAt}
}

// giftUsersSquad находит ровно один обычный сквад users_squad. При
// недоступности панели, сбое списка или отсутствии нужного сквада выдачи нет:
// общий набор тарифа вместо него не подставляется.
func (a *App) giftUsersSquad(ctx context.Context, panel *remnawave.Client) (string, bool) {
	squads, err := panel.ListSquads(ctx)
	if err != nil {
		a.log.Warn("подарок: список сквадов панели", "err", err)
		return "", false
	}
	found := ""
	matches := 0
	for _, sq := range squads {
		if strings.TrimSpace(sq.Name) != giftUsersSquadName {
			continue
		}
		matches++
		found = sq.UUID
	}
	if matches != 1 || strings.TrimSpace(found) == "" {
		a.log.Warn("подарок: нужный сквад недоступен", "matches", matches)
		return "", false
	}
	return found, true
}

// verifyGiftSubscription читает выданную учётку из панели и проверяет
// итоговый состав: только users_squad, без внешнего сквада и доп-подписки,
// 256 ГБ без сброса, два устройства и точно тот срок.
func (a *App) verifyGiftSubscription(ctx context.Context, panel *remnawave.Client, tgID int64, squadUUID, expireAt string) (bool, error) {
	pu, err := panel.FindByTelegramID(ctx, tgID)
	if err != nil {
		return false, err
	}
	if pu == nil {
		return false, nil
	}
	return a.giftCompositionMatches(ctx, panel, pu, tgID, squadUUID, expireAt)
}

// giftCompositionMatches проверяет итоговый состав выданной подписки:
// только users_squad, без внешнего сквада и доп-подписки, 256 ГБ без сброса,
// два устройства и точно тот срок. Общий для активации и сверки попытки.
func (a *App) giftCompositionMatches(ctx context.Context, panel *remnawave.Client, pu *remnawave.PanelUser, tgID int64, squadUUID, expireAt string) (bool, error) {
	if len(pu.InternalSquads) != 1 || pu.InternalSquads[0] != squadUUID {
		return false, nil
	}
	if pu.ExternalSquadUUID != "" {
		return false, nil
	}
	if pu.DeviceLimit != giftDeviceLimit {
		return false, nil
	}
	if pu.TrafficLimit != giftTrafficBytes {
		return false, nil
	}
	if pu.Strategy != giftTrafficStrategy {
		return false, nil
	}
	want, err1 := time.Parse(time.RFC3339, expireAt)
	got, err2 := time.Parse(time.RFC3339, pu.ExpireAt)
	if err1 != nil || err2 != nil || !got.UTC().Equal(want.UTC()) {
		return false, nil
	}
	extra, err := a.giftHasAddSub(ctx, panel, tgID, pu.Username)
	if err != nil {
		return false, err
	}
	if extra {
		return false, nil
	}
	return true, nil
}

// giftHasAddSub проверяет, что рядом с выданной учёткой не осталось
// дополнительной подписки (тейл-пользователя бота в панели).
func (a *App) giftHasAddSub(ctx context.Context, panel *remnawave.Client, tgID int64, mainUsername string) (bool, error) {
	a.mu.Lock()
	suffix := remnawave.DefaultAddSubSuffix
	if a.botCfg != nil && strings.TrimSpace(a.botCfg.AddSub.UsernameSuffix) != "" {
		suffix = strings.TrimSpace(a.botCfg.AddSub.UsernameSuffix)
	}
	a.mu.Unlock()
	names := []string{fmt.Sprintf("tg_%d%s", tgID, suffix)}
	if mainUsername != "" {
		names = append(names, mainUsername+suffix)
	}
	if suffix != remnawave.DefaultAddSubSuffix {
		names = append(names, fmt.Sprintf("tg_%d%s", tgID, remnawave.DefaultAddSubSuffix))
	}
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		pu, err := panel.FindByUsername(ctx, name)
		if err != nil {
			return false, err
		}
		if pu != nil {
			return true, nil
		}
	}
	return false, nil
}

func (a *App) markGiftAttemptUncertain(ctx context.Context, code string, tgID int64, now time.Time) {
	dbCtx, cancel := finalizeDBContext(ctx)
	defer cancel()
	if err := a.store.MarkGiftAttemptUncertain(dbCtx, code, tgID, now.Format(time.RFC3339)); err != nil {
		a.log.Warn("подарок: пометка сверки не записана", "tg_id", tgID, "err", err)
	}
}

// giftOwnerMatches сообщает, что подарок принадлежит зрителю: текущему
// идентификатору или одному из известных связанных с ним (web_users,
// перенесённый аккаунт). Ошибка чтения истории не раскрывает чужое владение.
func (a *App) giftOwnerMatches(ctx context.Context, viewer, owner int64) bool {
	if viewer == 0 || owner == 0 {
		return false
	}
	if viewer == owner {
		return true
	}
	if a.store == nil {
		return false
	}
	h, err := a.store.GiftHistory(ctx, viewer)
	if err != nil {
		a.log.Warn("подарок: связь аккаунтов зрителя", "err", err)
		return false
	}
	for _, id := range h.IDs {
		if id == owner {
			return true
		}
	}
	return false
}

// sendGiftRepeatScreen — экран повтора победителя по образцу 05.
func (a *App) sendGiftRepeatScreen(ctx context.Context, chatID int64, expireAt string) {
	lang := a.lang(chatID)
	var text string
	if formatted := formatGiftDeadline(expireAt); formatted != "" {
		text = i18n.T(lang, "gift.repeat", formatted)
	} else {
		text = i18n.T(lang, "gift.repeat_nodate")
	}
	rows := [][]models.InlineKeyboardButton{{
		btn(i18n.T(lang, "gift.btn_mysub"), cbGift+":sub"),
	}}
	a.sendKB(ctx, chatID, text, rows)
}

// sendGiftActivationResult рисует итог общей операции активации по образцу 05.
func (a *App) sendGiftActivationResult(ctx context.Context, chatID int64, res GiftActivationResult, code string) {
	lang := a.lang(chatID)
	switch res.Outcome {
	case GiftOutcomeActivated:
		text := i18n.T(lang, "gift.activated_ok", formatGiftDeadline(res.ExpireAt))
		rows := [][]models.InlineKeyboardButton{{
			btn(i18n.T(lang, "gift.btn_connect"), cbGift+":sub"),
		}}
		a.sendKB(ctx, chatID, text, rows)
	case GiftOutcomeAlreadyOwn:
		a.sendGiftRepeatScreen(ctx, chatID, res.ExpireAt)
	case GiftOutcomeChecking:
		a.sendGiftScreen(ctx, chatID, model.GiftStatusChecking, code, res.Deadline)
	case GiftOutcomeSquadUnavailable:
		rows := [][]models.InlineKeyboardButton{{
			btn(i18n.T(lang, "gift.btn_try_again"), cbGift+":retry:"+code),
		}}
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.no_squads"), rows)
	case GiftOutcomeRefused:
		rows := [][]models.InlineKeyboardButton{{
			btn(i18n.T(lang, "gift.btn_try_again"), cbGift+":retry:"+code),
		}}
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.refused"), rows)
	case GiftCheckTrial, GiftCheckSubscribed, GiftCheckBlocked, GiftCheckRetry:
		a.sendGiftEligibilityScreen(ctx, chatID, GiftEligibilityResult{Status: res.Outcome, Deadline: res.Deadline}, code)
	default:
		a.sendGiftScreen(ctx, chatID, res.Outcome, code, res.Deadline)
	}
}

// sendGiftStatusScreen показывает текущее состояние подарка по кнопке
// «Проверить статус» без новой выдачи: при ожидании сверки остаётся экран
// ожидания, победитель видит свою подписку, остальные — недоступность.
func (a *App) sendGiftStatusScreen(ctx context.Context, chatID int64, code string) {
	if a.store == nil {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, code, "")
		return
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		a.log.Warn("подарок: проверка статуса", "err", err)
		a.sendGiftScreen(ctx, chatID, model.GiftStatusChecking, code, "")
		return
	}
	if inv == nil || !inv.Gift() {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, code, "")
		return
	}
	deadline := formatGiftDeadline(inv.ExpiresAt)
	if inv.GiftStatus(a.serverNow()) == model.GiftStatusActivated {
		if a.giftOwnerMatches(ctx, chatID, inv.GiftRecipient) {
			a.sendGiftRepeatScreen(ctx, chatID, a.giftActivatedExpire(ctx, code, inv))
			return
		}
		a.sendGiftScreen(ctx, chatID, model.GiftStatusActivated, code, deadline)
		return
	}
	a.sendGiftScreen(ctx, chatID, a.giftDisplayStatus(ctx, inv), code, deadline)
}
