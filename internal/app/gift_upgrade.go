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
	Active bool
	// Expired — подарок уже закончился, но покупка ещё не совершалась:
	// оплаченный срок начинается с момента покупки, а не с даты подарка.
	Expired       bool
	ExpireAt      time.Time
	RemainingDays int
	FinalExpireAt time.Time
	// Now — момент расчёта (серверные часы), от него считается срок поздней покупки.
	Now time.Time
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

// formatGiftUntilDate — дата окончания в карточке подписки, как в образце:
// «14 января 2027 г.» (в английском — без «г.»).
func formatGiftUntilDate(t time.Time, lang string) string {
	if t.IsZero() {
		return ""
	}
	s := formatGiftUpgradeDate(t, lang)
	if lang == model.LangEN {
		return s
	}
	return s + " г."
}

func giftUpgradeFromUser(u *model.User, now time.Time, months, days int) giftUpgradeQuote {
	var q giftUpgradeQuote
	if u == nil || u.NotifyKind != "gift" || u.SubExpireAt == "" {
		return q
	}
	exp, err := time.Parse(time.RFC3339, u.SubExpireAt)
	if err != nil {
		return q
	}
	now = now.UTC()
	q.ExpireAt = exp.UTC()
	q.Now = now
	if !exp.After(now) {
		q.Expired = true
		if days > 0 {
			q.FinalExpireAt = now.AddDate(0, 0, days)
		} else if months > 0 {
			q.FinalExpireAt = now.AddDate(0, months, 0)
		}
		return q
	}
	q.Active = true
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

// giftUpgradeInfo — сведения о подарке получателя (активном или истёкшем) без
// привязки к сроку покупки.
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
	if !q.Active && !q.Expired {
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

// giftUpgradeLateTerms — условия витрины после окончания подарка: срок
// начинается с покупки, БС включается сразу.
func giftUpgradeLateTerms(lang string) string {
	if lang == model.LangEN {
		return "VPN with blocklist bypass will work right after payment."
	}
	return "Сразу после оплаты заработает VPN с обходом белых списков."
}

func giftUpgradeStorefrontTerms(lang string, q giftUpgradeQuote, months int) string {
	if q.Expired {
		return giftUpgradeLateTerms(lang)
	}
	return giftUpgradeKeepTerms(lang, q.RemainingDays, months)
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

func giftUpgradeLateSuccess(lang string) string {
	if lang == model.LangEN {
		return "Bypassing blocklists is already available."
	}
	return "Обход белых списков уже доступен."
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

func giftUpgradeLateFailedBody(lang string) string {
	if lang == model.LangEN {
		return "No money was charged. You can try again."
	}
	return "Деньги не списаны. Можно попробовать ещё раз."
}

// Тексты карточки подарка в «Моей подписке» и в мини-аппе/кабинете.

func giftSubActiveTitle(lang string) string {
	if lang == model.LangEN {
		return "🎁 Gift · Active"
	}
	return "🎁 Подарок · Активен"
}

func giftSubExpiredTitle(lang string) string {
	if lang == model.LangEN {
		return "🎁 Gift · Ended"
	}
	return "🎁 Подарок · Завершён"
}

func giftSubRemaining(lang string, days int) string {
	if lang == model.LangEN {
		if days == 1 {
			return "1 day left"
		}
		return fmt.Sprintf("%d days left", days)
	}
	return fmt.Sprintf("%s осталось", giftDaysPhrase(lang, days))
}

func giftSubUntil(lang string, date string) string {
	if lang == model.LangEN {
		return "Until " + date
	}
	return "До " + date
}

func giftSubExpiredHeading(lang string) string {
	if lang == model.LangEN {
		return "30 days of the gift are over"
	}
	return "30 дней подарка прошли"
}

func giftSubExpiredBody(lang, date string) string {
	if lang == model.LangEN {
		return fmt.Sprintf("VPN was disabled on %s. Choose a plan to reconnect.", date)
	}
	// formatGiftUntilDate уже заканчивается точкой после «г.».
	return fmt.Sprintf("VPN отключён с %s Выберите тариф, чтобы снова подключиться.", date)
}

func giftSubLoginKept(lang string) string {
	if lang == model.LangEN {
		return "Your account sign-in is kept."
	}
	return "Вход в аккаунт сохранён."
}

func giftSubInviteNote(lang string) string {
	if lang == model.LangEN {
		return "You can invite friends after your first subscription purchase."
	}
	return "Приглашать друзей можно после первой покупки подписки."
}

func giftSubServersNote(lang string) string {
	if lang == model.LangEN {
		return "Regular servers without blocklist bypass."
	}
	return "Обычные серверы без обхода белых списков."
}

func giftSubTrafficLabel(lang string) string {
	if lang == model.LangEN {
		return "Used"
	}
	return "Использовано"
}

func giftSubOf(lang string) string {
	if lang == model.LangEN {
		return "of"
	}
	return "из"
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
