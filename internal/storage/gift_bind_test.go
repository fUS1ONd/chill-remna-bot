package storage

import (
	"context"
	"testing"

	"remnabot/internal/model"
)

// При привязке Telegram подарок, попытка его активации и связи аккаунтов
// переезжают на новый идентификатор: история подарка, запреты и повтор
// ссылки должны видеть получателя и со старого, и с нового номера.
func TestMoveAccountMovesGiftHistory(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		const from, to = int64(-930001), int64(930001)
		const code = "move-gift-history"
		if err := st.UpsertUser(ctx, from); err != nil {
			t.Fatal(err)
		}
		if err := st.SetWhitelisted(ctx, from, true); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateWebUser(ctx, &model.WebUser{
			TgID: from, Email: "move-gift@example.com", PassHash: "x",
			CreatedAt: "2026-12-15T15:00:00Z", VerifiedAt: "2026-12-15T15:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: code, MaxUses: 1, ExpiresAt: "2027-01-14T15:00:00Z",
			CreatedAt: "2026-12-15T15:00:00Z", Grant: model.InviteGrantGift,
			GiftState: model.GiftStateAvailable,
		}); err != nil {
			t.Fatal(err)
		}
		now := gaTime(t, "2026-12-15T15:00:00Z")
		if res, err := st.ReserveGiftAttempt(ctx, code, from, now, "2027-01-14T15:00:00Z"); err != nil ||
			res.Status != GiftReserveOK {
			t.Fatalf("резервирование до переноса: %+v err=%v", res, err)
		}
		if _, err := st.CompleteGiftActivation(ctx, code, from,
			"2026-12-15T15:00:00Z", "2027-01-14T15:00:00Z"); err != nil {
			t.Fatalf("активация до переноса: %v", err)
		}

		if err := st.MoveAccount(ctx, from, to); err != nil {
			t.Fatalf("перенос: %v", err)
		}
		inv, err := st.GetInvite(ctx, code)
		if err != nil || inv == nil || inv.GiftRecipient != to ||
			inv.GiftState != model.GiftStateActivated || inv.GiftActivatedAt == "" {
			t.Fatalf("подарок после переноса: %+v err=%v", inv, err)
		}
		att, err := st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.TelegramID != to ||
			att.State != model.GiftAttemptActivated || att.PlannedExpire != "2027-01-14T15:00:00Z" {
			t.Fatalf("попытка после переноса: %+v err=%v", att, err)
		}
		for _, id := range []int64{to, from} {
			h, err := st.GiftHistory(ctx, id)
			if err != nil || !h.GiftUsed || !h.Subscribed || !h.TrialUsed {
				t.Fatalf("история %d после переноса: %+v err=%v", id, h, err)
			}
			hasTo, hasFrom := false, false
			for _, linked := range h.IDs {
				if linked == to {
					hasTo = true
				}
				if linked == from {
					hasFrom = true
				}
			}
			if !hasTo || !hasFrom {
				t.Fatalf("связь аккаунтов %d потеряна: %v", id, h.IDs)
			}
		}
		if locked, err := st.InviteGiftHold(ctx, to); err != nil || !locked {
			t.Fatalf("запрет приглашений после переноса: locked=%v err=%v", locked, err)
		}
	})
}
