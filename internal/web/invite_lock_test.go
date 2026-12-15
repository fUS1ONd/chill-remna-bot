package web

import (
	"strings"
	"testing"
)

// Обе темы мини-аппа и кабинета (classic и minimal) показывают ограничение
// акции подарка по одному контракту сервера: locked/lock_message/not_created,
// старые приглашения с отзывом, переход к тарифам и отказ по старой кнопке.
func TestInviteLockBothThemes(t *testing.T) {
	want := []string{
		"d.locked",
		"lock_message",
		"d.not_created",
		"Приглашение не создано",
		"Приглашений пока нет",
		"Приглашения",
		"Выбрать тариф",
		"Мои приглашения",
		"openPlans()",
	}
	for _, name := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		page := string(raw)
		for _, s := range want {
			if !strings.Contains(page, s) {
				t.Errorf("%s: нет %q", name, s)
			}
		}
		if strings.Contains(page, "inviteNew(this)") && !strings.Contains(page, "!d.locked") && !strings.Contains(page, "d.locked") {
			t.Errorf("%s: старая кнопка создания не закрыта ограничением", name)
		}
	}
	// В minimal возврат к списку со старой кнопки заменяет текущий экран, а не
	// сбрасывает стек: иначе на мобильном пропадает «Назад».
	raw, err := miniStaticFS.ReadFile("miniapp_static/minimal.html")
	if err != nil {
		t.Fatal(err)
	}
	minimal := string(raw)
	if !strings.Contains(minimal, `go(\'uinv\',{},{replace:true})`) {
		t.Error("minimal.html: возврат к приглашениям теряет стек назад")
	}
	if strings.Index(minimal, "if(d.not_created)") > strings.Index(minimal, "if(!d.allowed)") {
		t.Error("minimal.html: отказ старой кнопки должен проверяться раньше общего запрета")
	}
}
