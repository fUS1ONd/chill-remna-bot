package app

import (
	"context"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/remnawave"
)

// isGiftSubscriptionUser сообщает, что у пользователя действует подарочная
// подписка (до первой платной покупки вид подписки — gift).
func (a *App) isGiftSubscriptionUser(ctx context.Context, tgID int64) bool {
	if a.store == nil {
		return false
	}
	u, err := a.store.GetUser(ctx, tgID)
	return err == nil && u != nil && u.NotifyKind == "gift"
}

// giftTrafficLine — остаток трафика подарочной подписки в словах образца 11.
func giftTrafficLine(lang string, s remnawave.SubSnapshot) string {
	if s.TrafficLimit <= 0 {
		return trafficLine(lang, s)
	}
	left := s.TrafficLimit - s.TrafficUsed
	if left < 0 {
		left = 0
	}
	return "\n\n" + i18n.T(lang, "sub.gift_traffic", formatGB(left), formatGB(s.TrafficLimit))
}

func (a *App) subActiveText(ctx context.Context, chatID int64, link, expireAt string) string {
	lang := a.lang(chatID)
	if a.legacyPerpetual(ctx, chatID, expireAt) {
		return i18n.T(lang, "sub.active_perpetual", a.displayNameByID(ctx, chatID), link, link)
	}
	if remnawave.IsEternal(expireAt) {
		return i18n.T(lang, "sub.active_eternal", a.displayNameByID(ctx, chatID), link, link)
	}
	return i18n.T(lang, "sub.active", a.displayNameByID(ctx, chatID), formatExpire(expireAt, lang), link, link)
}

func (a *App) sendSubActive(ctx context.Context, chatID int64, link, expireAt string) {
	if !hasChat(chatID) {
		return
	}
	var rows [][]models.InlineKeyboardButton
	if sup := a.supportURL(); sup != "" {
		rows = append(rows, []models.InlineKeyboardButton{{Text: i18n.T(a.lang(chatID), "btn.support"), URL: sup}})
	}
	a.notifyKB(ctx, chatID, a.subActiveText(ctx, chatID, link, expireAt), rows)
}

func (a *App) displayNameByID(ctx context.Context, id int64) string {
	if a.store != nil {
		if u, _ := a.store.GetUser(ctx, id); u != nil {
			return displayName(a.lang(id), u.FirstName, u.Username)
		}
	}
	return displayName(a.lang(id), "", "")
}

func (a *App) supportURL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.botCfg != nil && validButtonURL(a.botCfg.Contact.SupportURL) {
		// Битый адрес отвергает всё сообщение целиком — см. contactRows.
		return a.botCfg.Contact.SupportURL
	}
	return ""
}

// displayTZ — пояс, в котором бот показывает время И считает границы суток для
// сводок. Одно место на оба: раньше печать шла по Москве, а «сегодня» в
// аналитике — по всемирным суткам, и выручка обнулялась в три ночи.
//
// ВАЖНО: на UTC завязаны ключи идемпотентности (autoPayPeriod, remindFailKey) —
// их переводить на этот пояс НЕЛЬЗЯ: на переводе часов ключ изменился бы, а
// это двойное списание.
var displayTZ = time.FixedZone("MSK", 3*60*60)

func formatExpire(raw, lang string) string {
	if raw == "" || remnawave.IsEternal(raw) {
		return i18n.T(lang, "sub.no_expire")
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {

		return t.In(displayTZ).Format("02.01.2006 15:04") + " " + i18n.T(lang, "sub.tz_msk")
	}
	return raw
}
