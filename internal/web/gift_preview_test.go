package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Сценарий тикета 01: обе темы кабинета (Classic и Minimal) содержат экраны
// и кнопки одобренного образца mockups/01-entry.html.
func TestGiftPreviewPagesMatchApprovedMockup(t *testing.T) {
	want := []string{
		"🎁 30 дней VPN в подарок",
		"256 ГБ на два устройства. Без карты и автосписаний. Обход белых списков не входит.",
		"Подарок доступен, если у вас ещё не было подписки или пробного периода. Он заменяет обычный пробный период.",
		"Активировать до ",
		"30 дней начнутся после активации.",
		"Проверяем подарок…",
		"Это займёт несколько секунд.",
		"В ссылке нет кода",
		"Откройте полную ссылку из сообщения с подарком.",
		"Подарок не найден",
		"Проверьте, что ссылка скопирована целиком, или попросите отправить её ещё раз.",
		"Срок активации истёк",
		"Забрать подарок можно было до ",
		"Подарок отозван",
		"Эта ссылка больше не действует. Свяжитесь с тем, кто отправил подарок.",
		"Подарок уже активирован",
		"Второй раз забрать его нельзя. Если это были вы, откройте подписку в том же аккаунте.",
		"🎁 Активировать",
		"Войти через Telegram",
		"Зарегистрироваться",
		"Подтвердите почту, затем нажмите «Активировать». Вход сам по себе подарок не расходует.",
		"Дальше — подтверждение почты и возврат к подарку.",
		"Дальше — проверка права на подарок и выдача VPN.",
	}
	for _, page := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + page)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: нет текста/кнопки образца %q", page, w)
			}
		}
	}
}

func (f *fakeMini) GiftPreview(_ context.Context, code string) GiftPreviewDTO {
	f.giftCode = code
	if f.giftResp.State == "" && !f.giftResp.Invite {
		return GiftPreviewDTO{State: "invalid"}
	}
	return f.giftResp
}

// Публичная ручка предпросмотра отдаёт состояние и срок, не эхо-ит код и
// работает без входа.
func TestGiftPreviewEndpoint(t *testing.T) {
	f := &fakeMini{giftResp: GiftPreviewDTO{State: "available", Deadline: "14 января 2027, 18:00 МСК"}}
	h := gateServer(t, f)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, gateReq(http.MethodGet, "/api/cabinet/gift?inv=GiftSecretCode", "", "", "203.0.113.90"))
	if w.Code != http.StatusOK || f.giftCode != "GiftSecretCode" {
		t.Fatalf("предпросмотр: код %d, передан код %q", w.Code, f.giftCode)
	}
	var got GiftPreviewDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != "available" || got.Deadline != "14 января 2027, 18:00 МСК" {
		t.Fatalf("ответ предпросмотра: %+v", got)
	}
	if strings.Contains(w.Body.String(), "GiftSecretCode") {
		t.Fatalf("код вернулся в ответе: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("кеширование ответа: %q", w.Header().Get("Cache-Control"))
	}

	// Пустой ?inv= отдаётся приложению как пустой код (состояние «нет кода»).
	f.giftResp = GiftPreviewDTO{State: "no_code"}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, gateReq(http.MethodGet, "/api/cabinet/gift?inv=", "", "", "203.0.113.91"))
	if w.Code != http.StatusOK || f.giftCode != "" {
		t.Fatalf("пустой код: код %d, передан %q", w.Code, f.giftCode)
	}

	// Слишком длинный ?inv= (>64 байт) даёт invalid, а не no_code.
	f.giftCode = "sentinel"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, gateReq(http.MethodGet, "/api/cabinet/gift?inv="+strings.Repeat("a", 65), "", "", "203.0.113.92"))
	if w.Code != http.StatusOK {
		t.Fatalf("длинный код: HTTP %d", w.Code)
	}
	var over GiftPreviewDTO
	if err := json.Unmarshal(w.Body.Bytes(), &over); err != nil {
		t.Fatal(err)
	}
	if over.State != "invalid" || f.giftCode != "sentinel" {
		t.Fatalf("длинный код: state=%q, giftCode=%q", over.State, f.giftCode)
	}
}

// Отозванная, просроченная и активированная web-ссылка отдают только
// состояние: ни кода, ни получателя, ни чужих данных в ответе нет.
func TestGiftPreviewEndpointRevokedExpiredActivatedNoLeak(t *testing.T) {
	for _, state := range []string{"revoked", "expired", "activated"} {
		f := &fakeMini{giftResp: GiftPreviewDTO{State: state}}
		h := gateServer(t, f)
		const secret = "GiftSecretCodeDoNotLeak"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gateReq(http.MethodGet, "/api/cabinet/gift?inv="+secret, "", "", "203.0.113.93"))
		if w.Code != http.StatusOK || f.giftCode != secret {
			t.Fatalf("%s: код %d, передан код %q", state, w.Code, f.giftCode)
		}
		var got GiftPreviewDTO
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if got.State != state || got.Invite {
			t.Fatalf("%s: ответ %+v", state, got)
		}
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "1000000999") {
			t.Fatalf("%s: ответ раскрыл код/получателя: %s", state, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: кеширование ответа %q", state, w.Header().Get("Cache-Control"))
		}
	}
}
