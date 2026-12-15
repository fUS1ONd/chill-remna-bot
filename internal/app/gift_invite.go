package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/model"
	"remnabot/internal/web"
)

// cbGift — callback-кнопки экрана подарка.
const cbGift = "gift"

// giftMonths — месяцы в родительном падеже для срока активации.
var giftMonths = [...]string{
	"января", "февраля", "марта", "апреля", "мая", "июня",
	"июля", "августа", "сентября", "октября", "ноября", "декабря",
}

// formatGiftDeadline печатает срок активации по Москве, как в одобренном
// образце: «14 января 2027, 18:00 МСК».
func formatGiftDeadline(raw string) string {
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return ""
	}
	t = t.In(displayTZ)
	return fmt.Sprintf("%d %s %d, %02d:%02d МСК",
		t.Day(), giftMonths[t.Month()-1], t.Year(), t.Hour(), t.Minute())
}

// GiftPreview — безопасный предпросмотр подарка по коду. Ничего не списывает
// и не меняет: только состояние и срок. Код в журналы не пишется.
func (a *App) GiftPreview(ctx context.Context, code string) web.GiftPreviewDTO {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return web.GiftPreviewDTO{State: model.GiftStatusNoCode}
	}
	if len(code) > 64 || a.store == nil {
		return web.GiftPreviewDTO{State: model.GiftStatusInvalid}
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		a.log.Warn("gift preview: чтение приглашения", "err", err)
		return web.GiftPreviewDTO{State: model.GiftStatusInvalid}
	}
	if inv == nil {
		return web.GiftPreviewDTO{State: model.GiftStatusInvalid}
	}
	if !inv.Gift() {
		return web.GiftPreviewDTO{Invite: true}
	}
	return web.GiftPreviewDTO{
		State:    a.giftDisplayStatus(ctx, inv),
		Deadline: formatGiftDeadline(inv.ExpiresAt),
	}
}

// isGiftInvite сообщает, что код принадлежит подарку; старые обработчики
// входа тогда ничего не делают с приглашением.
func (a *App) isGiftInvite(ctx context.Context, code string) bool {
	if a.store == nil {
		return false
	}
	inv, err := a.store.GetInvite(ctx, strings.ToLower(strings.TrimSpace(code)))
	return err == nil && inv != nil && inv.Gift()
}

// giftStartCode вынимает код приглашения из start-параметра входа. Параметр
// может быть строкой из нескольких ссылок (через перевод строки): подарок
// распознаётся по первому inv_.
func giftStartCode(start string) (string, bool) {
	for _, part := range strings.Split(start, "\n") {
		if code, ok := inviteParam(strings.TrimSpace(part)); ok {
			return strings.ToLower(strings.TrimSpace(code)), true
		}
	}
	return "", false
}

// errGiftUnavailable — по ссылке подарок существует, но уже недоступен
// (отозван, истёк или активирован). Ограниченный путь входа по нему не
// открывается.
var errGiftUnavailable = errors.New("подарок недоступен")

// giftStartInvite разбирает start-параметр входа. gift=true — код принадлежит
// существующему подарку (в любом состоянии): по нему нельзя проваливаться в
// обычное приглашение или реферальную ссылку. inv непустой только для
// доступного сейчас подарка: отозванный, истёкший и активированный ограниченный
// путь не открывают.
func (a *App) giftStartInvite(ctx context.Context, start string) (inv *model.Invite, gift bool) {
	code, ok := giftStartCode(start)
	if !ok || code == "" || len(code) > 64 || a.store == nil {
		return nil, false
	}
	got, err := a.store.GetInvite(ctx, code)
	if err != nil {
		// Код ссылки не логируем: это секрет.
		a.log.Warn("gift start: чтение приглашения", "err", err)
		return nil, false
	}
	if got == nil || !got.Gift() {
		return nil, false
	}
	if a.giftDisplayStatus(ctx, got) != model.GiftStatusAvailable {
		return nil, true
	}
	return got, true
}

// setGiftEntry отмечает аккаунт, пришедший по ссылке подарка. Отметка нужна
// только до активации: она не даёт Доступа, а открывает ограниченный путь
// входа, подтверждения почты и возврата к экрану подарка.
func (a *App) setGiftEntry(ctx context.Context, tgID int64) {
	if a.store == nil {
		return
	}
	_ = a.store.UpsertUser(ctx, tgID)
	if err := a.store.SetGiftEntry(ctx, tgID, true); err != nil {
		a.log.Warn("gift entry: отметка аккаунта", "err", err)
	}
}

// allowGiftEntry отмечает аккаунт, если у него ещё нет Доступа и владелец не
// отклонил его заявку. false — обходить обычный гейт нельзя.
func (a *App) allowGiftEntry(ctx context.Context, tgID int64) bool {
	if a.store == nil || a.accessGranted(ctx, tgID) {
		return false
	}
	if u, _ := a.store.GetUser(ctx, tgID); u != nil && u.WebDenied {
		return false
	}
	a.setGiftEntry(ctx, tgID)
	return true
}

// GiftEntryAllowed сообщает, что аккаунт пришёл в веб по подарку и ему открыт
// ограниченный путь до активации. Полный кабинет это не открывает.
func (a *App) GiftEntryAllowed(ctx context.Context, tgID int64) bool {
	if a.store == nil {
		return false
	}
	u, err := a.store.GetUser(ctx, tgID)
	if err != nil || u == nil {
		return false
	}
	return u.GiftEntry && !u.Blocked && !u.WebDenied
}

// CabinetGiftActivate — попытка активации подарка из веб-кабинета. Проверяет
// текущее состояние подарка и подтверждённую почту аккаунта; сама выдача VPN
// относится к отдельному тикету 08, поэтому подарок здесь не расходуется.
func (a *App) CabinetGiftActivate(ctx context.Context, tgID int64, code string) web.GiftActivateDTO {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return web.GiftActivateDTO{State: model.GiftStatusNoCode}
	}
	if len(code) > 64 || a.store == nil {
		return web.GiftActivateDTO{State: model.GiftStatusInvalid}
	}
	if u, _ := a.store.GetUser(ctx, tgID); u != nil && (u.Blocked || u.WebDenied) {
		return web.GiftActivateDTO{Error: "доступ ограничен"}
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		// Код ссылки не логируем: это секрет.
		a.log.Warn("gift activate: чтение приглашения", "err", err)
		return web.GiftActivateDTO{State: model.GiftStatusInvalid}
	}
	if inv == nil || !inv.Gift() {
		return web.GiftActivateDTO{State: model.GiftStatusInvalid}
	}
	status := inv.GiftStatus(a.serverNow())
	dto := web.GiftActivateDTO{State: status, Deadline: formatGiftDeadline(inv.ExpiresAt)}
	if status != model.GiftStatusAvailable {
		return dto
	}
	// Для почтового аккаунта веб-активация требует подтверждённой почты:
	// одного входа или открытия ссылки недостаточно. Личность Telegram-аккаунта
	// подтверждена Telegram, и почта ему для этого не нужна.
	wu := a.webAccount(ctx, tgID)
	if (wu != nil || tgID < 0) && (wu == nil || wu.VerifiedAt == "") {
		return web.GiftActivateDTO{Error: "подтвердите почту"}
	}
	dto.Verified = true
	dto.Pending = true
	return dto
}

// openGiftStart обрабатывает /start inv_<код> для подарка до обычного
// расходования приглашения. false — код не подарок (или не наш формат), и
// вызывающий продолжает старый разбор ссылки.
func (a *App) openGiftStart(ctx context.Context, chatID int64, payload string) bool {
	payload = strings.TrimSpace(payload)
	if !strings.HasPrefix(payload, "inv_") {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(payload, "inv_")))
	if code == "" {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusNoCode, "", "")
		return true
	}
	if a.store == nil || len(code) > 64 {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return true
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil {
		// Код ссылки не логируем: это секрет.
		a.log.Warn("gift start: чтение приглашения", "err", err)
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return true
	}
	if inv == nil {
		a.sendGiftScreen(ctx, chatID, model.GiftStatusInvalid, "", "")
		return true
	}
	if !inv.Gift() {
		return false
	}
	deadline := formatGiftDeadline(inv.ExpiresAt)
	status := a.giftDisplayStatus(ctx, inv)
	if status == model.GiftStatusActivated && inv.GiftRecipient == chatID {
		a.sendGiftRepeatScreen(ctx, chatID, a.giftActivatedExpire(ctx, code, inv))
		return true
	}
	a.sendGiftScreen(ctx, chatID, status, code, deadline)
	return true
}

// sendGiftScreen отправляет экран подарка по образцу. Для доступного подарка
// кнопка ведёт на проверку допуска и подтверждение, для сверки — на проверку
// статуса.
func (a *App) sendGiftScreen(ctx context.Context, chatID int64, state, code, deadline string) {
	lang := a.lang(chatID)
	var text string
	switch state {
	case model.GiftStatusAvailable:
		if deadline != "" {
			text = i18n.T(lang, "gift.available", deadline)
		} else {
			text = i18n.T(lang, "gift.available_nodate")
		}
	case model.GiftStatusNoCode:
		text = i18n.T(lang, "gift.no_code")
	case model.GiftStatusExpired:
		if deadline != "" {
			text = i18n.T(lang, "gift.expired", deadline)
		} else {
			text = i18n.T(lang, "gift.expired_nodate")
		}
	case model.GiftStatusRevoked:
		text = i18n.T(lang, "gift.revoked")
	case model.GiftStatusActivated:
		text = i18n.T(lang, "gift.activated")
	case model.GiftStatusChecking:
		text = i18n.T(lang, "gift.checking_activation")
	default:
		text = i18n.T(lang, "gift.invalid")
	}
	var rows [][]models.InlineKeyboardButton
	if state == model.GiftStatusAvailable && code != "" {
		rows = append(rows, []models.InlineKeyboardButton{
			btn(i18n.T(lang, "gift.btn_activate"), cbGift+":act:"+code),
		})
		browser := i18n.T(lang, "gift.btn_browser")
		if link := a.inviteCabinetLink(code); link != "" {
			rows = append(rows, []models.InlineKeyboardButton{{Text: browser, URL: link}})
		} else {
			rows = append(rows, []models.InlineKeyboardButton{btn(browser, cbGift+":browser")})
		}
	}
	if state == model.GiftStatusChecking && code != "" {
		rows = append(rows, []models.InlineKeyboardButton{
			btn(i18n.T(lang, "gift.btn_check_status"), cbGift+":status:"+code),
		})
	}
	a.sendKB(ctx, chatID, text, rows)
}

// sendGiftConfirmScreen — экран подтверждения выдачи по образцу 05: условия и
// единственная кнопка «Активировать», запускающая общую операцию выдачи.
func (a *App) sendGiftConfirmScreen(ctx context.Context, chatID int64, code, deadline string) {
	lang := a.lang(chatID)
	var text string
	if deadline != "" {
		text = i18n.T(lang, "gift.available", deadline)
	} else {
		text = i18n.T(lang, "gift.available_nodate")
	}
	rows := [][]models.InlineKeyboardButton{{
		btn(i18n.T(lang, "gift.btn_activate"), cbGift+":confirm:"+code),
	}}
	a.sendKB(ctx, chatID, text, rows)
}

// onGiftCallback отвечает на кнопки экрана подарка. «Активировать» на
// условиях запускает проверку допуска, «подтверждение» — общую выдачу.
func (a *App) onGiftCallback(ctx context.Context, chatID int64, cq *models.CallbackQuery) {
	lang := a.lang(chatID)
	rest := strings.TrimPrefix(cq.Data, cbGift+":")
	action, arg, _ := strings.Cut(rest, ":")
	code := strings.TrimSpace(arg)
	switch action {
	case "act", "retry":
		a.msg.AnswerCallback(ctx, cq.ID)
		if action == "retry" {
			a.sendKB(ctx, chatID, i18n.T(lang, "gift.checking"), nil)
		}
		res := a.CheckGiftEligibility(ctx, chatID, code)
		a.sendGiftEligibilityScreen(ctx, chatID, res, code)
	case "confirm":
		a.msg.AnswerCallback(ctx, cq.ID)
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.activating"), nil)
		res := a.ActivateGift(ctx, chatID, code)
		a.sendGiftActivationResult(ctx, chatID, res, code)
	case "status":
		a.msg.AnswerCallback(ctx, cq.ID)
		a.sendGiftStatusScreen(ctx, chatID, code)
	case "sub":
		a.msg.AnswerCallback(ctx, cq.ID)
		a.showMySubs(ctx, chatID)
	case "browser":
		a.msg.AnswerCallbackText(ctx, cq.ID, i18n.T(lang, "gift.browser_fail"))
	default:
		a.msg.AnswerCallback(ctx, cq.ID)
	}
}

// sendGiftEligibilityScreen показывает решение проверки допуска по образцу
// 04: для подходящего человека — условия и срок из образца 01.
func (a *App) sendGiftEligibilityScreen(ctx context.Context, chatID int64, res GiftEligibilityResult, code string) {
	lang := a.lang(chatID)
	switch res.Status {
	case GiftCheckEligible:
		a.sendGiftConfirmScreen(ctx, chatID, code, res.Deadline)
	case model.GiftStatusChecking:
		a.sendGiftScreen(ctx, chatID, model.GiftStatusChecking, code, res.Deadline)
	case model.GiftStatusActivated:
		if res.Recipient == chatID && chatID != 0 && a.store != nil {
			inv, _ := a.store.GetInvite(ctx, code)
			a.sendGiftRepeatScreen(ctx, chatID, a.giftActivatedExpire(ctx, code, inv))
			return
		}
		a.sendGiftScreen(ctx, chatID, res.Status, code, res.Deadline)
	case GiftCheckTrial:
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.check_trial"), nil)
	case GiftCheckSubscribed:
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.check_subscribed"), nil)
	case GiftCheckBlocked:
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.check_blocked"), nil)
	case GiftCheckRetry:
		rows := [][]models.InlineKeyboardButton{{
			btn(i18n.T(lang, "gift.btn_retry"), cbGift+":retry:"+code),
		}}
		a.sendKB(ctx, chatID, i18n.T(lang, "gift.check_failed"), rows)
	default:
		a.sendGiftScreen(ctx, chatID, res.Status, code, res.Deadline)
	}
}
