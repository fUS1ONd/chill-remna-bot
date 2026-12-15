package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
)

// inviteRightsPurchaseApp — приложение со стендом панели и ценами для
// настоящей покупки с баланса и внешней оплаты.
func inviteRightsPurchaseApp(t *testing.T) (*App, *fakeMsg, *fakeStore) {
	t.Helper()
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/by-telegram-id/") {
			_, _ = w.Write([]byte(`{"response":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{"uuid":"u1","subscriptionUrl":"https://sub/x","expireAt":"2030-06-01T00:00:00Z"}}`))
	}))
	t.Cleanup(panel.Close)
	a, fm, fs := uinvApp(t)
	a.botCfg.Pricing = model.Pricing{Currency: "₽", Base: map[int]string{1: "150"}}
	a.botCfg.NormalizePricing()
	a.panel = remnawave.New(model.PanelConfig{Mode: model.ModeRemote, BaseURL: panel.URL, APIToken: "t"})
	return a, fm, fs
}

// Настоящее пополнение баланса не снимает ограничение, а покупка подписки с
// этого баланса снимает.
func TestInviteRights_RealTopUpAndBalancePurchase(t *testing.T) {
	a, _, fs := inviteRightsPurchaseApp(t)
	ctx := context.Background()
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedOldInvite(t, fs, "old1", uinvAuthor)

	if err := a.finalizeTopUp(ctx, uinvAuthor, 15000, model.PayMethodYooKassa, "150 ₽", "topup-lock-1"); err != nil {
		t.Fatal(err)
	}
	if u, _ := fs.GetUser(ctx, uinvAuthor); u == nil || u.Balance != 15000 {
		t.Fatalf("пополнение не зачислено: %+v", u)
	}
	if got := miniInvitesJSON(t, a.MiniInvites(ctx, uinvAuthor))["locked"]; got != true {
		t.Fatalf("пополнение баланса открыло создание приглашений: %v", got)
	}
	if d := a.MiniInviteCreate(ctx, uinvAuthor); d.OK {
		t.Fatalf("создание прошло после пополнения: %+v", d)
	}

	a.onBuyPlan(ctx, uinvAuthor, "1")
	a.payFromBalance(ctx, uinvAuthor)
	if u, _ := fs.GetUser(ctx, uinvAuthor); u == nil || u.Balance != 0 {
		t.Fatalf("цена подписки не списана с баланса: %+v", u)
	}
	if got := miniInvitesJSON(t, a.MiniInvites(ctx, uinvAuthor))["locked"]; got == true {
		t.Fatalf("покупка подписки с баланса не открыла создание: %v", got)
	}
	if d := a.MiniInviteCreate(ctx, uinvAuthor); !d.OK {
		t.Fatalf("создание после покупки с баланса: %+v", d)
	}
}

// Внешняя успешная покупка подписки (вебхук ЮKassa) снимает ограничение.
// Отменённая оплата — не снимает.
func TestInviteRights_ExternalPurchaseWebhook(t *testing.T) {
	ctx := context.Background()
	a, _, fs := inviteRightsPurchaseApp(t)
	a.botCfg.YooKassa = model.YooKassaConfig{Enabled: true, ShopID: "shop", SecretKey: "sec"}
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedOldInvite(t, fs, "old1", uinvAuthor)

	// Отменённый платёж: вебхук обработан, но покупки нет и запрет остаётся.
	defer mockYooKassa(t, map[string]any{
		"id": "pay_lock_cancel", "status": "canceled", "paid": false,
		"amount":   map[string]string{"value": "150.00", "currency": "RUB"},
		"metadata": map[string]string{"telegram_id": "1000000501", "months": "1"},
	})()
	canceled, _ := json.Marshal(map[string]any{
		"event":  "payment.canceled",
		"object": map[string]any{"id": "pay_lock_cancel", "paid": false, "status": "canceled"},
	})
	if handled, err := a.HandleYooKassaWebhook(ctx, canceled); err != nil || !handled {
		t.Fatalf("отмена: handled=%v err=%v", handled, err)
	}
	if got := miniInvitesJSON(t, a.MiniInvites(ctx, uinvAuthor))["locked"]; got != true {
		t.Fatalf("отмена оплаты открыла создание: %v", got)
	}

	// Успешный платёж: подтверждение через API, выдача и снятие запрета.
	okMock := mockYooKassa(t, map[string]any{
		"id": "pay_lock_ok", "status": "succeeded", "paid": true,
		"amount":   map[string]string{"value": "150.00", "currency": "RUB"},
		"metadata": map[string]string{"telegram_id": "1000000501", "months": "1"},
	})
	defer okMock()
	body, _ := json.Marshal(map[string]any{
		"event": "payment.succeeded",
		"object": map[string]any{
			"id": "pay_lock_ok", "paid": true, "status": "succeeded",
			"metadata": map[string]string{"telegram_id": "1000000501", "months": "1"},
		},
	})
	if handled, err := a.HandleYooKassaWebhook(ctx, body); err != nil || !handled {
		t.Fatalf("успешная оплата: handled=%v err=%v", handled, err)
	}
	if got := miniInvitesJSON(t, a.MiniInvites(ctx, uinvAuthor))["locked"]; got == true {
		t.Fatalf("внешняя успешная покупка не открыла создание: %v", got)
	}
	if d := a.MiniInviteCreate(ctx, uinvAuthor); !d.OK {
		t.Fatalf("создание после внешней покупки: %+v", d)
	}
}

type inviteHoldErrStore struct {
	*fakeStore
	err error
}

func (s *inviteHoldErrStore) InviteGiftHold(context.Context, int64) (bool, error) {
	return false, s.err
}

// Недоступность источника для проверки ограничения не трактуется как
// «ограничения нет»: создание отклоняется с технической ошибкой.
func TestInviteRights_LockCheckErrorRefusesCreation(t *testing.T) {
	a, fm, fs := uinvApp(t)
	ctx := context.Background()
	seedActivatedGift(t, fs, uinvAuthor, time.Now().UTC().Add(-time.Hour))
	seedOldInvite(t, fs, "old1", uinvAuthor)
	broken := &inviteHoldErrStore{fakeStore: fs, err: errors.New("db down")}
	a.store = broken

	if d := a.MiniInvites(ctx, uinvAuthor); d.Allowed || d.Error == "" {
		t.Fatalf("экран мини-аппа при сбое проверки: %+v", d)
	}
	if d := a.MiniInviteCreate(ctx, uinvAuthor); d.OK || d.Error == "" {
		t.Fatalf("создание из мини-аппа при сбое проверки: %+v", d)
	}
	if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != 1 {
		t.Fatalf("при сбое проверки создано приглашение: %d", n)
	}
	a.handleCallback(ctx, cb(uinvAuthor, "uinv:new"))
	if !strings.Contains(fm.last(), "техническая ошибка") {
		t.Fatalf("старая кнопка при сбое проверки не показала ошибку:\n%s", fm.last())
	}
	if n := len(activeInvitesOf(t, fs, uinvAuthor)); n != 1 {
		t.Fatalf("старая кнопка при сбое проверки создала приглашение: %d", n)
	}
	a.handleCallback(ctx, cb(uinvAuthor, "menu:uinv"))
	if !strings.Contains(fm.last(), "техническая ошибка") {
		t.Fatalf("экран приглашений при сбое проверки не показал ошибку:\n%s", fm.last())
	}
}
