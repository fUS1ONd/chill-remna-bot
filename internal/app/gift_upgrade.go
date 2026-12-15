package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"remnabot/internal/model"
)

// Переход с активного подарка на платный тариф. Пока подарок действует,
// оплаченный период прибавляется к сохранённому сроку подарка без пересчёта
// остатка по цене (дни подарка бесплатные и переносятся один к одному).
// Расчёт общий для витрины, подтверждения, покупки с баланса и внешних
// платежей.

type giftUpgradeQuote struct {
	Active        bool
	ExpireAt      time.Time
	RemainingDays int
	FinalExpireAt time.Time
}

var giftMonthsEN = [...]string{
	"January", "February", "March", "April", "May", "June",
	"July", "August", "September", "October", "November", "December",
}

func ruPlural(n int, one, few, many string) string {
	if n < 0 {
		n = -n
	}
	n %= 100
	if n%10 == 1 && n%100 != 11 {
		return one
	}
	if n%10 >= 2 && n%10 <= 4 && (n%100 < 10 || n%100 >= 20) {
		return few
	}
	return many
}

func giftDaysPhrase(lang string, days int) string {
	if lang == model.LangEN {
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	return fmt.Sprintf("%d %s", days, ruPlural(days, "день", "дня", "дней"))
}

func giftMonthsPhrase(lang string, months int) string {
	if lang == model.LangEN {
		if months == 1 {
			return "1 month"
		}
		return fmt.Sprintf("%d months", months)
	}
	return fmt.Sprintf("%d %s", months, ruPlural(months, "месяц", "месяца", "месяцев"))
}

func giftDevicesPhrase(lang string, n int) string {
	if n <= 0 {
		return ""
	}
	if lang == model.LangEN {
		if n == 1 {
			return "1 device"
		}
		return fmt.Sprintf("%d devices", n)
	}
	if n == 1 {
		return "1 устройство"
	}
	return fmt.Sprintf("%d %s", n, ruPlural(n, "устройство", "устройства", "устройств"))
}

func formatGiftUpgradeDate(t time.Time, lang string) string {
	if t.IsZero() {
		return ""
	}
	t = t.In(displayTZ)
	if lang == model.LangEN {
		return fmt.Sprintf("%s %d, %d", giftMonthsEN[t.Month()-1], t.Day(), t.Year())
	}
	return fmt.Sprintf("%d %s %d", t.Day(), giftMonths[t.Month()-1], t.Year())
}

func formatGiftUpgradeShortDate(t time.Time, lang string) string {
	if t.IsZero() {
		return ""
	}
	t = t.In(displayTZ)
	if lang == model.LangEN {
		return fmt.Sprintf("%s %d", giftMonthsEN[t.Month()-1], t.Day())
	}
	return fmt.Sprintf("%d %s", t.Day(), giftMonths[t.Month()-1])
}

func giftUpgradeFromUser(u *model.User, now time.Time, months, days int) giftUpgradeQuote {
	var q giftUpgradeQuote
	if u == nil || u.NotifyKind != "gift" || u.SubExpireAt == "" {
		return q
	}
	exp, err := time.Parse(time.RFC3339, u.SubExpireAt)
	if err != nil || !exp.After(now) {
		return q
	}
	q.Active = true
	q.ExpireAt = exp.UTC()
	q.RemainingDays = daysUntil(exp, now)
	if days > 0 {
		q.FinalExpireAt = q.ExpireAt.AddDate(0, 0, days)
	} else {
		q.FinalExpireAt = q.ExpireAt.AddDate(0, months, 0)
	}
	return q
}

func (a *App) giftUpgradeFor(ctx context.Context, tgID int64, months, days int) giftUpgradeQuote {
	if a.store == nil || tgID == 0 {
		return giftUpgradeQuote{}
	}
	u, err := a.store.GetUser(ctx, tgID)
	if err != nil || u == nil {
		return giftUpgradeQuote{}
	}
	return giftUpgradeFromUser(u, a.serverNow(), months, days)
}

// giftUpgradeInfo — сведения об активном подарке без привязки к сроку покупки.
func (a *App) giftUpgradeInfo(ctx context.Context, tgID int64) giftUpgradeQuote {
	return a.giftUpgradeFor(ctx, tgID, 0, 0)
}

// salePlanName — короткое имя тарифа для текстов перехода.
func (a *App) salePlanName(ctx context.Context, lang string, s *sale) string {
	if s == nil {
		return ""
	}
	if s.Plan != nil {
		if name := strings.TrimSpace(s.Plan.Name); name != "" {
			return name
		}
		return planTitle(lang, s.Plan)
	}
	if p := a.basePlanRow(ctx); p != nil {
		if name := strings.TrimSpace(p.Name); name != "" {
			return name
		}
		return planTitle(lang, p)
	}
	return basePlanName(lang)
}

// saleTerms — условия продажи для подтверждения/итога.
type giftUpgradeTerms struct {
	Quote     giftUpgradeQuote
	PlanName  string
	TrafficGB int
	Devices   int
	PriceK    int64
	Price     string
}

func (a *App) giftUpgradeSale(ctx context.Context, tgID int64, s *sale) (giftUpgradeTerms, bool) {
	if s == nil || s.traffic() {
		return giftUpgradeTerms{}, false
	}
	months := s.Months
	q := a.giftUpgradeFor(ctx, tgID, months, 0)
	if !q.Active {
		return giftUpgradeTerms{}, false
	}
	snap := a.saleSnapshot(s)
	terms := giftUpgradeTerms{
		Quote:     q,
		PlanName:  a.salePlanName(ctx, a.lang(tgID), s),
		TrafficGB: 0,
		Devices:   0,
		Price:     a.saleBase(s),
	}
	if snap != nil {
		terms.TrafficGB = snap.TrafficGB
		terms.Devices = snap.DeviceLimit
	}
	if k, ok := rubToKopecks(terms.Price); ok {
		terms.PriceK = k
	}
	return terms, true
}

// Тексты одобренного образца 12-14-upgrade.html.

func giftUpgradeStorefrontTitle(lang string) string {
	if lang == model.LangEN {
		return "Choose a plan"
	}
	return "Выберите тариф"
}

func giftUpgradeStorefrontNote(lang string) string {
	if lang == model.LangEN {
		return "After payment you will receive the full traffic package."
	}
	return "После оплаты вы получите полный пакет трафика."
}

func giftUpgradeKeepTerms(lang string, days, months int) string {
	period := giftMonthsPhrase(lang, months)
	if months == 1 {
		if lang == model.LangEN {
			period = "a month"
		} else {
			period = "месяц"
		}
	}
	if lang == model.LangEN {
		return fmt.Sprintf("We will keep all %s of the gift and add %s. Bypassing blocklists will turn on immediately.",
			giftDaysPhrase(lang, days), period)
	}
	return fmt.Sprintf("Сохраним все %s подарка и добавим %s. Обход белых списков включится сразу.",
		giftDaysPhrase(lang, days), period)
}

func giftUpgradeConfirmTitle(lang string) string {
	if lang == model.LangEN {
		return "Review your purchase"
	}
	return "Проверьте покупку"
}

func giftUpgradeNewTrafficLine(lang string, gb, devices int) string {
	up := giftUpgradeUpToDevices(lang, devices)
	if lang == model.LangEN {
		tr := fmt.Sprintf("%d GB", gb)
		if gb <= 0 {
			tr = "Unlimited"
		}
		line := tr + " of new traffic"
		if up != "" {
			line += " · " + up
		}
		return line
	}
	if gb <= 0 {
		line := "Безлимитный трафик"
		if up != "" {
			line += " · " + up
		}
		return line
	}
	line := fmt.Sprintf("%d ГБ нового трафика", gb)
	if up != "" {
		line += " · " + up
	}
	return line
}

func giftUpgradeUpToDevices(lang string, n int) string {
	if n <= 0 {
		return ""
	}
	if lang == model.LangEN {
		return "up to " + giftDevicesPhrase(lang, n)
	}
	if n%100 != 11 && n%10 == 1 {
		return fmt.Sprintf("до %d устройства", n)
	}
	return fmt.Sprintf("до %d устройств", n)
}

func giftUpgradePlanLine(lang string, gb, devices int) string {
	tr := fmt.Sprintf("%d ГБ", gb)
	if lang == model.LangEN {
		tr = fmt.Sprintf("%d GB", gb)
	}
	if gb <= 0 {
		if lang == model.LangEN {
			tr = "Unlimited"
		} else {
			tr = "Безлимит"
		}
	}
	if devices <= 0 {
		return tr
	}
	return tr + " · " + giftDevicesPhrase(lang, devices)
}

func giftUpgradeWaiting(lang string) string {
	if lang == model.LangEN {
		return "<b>Checking payment…</b>\n\nNo need to pay again."
	}
	return "<b>Проверяем оплату…</b>\n\nПовторно платить не нужно."
}

func giftUpgradeSuccessKeep(lang string, days int) string {
	if lang == model.LangEN {
		return fmt.Sprintf("Bypassing blocklists is already available. All %s of the gift are kept.", giftDaysPhrase(lang, days))
	}
	return fmt.Sprintf("Обход белых списков уже доступен. Все %s подарка сохранены.", giftDaysPhrase(lang, days))
}

func giftUpgradeInsufficientTitle(lang string, shortfallK int64) string {
	if lang == model.LangEN {
		return fmt.Sprintf("Short by %s ₽", kopecksToRub(shortfallK))
	}
	return fmt.Sprintf("Не хватает %s ₽", kopecksToRub(shortfallK))
}

func giftUpgradeInsufficientBody(lang string, balanceK int64, planName string, costK int64) string {
	if lang == model.LangEN {
		return fmt.Sprintf("Balance %s ₽. The «%s» plan costs %s ₽.", kopecksToRub(balanceK), planName, kopecksToRub(costK))
	}
	return fmt.Sprintf("На балансе %s ₽. Тариф «%s» стоит %s ₽.", kopecksToRub(balanceK), planName, kopecksToRub(costK))
}

func giftUpgradeInsufficientNote(lang string) string {
	if lang == model.LangEN {
		return "A top-up alone does not activate the plan."
	}
	return "Пополнение само по себе не подключает тариф."
}

func giftUpgradeFailedTitle(lang string) string {
	if lang == model.LangEN {
		return "Payment failed"
	}
	return "Оплата не прошла"
}

func giftUpgradeFailedBody(lang string, untilShort string) string {
	if lang == model.LangEN {
		return fmt.Sprintf("No money was charged. The gift remains active until %s.", untilShort)
	}
	return fmt.Sprintf("Деньги не списаны. Подарок продолжает действовать до %s.", untilShort)
}

func giftUpgradeSuccessTitle(lang string) string {
	if lang == model.LangEN {
		return "✅ Plan activated"
	}
	return "✅ Тариф подключён"
}

func giftUpgradeSuccessPlanLine(lang, planName, finalDate string) string {
	if lang == model.LangEN {
		return fmt.Sprintf("«%s» is active until %s.", planName, finalDate)
	}
	return fmt.Sprintf("«%s» действует до %s.", planName, finalDate)
}

func giftUpgradeSuccessChargeLine(lang string, costK, balanceK int64) string {
	if lang == model.LangEN {
		return fmt.Sprintf("Charged %s ₽ from balance. %s ₽ left.", kopecksToRub(costK), kopecksToRub(balanceK))
	}
	return fmt.Sprintf("С баланса списано %s ₽. Осталось %s ₽.", kopecksToRub(costK), kopecksToRub(balanceK))
}
