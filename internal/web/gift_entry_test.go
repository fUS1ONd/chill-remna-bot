package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Сценарий тикета 07: обе темы кабинета (Classic и Minimal) содержат экраны и
// кнопки дополнительных состояний одобренного образца mockups/04-07-check.html:
// ожидание письма, письмо отправлено, устаревшая ссылка, почта подтверждена,
// уже вошёл и активация. Возврат из письма и ошибка подтверждения ведут на
// экран подарка.
func TestGiftEntryPagesMatchApprovedMockup(t *testing.T) {
	want := []string{
		// Ожидание письма.
		"Подтвердите почту",
		"Отправили ссылку на ",
		"Откройте её, чтобы вернуться к подарку.",
		"30 дней начнутся только после активации.",
		"Отправить письмо ещё раз",
		// Письмо отправлено.
		"Письмо отправлено",
		"Проверьте почту ",
		"и папку «Спам».",
		// Устаревшая/неверная ссылка из письма.
		"Ссылка из письма устарела",
		"Запросите новое письмо для ",
		"Подарок не использован.",
		"Отправить новое письмо",
		// После письма и для уже вошедшего.
		"🎁 30 дней VPN в подарок",
		"Почта подтверждена.",
		"Вы вошли как ",
		"256 ГБ на два устройства. Без карты и автосписаний. Обход белых списков не входит.",
		"Подарок заменяет обычный пробный период.",
		"Активировать",
		// Обработчики и ручки, которыми состояния достигаются.
		"giftResend",
		"giftActivate",
		"/api/cabinet/gift/activate",
		"/api/cabinet/email/verify/send",
		"/api/cabinet/account",
		"giftJustVerified",
		"giftVerifyError",
		"giftMailSent",
		// Уже вошедший Telegram-пользователь без почты не застревает на
		// подтверждении почты; логин передаёт start и помнит срок подарка.
		"acct.tg_linked&&!acct.email",
		"loggedTelegram",
		"var st=serverStart",
		"STATE.giftDeadline",
		"replace('{e}',function()",
	}
	for _, page := range []string{"index.html", "minimal.html"} {
		raw, err := miniStaticFS.ReadFile("miniapp_static/" + page)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: нет текста/кнопки/ручки образца 04-07 %q", page, w)
			}
		}
	}
}

func (f *fakeMini) GiftEntryAllowed(context.Context, int64) bool { return f.giftEntry }

func (f *fakeMini) CabinetGiftActivate(_ context.Context, _ int64, code string) GiftActivateDTO {
	f.giftActivateCalls++
	f.giftActivateCode = code
	return f.giftActivateResp
}

func (f *fakeMini) CabinetSendVerify(context.Context, int64) error {
	f.verifySent++
	return nil
}

// Прямой HTTP-запрос активации с неподтверждённой почтой сервер отвергает, а
// аккаунту, пришедшему по подарку, открыт только ограниченный путь до
// активации: статус/повтор письма, подтверждение и активация. Полный кабинет
// (разделы и покупки) ему по-прежнему закрыт.
func TestGiftEntryEndpointsAndGates(t *testing.T) {
	f := &fakeMini{
		giftEntry:        true,
		denied:           true,
		giftActivateResp: GiftActivateDTO{Error: "подтвердите почту"},
	}
	h := gateServer(t, f)
	tok := webToken(f, -7, 0)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, gateReq(http.MethodPost, "/api/cabinet/gift/activate", `{"code":"GiftSecretCode"}`, tok, "203.0.113.201"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("активация с неподтверждённой почтой: код %d, тело %s", w.Code, w.Body.String())
	}
	if f.giftActivateCode != "GiftSecretCode" || f.giftActivateCalls != 1 {
		t.Fatalf("код не дошёл до серверной проверки: code=%q calls=%d", f.giftActivateCode, f.giftActivateCalls)
	}
	if strings.Contains(w.Body.String(), "GiftSecretCode") {
		t.Fatalf("код подарка вернулся в ответе: %s", w.Body.String())
	}
	if !containsKey(w.Body.Bytes(), "error") {
		t.Fatalf("нет текста отказа: %s", w.Body.String())
	}

	// Необходимый путь входа и подтверждения открыт без Доступа.
	f.giftActivateResp = GiftActivateDTO{State: "available", Deadline: "14 января 2027, 18:00 МСК", Verified: true, Pending: true}
	for i, st := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/cabinet/account", ""},
		{http.MethodPost, "/api/cabinet/email/verify/send", "{}"},
		{http.MethodPost, "/api/cabinet/gift/activate", `{"code":"GiftSecretCode"}`},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gateReq(st.method, st.path, st.body, tok, fmt.Sprintf("203.0.113.%d", 210+i)))
		if w.Code != http.StatusOK {
			t.Fatalf("путь подарка %s %s закрыт: %d %s", st.method, st.path, w.Code, w.Body.String())
		}
	}
	if f.verifySent != 1 || f.giftActivateCalls != 2 {
		t.Fatalf("ручки подарка не дошли до приложения: verify=%d activate=%d", f.verifySent, f.giftActivateCalls)
	}

	// Полный кабинет до активации закрыт.
	for i, path := range []string{"/api/miniapp/me", "/api/miniapp/menu", "/api/miniapp/plans", "/api/miniapp/checkout"} {
		body := ""
		method := http.MethodGet
		if path == "/api/miniapp/checkout" {
			method, body = http.MethodPost, `{"months":1}`
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gateReq(method, path, body, tok, fmt.Sprintf("203.0.113.%d", 220+i)))
		if w.Code != http.StatusForbidden || !containsKey(w.Body.Bytes(), "access_denied") {
			t.Fatalf("полный кабинет открыт без Доступа (%s): %d %s", path, w.Code, w.Body.String())
		}
	}

	// Обычный аккаунт без Доступа (не по подарку) правил не теряет.
	f.giftEntry = false
	f.denied = true
	for i, st := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/cabinet/account", ""},
		{http.MethodPost, "/api/cabinet/email/verify/send", "{}"},
		{http.MethodPost, "/api/cabinet/gift/activate", `{"code":"GiftSecretCode"}`},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gateReq(st.method, st.path, st.body, tok, fmt.Sprintf("203.0.113.%d", 230+i)))
		if w.Code != http.StatusForbidden || !containsKey(w.Body.Bytes(), "access_denied") {
			t.Fatalf("обычный аккаунт без Доступа пущен на %s: %d %s", st.path, w.Code, w.Body.String())
		}
	}
}

// Настоящий аккаунт по подарку без Доступа (не двойник) не может получить
// доступ к полному кабинету через ограниченные ручки.
func TestGiftActivateResponseDoesNotEchoCode(t *testing.T) {
	f := &fakeMini{
		giftEntry:        true,
		giftActivateResp: GiftActivateDTO{State: "revoked", Deadline: "14 января 2027, 18:00 МСК"},
	}
	h := gateServer(t, f)
	tok := webToken(f, -7, 0)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, gateReq(http.MethodPost, "/api/cabinet/gift/activate", `{"code":"AnotherSecretCode"}`, tok, "203.0.113.240"))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "AnotherSecretCode") {
		t.Fatalf("ответ активации: %d %s", w.Code, w.Body.String())
	}
	var got GiftActivateDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != "revoked" {
		t.Fatalf("состояние в ответе: %+v", got)
	}
}
