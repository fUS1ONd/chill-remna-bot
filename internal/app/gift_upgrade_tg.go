package app

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/assets"
	"remnabot/internal/model"
)

func giftPayBalanceLabel(lang, price string) string {
	if lang == model.LangEN {
		return fmt.Sprintf("Pay from balance · %s ₽", price)
	}
	return fmt.Sprintf("Оплатить с баланса · %s ₽", price)
}

func giftBackToPlansLabel(lang string) string {
	if lang == model.LangEN {
		return "Back to plans"
	}
	return "Назад к тарифам"
}

func giftTopUpLabel(lang string) string {
	if lang == model.LangEN {
		return "Top up balance"
	}
	return "Пополнить баланс"
}

func giftRetryLabel(lang string) string {
	if lang == model.LangEN {
		return "Try again"
	}
	return "Попробовать снова"
}

func (a *App) giftDefaultMonths(plans []model.Plan) int {
	for i := range plans {
		for _, d := range plans[i].Durations {
			if d.Months == 1 && d.Base != "" {
				return 1
			}
		}
	}
	for i := range plans {
		for _, d := range plans[i].Durations {
			if d.Months > 0 && d.Base != "" {
				return d.Months
			}
		}
	}
	return 1
}

func (a *App) showGiftStorefront(ctx context.Context, chatID int64, plans []model.Plan, gift giftUpgradeQuote) {
	lang := a.lang(chatID)
	months := a.giftDefaultMonths(plans)
	text := "<b>" + giftUpgradeStorefrontTitle(lang) + "</b>\n\n" +
		html.EscapeString(giftUpgradeStorefrontTerms(lang, gift, months)) + "\n\n" +
		html.EscapeString(giftUpgradeStorefrontNote(lang))
	var rows [][]models.InlineKeyboardButton
	cur := a.pricing().Currency
	for i := range plans {
		p := &plans[i]
		price, mo := planMinPrice(p)
		if price == "" {
			continue
		}
		d := p.Duration(mo)
		gb := p.TrafficGBFor(d)
		devices := p.DeviceLimitFor(d)
		label := planTitle(lang, p) + " — " + price + curSuffix(planCurrencyOr(p, cur))
		if gb > 0 || devices > 0 {
			label += "\n" + giftUpgradePlanLine(lang, gb, devices)
		}
		rows = append(rows, []models.InlineKeyboardButton{btn(label, "plo:"+p.Code)})
	}
	if len(rows) == 0 {
		a.sendKB(ctx, chatID, i18nBuyNoPlansFallback(lang), [][]models.InlineKeyboardButton{homeRow(lang)})
		return
	}
	rows = append(rows, promoRow(lang), homeRow(lang))
	a.sendKBSection(ctx, chatID, assets.SectionBuySubscription, text, rows)
}

func i18nBuyNoPlansFallback(lang string) string {
	if lang == model.LangEN {
		return "No plans yet."
	}
	return "Тарифы пока не настроены."
}

func (a *App) giftConfirmText(lang string, t giftUpgradeTerms, months int, balanceK int64) string {
	planLabel, periodLabel, untilLabel, payLabel, balanceLabel := "Тариф", "Срок", "Действует до", "К оплате", "На балансе"
	if lang == model.LangEN {
		planLabel, periodLabel, untilLabel, payLabel, balanceLabel = "Plan", "Duration", "Valid until", "Amount", "Balance"
	}
	var b strings.Builder
	b.WriteString("<b>" + giftUpgradeConfirmTitle(lang) + "</b>\n\n")
	b.WriteString(planLabel + ": «" + html.EscapeString(t.PlanName) + "»\n")
	b.WriteString(periodLabel + ": " + giftMonthsPhrase(lang, months) + "\n")
	b.WriteString(untilLabel + ": " + formatGiftUpgradeDate(t.Quote.FinalExpireAt, lang) + "\n")
	b.WriteString(payLabel + ": " + kopecksToRub(t.PriceK) + " ₽\n\n")
	b.WriteString(html.EscapeString(giftUpgradeStorefrontTerms(lang, t.Quote, months)) + "\n\n")
	b.WriteString(html.EscapeString(giftUpgradeNewTrafficLine(lang, t.TrafficGB, t.Devices)) + "\n")
	if lang == model.LangEN {
		b.WriteString(fmt.Sprintf("%s: %s ₽", balanceLabel, kopecksToRub(balanceK)))
	} else {
		b.WriteString(fmt.Sprintf("%s %s ₽", balanceLabel, kopecksToRub(balanceK)))
	}
	return b.String()
}

func (a *App) sendGiftUpgradeSuccess(ctx context.Context, chatID int64, t giftUpgradeTerms, costK int64, expireAt string, balanceK int64) {
	lang := a.lang(chatID)
	final := t.Quote.FinalExpireAt
	if expireAt != "" {
		if parsed, err := time.Parse(time.RFC3339, expireAt); err == nil {
			final = parsed.UTC()
		}
	}
	text := "<b>" + giftUpgradeSuccessTitle(lang) + "</b>\n\n" +
		html.EscapeString(giftUpgradeSuccessPlanLine(lang, t.PlanName, formatGiftUpgradeDate(final, lang))) + "\n\n" +
		html.EscapeString(giftUpgradeSuccessNote(lang, t.Quote)) + "\n\n" +
		html.EscapeString(giftUpgradeSuccessChargeLine(lang, costK, balanceK))
	rows := [][]models.InlineKeyboardButton{
		{btn(btnTextGiftConnect(lang), cbGift+":sub")},
		homeRow(lang),
	}
	a.sendKB(ctx, chatID, text, rows)
}

func giftUpgradeSuccessNote(lang string, q giftUpgradeQuote) string {
	if q.Expired {
		return giftUpgradeLateSuccess(lang)
	}
	return giftUpgradeSuccessKeep(lang, q.RemainingDays)
}

func btnTextGiftConnect(lang string) string {
	if lang == model.LangEN {
		return "Connect VPN"
	}
	return "Подключить VPN"
}

func (a *App) sendGiftUpgradeInsufficient(ctx context.Context, chatID int64, t giftUpgradeTerms, costK, balanceK int64) {
	lang := a.lang(chatID)
	shortfall := costK - balanceK
	if shortfall < 0 {
		shortfall = 0
	}
	text := "<b>" + html.EscapeString(giftUpgradeInsufficientTitle(lang, shortfall)) + "</b>\n\n" +
		html.EscapeString(giftUpgradeInsufficientBody(lang, balanceK, t.PlanName, costK)) + "\n\n" +
		html.EscapeString(giftUpgradeInsufficientNote(lang))
	var rows [][]models.InlineKeyboardButton
	if a.topUpOpen(false) {
		rows = append(rows, []models.InlineKeyboardButton{btn(giftTopUpLabel(lang), "menu:topup")})
	}
	rows = append(rows, []models.InlineKeyboardButton{btn(giftBackToPlansLabel(lang), "menu:buy")})
	a.sendKB(ctx, chatID, text, rows)
}

func (a *App) sendGiftUpgradeFailed(ctx context.Context, chatID int64, s *sale, t giftUpgradeTerms) {
	lang := a.lang(chatID)
	body := giftUpgradeLateFailedBody(lang)
	if !t.Quote.Expired {
		body = giftUpgradeFailedBody(lang, formatGiftUpgradeShortDate(t.Quote.ExpireAt, lang))
	}
	text := "<b>" + giftUpgradeFailedTitle(lang) + "</b>\n\n" +
		html.EscapeString(body)
	code := s.planCode()
	retry := "plb:" + code + ":" + strconv.Itoa(s.Months)
	rows := [][]models.InlineKeyboardButton{
		{btn(giftRetryLabel(lang), retry)},
		{btn(giftBackToPlansLabel(lang), "menu:buy")},
	}
	a.sendKB(ctx, chatID, text, rows)
}
