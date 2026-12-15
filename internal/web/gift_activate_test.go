package web

import (
	"strings"
	"testing"
)

// Сценарий тикета 08: обе темы кабинета (Classic и Minimal) и общий скрипт
// содержат экраны и действия одобренного образца mockups/05-06-08-10-11.html:
// успех с датой и подключением, повтор, ожидание сверки с проверкой статуса,
// недоступные серверы, подтверждённый отказ и отказы по истории.
func TestGiftActivatePagesMatchApprovedMockup(t *testing.T) {
	wantPage := []string{
		// Условия и кнопка до активации.
		"🎁 30 дней VPN в подарок",
		"Подарок заменяет обычный пробный период.",
		"Активировать",
		// Успех: дата и подключение.
		"Подключить VPN",
		"giftOpenConnect(",
		// Повтор.
		"Моя подписка",
		"giftOpenSub(",
		// Ожидание сверки: только проверка статуса.
		"Проверить статус",
		"giftStatusCheck(",
		// Новые исходы вызова в обеих темах.
		"giftOutcomeHTML(",
		"giftActivate(",
	}
	wantShared := []string{
		"🎁 Подарок активирован",
		"Подписка до ",
		"Подключить VPN",
		"Вы уже получили подарок",
		"Моя подписка",
		"Обычные серверы временно недоступны",
		"Подарок не использован. Попробуйте позже по той же ссылке.",
		"Попробовать снова",
		"Проверяем активацию",
		"Ответ задерживается. Проверьте статус через пару минут.",
		"Проверить статус",
		"Не удалось активировать подарок",
		"Подписка не выдана. Подарок можно забрать по этой же ссылке до окончания срока активации.",
		"У вас уже был пробный период",
		"Подарок доступен только тем, у кого ещё не было подписки или пробного периода.",
		"У вас уже была подписка",
		"Подарок можно получить только до первой подписки или пробного периода.",
		"Активация недоступна",
		"Для этого аккаунта доступ ограничен. Если это ошибка, обратитесь в поддержку.",
		"Не удалось проверить аккаунт",
		"Подарок не использован. Попробуйте ещё раз через несколько минут.",
		"gift_activated",
		"already_owned",
		"checking",
		"squad_unavailable",
		"refused",
		"trial_used",
		"subscribed",
		"blocked",
		"check_failed",
		"giftOutcomeHTML",
		"giftOpenConnect",
		"giftOpenSub",
		"giftStatusCheck",
	}

	for _, page := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + page)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, w := range wantPage {
			if !strings.Contains(body, w) {
				t.Errorf("%s: нет текста/действия образца 08 %q", page, w)
			}
		}
	}
	sharedRaw, err := miniStaticFS.ReadFile("miniapp_static/shared.js")
	if err != nil {
		t.Fatal(err)
	}
	shared := string(sharedRaw)
	for _, w := range wantShared {
		if !strings.Contains(shared, w) {
			t.Errorf("shared.js: нет текста/состояния образца 08 %q", w)
		}
	}
}
