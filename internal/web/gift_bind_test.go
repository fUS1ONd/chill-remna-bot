package web

import (
	"strings"
	"testing"
)

// Сценарий тикета 11: обе темы кабинета (Classic и Minimal) содержат экраны
// одобренного образца mockups/05-06-08-10-11.html — привязку Telegram до,
// во время, после и при ошибке, а также подарочную подписку после привязки
// с согласованными сроком, остатком трафика, устройствами и подключением.
func TestGiftBindPagesMatchApprovedMockup(t *testing.T) {
	want := []string{
		"Привязать Telegram",
		"В боте появится ваша подписка. Ссылка для подключения останется прежней.",
		"Ждём подтверждения",
		"Подтвердите привязку в Telegram. Подписка в кабинете продолжает работать.",
		"Отменить",
		"Telegram привязан",
		"Telegram не привязан",
		"Подписка осталась в кабинете. Попробуйте привязать Telegram ещё раз.",
		"Попробовать снова",
		"Моя подписка",
		"🎁 Подарочная подписка",
		"Осталось ",
		"Подключено устройств — ",
		"Обычные серверы без обхода белых списков.",
		"Подключить VPN",
		"sub.gift",
		"bindState",
		"/api/cabinet/tg/bind",
	}
	for _, page := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + page)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: нет текста/действия образца 11 %q", page, w)
			}
		}
	}
}
