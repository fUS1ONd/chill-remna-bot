package web

import (
	"strings"
	"testing"
)

// Сценарий тикета 14: обе темы кабинета и мини-аппа (Classic и Minimal)
// показывают одобренный образец mockups/12-14-upgrade.html — активный подарок,
// окончание 30 суток без оплаты, позднюю покупку и её ошибки.
func TestGiftExpiryPagesMatchApprovedMockup(t *testing.T) {
	wantPage := []string{
		// Активный подарок.
		"🎁 Подарок",
		"Активен",
		"Обычные серверы без обхода белых списков.",
		"Подключить VPN",
		// Истёкший подарок.
		"Завершён",
		"30 дней подарка прошли",
		"VPN отключён с ",
		"Выберите тариф, чтобы снова подключиться.",
		"Вход в аккаунт сохранён.",
		"Приглашать друзей можно после первой покупки подписки.",
		// Поздняя покупка и её состояния.
		"Сразу после оплаты заработает VPN с обходом белых списков.",
		"Обход белых списков уже доступен.",
		"Деньги не списаны. Можно попробовать ещё раз.",
		// Просроченный подарок ведёт себя как подарок на витрине и в оплате.
		"STATE.gift.expired",
		"giftMode(",
	}
	for _, page := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + page)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, w := range wantPage {
			if !strings.Contains(body, w) {
				t.Errorf("%s: нет текста/состояния образца 12-14 %q", page, w)
			}
		}
	}
}
