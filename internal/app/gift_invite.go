package app

import (
	"context"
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
		State:    inv.GiftStatus(a.serverNow()),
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
	a.sendGiftScreen(ctx, chatID, inv.GiftStatus(a.serverNow()), code, deadline)
	return true
}

// sendGiftScreen отправляет экран подарка по образцу. Кнопка активации пока
// только даёт нейтральный отклик — выдачу делает отдельный тикет.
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
	a.sendKB(ctx, chatID, text, rows)
}

// onGiftCallback отвечает на кнопки экрана подарка. «Активировать» запускает
// общую проверку допуска, ничего не списывая: выдачу делает подтверждение.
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
		a.sendGiftScreen(ctx, chatID, model.GiftStatusAvailable, code, res.Deadline)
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
