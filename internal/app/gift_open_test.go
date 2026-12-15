package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// Сценарная проверка тикета 01 по одобренному образцу mockups/01-entry.html:
// подарок открывается в Telegram и кабинете до обычного расходования, экран
// и кнопки совпадают с образцом, а старые обработчики подарок не тратят.
func giftOpenTestApp(t *testing.T) (*App, *fakeMsg, *fakeStore, *bytes.Buffer) {
	t.Helper()
	a, fm, fs := newTestApp(t)
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a.store = fs
	a.botCfg = &model.BotConfig{Installed: true, Language: "ru"}
	a.botCfg.NormalizeCabinet()
	a.botCfg.Cabinet.Enabled = true
	a.botCfg.Cabinet.Path = "/cabinet/"
	a.botCfg.Webhook.PublicBaseURL = "https://vpn.example"
	a.botUser = "example_bot"
	a.setAccessMode(context.Background(), model.AccessInvite, false)
	return a, fm, fs, &logs
}

func createGift(t *testing.T, fs *fakeStore, code string, expires time.Time, mutate func(*model.Invite)) {
	t.Helper()
	inv := &model.Invite{
		Code:      code,
		MaxUses:   1,
		ExpiresAt: expires.Format(time.RFC3339),
		Grant:     "gift",
	}
	if mutate != nil {
		mutate(inv)
	}
	if err := fs.CreateInvite(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
}

func giftKeyboardLabels(rows [][]models.InlineKeyboardButton) []string {
	var out []string
	for _, row := range rows {
		for _, b := range row {
			out = append(out, b.Text)
		}
	}
	return out
}

func TestGiftOpen_MockupTelegramAndNoPrematureSpend(t *testing.T) {
	a, fm, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	const recipient = int64(1000000901)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC) // 18:00 МСК
	createGift(t, fs, "giftcode", deadline, nil)

	a.handleMessage(ctx, msgText(recipient, "/start inv_giftcode"))
	msg := fm.joined()
	for _, want := range []string{
		"🎁 30 дней VPN в подарок",
		"256 ГБ на два устройства. Без карты и автосписаний. Обход белых списков не входит.",
		"Подарок доступен, если у вас ещё не было подписки или пробного периода. Он заменяет обычный пробный период.",
		"Активировать до 14 января 2027, 18:00 МСК. 30 дней начнутся после активации.",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("в экране Telegram нет %q:\n%s", want, msg)
		}
	}
	labels := giftKeyboardLabels(fm.lastKB)
	for _, want := range []string{"🎁 Активировать", "Открыть в браузере ↗"} {
		if !containsString(labels, want) {
			t.Fatalf("в кнопках Telegram нет %q: %v", want, labels)
		}
	}
	var browserURL string
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.Text == "Открыть в браузере ↗" {
				browserURL = b.URL
			}
		}
	}
	if browserURL != "https://vpn.example/cabinet/?inv=giftcode" {
		t.Fatalf("ссылка браузера: %q", browserURL)
	}

	if inv, _ := fs.GetInvite(ctx, "giftcode"); inv == nil || inv.Used != 0 || inv.Revoked {
		t.Fatalf("открытие подарка изменило приглашение: %+v", inv)
	}
	if a.accessGranted(ctx, recipient) {
		t.Fatal("открытие подарка выдало Доступ")
	}
	if u := fs.users[recipient]; u != nil && (u.Whitelisted || u.SubExpireAt != "" || u.TrialUsedAt != "") {
		t.Fatalf("открытие подарка изменило пользователя: %+v", u)
	}
	if n, _ := fs.CountWhitelisted(ctx); n != 0 {
		t.Fatalf("в базе появился Доступ: %d", n)
	}

	// Повторное открытие ничего не меняет.
	a.handleMessage(ctx, msgText(recipient, "/start inv_giftcode"))
	if inv, _ := fs.GetInvite(ctx, "giftcode"); inv == nil || inv.Used != 0 {
		t.Fatalf("повторное открытие потратило подарок: %+v", inv)
	}
	if a.accessGranted(ctx, recipient) {
		t.Fatal("повторное открытие выдало Доступ")
	}

	// Кнопка «🎁 Активировать» запускает проверку допуска: подходящему
	// новичку показываются условия и срок, ничего не списывая.
	panelStub := newFakeGiftPanel()
	panel := remnawave.New(model.PanelConfig{BaseURL: panelStub.serve(t).URL})
	panel.SetEmailResolver(a.panelEmailFor)
	a.mu.Lock()
	a.panel = panel
	a.mu.Unlock()
	before := len(fm.texts)
	if len(fm.cbData) == 0 {
		t.Fatalf("у экрана подарка нет кнопок действий")
	}
	var activateData string
	for _, d := range fm.allCallbackData() {
		if strings.HasPrefix(d, "gift:") {
			activateData = d
			break
		}
	}
	if activateData == "" {
		t.Fatalf("нет callback-кнопки подарка: %v", fm.allCallbackData())
	}
	a.handleCallback(ctx, cb(recipient, activateData))
	answers := strings.Join(fm.texts[before:], "\n")
	for _, want := range []string{
		"🎁 30 дней VPN в подарок",
		"256 ГБ на два устройства. Без карты и автосписаний. Обход белых списков не входит.",
		"Подарок доступен, если у вас ещё не было подписки или пробного периода. Он заменяет обычный пробный период.",
		"Активировать до 14 января 2027, 18:00 МСК. 30 дней начнутся после активации.",
	} {
		if !strings.Contains(answers, want) {
			t.Fatalf("проверка допуска: нет %q:\n%s", want, answers)
		}
	}
	if inv, _ := fs.GetInvite(ctx, "giftcode"); inv == nil || inv.Used != 0 {
		t.Fatalf("кнопка активации потратила подарок: %+v", inv)
	}
	if a.accessGranted(ctx, recipient) {
		t.Fatal("кнопка активации выдала Доступ")
	}

	// Существующий Доступ и подписка сохраняются.
	const existing = int64(1000000902)
	_ = fs.UpsertUser(ctx, existing)
	_ = fs.SetWhitelisted(ctx, existing, true)
	_ = fs.SetSubExpiry(ctx, existing, "2030-01-01T00:00:00Z", "paid")
	beforeUser, _ := fs.GetUser(ctx, existing)
	a.handleMessage(ctx, msgText(existing, "/start inv_giftcode"))
	afterUser, _ := fs.GetUser(ctx, existing)
	if afterUser == nil || !afterUser.Whitelisted || afterUser.SubExpireAt != beforeUser.SubExpireAt {
		t.Fatalf("существующий Доступ/подписка изменились: %+v", afterUser)
	}
	if inv, _ := fs.GetInvite(ctx, "giftcode"); inv == nil || inv.Used != 0 {
		t.Fatalf("существующий пользователь потратил подарок: %+v", inv)
	}

	if strings.Contains(logs.String(), "giftcode") {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

func TestGiftOpen_StatesMatchMockup(t *testing.T) {
	a, fm, fs, _ := giftOpenTestApp(t)
	ctx := context.Background()
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)

	// Нет кода.
	a.handleMessage(ctx, msgText(1000000910, "/start inv_"))
	for _, want := range []string{"В ссылке нет кода", "Откройте полную ссылку из сообщения с подарком."} {
		if !strings.Contains(fm.joined(), want) {
			t.Fatalf("нет кода: нет %q:\n%s", want, fm.joined())
		}
	}
	// Неизвестный код не открывает вход.
	before := len(fm.texts)
	a.handleMessage(ctx, msgText(1000000911, "/start inv_nosuchgift"))
	for _, want := range []string{"Подарок не найден", "Проверьте, что ссылка скопирована целиком, или попросите отправить её ещё раз."} {
		if !strings.Contains(strings.Join(fm.texts[before:], "\n"), want) {
			t.Fatalf("неизвестный код: нет %q:\n%s", want, fm.joined())
		}
	}
	if a.accessGranted(ctx, 1000000911) {
		t.Fatal("неизвестный код выдал Доступ")
	}
	// Истёк.
	expiredAt := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	createGift(t, fs, "expiredgift", expiredAt, nil)
	before = len(fm.texts)
	a.handleMessage(ctx, msgText(1000000912, "/start inv_expiredgift"))
	expired := strings.Join(fm.texts[before:], "\n")
	for _, want := range []string{"Срок активации истёк", "Забрать подарок можно было до " + formatGiftTestDeadline(expiredAt) + "."} {
		if !strings.Contains(expired, want) {
			t.Fatalf("истёк: нет %q:\n%s", want, expired)
		}
	}
	// Отозван.
	createGift(t, fs, "revokedgift", deadline, func(inv *model.Invite) { inv.Revoked = true })
	before = len(fm.texts)
	a.handleMessage(ctx, msgText(1000000913, "/start inv_revokedgift"))
	for _, want := range []string{"Подарок отозван", "Эта ссылка больше не действует. Свяжитесь с тем, кто отправил подарок."} {
		if !strings.Contains(strings.Join(fm.texts[before:], "\n"), want) {
			t.Fatalf("отозван: нет %q:\n%s", want, fm.joined())
		}
	}
	// Уже забрали.
	createGift(t, fs, "claimedgift", deadline, func(inv *model.Invite) { inv.Used = 1 })
	before = len(fm.texts)
	a.handleMessage(ctx, msgText(1000000914, "/start inv_claimedgift"))
	for _, want := range []string{"Подарок уже активирован", "Второй раз забрать его нельзя. Если это были вы, откройте подписку в том же аккаунте."} {
		if !strings.Contains(strings.Join(fm.texts[before:], "\n"), want) {
			t.Fatalf("уже забрали: нет %q:\n%s", want, fm.joined())
		}
	}
	for _, id := range []int64{1000000912, 1000000913, 1000000914} {
		if a.accessGranted(ctx, id) {
			t.Fatalf("нерабочий подарок выдал Доступ %d", id)
		}
	}
}

func TestGiftOpen_OldHandlersDoNotSpendOrGrant(t *testing.T) {
	a, fm, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	deadline := time.Now().UTC().Add(24 * time.Hour)
	createGift(t, fs, "giftoldhandlers", deadline, nil)

	// MiniStart (старт мини-аппа/кабинета) не тратит и не выдаёт Доступ.
	a.MiniStart(ctx, 1000000920, "inv_giftoldhandlers", "", "", false)
	if inv, _ := fs.GetInvite(ctx, "giftoldhandlers"); inv == nil || inv.Used != 0 {
		t.Fatalf("MiniStart потратил подарок: %+v", inv)
	}
	if a.accessGranted(ctx, 1000000920) {
		t.Fatal("MiniStart выдал Доступ по подарку")
	}
	if u := fs.users[1000000920]; u != nil && u.Whitelisted {
		t.Fatalf("MiniStart выдал Доступ: %+v", u)
	}

	// Регистрация кабинета по почте с подарком заводит ограниченный вход к
	// подарку, но не тратит подарок и не открывает Доступ.
	if _, err := a.CabinetEmailRegister(ctx, "gift@example.com", "password1", "inv_giftoldhandlers"); err != nil {
		t.Fatalf("регистрация по подарку обязана заводить аккаунт: %v", err)
	}
	if inv, _ := fs.GetInvite(ctx, "giftoldhandlers"); inv == nil || inv.Used != 0 {
		t.Fatalf("CabinetEmailRegister потратил подарок: %+v", inv)
	}
	if wu, _ := fs.GetWebUserByEmail(ctx, "gift@example.com"); wu == nil {
		t.Fatal("аккаунт по почте с подарком не заведён")
	} else {
		if !a.MiniAccessDenied(ctx, wu.TgID) || a.CabinetGate(ctx, wu.TgID, true) == nil {
			t.Fatalf("почтовый аккаунт с подарком получил Доступ: %+v", wu)
		}
		if !a.GiftEntryAllowed(ctx, wu.TgID) {
			t.Fatalf("ограниченный путь к подарку закрыт: %+v", wu)
		}
	}

	// В открытом режиме старый markOpenInvite тоже не должен писать приход.
	a.setAccessMode(ctx, model.AccessPublic, false)
	a.handleMessage(ctx, msgText(1000000921, "/start inv_giftoldhandlers"))
	a.markOpenInvite(ctx, 1000000922, "giftoldhandlers")
	if inv, _ := fs.GetInvite(ctx, "giftoldhandlers"); inv == nil || inv.Used != 0 {
		t.Fatalf("открытый режим потратил подарок: %+v", inv)
	}
	if _, n, _ := fs.InviteUses(ctx, "giftoldhandlers", 0, 0); n != 0 {
		t.Fatalf("старый обработчик записал приход по подарку: %d", n)
	}
	if a.accessGranted(ctx, 1000000921) || a.accessGranted(ctx, 1000000922) {
		t.Fatal("открытый режим выдал Доступ по подарку")
	}
	if strings.Contains(logs.String(), "giftoldhandlers") {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
	_ = fm
}

func TestGiftPreview_SafeStatesAndNoMutation(t *testing.T) {
	a, _, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	createGift(t, fs, "previewgift", deadline, nil)

	dto := a.GiftPreview(ctx, " PREVIEWGIFT ")
	if dto.State != model.GiftStatusAvailable || dto.Deadline != "14 января 2027, 18:00 МСК" || dto.Invite {
		t.Fatalf("доступный подарок: %+v", dto)
	}
	if inv, _ := fs.GetInvite(ctx, "previewgift"); inv == nil || inv.Used != 0 || inv.GiftState != model.GiftStateAvailable {
		t.Fatalf("предпросмотр изменил подарок: %+v", inv)
	}
	if a.accessGranted(ctx, 1000000930) {
		t.Fatal("предпросмотр выдал Доступ")
	}
	if dto := a.GiftPreview(ctx, ""); dto.State != model.GiftStatusNoCode {
		t.Fatalf("пустой код: %+v", dto)
	}
	if dto := a.GiftPreview(ctx, "nosuch"); dto.State != model.GiftStatusInvalid {
		t.Fatalf("неизвестный код: %+v", dto)
	}
	if dto := a.GiftPreview(ctx, strings.Repeat("x", 65)); dto.State != model.GiftStatusInvalid {
		t.Fatalf("слишком длинный код: %+v", dto)
	}
	if err := fs.CreateInvite(ctx, &model.Invite{Code: "normalinv", MaxUses: 1}); err != nil {
		t.Fatal(err)
	}
	if dto := a.GiftPreview(ctx, "normalinv"); !dto.Invite || dto.State != "" {
		t.Fatalf("обычное приглашение: %+v", dto)
	}
	createGift(t, fs, "expiredpreview", time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), nil)
	if dto := a.GiftPreview(ctx, "expiredpreview"); dto.State != model.GiftStatusExpired ||
		dto.Deadline != "1 декабря 2026, 18:00 МСК" {
		t.Fatalf("истёкший подарок: %+v", dto)
	}
	createGift(t, fs, "revokedpreview", deadline, func(inv *model.Invite) { inv.Revoked = true })
	if dto := a.GiftPreview(ctx, "revokedpreview"); dto.State != model.GiftStatusRevoked {
		t.Fatalf("отозванный подарок: %+v", dto)
	}
	createGift(t, fs, "activatedpreview", deadline, func(inv *model.Invite) {
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = 1000000931
		inv.GiftActivatedAt = time.Now().UTC().Format(time.RFC3339)
	})
	if dto := a.GiftPreview(ctx, "activatedpreview"); dto.State != model.GiftStatusActivated {
		t.Fatalf("активированный подарок: %+v", dto)
	}
	if strings.Contains(logs.String(), "previewgift") || strings.Contains(logs.String(), "PREVIEWGIFT") {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

func containsString(list []string, want string) bool {
	for _, x := range list {
		if x == want {
			return true
		}
	}
	return false
}

func formatGiftTestDeadline(t time.Time) string {
	months := [...]string{"января", "февраля", "марта", "апреля", "мая", "июня",
		"июля", "августа", "сентября", "октября", "ноября", "декабря"}
	t = t.In(time.FixedZone("MSK", 3*60*60))
	return t.Format("2 ") + months[t.Month()-1] + t.Format(" 2006, 15:04 МСК")
}
