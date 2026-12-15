package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Сценарная проверка тикета 12 по одобренному образцу
// mockups/12-14-upgrade.html: витрина открыта весь активный подарок в боте,
// кабинете и мини-аппе (в том числе при запрещённой ранней покупке на штатном
// триале), показанный и фактический срок совпадают для «Личного», «Базового» и
// «Семейного», списание с баланса сразу включает БС, полные лимиты и новый
// пакет трафика, а нехватка денег или отказ панели сохраняют подарок.

const (
	acGiftUpgradeToday    = "2026-12-17T15:00:00Z" // 17 декабря 2026, 18:00 МСК
	acGiftUpgradeActivate = "2026-12-15T15:00:00Z" // 15 декабря 2026, 18:00 МСК
	acGiftUpgradeExpire   = "2027-01-14T15:00:00Z" // +30 суток подарка
	acGiftUpgradeFinal    = "2027-02-14T15:00:00Z" // +1 месяц к подарку
)

func giftUpgradeTestApp(t *testing.T, panel *giftActivationPanel) (*App, *fakeMsg, *fakeStore, *bytes.Buffer) {
	t.Helper()
	a, fm, fs, logs := giftOpenTestApp(t)
	a.cfg.BotToken = "123456:TESTTOKEN"
	panel.mu.Lock()
	panel.squads = append(panel.squads, giftPanelSquad{UUID: "sq-family", Name: "Family"})
	panel.mu.Unlock()
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	client.SetNow(a.serverNow)
	a.mu.Lock()
	a.panel = client
	a.botCfg.Trial.Enabled = true
	a.botCfg.Trial.Days = 3
	a.botCfg.Trial.AllowBuy = false
	a.botCfg.MiniApp.Enabled = true
	a.botCfg.Cabinet.Enabled = true
	a.botCfg.Cabinet.Path = "/cabinet/"
	a.botCfg.Pricing = model.Pricing{
		Currency:        "₽",
		Base:            map[int]string{1: "400"},
		Traffic:         map[int]int{1: 512},
		Devices:         map[int]int{1: 5},
		DeviceLimit:     5,
		TrafficStrategy: "NO_RESET",
	}
	a.botCfg.Plan.ActiveInternalSquads = []string{acUsersSquadUUID, acWLSquadUUID}
	a.botCfg.NormalizePricing()
	a.mu.Unlock()
	ctx := context.Background()
	if err := a.syncBasePlan(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*model.Plan{
		{
			Code: "personal", Name: "Личный", Enabled: true, Availability: model.PlanAvailAll,
			Currency: "₽", Strategy: "NO_RESET", TrafficGB: 256, DeviceLimit: 2,
			IntSquads: []string{acUsersSquadUUID, acWLSquadUUID},
			Durations: []model.PlanDuration{{Months: 1, Base: "250"}},
		},
		{
			Code: "family", Name: "Семейный", Enabled: true, Availability: model.PlanAvailAll,
			Currency: "₽", Strategy: "NO_RESET", TrafficGB: 1024, DeviceLimit: 8,
			IntSquads: []string{acUsersSquadUUID, acWLSquadUUID, "sq-family"},
			Durations: []model.PlanDuration{{Months: 1, Base: "650"}},
		},
	} {
		if err := fs.SavePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	return a, fm, fs, logs
}

func activateGiftUpgradeAccount(t *testing.T, a *App, fs *fakeStore, panel *giftActivationPanel, uid int64, code string, balance int64) {
	t.Helper()
	ctx := context.Background()
	activateAt, _ := time.Parse(time.RFC3339, acGiftUpgradeActivate)
	a.now = func() time.Time { return activateAt }
	createGift(t, fs, code, activateAt.Add(giftDuration), nil)
	res := a.ActivateGift(ctx, uid, code)
	if res.Outcome != GiftOutcomeActivated {
		t.Fatalf("активация подарка %s: %+v", code, res)
	}
	panel.setUsed(uid, int64(43)<<30)
	if balance > 0 {
		if err := fs.AddBalance(ctx, uid, balance); err != nil {
			t.Fatal(err)
		}
	}
	now, _ := time.Parse(time.RFC3339, acGiftUpgradeToday)
	a.now = func() time.Time { return now }
}

func signUpgradeInitData(t *testing.T, tok string, tgID int64) string {
	t.Helper()
	v := url.Values{}
	v.Set("auth_date", strconv.FormatInt(time.Now().Unix(), 10))
	v.Set("user", fmt.Sprintf(`{"id":%d,"first_name":"T"}`, tgID))
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k + "=" + v.Get(k))
	}
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	_, _ = secret.Write([]byte(tok))
	mac := hmac.New(sha256.New, secret.Sum(nil))
	_, _ = mac.Write([]byte(b.String()))
	v.Set("hash", hex.EncodeToString(mac.Sum(nil)))
	return v.Encode()
}

func cabinetHTTPToken(t *testing.T, fs *fakeStore, base string, uid int64, email string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("password1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.CreateWebUser(context.Background(), &model.WebUser{
		TgID: uid, Email: email, PassHash: string(hash), VerifiedAt: acGiftUpgradeToday,
	}); err != nil {
		t.Fatal(err)
	}
	_, resp := giftHTTPJSON(t, "POST", base+"/api/cabinet/auth/login", "",
		fmt.Sprintf(`{"email":%q,"password":"password1"}`, email), 200)
	token, _ := resp["token"].(string)
	if token == "" {
		t.Fatalf("кабинет не выдал пропуск: %v", resp)
	}
	return token
}

func miniHTTPToken(t *testing.T, a *App, base string, uid int64) string {
	t.Helper()
	initData := signUpgradeInitData(t, a.cfg.BotToken, uid)
	body, _ := json.Marshal(map[string]string{"init_data": initData})
	_, resp := giftHTTPJSON(t, "POST", base+"/api/miniapp/auth", "", string(body), 200)
	token, _ := resp["token"].(string)
	if token == "" {
		t.Fatalf("мини-апп не выдал пропуск: %v", resp)
	}
	return token
}

func jsonPlanDuration(t *testing.T, resp map[string]any, code string, months int) map[string]any {
	t.Helper()
	plans, _ := resp["plans"].([]any)
	for _, raw := range plans {
		p, _ := raw.(map[string]any)
		if p["code"] != code {
			continue
		}
		durations, _ := p["durations"].([]any)
		for _, draw := range durations {
			d, _ := draw.(map[string]any)
			if int(d["months"].(float64)) == months {
				return d
			}
		}
	}
	t.Fatalf("в ответе нет тарифа %q на %d мес: %v", code, months, resp)
	return nil
}

func requireTexts(t *testing.T, text, where string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s: нет %q:\n%s", where, want, text)
		}
	}
}

func TestGiftUpgrade_StorefrontAndBalanceForThreePlans(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	const (
		uidPersonal = int64(1000007001)
		uidBase     = int64(1000007002)
		uidFamily   = int64(1000007003)
	)
	activateGiftUpgradeAccount(t, a, fs, panel, uidPersonal, "giftupgpersonal", 70000)
	activateGiftUpgradeAccount(t, a, fs, panel, uidBase, "giftupgbase", 70000)
	activateGiftUpgradeAccount(t, a, fs, panel, uidFamily, "giftupgfamily", 70000)

	base := startGiftWebServer(t, a, a.log)

	// 1. Сторонняя проверка: обычный триал по-прежнему заблокирован, а
	// подарок витрину не закрывает.
	const trialUID = int64(1000007004)
	_ = fs.UpsertUser(ctx, trialUID)
	_ = fs.SetWhitelisted(ctx, trialUID, true)
	_ = fs.SetSubExpiry(ctx, trialUID, time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC).Format(time.RFC3339), "trial")
	trialMini := miniHTTPToken(t, a, base, trialUID)
	_, trialPlans := giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", trialMini, "", 200)
	trialList, _ := trialPlans["plans"].([]any)
	if len(trialList) != 0 || trialPlans["notice"] == nil {
		t.Fatalf("обычный триал должен оставаться закрытым: %v", trialPlans)
	}

	// 2. Telegram: витрина, подтверждение и успешная покупка «Личного».
	a.handleCallback(ctx, cb(uidPersonal, "menu:buy"))
	storefront := fm.last()
	requireTexts(t, storefront, "витрина Telegram",
		"Выберите тариф",
		"Сохраним все 28 дней подарка и добавим месяц. Обход белых списков включится сразу.",
		"После оплаты вы получите полный пакет трафика.",
	)
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "256 ГБ · 2 устройства") {
		t.Fatalf("на витрине нет условий «Личного»: %v", fm.lastKB)
	}
	planCB := ""
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.CallbackData == "plo:personal" {
				planCB = b.CallbackData
			}
		}
	}
	if planCB == "" {
		t.Fatalf("на витрине нет кнопки «Личного»: %v", fm.lastKB)
	}
	a.handleCallback(ctx, cb(uidPersonal, planCB))
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "1 мес — 250") {
		// В активном подарке карточка тарифа тоже показывает условия сохранения.
		requireTexts(t, fm.joined(), "карточка тарифа", "Сохраним все 28 дней подарка")
	}
	confirmCB := ""
	for _, row := range fm.lastKB {
		for _, b := range row {
			if strings.HasPrefix(b.CallbackData, "plb:personal:1") {
				confirmCB = b.CallbackData
			}
		}
	}
	if confirmCB == "" {
		t.Fatalf("в карточке нет кнопки «Личного» на месяц: %v", fm.lastKB)
	}
	a.handleCallback(ctx, cb(uidPersonal, confirmCB))
	confirm := fm.last()
	requireTexts(t, confirm, "подтверждение Telegram",
		"Проверьте покупку",
		"«Личный»",
		"1 месяц",
		"Действует до",
		"14 февраля 2027",
		"250 ₽",
		"256 ГБ нового трафика · до 2 устройств",
		"На балансе 700 ₽",
		"Сохраним все 28 дней подарка и добавим месяц. Обход белых списков включится сразу.",
	)
	if !strings.Contains(strings.Join(giftKeyboardLabels(fm.lastKB), "\n"), "Оплатить с баланса · 250 ₽") {
		t.Fatalf("в подтверждении нет кнопки оплаты с баланса: %v", fm.lastKB)
	}
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uidPersonal, "method:bal"))
	result := strings.Join(fm.texts[before:], "\n")
	requireTexts(t, result, "успех Telegram",
		"Проверяем оплату…",
		"Повторно платить не нужно.",
		"✅ Тариф подключён",
		"«Личный» действует до 14 февраля 2027.",
		"Обход белых списков уже доступен. Все 28 дней подарка сохранены.",
		"С баланса списано 250 ₽. Осталось 450 ₽.",
	)
	if pu := panel.userByTelegram(uidPersonal); pu == nil ||
		pu.ExpireAt != acGiftUpgradeFinal ||
		pu.Traffic != int64(256)<<30 ||
		pu.HWID == nil || *pu.HWID != 2 ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID {
		t.Fatalf("панель после покупки «Личного»: %+v", pu)
	}
	if panel.usage(uidPersonal) != 0 || panel.resetCount(uidPersonal) != 1 {
		t.Fatalf("подарочный расход не сброшен: used=%d resets=%d", panel.usage(uidPersonal), panel.resetCount(uidPersonal))
	}
	if u, _ := fs.GetUser(ctx, uidPersonal); u == nil || u.Balance != 45000 || u.Snapshot == nil || u.Snapshot.Code != "personal" || u.NotifyKind != "paid" {
		t.Fatalf("пользователь после покупки «Личного»: %+v", u)
	}
	a.handleCallback(ctx, cb(uidPersonal, "method:bal"))
	if u, _ := fs.GetUser(ctx, uidPersonal); u == nil || u.Balance != 45000 || panel.resetCount(uidPersonal) != 1 {
		t.Fatalf("повторное нажатие списало ещё раз: %+v resets=%d", u, panel.resetCount(uidPersonal))
	}

	// 3. Кабинет (HTTP): «Базовый» и повтор запроса.
	cabToken := cabinetHTTPToken(t, fs, base, uidBase, "upgbase@example.com")
	_, plansBase := giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", cabToken, "", 200)
	gift, _ := plansBase["gift"].(map[string]any)
	if gift == nil || gift["active"] != true || int(gift["remaining_days"].(float64)) != 28 {
		t.Fatalf("витрина кабинета без данных подарка: %v", plansBase)
	}
	dBase := jsonPlanDuration(t, plansBase, model.PlanCodeBase, 1)
	if dBase["gift_final_expire_at"] != acGiftUpgradeFinal ||
		dBase["gift_final_date"] != "14 февраля 2027" ||
		dBase["gift_terms"] != "Сохраним все 28 дней подарка и добавим месяц. Обход белых списков включится сразу." {
		t.Fatalf("срок/условия «Базового» в витрине: %v", dBase)
	}
	_, baseCheckout := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", cabToken,
		`{"plan":"base","months":1,"method":"balance","price":"400"}`, 200)
	if baseCheckout["ok"] != true || baseCheckout["done"] != true {
		t.Fatalf("покупка «Базового» через кабинет не прошла: %v", baseCheckout)
	}
	up, _ := baseCheckout["upgrade"].(map[string]any)
	if up == nil || up["ok"] != true || up["plan_name"] != "Базовый" ||
		up["final_date"] != "14 февраля 2027" || int(up["gift_days"].(float64)) != 28 ||
		int(up["traffic_gb"].(float64)) != 512 || int(up["devices"].(float64)) != 5 ||
		int64(up["cost_kopecks"].(float64)) != 40000 || int64(up["balance_kopecks"].(float64)) != 30000 {
		t.Fatalf("ответ кабинета после покупки «Базового»: %v", baseCheckout)
	}
	if pu := panel.userByTelegram(uidBase); pu == nil ||
		pu.ExpireAt != acGiftUpgradeFinal || pu.Traffic != int64(512)<<30 ||
		pu.HWID == nil || *pu.HWID != 5 ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID ||
		panel.usage(uidBase) != 0 || panel.resetCount(uidBase) != 1 {
		t.Fatalf("панель после покупки «Базового»: %+v used=%d resets=%d", pu, panel.usage(uidBase), panel.resetCount(uidBase))
	}
	_, repeatBase := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", cabToken,
		`{"plan":"base","months":1,"method":"balance","price":"400"}`, 200)
	if repeatBase["ok"] == true {
		t.Fatalf("повтор checkout «Базового» прошёл: %v", repeatBase)
	}
	if u, _ := fs.GetUser(ctx, uidBase); u == nil || u.Balance != 30000 || panel.resetCount(uidBase) != 1 {
		t.Fatalf("повтор checkout списал ещё раз: %+v resets=%d", u, panel.resetCount(uidBase))
	}

	// 4. Мини-апп (HTTP): «Семейный».
	miniTok := miniHTTPToken(t, a, base, uidFamily)
	_, plansFamily := giftHTTPJSON(t, "GET", base+"/api/miniapp/plans", miniTok, "", 200)
	dFamily := jsonPlanDuration(t, plansFamily, "family", 1)
	if dFamily["gift_final_expire_at"] != acGiftUpgradeFinal || dFamily["gift_final_date"] != "14 февраля 2027" {
		t.Fatalf("срок «Семейного» в мини-аппе: %v", dFamily)
	}
	_, famCheckout := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", miniTok,
		`{"plan":"family","months":1,"method":"balance","price":"650"}`, 200)
	if famCheckout["ok"] != true || famCheckout["done"] != true {
		t.Fatalf("покупка «Семейного» через мини-апп не прошла: %v", famCheckout)
	}
	fup, _ := famCheckout["upgrade"].(map[string]any)
	if fup == nil || fup["plan_name"] != "Семейный" || fup["final_date"] != "14 февраля 2027" ||
		int(fup["traffic_gb"].(float64)) != 1024 || int(fup["devices"].(float64)) != 8 {
		t.Fatalf("ответ мини-аппа после покупки «Семейного»: %v", famCheckout)
	}
	if pu := panel.userByTelegram(uidFamily); pu == nil ||
		pu.ExpireAt != acGiftUpgradeFinal || pu.Traffic != int64(1024)<<30 ||
		pu.HWID == nil || *pu.HWID != 8 ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID+","+acWLSquadUUID+",sq-family" ||
		panel.usage(uidFamily) != 0 || panel.resetCount(uidFamily) != 1 {
		t.Fatalf("панель после покупки «Семейного»: %+v used=%d resets=%d", pu, panel.usage(uidFamily), panel.resetCount(uidFamily))
	}
	if u, _ := fs.GetUser(ctx, uidFamily); u == nil || u.Balance != 5000 || u.Snapshot == nil || u.Snapshot.Code != "family" {
		t.Fatalf("пользователь после покупки «Семейного»: %+v", u)
	}
	for _, id := range []int64{uidPersonal, uidBase, uidFamily} {
		if strings.Contains(logs.String(), fmt.Sprintf("giftupg%c", map[int64]byte{uidPersonal: 'p', uidBase: 'b', uidFamily: 'f'}[id])) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	}
}

// Нехватка баланса и отказ панели сохраняют прежние срок и сквады: подарок
// остаётся активным, баланс не теряется, повторная выдача не происходит.
func TestGiftUpgrade_InsufficientAndRefusalKeepGift(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	const (
		uidPoor    = int64(1000007011)
		uidRefused = int64(1000007012)
	)
	activateGiftUpgradeAccount(t, a, fs, panel, uidPoor, "giftupgpoor", 10000)
	activateGiftUpgradeAccount(t, a, fs, panel, uidRefused, "giftupgrefuse", 25000)
	base := startGiftWebServer(t, a, a.log)

	tokPoor := miniHTTPToken(t, a, base, uidPoor)
	_, poor := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", tokPoor,
		`{"plan":"personal","months":1,"method":"balance","price":"250"}`, 200)
	if poor["ok"] == true || !strings.Contains(fmt.Sprint(poor["error"]), "Не хватает 150 ₽") {
		t.Fatalf("нехватка баланса: %v", poor)
	}
	pup, _ := poor["upgrade"].(map[string]any)
	if pup == nil || pup["insufficient"] != true || pup["final_date"] != "14 февраля 2027" ||
		int64(pup["shortfall_kopecks"].(float64)) != 15000 {
		t.Fatalf("ответ при нехватке баланса: %v", poor)
	}
	if u, _ := fs.GetUser(ctx, uidPoor); u == nil || u.Balance != 10000 || u.NotifyKind != "gift" ||
		u.SubExpireAt != acGiftUpgradeExpire || u.Snapshot != nil {
		t.Fatalf("подарок/баланс после нехватки: %+v", u)
	}
	if pu := panel.userByTelegram(uidPoor); pu == nil || pu.ExpireAt != acGiftUpgradeExpire ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID || panel.resetCount(uidPoor) != 0 {
		t.Fatalf("панель после нехватки: %+v resets=%d", pu, panel.resetCount(uidPoor))
	}
	// В Telegram нехватка баланса показывает те же тексты образца и не списывает.
	a.handleCallback(ctx, cb(uidPoor, "menu:buy"))
	a.handleCallback(ctx, cb(uidPoor, "plo:personal"))
	a.handleCallback(ctx, cb(uidPoor, "plb:personal:1"))
	beforePoor := len(fm.texts)
	a.handleCallback(ctx, cb(uidPoor, "method:bal"))
	poorTG := strings.Join(fm.texts[beforePoor:], "\n")
	requireTexts(t, poorTG, "нехватка Telegram",
		"Проверяем оплату…",
		"Не хватает 150 ₽",
		"На балансе 100 ₽. Тариф «Личный» стоит 250 ₽.",
		"Пополнение само по себе не подключает тариф.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Назад к тарифам") {
		t.Fatalf("в экране нехватки нет возврата к тарифам: %v", fm.lastKB)
	}

	// Отказ панели после списания: деньги возвращаются, подарок не меняется.
	panel.setWriteStatus(500)
	tokRefused := miniHTTPToken(t, a, base, uidRefused)
	_, refused := giftHTTPJSON(t, "POST", base+"/api/miniapp/checkout", tokRefused,
		`{"plan":"personal","months":1,"method":"balance","price":"250"}`, 200)
	panel.setWriteStatus(0)
	if refused["ok"] == true || refused["error"] == nil {
		t.Fatalf("отказ панели прошёл как успех: %v", refused)
	}
	rup, _ := refused["upgrade"].(map[string]any)
	if rup == nil || rup["failed"] != true || rup["final_date"] != "14 февраля 2027" {
		t.Fatalf("ответ при отказе панели: %v", refused)
	}
	if u, _ := fs.GetUser(ctx, uidRefused); u == nil || u.Balance != 25000 || u.NotifyKind != "gift" ||
		u.SubExpireAt != acGiftUpgradeExpire || u.Snapshot != nil {
		t.Fatalf("подарок/баланс после отказа: %+v", u)
	}
	if pu := panel.userByTelegram(uidRefused); pu == nil || pu.ExpireAt != acGiftUpgradeExpire ||
		strings.Join(pu.Squads, ",") != acUsersSquadUUID || panel.resetCount(uidRefused) != 0 {
		t.Fatalf("панель после отказа: %+v resets=%d", pu, panel.resetCount(uidRefused))
	}
	for _, p := range fs.pays {
		if p.TelegramID == uidRefused && p.Method == model.PayMethodBalance && p.Status == model.PaymentPaid {
			t.Fatalf("после отказа осталась запись платежа: %+v", p)
		}
	}
}

// Повторная обычная смена платного тарифа после перехода с подарка не
// применяет подарочный бонус ещё раз: остаток пересчитывается по обычным
// правилам смены тарифа, а витрина больше не показывает условия подарка.
func TestGiftUpgrade_SecondPlanChangeIsNormal(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000007021)
	now := time.Now().UTC().Truncate(time.Second)
	a.now = func() time.Time { return now }
	createGift(t, fs, "giftupgrepeat", now.Add(giftDuration), nil)
	if res := a.ActivateGift(ctx, uid, "giftupgrepeat"); res.Outcome != GiftOutcomeActivated {
		t.Fatalf("активация подарка: %+v", res)
	}
	giftExpire, _ := time.Parse(time.RFC3339, a.userExpireForTest(t, uid))
	if err := fs.AddBalance(ctx, uid, 250000); err != nil {
		t.Fatal(err)
	}

	first := a.MiniCheckout(ctx, uid, "personal", 1, "", model.PayMethodBalance, "250", false, false)
	if !first.OK {
		plogs, _ := fs.PayLogs(ctx, "", uid, 0)
		var alogs []remnawave.APIEvent
		if pc := a.panelClient(); pc != nil {
			alogs = pc.Logs()
		}
		t.Fatalf("первая покупка после подарка не прошла: %+v logs=%+v api=%+v", first, plogs, alogs)
	}
	firstExpire := giftExpire.AddDate(0, 1, 0)
	if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != firstExpire.Format(time.RFC3339) {
		t.Fatalf("срок после первой покупки: %+v, ждали %s", pu, firstExpire.Format(time.RFC3339))
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.NotifyKind != "paid" {
		t.Fatalf("после первой покупки пользователь всё ещё подарок: %+v", u)
	}
	// Витрина больше не обещает сохранить дни подарка.
	rawPlans, _ := json.Marshal(a.MiniPlans(ctx, uid))
	var plans map[string]any
	_ = json.Unmarshal(rawPlans, &plans)
	if plans["gift"] != nil {
		t.Fatalf("после перехода витрина снова показывает подарок: %v", plans)
	}
	if strings.Contains(string(rawPlans), "gift_terms") || strings.Contains(string(rawPlans), "gift_final_date") {
		t.Fatalf("после перехода в сроках снова условия подарка: %s", rawPlans)
	}

	second := a.MiniCheckout(ctx, uid, "family", 1, "", model.PayMethodBalance, "650", false, false)
	if !second.OK {
		t.Fatalf("смена тарифа после подарка не прошла: %+v", second)
	}
	// Обычные правила: +1 месяц к текущему концу и зачёт оплаченного окна
	// (30 дней «Личного» 250 ₽ → 11.54 дня «Семейного» 650 ₽, поправка −18 дней).
	want := firstExpire.AddDate(0, 1, 0).AddDate(0, 0, -18)
	if pu := panel.userByTelegram(uid); pu == nil || pu.ExpireAt != want.Format(time.RFC3339) {
		t.Fatalf("срок после обычной смены тарифа: %+v, ждали %s", pu, want.Format(time.RFC3339))
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.Snapshot == nil || u.Snapshot.Code != "family" {
		t.Fatalf("снимок после смены тарифа: %+v", u)
	}
	_ = fm
}

func (a *App) userExpireForTest(t *testing.T, uid int64) string {
	t.Helper()
	u, err := a.store.GetUser(context.Background(), uid)
	if err != nil || u == nil {
		t.Fatalf("пользователь %d не прочитан: %v", uid, err)
	}
	return u.SubExpireAt
}

// Трафиковые тарифы не получают условий сохранения подарка, валюта тарифа
// управляет доступностью оплаты с баланса, а английские подписи и склонения
// не смешиваются с русскими.
func TestGiftUpgrade_TrafficPlanForeignCurrencyAndEN(t *testing.T) {
	panel := newGiftActivationPanel()
	a, _, fs, _ := giftUpgradeTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000007031)
	activateGiftUpgradeAccount(t, a, fs, panel, uid, "giftupgtexts", 0)
	for _, p := range []*model.Plan{
		{
			Code: "foreign", Name: "Foreign", Enabled: true, Availability: model.PlanAvailAll,
			Currency: "$", Strategy: "NO_RESET", TrafficGB: 100, DeviceLimit: 3,
			IntSquads: []string{acUsersSquadUUID},
			Durations: []model.PlanDuration{{Months: 1, Base: "5"}},
		},
		{
			Code: "packplan", Name: "Pack", Kind: model.PlanKindTraffic,
			Enabled: true, Availability: model.PlanAvailAll, Currency: "₽",
			TrafficGB: 100, DeviceLimit: 3, IntSquads: []string{acUsersSquadUUID},
			Traffic: &model.PlanTraffic{Price: "300"},
		},
	} {
		if err := fs.SavePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	dto := a.MiniPlans(ctx, uid)
	for _, p := range dto.Plans {
		for _, d := range p.Durations {
			if p.Code == "foreign" && d.BalanceOK {
				t.Fatalf("тариф в чужой валюте разрешил оплату с баланса: %+v", d)
			}
			if p.Code == "personal" && !d.BalanceOK {
				t.Fatalf("«Личный» в рублях запретил оплату с баланса: %+v", d)
			}
			if p.Code == "personal" && d.GiftTerms == "" {
				t.Fatalf("«Личный» во время подарка без условий сохранения: %+v", d)
			}
		}
	}
	if len(dto.Traffic) == 0 {
		t.Fatalf("трафиковый тариф не попал в витрину: %+v", dto)
	}
	for _, p := range dto.Traffic {
		for _, d := range p.Durations {
			if d.GiftTerms != "" || d.GiftFinalDate != "" || d.GiftFinalExpireAt != "" {
				t.Fatalf("трафиковый тариф получил условия подарка: %+v", d)
			}
		}
	}

	expire, _ := time.Parse(time.RFC3339, acGiftUpgradeExpire)
	final, _ := time.Parse(time.RFC3339, acGiftUpgradeFinal)
	terms := giftUpgradeTerms{
		Quote:     giftUpgradeQuote{Active: true, RemainingDays: 28, ExpireAt: expire, FinalExpireAt: final},
		PlanName:  "Personal",
		TrafficGB: 256,
		Devices:   1,
		PriceK:    25000,
	}
	en := a.giftConfirmText("en", terms, 1, 70000)
	requireTexts(t, en, "EN confirm",
		"Plan:", "Duration:", "Valid until:", "Amount:", "Balance: 700 ₽",
		"256 GB of new traffic · up to 1 device",
	)
	if got := giftUpgradePlanLine("en", 256, 2); got != "256 GB · 2 devices" {
		t.Fatalf("EN строка тарифа: %q", got)
	}
	if got := giftUpgradeNewTrafficLine("ru", 256, 0); got != "256 ГБ нового трафика" {
		t.Fatalf("строка без устройств: %q", got)
	}
	if got := giftUpgradeNewTrafficLine("ru", 256, 1); got != "256 ГБ нового трафика · до 1 устройства" {
		t.Fatalf("строка с одним устройством: %q", got)
	}
}
