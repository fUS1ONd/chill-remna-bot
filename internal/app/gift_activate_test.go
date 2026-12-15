package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Сценарная проверка тикета 05 по одобренному образцу
// mockups/05-06-08-10-11.html: подтверждение выдачи, полные 30 суток,
// 256 ГБ на два устройства без сброса и БС, только обычный сквад users_squad,
// повтор победителя, отказ при недоступном скваде/панели и ожидание сверки.

const (
	acUsersSquadName = "users_squad"
	acUsersSquadUUID = "sq-users"
	acWLSquadUUID    = "sq-wl"
	acGiftExpiry     = 30 * 24 * time.Hour
)

// giftActivationPanel — изолированная панель Remnawave для сценария 05:
// хранит выданные подписки и их итоговый состав, отдаёт список сквадов и
// умеет имитировать отказ до записи, потерю ответа после записи и подмену
// итоговой конфигурации.
type giftActivationPanel struct {
	mu         sync.Mutex
	users      map[string]*giftPanelUser
	nextID     int64
	squads     []giftPanelSquad
	squadsFail bool
	// down — панель недоступна на любой запрос (проверка ожидания сверки).
	down bool
	// writeStatus — код ответа на POST/PATCH без записи (0 — записывать).
	writeStatus int
	// writeMode: "" — обычная запись; "drop" — записать и оборвать ответ;
	// "wrong_squads" — записать состав с WL servers вместо запрошенного.
	writeMode string
	// beforeWrite вызывается при получении запроса на запись до применения:
	// сценарий гонки проверяет, что попытка уже сохранена в базе.
	beforeWrite func()

	writeAttempts int
	writes        int
	writeBodies   []map[string]any
	// trafficUsed — израсходованный трафик по telegram id; сброс панели
	// обнуляет его, как настоящая панель.
	trafficUsed map[int64]int64
	resets      int
	resetByTg   map[int64]int
}

type giftPanelSquad struct {
	UUID string
	Name string
}

type giftPanelUser struct {
	UUID        string
	ID          int64
	Username    string
	TelegramID  int64
	Email       string
	Tag         string
	Status      string
	ExpireAt    string
	Traffic     int64
	TrafficUsed int64
	Strategy    string
	HWID        *int
	Squads      []string
	External    string
	CreatedAt   string
	SubURL      string
	Devices     int
}

func newGiftActivationPanel() *giftActivationPanel {
	return &giftActivationPanel{
		users:       map[string]*giftPanelUser{},
		nextID:      100,
		trafficUsed: map[int64]int64{},
		resetByTg:   map[int64]int{},
		squads: []giftPanelSquad{
			{UUID: acUsersSquadUUID, Name: acUsersSquadName},
			{UUID: acWLSquadUUID, Name: "WL servers"},
		},
	}
}

func (p *giftActivationPanel) setUsed(tgID, bytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.trafficUsed[tgID] = bytes
}

func (p *giftActivationPanel) usage(tgID int64) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.trafficUsed[tgID]
}

func (p *giftActivationPanel) resetCount(tgID int64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resetByTg[tgID]
}

func (p *giftActivationPanel) setSquads(squads ...giftPanelSquad) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.squads = append([]giftPanelSquad(nil), squads...)
}

func (p *giftActivationPanel) setSquadsFail(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.squadsFail = fail
}

func (p *giftActivationPanel) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
}

func (p *giftActivationPanel) setWriteStatus(code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writeStatus = code
}

func (p *giftActivationPanel) setWriteMode(mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writeMode = mode
}

func (p *giftActivationPanel) setBeforeWrite(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeWrite = fn
}

// setUsage задаёт израсходованный трафик и число подключённых устройств
// учётки панели: сценарий привязки проверяет, что они не меняются.
func (p *giftActivationPanel) setUsage(username string, used int64, devices int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := p.users[username]
	if u == nil {
		return
	}
	u.TrafficUsed = used
	u.Devices = devices
}

// seedUser добавляет готовую учётку панели (например, занятый Telegram).
func (p *giftActivationPanel) seedUser(u giftPanelUser) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := u
	cp.Squads = append([]string(nil), u.Squads...)
	p.users[u.Username] = &cp
}

func (p *giftActivationPanel) userByTelegram(id int64) *giftPanelUser {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, u := range p.users {
		if u.TelegramID == id {
			cp := *u
			cp.Squads = append([]string(nil), u.Squads...)
			return &cp
		}
	}
	return nil
}

func (p *giftActivationPanel) userByUsername(name string) *giftPanelUser {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := p.users[name]
	if u == nil {
		return nil
	}
	cp := *u
	cp.Squads = append([]string(nil), u.Squads...)
	return &cp
}

func (p *giftActivationPanel) snapshot() (attempts, writes, users int, bodies []map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writeAttempts, p.writes, len(p.users), append([]map[string]any(nil), p.writeBodies...)
}

func (p *giftActivationPanel) userJSON(u *giftPanelUser) map[string]any {
	out := map[string]any{
		"uuid":                 u.UUID,
		"id":                   u.ID,
		"shortUuid":            "short-" + u.Username,
		"username":             u.Username,
		"telegramId":           u.TelegramID,
		"email":                u.Email,
		"tag":                  u.Tag,
		"status":               u.Status,
		"expireAt":             u.ExpireAt,
		"subscriptionUrl":      u.SubURL,
		"createdAt":            u.CreatedAt,
		"trafficLimitBytes":    u.Traffic,
		"usedTrafficBytes":     u.TrafficUsed,
		"trafficLimitStrategy": u.Strategy,
		"usedTrafficBytes":     p.trafficUsed[u.TelegramID],
		"userTraffic":          map[string]any{"usedTrafficBytes": p.trafficUsed[u.TelegramID]},
		"activeInternalSquads": u.Squads,
		"externalSquadUuid":    u.External,
	}
	if u.HWID != nil {
		out["hwidDeviceLimit"] = *u.HWID
	}
	return out
}

func (p *giftActivationPanel) findLocked(key string) *giftPanelUser {
	if u := p.users[key]; u != nil {
		return u
	}
	for _, u := range p.users {
		if u.UUID == key || (u.ID > 0 && strconv.FormatInt(u.ID, 10) == key) {
			return u
		}
	}
	return nil
}

func stringList(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return append([]string(nil), ss...)
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func numberInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

func numberInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}

// applyWriteLocked применяет POST/PATCH к хранилищу панели и возвращает итог.
func (p *giftActivationPanel) applyWriteLocked(method string, body map[string]any) *giftPanelUser {
	var u *giftPanelUser
	if method == http.MethodPatch {
		key := ""
		if s, _ := body["username"].(string); s != "" {
			key = s
		}
		if key == "" {
			if id := numberInt64(body["id"]); id > 0 {
				key = strconv.FormatInt(id, 10)
			}
		}
		if key == "" {
			key, _ = body["uuid"].(string)
		}
		u = p.findLocked(key)
		if u == nil {
			return nil
		}
	} else {
		username, _ := body["username"].(string)
		tgID := numberInt64(body["telegramId"])
		if username == "" && tgID != 0 {
			username = fmt.Sprintf("tg_%d", tgID)
		}
		p.nextID++
		u = &giftPanelUser{
			UUID:       fmt.Sprintf("uuid-%s", username),
			ID:         p.nextID,
			Username:   username,
			TelegramID: tgID,
			Tag:        "CHILLBOT",
			Status:     "ACTIVE",
			CreatedAt:  "2026-12-15T00:00:00Z",
			SubURL:     "https://sub.example/" + username,
		}
		p.users[username] = u
	}
	if v, ok := body["telegramId"]; ok {
		u.TelegramID = numberInt64(v)
	}
	if v, _ := body["email"].(string); v != "" {
		u.Email = v
	}
	if v, ok := body["tag"].(string); ok && v != "" {
		u.Tag = v
	}
	if v, ok := body["expireAt"].(string); ok {
		u.ExpireAt = v
	}
	if v, ok := body["trafficLimitBytes"]; ok {
		u.Traffic = numberInt64(v)
	}
	if v, ok := body["trafficLimitStrategy"].(string); ok {
		u.Strategy = v
	}
	if v, ok := body["hwidDeviceLimit"]; ok {
		if v == nil {
			u.HWID = nil
		} else {
			n := numberInt(v)
			u.HWID = &n
		}
	}
	if v, ok := body["activeInternalSquads"]; ok {
		u.Squads = stringList(v)
	}
	if v, ok := body["externalSquadUuid"]; ok {
		u.External, _ = v.(string)
	}
	if p.writeMode == "wrong_squads" {
		u.Squads = append(append([]string(nil), u.Squads...), acWLSquadUUID)
		u.External = "ext-wl"
	}
	return u
}

func (p *giftActivationPanel) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path

		if r.Method == http.MethodPost || r.Method == http.MethodPatch {
			if r.Method == http.MethodPost && strings.HasSuffix(path, "/actions/reset-traffic") {
				p.resets++
				rest := strings.TrimPrefix(path, "/api/users/")
				rest = strings.TrimSuffix(rest, "/actions/reset-traffic")
				if u := p.findLocked(rest); u != nil {
					p.trafficUsed[u.TelegramID] = 0
					p.resetByTg[u.TelegramID]++
				}
				_, _ = w.Write([]byte(`{"response":{}}`))
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				body = map[string]any{}
			}
			p.mu.Lock()
			if p.down {
				p.mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"panel unavailable"}`))
				return
			}
			p.writeAttempts++
			p.writeBodies = append(p.writeBodies, body)
			if p.writeStatus != 0 {
				status := p.writeStatus
				p.mu.Unlock()
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"panel refused"}`))
				return
			}
			before := p.beforeWrite
			p.mu.Unlock()
			// Гейт до записи вызывается без удерживаемого p.mu: пока запрос
			// ждёт на границе панели, соседние запросы должны получать
			// чтения и отказы, а не замирать на замке имитатора.
			if before != nil {
				before()
			}
			p.mu.Lock()
			if p.down {
				p.mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"panel unavailable"}`))
				return
			}
			defer p.mu.Unlock()
			if path == "/api/users" {
				u := p.applyWriteLocked(r.Method, body)
				if u == nil {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
					return
				}
				p.writes++
				if p.writeMode == "drop" {
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
					panic(http.ErrAbortHandler)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"response": p.userJSON(u)})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}

		p.mu.Lock()
		defer p.mu.Unlock()
		if p.down {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"panel unavailable"}`))
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		if path == "/api/internal-squads" {
			if p.squadsFail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"squads unavailable"}`))
				return
			}
			list := make([]any, 0, len(p.squads))
			for _, sq := range p.squads {
				list = append(list, map[string]any{"uuid": sq.UUID, "name": sq.Name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{"total": len(list), "internalSquads": list},
			})
			return
		}
		if rest, ok := strings.CutPrefix(path, "/api/users/by-telegram-id/"); ok {
			id, _ := strconv.ParseInt(rest, 10, 64)
			var found *giftPanelUser
			for _, u := range p.users {
				if u.TelegramID == id {
					found = u
					break
				}
			}
			if found != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"response": []any{p.userJSON(found)}})
				return
			}
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		if rest, ok := strings.CutPrefix(path, "/api/users/by-username/"); ok {
			if u := p.users[rest]; u != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"response": p.userJSON(u)})
				return
			}
			_, _ = w.Write([]byte(`{"response":{}}`))
			return
		}
		if strings.HasPrefix(path, "/api/users/by-email/") {
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		if rest, ok := strings.CutPrefix(path, "/api/users/"); ok && !strings.Contains(rest, "/") {
			if u := p.findLocked(rest); u != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"response": p.userJSON(u)})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
			return
		}
		if rest, ok := strings.CutPrefix(path, "/api/hwid/devices/"); ok {
			u := p.findLocked(rest)
			total := 0
			devices := []any{}
			if u != nil {
				total = u.Devices
				for i := 0; i < total; i++ {
					devices = append(devices, map[string]any{
						"hwid":        u.Username + "-dev-" + strconv.Itoa(i+1),
						"platform":    "Linux",
						"osVersion":   "6.0",
						"deviceModel": "Test",
						"userAgent":   "test-client",
						"createdAt":   "2026-12-15T13:00:00Z",
						"updatedAt":   "2026-12-15T13:30:00Z",
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{"total": total, "devices": devices},
			})
			return
		}
		if path == "/api/users/stream" {
			_, _ = w.Write([]byte(`{"response":{"users":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func giftActivateTestApp(t *testing.T, panel *giftActivationPanel) (*App, *fakeMsg, *fakeStore, *bytes.Buffer) {
	t.Helper()
	a, fm, fs, logs := giftOpenTestApp(t)
	if panel == nil {
		panel = newGiftActivationPanel()
	}
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.botCfg.Trial.Enabled = true
	a.botCfg.Trial.Days = 3
	a.botCfg.Trial.TrafficGB = 5
	// Общий набор тарифов не должен подставляться вместо users_squad.
	a.botCfg.Plan.ActiveInternalSquads = []string{acWLSquadUUID}
	a.botCfg.Plan.ExternalSquadUUID = "ext-wl"
	a.mu.Unlock()
	return a, fm, fs, logs
}

func pressGiftActivate(t *testing.T, a *App, fm *fakeMsg, uid int64, code string) string {
	t.Helper()
	openGiftScreenFor(t, a, fm, uid, code)
	return pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
}

func assertGiftAvailableForOther(t *testing.T, a *App, fm *fakeMsg, code string, uid int64) {
	t.Helper()
	got := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "🎁 30 дней VPN в подарок")
	if !containsString(giftKeyboardLabels(fm.lastKB), "🎁 Активировать") {
		t.Fatalf("у подарка нет кнопки активации для подходящего получателя: %v", fm.lastKB)
	}
}

// Успешная активация по образцу 05: ожидание, дата окончания, переход к
// подключению; панель и конфигурация содержат только users_squad, 256 ГБ,
// NO_RESET и два устройства. Доступ и замена триала зафиксированы, платежей,
// чеков, автосписаний и реферальных начислений нет.
func TestGiftActivate_SuccessMockupAndComposition(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005001)
	const code = "actgiftsuccess"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC) // 18:00 МСК
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)     // 18:00 МСК
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)

	// Открытие ссылки показывает условия и ничего не списывает и не пишет
	// в панель. Одно нажатие «Активировать» сразу запускает выдачу.
	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, "🎁 30 дней VPN в подарок", "256 ГБ на два устройства", formatGiftTestDeadline(deadline))
	if attempts, writes, _, _ := panel.snapshot(); attempts != 0 || writes != 0 {
		t.Fatalf("до нажатия «Активировать» панель получила запись: попыток %d, записей %d", attempts, writes)
	}
	assertGiftNotConsumed(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)

	// Нажатие «Активировать»: ожидание выдачи, успех с датой и подключением.
	got := pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	if strings.Contains(got, "🎁 30 дней VPN в подарок") {
		t.Fatalf("нажатие «Активировать» снова показало дублирующий экран условий:\n%s", got)
	}
	requireGiftScreenText(t, got,
		"Активируем подарок…",
		"Настраиваем VPN для вас.",
		"🎁 Подарок активирован",
		"Подписка до 14 января 2027, 18:00 МСК.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
		t.Fatalf("на экране успеха нет кнопки «Подключить VPN»: %v", fm.lastKB)
	}

	const wantExpire = "2027-01-14T15:00:00Z" // 2026-12-15 15:00 UTC + 30 суток
	pu := panel.userByTelegram(uid)
	if pu == nil {
		t.Fatalf("в панели нет подписки получателя")
	}
	if pu.ExpireAt != wantExpire {
		t.Fatalf("срок подписки в панели %q, ждали %q", pu.ExpireAt, wantExpire)
	}
	if pu.Traffic != int64(256)<<30 {
		t.Fatalf("трафик подписки %d, ждали 256 ГБ", pu.Traffic)
	}
	if pu.Strategy != "NO_RESET" {
		t.Fatalf("стратегия сброса трафика %q, ждали NO_RESET", pu.Strategy)
	}
	if pu.HWID == nil || *pu.HWID != 2 {
		t.Fatalf("лимит устройств %v, ждали 2", pu.HWID)
	}
	if len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
		t.Fatalf("сквады подписки %v, ждали только users_squad %s", pu.Squads, acUsersSquadUUID)
	}
	if pu.External != "" {
		t.Fatalf("у подписки лишний внешний сквад %q", pu.External)
	}
	if pu.Username != fmt.Sprintf("tg_%d", uid) {
		t.Fatalf("имя подписки %q", pu.Username)
	}

	attempts, writes, users, bodies := panel.snapshot()
	if attempts != 1 || writes != 1 || users != 1 || len(bodies) != 1 {
		t.Fatalf("запись в панель: попыток %d, записей %d, пользователей %d, тел %d", attempts, writes, users, len(bodies))
	}
	body := bodies[0]
	sq := stringList(body["activeInternalSquads"])
	if len(sq) != 1 || sq[0] != acUsersSquadUUID {
		t.Fatalf("в запросе панели сквады %v, ждали только %s", sq, acUsersSquadUUID)
	}
	if v, ok := body["externalSquadUuid"]; ok && v != nil && v != "" {
		t.Fatalf("в запросе панели лишний внешний сквад: %v", v)
	}
	if numberInt64(body["trafficLimitBytes"]) != int64(256)<<30 {
		t.Fatalf("в запросе панели трафик %v", body["trafficLimitBytes"])
	}
	if body["trafficLimitStrategy"] != "NO_RESET" {
		t.Fatalf("в запросе панели стратегия %v", body["trafficLimitStrategy"])
	}
	if numberInt(body["hwidDeviceLimit"]) != 2 {
		t.Fatalf("в запросе панели устройств %v", body["hwidDeviceLimit"])
	}
	if body["expireAt"] != wantExpire {
		t.Fatalf("в запросе панели срок %v, ждали %s", body["expireAt"], wantExpire)
	}

	inv, err := fs.GetInvite(ctx, code)
	if err != nil || inv == nil {
		t.Fatalf("подарок не читается: %v %v", inv, err)
	}
	if inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid || inv.GiftActivatedAt == "" {
		t.Fatalf("активация не зафиксирована в подарке: %+v", inv)
	}
	u, err := fs.GetUser(ctx, uid)
	if err != nil || u == nil {
		t.Fatalf("пользователь не читается: %v %v", u, err)
	}
	if !u.Whitelisted {
		t.Fatalf("Доступ не выдан: %+v", u)
	}
	if u.TrialUsedAt == "" {
		t.Fatalf("замена триала не зафиксирована: %+v", u)
	}
	if u.SubExpireAt != wantExpire || u.NotifyKind != "gift" {
		t.Fatalf("срок/вид подписки в базе: %q/%q", u.SubExpireAt, u.NotifyKind)
	}
	if u.GiftEntry {
		t.Fatalf("отметка входа по подарку не снята: %+v", u)
	}
	if a.trialAvailable(ctx, uid) {
		t.Fatal("после подарка обычный триал остался доступен")
	}
	if len(fs.pays) != 0 || len(fs.receipts) != 0 || len(fs.autopays) != 0 {
		t.Fatalf("бесплатная выдача создала платёж/чек/автосписание: payments=%d receipts=%d autopays=%d",
			len(fs.pays), len(fs.receipts), len(fs.autopays))
	}
	if u.Balance != 0 || u.RefEarned != 0 || u.RefBonusPaid {
		t.Fatalf("бесплатная выдача начислила деньги/реферал: %+v", u)
	}
	h, err := fs.GiftHistory(ctx, uid)
	if err != nil || !h.GiftUsed || !h.Subscribed || !h.TrialUsed {
		t.Fatalf("история после активации: %+v err=%v", h, err)
	}

	// Переход к подключению открывает экран подписки с датой и ссылкой.
	conn := pressGiftButtonFor(t, a, fm, uid, "Подключить VPN")
	requireGiftScreenText(t, conn, "ваша подписка активна до", "https://sub.example/tg_"+strconv.FormatInt(uid, 10))

	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Последняя допустимая секунда даёт полные 30 суток от успеха, точная
// граница срока отклоняет подтверждение. Подарок, пересекающий начало месяца,
// получает 256 ГБ без сброса и два устройства.
func TestGiftActivate_Full30DaysBoundaryAndMonthCrossing(t *testing.T) {
	ctx := context.Background()
	t.Run("за секунду до окончания", func(t *testing.T) {
		panel := newGiftActivationPanel()
		a, fm, fs, logs := giftActivateTestApp(t, panel)
		const uid = int64(1000005101)
		const code = "actgiftlastsecond"
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		now := deadline.Add(-time.Second)
		a.now = func() time.Time { return now }
		createGift(t, fs, code, deadline, nil)

		got := pressGiftActivate(t, a, fm, uid, code)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
		requireGiftScreenText(t, got, "🎁 Подарок активирован", "Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)))
		pu := panel.userByTelegram(uid)
		if pu == nil || pu.ExpireAt != wantExpire {
			t.Fatalf("срок панели: %+v, ждали %s", pu, wantExpire)
		}
		u, _ := fs.GetUser(ctx, uid)
		if u == nil || u.SubExpireAt != wantExpire || !u.Whitelisted {
			t.Fatalf("пользователь: %+v, ждали срок %s", u, wantExpire)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("ровно на границе", func(t *testing.T) {
		panel := newGiftActivationPanel()
		a, fm, fs, logs := giftActivateTestApp(t, panel)
		const uid = int64(1000005102)
		const code = "actgiftboundary"
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		now := deadline.Add(-time.Second)
		a.now = func() time.Time { return now }
		createGift(t, fs, code, deadline, nil)

		openGiftScreenFor(t, a, fm, uid, code)
		now = deadline
		got := pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
		requireGiftScreenText(t, got, "Срок активации истёк",
			"Забрать подарок можно было до "+formatGiftTestDeadline(deadline)+".")
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
			t.Fatalf("на границе срока панель получила запись: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		assertGiftUntouched(t, fs, code)
		assertGiftNoAccessGranted(t, a, fs, uid)
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("подарок пересекает начало месяца", func(t *testing.T) {
		panel := newGiftActivationPanel()
		a, fm, fs, logs := giftActivateTestApp(t, panel)
		const uid = int64(1000005103)
		const code = "actgiftmonth"
		now := time.Date(2027, 1, 31, 23, 30, 0, 0, time.UTC)
		deadline := time.Date(2027, 2, 10, 15, 0, 0, 0, time.UTC)
		a.now = func() time.Time { return now }
		createGift(t, fs, code, deadline, nil)

		got := pressGiftActivate(t, a, fm, uid, code)
		wantExpire := "2027-03-02T23:30:00Z"
		requireGiftScreenText(t, got, "🎁 Подарок активирован")
		pu := panel.userByTelegram(uid)
		if pu == nil || pu.ExpireAt != wantExpire {
			t.Fatalf("срок через границу месяца: %+v, ждали %s", pu, wantExpire)
		}
		if pu.Strategy != "NO_RESET" || pu.Traffic != int64(256)<<30 || pu.HWID == nil || *pu.HWID != 2 {
			t.Fatalf("условия через границу месяца: %+v", pu)
		}
		if len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
			t.Fatalf("сквады через границу месяца: %v", pu.Squads)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}

// Повтор победителя ведёт к его подписке без продления, чужой повтор не
// выдаёт VPN и не раскрывает чужих данных.
func TestGiftActivate_RepeatWinnerAndOtherPerson(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const winner = int64(1000005201)
	const other = int64(1000005202)
	const code = "actgiftrepeat"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, winner, code)
	requireGiftScreenText(t, got, "🎁 Подарок активирован")
	if _, writes, _, _ := panel.snapshot(); writes != 1 {
		t.Fatalf("после успеха записей в панели: %d", writes)
	}
	before := panel.userByTelegram(winner)

	// Победитель открывает ту же ссылку снова.
	again := openGiftScreenFor(t, a, fm, winner, code)
	requireGiftScreenText(t, again,
		"Вы уже получили подарок",
		"Подписка до 14 января 2027, 18:00 МСК.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Моя подписка") {
		t.Fatalf("на повторе победителя нет кнопки «Моя подписка»: %v", fm.lastKB)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("повтор победителя изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	after := panel.userByTelegram(winner)
	if after == nil || before == nil || after.ExpireAt != before.ExpireAt {
		t.Fatalf("повтор победителя продлил срок: было %+v, стало %+v", before, after)
	}

	// Прямой повторный callback победителя тоже безопасен.
	beforeTexts := len(fm.texts)
	a.handleCallback(ctx, cb(winner, cbGift+":confirm:"+code))
	reply := strings.Join(fm.texts[beforeTexts:], "\n")
	requireGiftScreenText(t, reply, "Вы уже получили подарок")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("прямой повтор победителя изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	// Чужой повтор не выдаёт VPN и не показывает кнопку активации.
	foreign := openGiftScreenFor(t, a, fm, other, code)
	requireGiftScreenText(t, foreign,
		"Подарок уже активирован",
		"Второй раз забрать его нельзя. Если это были вы, откройте подписку в том же аккаунте.",
	)
	for _, label := range giftKeyboardLabels(fm.lastKB) {
		if label == "🎁 Активировать" || label == "Подключить VPN" {
			t.Fatalf("чужому получателю показана кнопка %q", label)
		}
	}
	beforeTexts = len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":confirm:"+code))
	foreignReply := strings.Join(fm.texts[beforeTexts:], "\n")
	requireGiftScreenText(t, foreignReply, "Подарок уже активирован")
	if panel.userByTelegram(other) != nil {
		t.Fatal("чужой повтор создал подписку в панели")
	}
	if a.accessGranted(ctx, other) {
		t.Fatal("чужой повтор выдал Доступ")
	}
	if u, _ := fs.GetUser(ctx, other); u != nil && (u.Whitelisted || u.SubExpireAt != "" || u.TrialUsedAt != "") {
		t.Fatalf("чужой повтор изменил пользователя: %+v", u)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("чужой повтор изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(foreignReply, strconv.FormatInt(winner, 10)) {
		t.Fatalf("чужому получателю раскрыт id победителя:\n%s", foreignReply)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Без нужного сквада выдача останавливается без подстановки общего набора;
// после возврата users_squad подарок можно забрать по той же ссылке.
func TestGiftActivate_SquadUnavailableNoFallback(t *testing.T) {
	panel := newGiftActivationPanel()
	// Остался только WL servers и сбой списка — users_squad недоступен.
	panel.setSquads(giftPanelSquad{UUID: acWLSquadUUID, Name: "WL servers"})
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	const uid = int64(1000005301)
	const code = "actgiftsquad"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got,
		"Обычные серверы временно недоступны",
		"Подарок не использован. Попробуйте позже по той же ссылке.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Попробовать снова") {
		t.Fatalf("на экране недоступных серверов нет кнопки повтора: %v", fm.lastKB)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("без users_squad панель получила запись: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	assertGiftUntouched(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)

	// Сбой получения списка сквадов — тот же экран без выдачи.
	panel.setSquadsFail(true)
	panel.setSquads(giftPanelSquad{UUID: acUsersSquadUUID, Name: acUsersSquadName},
		giftPanelSquad{UUID: acWLSquadUUID, Name: "WL servers"})
	got = pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Обычные серверы временно недоступны")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("при сбое списка сквадов панель получила запись: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	assertGiftUntouched(t, fs, code)

	// Сквад вернулся: повтор по той же ссылке доводит до выдачи.
	panel.setSquadsFail(false)
	pressGiftButtonFor(t, a, fm, uid, "Попробовать снова")
	got = pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	requireGiftScreenText(t, got, "🎁 Подарок активирован")
	pu := panel.userByTelegram(uid)
	if pu == nil || len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
		t.Fatalf("после возврата сквада подписка: %+v", pu)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Доказанный отказ панели до записи освобождает резервирование: экран
// отказа, подарок снова доступен в пределах срока, повтор приводит к успеху.
func TestGiftActivate_PanelRefusalReleasesGift(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteStatus(http.StatusInternalServerError)
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005401)
	const code = "actgiftrefuse"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got,
		"Не удалось активировать подарок",
		"Подписка не выдана. Подарок можно забрать по этой же ссылке до окончания срока активации.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Попробовать снова") {
		t.Fatalf("на экране отказа нет кнопки повтора: %v", fm.lastKB)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts == 0 || writes != 0 || users != 0 {
		t.Fatalf("отказ панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	assertGiftNotConsumed(t, fs, code)
	assertGiftNoAccessGranted(t, a, fs, uid)

	// Запоминаем кнопку повтора с экрана отказа, пока не открыли подарок
	// другим получателем (у двойника Telegram последняя клавиатура общая).
	retryData := ""
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.Text == "Попробовать снова" {
				retryData = b.CallbackData
			}
		}
	}

	// Подарок свободен: другой подходящий человек видит условия и кнопку.
	assertGiftAvailableForOther(t, a, fm, code, uid+1)

	// Панель восстановилась — повтор по той же ссылке выдаёт подписку.
	panel.setWriteStatus(0)
	if retryData == "" {
		t.Fatal("не запомнили callback кнопки «Попробовать снова»")
	}
	beforeTexts := len(fm.texts)
	a.handleCallback(ctx, cb(uid, retryData))
	if len(fm.texts) == beforeTexts {
		t.Fatal("кнопка «Попробовать снова» ничего не ответила")
	}
	got = pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	requireGiftScreenText(t, got, "🎁 Подарок активирован")
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("повтор после отказа не активировал подарок: %+v", inv)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Неясный исход (ответ потерян после записи) сохраняет попытку в ожидании
// сверки: подарок не освобождается, повторного начисления нет, доступен
// только экран проверки статуса.
func TestGiftActivate_UncertainOutcomeStaysChecking(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteMode("drop")
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005501)
	const other = int64(1000005502)
	const code = "actgiftuncertain"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got,
		"Проверяем активацию",
		"Ответ задерживается. Проверьте статус через пару минут.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Проверить статус") {
		t.Fatalf("на экране сбоя нет кнопки «Проверить статус»: %v", fm.lastKB)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("потеря ответа: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	// Локально выдача не зафиксирована, Доступа нет.
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
		t.Fatalf("неясный исход преждевременно изменил подарок: %+v", inv)
	}
	if u, _ := fs.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("неясный исход выдал Доступ/срок: %+v", u)
	}

	// Повторное подтверждение победителя — снова только ожидание, без записи.
	beforeTexts := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":confirm:"+code))
	reply := strings.Join(fm.texts[beforeTexts:], "\n")
	requireGiftScreenText(t, reply, "Проверяем активацию")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("повтор при сверке изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	// Другой получатель не видит свободный подарок и не может его забрать.
	foreign := openGiftScreenFor(t, a, fm, other, code)
	requireGiftScreenText(t, foreign, "Проверяем активацию")
	for _, label := range giftKeyboardLabels(fm.lastKB) {
		if label == "🎁 Активировать" {
			t.Fatalf("во время сверки другому получателю показана кнопка активации")
		}
	}
	beforeTexts = len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":confirm:"+code))
	foreignReply := strings.Join(fm.texts[beforeTexts:], "\n")
	requireGiftScreenText(t, foreignReply, "Проверяем активацию")
	if panel.userByTelegram(other) != nil {
		t.Fatal("во время сверки другой получатель получил подписку")
	}
	if a.accessGranted(ctx, other) {
		t.Fatal("во время сверки другой получатель получил Доступ")
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("чужой запрос при сверке изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	// Проверка статуса сверяет попытку с панелью и восстанавливает успех без
	// второй записи и без удвоения срока.
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"✅ Подарок активирован",
		"Подписка до "+formatGiftTestDeadline(time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)),
	)
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("проверка статуса изменила панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("проверка статуса не восстановила подарок: %+v", inv)
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || !u.Whitelisted || u.SubExpireAt != "2027-01-14T15:00:00Z" {
		t.Fatalf("проверка статуса не восстановила Доступ/срок: %+v", u)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Композиция выданной подписки проверяется целиком: лишние сквады/внешний
// сквад не считаются успешной активацией.
func TestGiftActivate_CompositionMismatchIsNotSuccess(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteMode("wrong_squads")
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005601)
	const code = "actgiftcomposition"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	if strings.Contains(got, "🎁 Подарок активирован") || strings.Contains(got, "Подключить VPN") {
		t.Fatalf("при неверном составе подписки показан успех:\n%s", got)
	}
	requireGiftScreenText(t, got, "Проверяем активацию")
	if !containsString(giftKeyboardLabels(fm.lastKB), "Проверить статус") {
		t.Fatalf("при неверном составе нет кнопки проверки статуса: %v", fm.lastKB)
	}
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState == model.GiftStateActivated || inv.GiftRecipient != 0 {
		t.Fatalf("при неверном составе подарок отмечен активированным: %+v", inv)
	}
	if a.accessGranted(ctx, uid) {
		t.Fatal("при неверном составе выдан Доступ")
	}
	if u, _ := fs.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("при неверном составе изменён пользователь: %+v", u)
	}
	pu := panel.userByTelegram(uid)
	if pu == nil {
		t.Fatal("панель не записала подписку для проверки состава")
	}
	foundWL := false
	for _, s := range pu.Squads {
		if s == acWLSquadUUID {
			foundWL = true
		}
	}
	if !foundWL {
		t.Fatalf("имитатор панели не добавил WL servers: %v", pu.Squads)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// На подтверждении права и история проверяются повторно: если человек успел
// потратить триал между условиями и кнопкой, выдачи нет, подарок остаётся
// свободным.
func TestGiftActivate_ConfirmRechecksHistory(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005701)
	const code = "actgiftrecheck"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)

	openGiftScreenFor(t, a, fm, uid, code)

	// Между показом условий и нажатием «Активировать» появился прошлый триал.
	if err := fs.UpsertUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetTrialUsed(ctx, uid, "2026-12-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	got := pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	requireGiftScreenText(t, got,
		"У вас уже был пробный период",
		"Подарок не использован. Можете передать ссылку другу.",
	)
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("отказ по истории записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	assertGiftNotConsumed(t, fs, code)
	assertGiftAvailableForOther(t, a, fm, code, uid+1)
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Дополнительная подписка рядом с выданной учёткой не допускается: итоговый
// состав содержит только основную подписку с users_squad.
func TestGiftActivate_ExistingAddSubIsNotSuccess(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005651)
	const code = "actgiftaddsub"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, nil)
	addName := fmt.Sprintf("tg_%d_addsub", uid)
	panel.mu.Lock()
	panel.users[addName] = &giftPanelUser{
		UUID: "uuid-addsub", ID: 777, Username: addName, Tag: "CHILLBOT_ADD",
		Status: "ACTIVE", ExpireAt: deadline.Format(time.RFC3339),
		SubURL: "https://sub.example/" + addName,
	}
	panel.mu.Unlock()

	got := pressGiftActivate(t, a, fm, uid, code)
	if strings.Contains(got, "🎁 Подарок активирован") || strings.Contains(got, "Подключить VPN") {
		t.Fatalf("при наличии доп-подписки показан успех:\n%s", got)
	}
	requireGiftScreenText(t, got, "Проверяем активацию")
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState == model.GiftStateActivated || inv.GiftRecipient != 0 {
		t.Fatalf("при наличии доп-подписки подарок отмечен активированным: %+v", inv)
	}
	if a.accessGranted(ctx, uid) {
		t.Fatal("при наличии доп-подписки выдан Доступ")
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Неясный исход остаётся ожиданием сверки и после истечения срока
// активации: подарок не превращается в просроченный, другой получатель не
// забирает его, повторного начисления нет.
func TestGiftActivate_UncertainSurvivesExpiry(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteMode("drop")
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005901)
	const other = int64(1000005902)
	const code = "actgiftuncertainexp"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Проверяем активацию")
	if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptUncertain {
		t.Fatalf("попытка после потери ответа: %+v", att)
	}

	// Срок активации прошёл — исход всё ещё не установлен.
	now = deadline.Add(time.Hour)
	if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusChecking {
		t.Fatalf("предпросмотр после срока при сверке: %+v, ждали checking", dto)
	}
	again := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, again, "Проверяем активацию",
		"Ответ задерживается. Проверьте статус через пару минут.")
	if strings.Contains(again, "Срок активации истёк") {
		t.Fatalf("после срока показано истечение вместо сверки:\n%s", again)
	}
	if !containsString(giftKeyboardLabels(fm.lastKB), "Проверить статус") {
		t.Fatalf("после срока нет кнопки проверки статуса: %v", fm.lastKB)
	}
	foreign := openGiftScreenFor(t, a, fm, other, code)
	requireGiftScreenText(t, foreign, "Проверяем активацию")
	if strings.Contains(foreign, "Срок активации истёк") {
		t.Fatalf("другому после срока показано истечение вместо сверки:\n%s", foreign)
	}
	// Прямое нажатие старой кнопки после срока тоже показывает сверку, а не
	// истечение и не выдаёт вторую подписку.
	before := len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":act:"+code))
	reply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, reply, "Проверяем активацию")
	if strings.Contains(reply, "Срок активации истёк") {
		t.Fatalf("после срока повторный callback показал истечение:\n%s", reply)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("после срока сверка изменила панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if a.accessGranted(ctx, other) {
		t.Fatal("после срока другой получил Доступ")
	}
	// Повторная проверка допуска (gift:retry) после срока тоже показывает
	// ожидание сверки, а не истечение.
	before = len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":retry:"+code))
	retryReply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, retryReply, "Проверяем аккаунт…", "Проверяем активацию")
	if strings.Contains(retryReply, "Срок активации истёк") {
		t.Fatalf("повторная проверка после срока показала истечение:\n%s", retryReply)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Пользователь с существующим Доступом, но без истории подписок, успешно
// активирует подарок; Доступ сохраняется, подписка выдаётся однократно.
func TestGiftActivate_ExistingAccessWithoutHistory(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005951)
	const code = "actgiftaccessonly"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if err := fs.UpsertUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetWhitelisted(ctx, uid, true); err != nil {
		t.Fatal(err)
	}
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Активируем подарок…", "Настраиваем VPN для вас.", "🎁 Подарок активирован")
	u, _ := fs.GetUser(ctx, uid)
	if u == nil || !u.Whitelisted || u.SubExpireAt == "" || u.TrialUsedAt == "" {
		t.Fatalf("пользователь с существующим Доступом после подарка: %+v", u)
	}
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("подарок после активации существующим пользователем: %+v", inv)
	}
	pu := panel.userByTelegram(uid)
	if pu == nil || len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
		t.Fatalf("подписка в панели: %+v", pu)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("запись в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Callback перехода к подписке не обходит проверку Доступа: человек без
// Доступа или заблокированный получает обычный отказ.
func TestGiftSub_RespectsAccessGate(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000005971)
	const noAccess = int64(1000005972)
	const blocked = int64(1000005973)
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	createGift(t, fs, "actgiftsubgate", deadline, nil)
	got := pressGiftActivate(t, a, fm, uid, "actgiftsubgate")
	requireGiftScreenText(t, got, "🎁 Подарок активирован")

	if err := fs.UpsertUser(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetBlocked(ctx, blocked, true); err != nil {
		t.Fatal(err)
	}

	before := len(fm.texts)
	a.handleCallback(ctx, cb(noAccess, cbGift+":sub"))
	denied := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, denied, "Бот работает по приглашениям")
	if strings.Contains(denied, "ваша подписка активна") {
		t.Fatalf("пользователь без Доступа открыл подписку:\n%s", denied)
	}

	before = len(fm.texts)
	a.handleCallback(ctx, cb(blocked, cbGift+":sub"))
	blockedReply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, blockedReply, "Доступ к боту ограничен")
	if strings.Contains(blockedReply, "ваша подписка активна") {
		t.Fatalf("заблокированный открыл подписку:\n%s", blockedReply)
	}

	// Победитель с Доступом по-прежнему попадает в свою подписку.
	before = len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":sub"))
	mine := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, mine, "ваша подписка активна")
	if strings.Contains(logs.String(), "actgiftsubgate") {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Повтор победителя без сохранённого срока (старые данные) не подставляет
// синтетическую дату, а показывает экран повтора без даты.
func TestGiftActivate_RepeatWithoutExpiryShowsNoDate(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	const uid = int64(1000005981)
	const code = "actgiftrepeatnodate"
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC) }
	createGift(t, fs, code, deadline, func(inv *model.Invite) {
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = uid
	})
	got := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Вы уже получили подарок", "Подписка уже активна в вашем аккаунте.")
	if !containsString(giftKeyboardLabels(fm.lastKB), "Моя подписка") {
		t.Fatalf("на повторе без срока нет кнопки подписки: %v", fm.lastKB)
	}
	if strings.Contains(got, "Подписка до ") {
		t.Fatalf("повтор без срока показал синтетическую дату:\n%s", got)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("повтор без срока записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}
