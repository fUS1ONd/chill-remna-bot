package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remnabot/internal/model"
)

// Сценарная проверка тикета 10 по одобренному образцу
// mockups/05-06-08-10-11.html: приглашения получателя подарка до первой
// успешной покупки подписки, старые ссылки, старая кнопка и открытие после
// оплаты.

const giftInviteLockText = "Чтобы приглашать друзей, купите подписку. Можно оплатить с баланса."

func seedActivatedGift(t *testing.T, fs *fakeStore, tgID int64, activatedAt time.Time) {
	t.Helper()
	if err := fs.CreateInvite(context.Background(), &model.Invite{
		Code:            "gift_of_" + fmt.Sprint(tgID),
		MaxUses:         1,
		ExpiresAt:       activatedAt.Add(30 * 24 * time.Hour).Format(time.RFC3339),
		CreatedAt:       activatedAt.Format(time.RFC3339),
		Grant:           model.InviteGrantGift,
		GiftState:       model.GiftStateActivated,
		GiftRecipient:   tgID,
		GiftActivatedAt: activatedAt.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
}

func seedOldInvite(t *testing.T, fs *fakeStore, code string, author int64) {
	t.Helper()
	if err := fs.CreateInvite(context.Background(), &model.Invite{
		Code:      code,
		MaxUses:   1,
		CreatedBy: author,
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
}

func seedGiftLockPurchase(t *testing.T, fs *fakeStore, tgID int64, p model.Payment) {
	t.Helper()
	p.TelegramID = tgID
	if p.ExtID == "" {
		p.ExtID = fmt.Sprintf("gift-lock-%d-%d", tgID, time.Now().UnixNano())
	}
	if err := fs.AddPayment(context.Background(), &p); err != nil {
		t.Fatal(err)
	}
}

func inviteLockKeyboardTexts(fm *fakeMsg) (labels []string, callbacks []string) {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.Text != "" {
				labels = append(labels, b.Text)
			}
			if b.CallbackData != "" {
				callbacks = append(callbacks, b.CallbackData)
			}
		}
	}
	return labels, callbacks
}

func hasLabel(list []string, want string) bool {
	for _, v := range list {
		if strings.Contains(v, want) {
			return true
		}
	}
	return false
}

func miniInvitesJSON(t *testing.T, d any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func inviteRightsWebApp(t *testing.T) (*App, *fakeMsg, *fakeStore) {
	t.Helper()
	a, fm, fs := uinvApp(t)
	a.cfg.BotToken = "123456:TESTTOKEN"
	a.botCfg.NormalizeCabinet()
	a.botCfg.Cabinet.Enabled = true
	a.botCfg.MiniApp.Enabled = true
	a.botCfg.Webhook.PublicBaseURL = "https://vpn.example"
	return a, fm, fs
}

// Telegram: до покупки экран приглашений закрыт для создания, но старые
// приглашения видны и отзываются; пустое состояние и старая кнопка совпадают
// с образцом; после покупки создание возвращается.
func TestInviteRights_GiftMockupTelegram(t *testing.T) {
	a, fm, fs := uinvApp(t)
	ctx := context.Background()
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedOldInvite(t, fs, "old1", uinvAuthor)

	a.handleCallback(ctx, cb(uinvAuthor, "menu:uinv"))
	screen := fm.last()
	for _, want := range []string{"Приглашения", giftInviteLockText, "inv_old1"} {
		if !strings.Contains(screen, want) {
			t.Fatalf("экран старых ссылок без %q:\n%s", want, screen)
		}
	}
	labels, callbacks := inviteLockKeyboardTexts(fm)
	if !hasLabel(labels, "Выбрать тариф") || !hasLabel(callbacks, "menu:buy") {
		t.Fatalf("нет кнопки «Выбрать тариф»: labels=%v callbacks=%v", labels, callbacks)
	}
	if !hasLabel(callbacks, "uinv:revoke:old1") {
		t.Fatalf("нет кнопки отзыва старого приглашения: %v", callbacks)
	}
	if hasLabel(labels, "Создать приглашение") || hasLabel(callbacks, "uinv:new") {
		t.Fatalf("создание приглашения доступно до покупки: labels=%v callbacks=%v", labels, callbacks)
	}

	// Старая кнопка «создать» из прежнего сообщения: отказ по образцу.
	before := len(activeInvitesOf(t, fs, uinvAuthor))
	a.handleCallback(ctx, cb(uinvAuthor, "uinv:new"))
	refusal := fm.last()
	for _, want := range []string{"Приглашение не создано", giftInviteLockText} {
		if !strings.Contains(refusal, want) {
			t.Fatalf("отказ старой кнопки без %q:\n%s", want, refusal)
		}
	}
	labels, callbacks = inviteLockKeyboardTexts(fm)
	if !hasLabel(labels, "Мои приглашения") || !hasLabel(callbacks, "uinv") {
		t.Fatalf("нет кнопки «Мои приглашения»: labels=%v callbacks=%v", labels, callbacks)
	}
	if !hasLabel(labels, "Выбрать тариф") || !hasLabel(callbacks, "menu:buy") {
		t.Fatalf("нет кнопки «Выбрать тариф» в отказе: labels=%v callbacks=%v", labels, callbacks)
	}
	if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != before {
		t.Fatalf("старая кнопка создала приглашение: было %d, стало %d", before, n)
	}
	// «Мои приглашения» возвращает список.
	a.handleCallback(ctx, cb(uinvAuthor, "uinv"))
	if !strings.Contains(fm.last(), "inv_old1") || !strings.Contains(fm.last(), giftInviteLockText) {
		t.Fatalf("возврат к списку приглашений:\n%s", fm.last())
	}

	// Отзыв старого приглашения работает под запретом создания, и пустой
	// список показывает своё состояние образца.
	a.handleCallback(ctx, cb(uinvAuthor, "uinv:revoke:old1"))
	empty := fm.last()
	for _, want := range []string{"Приглашений пока нет", giftInviteLockText} {
		if !strings.Contains(empty, want) {
			t.Fatalf("пустой экран без %q:\n%s", want, empty)
		}
	}
	if inv, _ := fs.GetInvite(ctx, "old1"); inv == nil || !inv.Revoked {
		t.Fatalf("старое приглашение не отозвано: %+v", inv)
	}
	labels, callbacks = inviteLockKeyboardTexts(fm)
	if !hasLabel(labels, "Выбрать тариф") || hasLabel(labels, "Создать приглашение") {
		t.Fatalf("пустой экран до покупки: labels=%v callbacks=%v", labels, callbacks)
	}

	// Покупка подписки снимает только ограничение акции.
	seedGiftLockPurchase(t, fs, uinvAuthor, model.Payment{
		Method: model.PayMethodBalance, Months: 1, Amount: "150 ₽", Status: model.PaymentPaid,
	})
	a.handleCallback(ctx, cb(uinvAuthor, "menu:uinv"))
	afterBuy := fm.last()
	if !strings.Contains(afterBuy, "Создать приглашение") && !strings.Contains(afterBuy, "Пригласить друга") {
		t.Fatalf("после покупки экран не вернул создание:\n%s", afterBuy)
	}
	labels, callbacks = inviteLockKeyboardTexts(fm)
	if !hasLabel(labels, "Создать приглашение") || !hasLabel(callbacks, "uinv:new") {
		t.Fatalf("после покупки нет кнопки создания: labels=%v callbacks=%v", labels, callbacks)
	}
	if strings.Contains(afterBuy, giftInviteLockText) {
		t.Fatalf("после покупки осталось объяснение запрета:\n%s", afterBuy)
	}
}

// Уже созданные ссылки работают до своего срока, даже пока автору закрыто
// создание новых.
func TestInviteRights_GiftOldInviteStaysValid(t *testing.T) {
	a, _, fs := uinvApp(t)
	ctx := context.Background()
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-48*time.Hour))
	seedOldInvite(t, fs, "oldfriend", uinvAuthor)

	a.handleMessage(ctx, startMsg(uinvFriend, "Друг", "inv_oldfriend"))
	u, _ := fs.GetUser(ctx, uinvFriend)
	if u == nil || !u.Whitelisted {
		t.Fatalf("старое приглашение не открыло Доступ: %+v", u)
	}
	if inviteUsed(t, fs, "oldfriend") != 1 {
		t.Fatal("старое приглашение не списалось")
	}
}

// Покупка идёт по связанным аккаунтам: подарок на связанном кабинете, оплата
// на основном (и наоборот) — создание закрыто до любой успешной оплаты.
func TestInviteRights_GiftLinkedAccounts(t *testing.T) {
	ctx := context.Background()
	const (
		linkedGift = int64(-910001)
		linkedPay  = int64(-910002)
	)
	for _, tc := range []struct {
		name    string
		uid     int64
		link    int64
		giftOn  int64
		payOn   int64
		locked0 bool
	}{
		{"подарок на связанном, оплата на основном", uinvAuthor, linkedGift, linkedGift, uinvAuthor, true},
		{"подарок на основном, оплата на связанном", uinvAuthor, linkedPay, uinvAuthor, linkedPay, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, fs := uinvApp(t)
			_ = fs.CreateWebUser(ctx, &model.WebUser{
				TgID:       tc.link,
				Email:      fmt.Sprintf("link%d@example.com", tc.link),
				PassHash:   "x",
				CreatedAt:  "2026-01-01T00:00:00Z",
				VerifiedAt: "2026-01-01T00:00:00Z",
				PrevTgID:   tc.uid,
			})
			seedActivatedGift(t, fs, tc.giftOn, time.Now().UTC().Add(-time.Hour))

			d := a.MiniInvites(ctx, tc.uid)
			if locked := miniInvitesJSON(t, d)["locked"]; tc.locked0 && locked != true {
				t.Fatalf("до оплаты создание не закрыто: %v", miniInvitesJSON(t, d))
			}
			seedGiftLockPurchase(t, fs, tc.payOn, model.Payment{
				Method: model.PayMethodYooKassa, Months: 1, Amount: "150 ₽", Status: model.PaymentPaid,
			})
			if got := miniInvitesJSON(t, a.MiniInvites(ctx, tc.uid))["locked"]; got == true {
				t.Fatalf("оплата связанного аккаунта не открыла создание: %v", got)
			}
		})
	}
}

// Пополнение, отмена/ошибка, возврат, бесплатная выдача и трафик-тариф не
// открывают создание; успешная покупка подписки (внешняя или с баланса)
// открывает. Истёкший подарок не снимает запрет.
func TestInviteRights_GiftOnlyPaidSubscriptionUnlocks(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		pay   *model.Payment
		after bool // true — оплата должна открыть создание
	}{
		{"пополнение баланса", &model.Payment{Method: model.PayMethodYooKassa, Months: 0, Status: model.PaymentPaid, Comment: "topup"}, false},
		{"отменённая оплата", &model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentRejected}, false},
		{"возвращённая оплата", &model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentRefunded}, false},
		{"бесплатная выдача", &model.Payment{Method: model.PayMethodGrant, Months: 1, Status: model.PaymentPaid}, false},
		{"трафик-тариф", &model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid,
			Snapshot: &model.PlanSnapshot{Kind: model.PlanKindTraffic}}, false},
		{"внешняя покупка подписки", &model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid}, true},
		{"покупка подписки с баланса", &model.Payment{Method: model.PayMethodBalance, Months: 1, Status: model.PaymentPaid}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fm, fs := uinvApp(t)
			// Подарок уже истёк: запрет до покупки всё равно действует.
			seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-90*24*time.Hour))
			seedOldInvite(t, fs, "old1", uinvAuthor)
			if tc.pay != nil {
				seedGiftLockPurchase(t, fs, uinvAuthor, *tc.pay)
			}

			a.handleCallback(ctx, cb(uinvAuthor, "uinv:new"))
			labels, _ := inviteLockKeyboardTexts(fm)
			created := hasLabel(labels, "Создать приглашение")
			if created != tc.after {
				t.Fatalf("создание после %q: %v (ждали %v), экран:\n%s", tc.name, created, tc.after, fm.last())
			}
			if tc.after {
				if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != 2 {
					t.Fatalf("после оплаты активных приглашений %d, ждали 2", n)
				}
			} else {
				if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != 1 {
					t.Fatalf("без оплаты активных приглашений %d, ждали 1 (старое)", n)
				}
				if !strings.Contains(fm.last(), giftInviteLockText) {
					t.Fatalf("нет объяснения запрета:\n%s", fm.last())
				}
			}
		})
	}
}

// Мини-апп и кабинет: экран отдаёт запрет и старые приглашения, старая кнопка
// и прямой HTTP-запрос не создают приглашение, отзыв работает, а после
// покупки создание возвращается.
func TestInviteRights_GiftMiniAppAndHTTP(t *testing.T) {
	a, _, fs := inviteRightsWebApp(t)
	ctx := context.Background()
	author := uinvAuthor
	seedActivatedGift(t, fs, author, time.Now().UTC().Add(-time.Hour))
	seedOldInvite(t, fs, "old1", author)

	d := a.MiniInvites(ctx, author)
	obj := miniInvitesJSON(t, d)
	if d.Allowed != true || len(d.Invites) != 1 || d.Active != 1 {
		t.Fatalf("экран приглашений до покупки: %+v", d)
	}
	if obj["locked"] != true || obj["lock_message"] != giftInviteLockText {
		t.Fatalf("запрет не отдан экрану: %v", obj)
	}

	refused := a.MiniInviteCreate(ctx, author)
	refObj := miniInvitesJSON(t, refused)
	if refused.OK || refused.Error != giftInviteLockText || refObj["locked"] != true || refObj["not_created"] != true {
		t.Fatalf("создание до покупки: %+v (%v)", refused, refObj)
	}
	if n := len(activeInvitesOf(t, fs, author)); n != 1 {
		t.Fatalf("прямое создание из мини-аппа создало приглашение: %d", n)
	}

	revoked := a.MiniInviteRevoke(ctx, author, "old1")
	if !revoked.OK || len(revoked.Invites) != 0 || revoked.Active != 0 {
		t.Fatalf("отзыв старого приглашения под запретом: %+v", revoked)
	}
	if inv, _ := fs.GetInvite(ctx, "old1"); inv == nil || !inv.Revoked {
		t.Fatalf("старое приглашение не отозвано: %+v", inv)
	}

	// Те же проверки прямым HTTP-запросом кабинета: список, старая кнопка
	// создания, отзыв и восстановление после покупки.
	hash, err := bcrypt.GenerateFromPassword([]byte("password1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.CreateWebUser(ctx, &model.WebUser{
		TgID: author, Email: "inviterights@example.com", PassHash: string(hash),
		CreatedAt: "2026-01-01T00:00:00Z", VerifiedAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	seedOldInvite(t, fs, "old2", author)
	base := startGiftWebServer(t, a, a.log)
	_, login := giftHTTPJSON(t, "POST", base+"/api/cabinet/auth/login", "",
		`{"email":"inviterights@example.com","password":"password1"}`, 200)
	token, _ := login["token"].(string)
	if token == "" {
		t.Fatalf("вход в кабинет не дал пропуск: %v", login)
	}

	_, list := giftHTTPJSON(t, "GET", base+"/api/miniapp/invites", token, "", 200)
	if list["allowed"] != true || list["locked"] != true || list["lock_message"] != giftInviteLockText {
		t.Fatalf("HTTP-экран приглашений: %v", list)
	}
	if invs, _ := list["invites"].([]any); len(invs) != 1 {
		t.Fatalf("HTTP-экран потерял старое приглашение: %v", list)
	}

	_, stale := giftHTTPJSON(t, "POST", base+"/api/miniapp/invites/new", token, `{}`, 200)
	if stale["ok"] == true || stale["locked"] != true || stale["not_created"] != true {
		t.Fatalf("HTTP старая кнопка создания: %v", stale)
	}
	if n := len(activeInvitesOf(t, fs, author)); n != 1 {
		t.Fatalf("HTTP-запрос создал приглашение до покупки: %d", n)
	}

	_, rev := giftHTTPJSON(t, "POST", base+"/api/miniapp/invites/revoke", token,
		`{"code":"old2"}`, 200)
	if rev["ok"] != true {
		t.Fatalf("HTTP-отзыв старого приглашения: %v", rev)
	}

	seedGiftLockPurchase(t, fs, author, model.Payment{
		Method: model.PayMethodYooKassa, Months: 1, Amount: "150 ₽", Status: model.PaymentPaid,
	})
	_, after := giftHTTPJSON(t, "GET", base+"/api/miniapp/invites", token, "", 200)
	if after["locked"] == true {
		t.Fatalf("HTTP-экран остался под запретом после покупки: %v", after)
	}
	_, created := giftHTTPJSON(t, "POST", base+"/api/miniapp/invites/new", token, `{}`, 200)
	if created["ok"] != true {
		t.Fatalf("HTTP-создание после покупки: %v", created)
	}
	if n := len(activeInvitesOf(t, fs, author)); n != 1 {
		t.Fatalf("после покупки активных приглашений %d, ждали 1", n)
	}
}

// После покупки действуют обычные правила: переключатель, блокировка, 20
// активных и 50 за сутки, а у пользователя без подарка всё как прежде.
func TestInviteRights_GiftNormalRulesAfterPurchase(t *testing.T) {
	a, fm, fs := uinvApp(t)
	ctx := context.Background()
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedGiftLockPurchase(t, fs, uinvAuthor, model.Payment{
		Method: model.PayMethodYooKassa, Months: 1, Amount: "150 ₽", Status: model.PaymentPaid,
	})
	for i := 0; i < 20; i++ {
		seedOldInvite(t, fs, "many"+itoa(i), uinvAuthor)
	}
	before := len(activeInvitesOf(t, fs, uinvAuthor))
	a.handleCallback(ctx, cb(uinvAuthor, "uinv:new"))
	if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != before {
		t.Fatalf("лимит 20 активных обойдён: было %d, стало %d", before, n)
	}
	if !strings.Contains(fm.last(), "20 активных") {
		t.Fatalf("нет отказа про лимит активных:\n%s", fm.last())
	}

	// Глобальный тумблер и блокировка по-прежнему важнее оплаты.
	a.botCfg.UserInvites = false
	if d := a.MiniInvites(ctx, uinvAuthor); d.Allowed {
		t.Fatalf("тумблер выключен, а экран разрешён: %+v", d)
	}
	a.botCfg.UserInvites = true
	_ = fs.SetBlocked(ctx, uinvAuthor, true)
	if d := a.MiniInvites(ctx, uinvAuthor); d.Allowed {
		t.Fatalf("заблокированный видит экран приглашений: %+v", d)
	}

	// Лимит 50 созданий за скользящие сутки после покупки тоже действует.
	lim, _, limStore := uinvApp(t)
	seedActivatedGift(t, limStore, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedGiftLockPurchase(t, limStore, uinvAuthor, model.Payment{
		Method: model.PayMethodYooKassa, Months: 1, Amount: "150 ₽", Status: model.PaymentPaid,
	})
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	for i := 0; i < 50; i++ {
		if err := limStore.CreateInvite(ctx, &model.Invite{
			Code: "day" + itoa(i), MaxUses: 1, CreatedBy: uinvAuthor, CreatedAt: recent, Revoked: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if d := lim.MiniInviteCreate(ctx, uinvAuthor); d.OK || !strings.Contains(d.Error, "50") {
		t.Fatalf("лимит 50 за сутки после покупки: %+v", d)
	}
	if list, _ := limStore.ListInvitesBy(ctx, uinvAuthor); len(list) != 50 {
		t.Fatalf("51-е приглашение за сутки создано: %d", len(list))
	}

	// Обычный пользователь без подарка не затронут.
	b, fm2, fs2 := uinvApp(t)
	b.handleCallback(ctx, cb(uinvAuthor, "uinv:new"))
	labels, callbacks := inviteLockKeyboardTexts(fm2)
	if !hasLabel(labels, "Создать приглашение") || !hasLabel(callbacks, "uinv:new") {
		t.Fatalf("обычный пользователь не может создавать: labels=%v", labels)
	}
	if n := len(activeInvitesOf(t, fs2, uinvAuthor)); n != 1 {
		t.Fatalf("обычный пользователь создал %d приглашений", n)
	}
}
