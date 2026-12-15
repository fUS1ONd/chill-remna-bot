package app

import (
	"context"
	"html"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/assets"
	"remnabot/internal/i18n"
	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Показ подписки-подарка в «Моих подписках»: активный (осталось дней,
// использованный трафик, устройства, выбор тарифа) и истёкший (30 дней
// подарка прошли, вход сохранён, выбор тарифа). Обычные подписки и Бессрочная
// идут прежним путём.

func giftSubDevicesValue(lang string, info remnawave.DeviceInfo) string {
	val := strconv.Itoa(info.Used)
	if info.HasLimit {
		val += " " + giftSubOf(lang) + " " + strconv.Itoa(info.Limit)
	}
	return val
}

func giftSubDevicesLabel(lang string) string {
	if lang == model.LangEN {
		return "Devices"
	}
	return "Устройства"
}

func giftSubTrafficValue(lang string, used, limit int64) string {
	unit := "ГБ"
	if lang == model.LangEN {
		unit = "GB"
	}
	if limit > 0 {
		return formatGB(used) + " " + giftSubOf(lang) + " " + formatGB(limit) + " " + unit
	}
	return formatGB(used) + " " + unit
}

func (a *App) showGiftSubScreen(ctx context.Context, chatID int64, lang string, snap remnawave.SubSnapshot, q giftUpgradeQuote, panel *remnawave.Client) {
	var rows [][]models.InlineKeyboardButton
	var text string
	if q.Expired {
		date := formatGiftUntilDate(q.ExpireAt, lang)
		text = "<b>" + html.EscapeString(giftSubExpiredTitle(lang)) + "</b>\n\n" +
			"<b>" + html.EscapeString(giftSubExpiredHeading(lang)) + "</b>\n" +
			html.EscapeString(giftSubExpiredBody(lang, date)) + "\n\n" +
			html.EscapeString(giftSubLoginKept(lang)) + "\n\n" +
			html.EscapeString(giftSubInviteNote(lang))
		rows = append(rows, []models.InlineKeyboardButton{
			btn(i18n.T(lang, "uinv.btn_plans"), "menu:buy"),
		})
	} else {
		var b strings.Builder
		b.WriteString("<b>" + html.EscapeString(giftSubActiveTitle(lang)) + "</b>\n\n")
		b.WriteString("<b>" + html.EscapeString(giftSubRemaining(lang, q.RemainingDays)) + "</b>\n")
		b.WriteString(html.EscapeString(giftSubUntil(lang, formatGiftUntilDate(q.ExpireAt, lang))) + "\n\n")
		b.WriteString(html.EscapeString(giftSubTrafficLabel(lang)) + ": <b>" +
			html.EscapeString(giftSubTrafficValue(lang, snap.TrafficUsed, snap.TrafficLimit)) + "</b>\n")
		devicesOK := false
		if panel != nil {
			if info, ok := panel.DevicesByTelegramID(ctx, chatID); ok {
				devicesOK = true
				info = a.withHwidDefault(ctx, info)
				b.WriteString(html.EscapeString(giftSubDevicesLabel(lang)) + ": <b>" +
					html.EscapeString(giftSubDevicesValue(lang, info)) + "</b>\n")
			}
		}
		b.WriteString(html.EscapeString(giftSubServersNote(lang)) + "\n\n")
		b.WriteString(html.EscapeString(giftSubInviteNote(lang)))
		b.WriteString("\n\n")
		b.WriteString(a.subActiveText(ctx, chatID, snap.URL, snap.ExpireAt))
		text = b.String()
		if snap.URL != "" {
			rows = append(rows, []models.InlineKeyboardButton{{Text: btnTextGiftConnect(lang), URL: snap.URL}})
		}
		rows = append(rows, []models.InlineKeyboardButton{
			btn(i18n.T(lang, "uinv.btn_plans"), "menu:buy"),
		})
		if devicesOK {
			rows = append(rows, []models.InlineKeyboardButton{
				btn(i18n.T(lang, "dev.btn_reset"), "dev:reset"),
			})
		}
	}
	if sup := a.supportURL(); sup != "" {
		rows = append(rows, []models.InlineKeyboardButton{{Text: i18n.T(lang, "btn.support"), URL: sup}})
	}
	rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, "btn.home"), "menu:home")})
	a.sendKBSection(ctx, chatID, assets.SectionMySubscription, text, rows)
}
