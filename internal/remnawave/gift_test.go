package remnawave

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"remnabot/internal/model"
)

// GrantGift передаёт точный срок и ровно переданные условия (только
// users_squad, 256 ГБ, NO_RESET, два устройства) без подстановки общих
// наборов; отказ и потеря ответа различаются.
func TestGrantGiftCompositionAndErrors(t *testing.T) {
	var mu sync.Mutex
	var wrote []map[string]any
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/users/by-telegram-id/"):
			_, _ = w.Write([]byte(`{"response":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/users/by-username/"):
			_, _ = w.Write([]byte(`{"response":{}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/users":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			modeNow := mode
			wrote = append(wrote, body)
			mu.Unlock()
			if modeNow == "refuse" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"refused"}`))
				return
			}
			if modeNow == "drop" {
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"response": map[string]any{
				"uuid": "u-1", "username": "tg_500", "telegramId": 500,
				"expireAt": body["expireAt"], "subscriptionUrl": "https://sub/500",
				"activeInternalSquads": body["activeInternalSquads"],
				"trafficLimitStrategy": body["trafficLimitStrategy"],
				"hwidDeviceLimit":      body["hwidDeviceLimit"],
				"trafficLimitBytes":    body["trafficLimitBytes"],
			}})
		default:
			_, _ = w.Write([]byte(`{"response":{}}`))
		}
	}))
	defer srv.Close()
	c := New(model.PanelConfig{BaseURL: srv.URL})
	limits := UserLimits{
		TrafficBytes: 256 << 30, TrafficSet: true,
		DeviceLimit: 2, Strategy: "NO_RESET",
		InternalSquads: []string{"sq-users"},
	}
	link, expire, err := c.GrantGift(context.Background(), 500, "2027-01-14T15:00:00Z", limits)
	if err != nil || link != "https://sub/500" || expire != "2027-01-14T15:00:00Z" {
		t.Fatalf("GrantGift: link=%q expire=%q err=%v", link, expire, err)
	}
	mu.Lock()
	if len(wrote) != 1 {
		mu.Unlock()
		t.Fatalf("запросов записи: %d", len(wrote))
	}
	body := wrote[0]
	mode = "refuse"
	mu.Unlock()
	if body["expireAt"] != "2027-01-14T15:00:00Z" ||
		body["trafficLimitStrategy"] != "NO_RESET" ||
		int(body["hwidDeviceLimit"].(float64)) != 2 ||
		int64(body["trafficLimitBytes"].(float64)) != int64(256<<30) {
		t.Fatalf("тело запроса: %v", body)
	}
	sq, _ := body["activeInternalSquads"].([]any)
	if len(sq) != 1 || sq[0] != "sq-users" {
		t.Fatalf("сквады запроса: %v", body["activeInternalSquads"])
	}
	if _, ok := body["externalSquadUuid"]; ok {
		t.Fatalf("в создании лишний внешний сквад: %v", body["externalSquadUuid"])
	}

	// Отказ панели — доказанный отказ до записи.
	if _, _, err := c.GrantGift(context.Background(), 501, "2027-01-14T15:00:00Z", limits); !errors.Is(err, ErrGiftWriteBefore) {
		t.Fatalf("отказ панели: %v, ждали ErrGiftWriteBefore", err)
	}
	// Потеря ответа — неясный исход.
	mu.Lock()
	mode = "drop"
	mu.Unlock()
	if _, _, err := c.GrantGift(context.Background(), 502, "2027-01-14T15:00:00Z", limits); !errors.Is(err, ErrGiftWriteUncertain) {
		t.Fatalf("потеря ответа: %v, ждали ErrGiftWriteUncertain", err)
	}
}

// Недоступный адрес панели до отправки запроса — доказанный отказ, а не
// ожидание сверки.
func TestGrantGiftDialRefusedIsBeforeWrite(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c := New(model.PanelConfig{BaseURL: "http://" + addr})
	_, _, err = c.GrantGift(context.Background(), 503, "2027-01-14T15:00:00Z", UserLimits{
		TrafficBytes: 256 << 30, TrafficSet: true, DeviceLimit: 2,
		Strategy: "NO_RESET", InternalSquads: []string{"sq-users"},
	})
	if !errors.Is(err, ErrGiftWriteBefore) {
		t.Fatalf("недоступный адрес: %v, ждали ErrGiftWriteBefore", err)
	}
}

// Панель отдаёт activeInternalSquads массивом объектов, а запрос принимает
// массив uuid: разбор обязан понимать обе формы и null.
func TestSquadUUIDListParsesPanelShapes(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{`[{"uuid":"sq-users","name":"users_squad"},{"uuid":"sq-wl","name":"WL servers"}]`, []string{"sq-users", "sq-wl"}},
		{`["sq-users","sq-wl"]`, []string{"sq-users", "sq-wl"}},
		{`null`, nil},
		{`[]`, []string{}},
	}
	for _, tc := range cases {
		var got squadUUIDList
		if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s: получили %v, ждали %v", tc.raw, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%s: получили %v, ждали %v", tc.raw, got, tc.want)
			}
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/users/by-telegram-id/") {
			_, _ = w.Write([]byte(`{"response":[{"uuid":"u-700","username":"tg_700","telegramId":700,` +
				`"expireAt":"2027-01-14T15:00:00Z","subscriptionUrl":"https://sub/700","status":"ACTIVE",` +
				`"activeInternalSquads":[{"uuid":"sq-users","name":"users_squad"}]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{}}`))
	}))
	defer srv.Close()
	pu, err := New(model.PanelConfig{BaseURL: srv.URL}).FindByTelegramID(context.Background(), 700)
	if err != nil || pu == nil {
		t.Fatalf("FindByTelegramID: pu=%+v err=%v", pu, err)
	}
	if len(pu.InternalSquads) != 1 || pu.InternalSquads[0] != "sq-users" {
		t.Fatalf("сквады из объектного ответа панели: %v", pu.InternalSquads)
	}
}

// Прокси/панель при таймауте после записи могут ответить 502/504/408:
// это неясный исход, а не доказанный отказ до записи.
func TestGrantGiftProxyTimeoutIsUncertain(t *testing.T) {
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/users/by-telegram-id/") {
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/users/by-username/") {
			_, _ = w.Write([]byte(`{"response":{}}`))
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"timeout"}`))
	}))
	defer srv.Close()
	c := New(model.PanelConfig{BaseURL: srv.URL})
	limits := UserLimits{
		TrafficBytes: 256 << 30, TrafficSet: true, DeviceLimit: 2,
		Strategy: "NO_RESET", InternalSquads: []string{"sq-users"},
	}
	for _, st := range []int{http.StatusBadGateway, http.StatusGatewayTimeout, http.StatusRequestTimeout} {
		status = st
		if _, _, err := c.GrantGift(context.Background(), 504, "2027-01-14T15:00:00Z", limits); !errors.Is(err, ErrGiftWriteUncertain) {
			t.Fatalf("HTTP %d: %v, ждали ErrGiftWriteUncertain", st, err)
		}
	}
	status = http.StatusInternalServerError
	if _, _, err := c.GrantGift(context.Background(), 505, "2027-01-14T15:00:00Z", limits); !errors.Is(err, ErrGiftWriteBefore) {
		t.Fatalf("HTTP 500: %v, ждали ErrGiftWriteBefore", err)
	}
}
