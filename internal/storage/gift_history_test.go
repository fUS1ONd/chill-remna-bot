package storage

import (
	"context"
	"testing"

	"remnabot/internal/model"
)

// GiftHistory собирает текущий и связанные идентификаторы, блокировки,
// триал, подписки, платежи и прошлые подарки в обеих СУБД.
func TestGiftHistoryStore(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()

		check := func(id int64, blocked, trial, sub, gift bool) GiftHistory {
			t.Helper()
			h, err := st.GiftHistory(ctx, id)
			if err != nil {
				t.Fatalf("GiftHistory(%d): %v", id, err)
			}
			if h.Blocked != blocked || h.TrialUsed != trial || h.Subscribed != sub || h.GiftUsed != gift {
				t.Fatalf("GiftHistory(%d) = %+v, ждали blocked=%v trial=%v sub=%v gift=%v",
					id, h, blocked, trial, sub, gift)
			}
			return h
		}

		// Новичок: только сам идентификатор, истории нет.
		if h := check(900001, false, false, false, false); len(h.IDs) != 1 || h.IDs[0] != 900001 {
			t.Fatalf("идентификаторы новичка: %v", h.IDs)
		}

		// Доступ без подписок не мешает.
		_ = st.UpsertUser(ctx, 900002)
		if err := st.SetWhitelisted(ctx, 900002, true); err != nil {
			t.Fatal(err)
		}
		check(900002, false, false, false, false)

		// Триал, истёкшая подписка, блокировка и веб-отказ.
		_ = st.UpsertUser(ctx, 900003)
		if err := st.SetTrialUsed(ctx, 900003, "2025-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		check(900003, false, true, false, false)

		_ = st.UpsertUser(ctx, 900004)
		if err := st.SetSubExpiry(ctx, 900004, "2025-01-01T00:00:00Z", "paid"); err != nil {
			t.Fatal(err)
		}
		check(900004, false, false, true, false)

		// Срок с видом «trial» — это прошлый триал, а не подписка.
		_ = st.UpsertUser(ctx, 900040)
		if err := st.SetSubExpiry(ctx, 900040, "2025-01-04T00:00:00Z", "trial"); err != nil {
			t.Fatal(err)
		}
		check(900040, false, true, false, false)

		_ = st.UpsertUser(ctx, 900005)
		if err := st.SetBlocked(ctx, 900005, true); err != nil {
			t.Fatal(err)
		}
		check(900005, true, false, false, false)

		_ = st.UpsertUser(ctx, 900006)
		if err := st.SetWebDenied(ctx, 900006, true); err != nil {
			t.Fatal(err)
		}
		check(900006, true, false, false, false)

		// Платежи: триал отдельно, подписка платная/возвращённая, отказные и
		// пополнения без месяцев историей подписки не считаются.
		if err := st.AddPayment(ctx, &model.Payment{
			TelegramID: 900007, Method: model.PayMethodTrial, Months: 0, Status: model.PaymentPaid,
		}); err != nil {
			t.Fatal(err)
		}
		check(900007, false, true, false, false)
		for i, status := range []string{model.PaymentPaid, model.PaymentRefunded} {
			id := int64(900008 + i)
			if err := st.AddPayment(ctx, &model.Payment{
				TelegramID: id, Method: model.PayMethodYooKassa, Months: 1, Status: status,
			}); err != nil {
				t.Fatal(err)
			}
			check(id, false, false, true, false)
		}
		if err := st.AddPayment(ctx, &model.Payment{
			TelegramID: 900010, Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentRejected,
		}); err != nil {
			t.Fatal(err)
		}
		check(900010, false, false, false, false)
		if err := st.AddPayment(ctx, &model.Payment{
			TelegramID: 900011, Method: model.PayMethodCryptoBot, Months: 0, Status: model.PaymentPaid,
		}); err != nil {
			t.Fatal(err)
		}
		check(900011, false, false, false, false)

		// Прошлый подарок в gift_invites.
		exp := "2027-01-14T15:00:00Z"
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "past-gift-history", MaxUses: 1, ExpiresAt: exp,
			Grant: model.InviteGrantGift, GiftState: model.GiftStateActivated,
			GiftRecipient: 900012, GiftActivatedAt: "2026-01-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		check(900012, false, false, false, true)

		// Связка Telegram ↔ web_users / перенесённый аккаунт: старый номер
		// остаётся в prev_tg_id и его история видна с обеих сторон.
		b := baseOf(t, st)
		link := func(root, prev int64, email string) {
			t.Helper()
			if err := st.CreateWebUser(ctx, &model.WebUser{
				TgID: root, Email: email, PassHash: "x",
				CreatedAt: "2026-01-01T00:00:00Z", VerifiedAt: "2026-01-01T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := b.db.ExecContext(ctx,
				"UPDATE web_users SET prev_tg_id = "+b.ph(1)+" WHERE tg_id = "+b.ph(2), prev, root); err != nil {
				t.Fatal(err)
			}
		}

		// Старый связанный аккаунт с триалом.
		link(900020, -900020, "link-trial@example.com")
		_ = st.UpsertUser(ctx, -900020)
		if err := st.SetTrialUsed(ctx, -900020, "2025-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if h := check(900020, false, true, false, false); len(h.IDs) != 2 {
			t.Fatalf("связанные идентификаторы с триалом: %v", h.IDs)
		}
		if h := check(-900020, false, true, false, false); len(h.IDs) != 2 {
			t.Fatalf("обратная связь по prev_tg_id: %v", h.IDs)
		}

		// История подписки на текущем номере видна со старого связанного.
		link(900021, -900021, "link-sub@example.com")
		if err := st.AddPayment(ctx, &model.Payment{
			TelegramID: 900021, Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid,
		}); err != nil {
			t.Fatal(err)
		}
		check(-900021, false, false, true, false)

		// Блокировка и подарок на связанном аккаунте тоже исключают.
		link(900022, -900022, "link-block@example.com")
		_ = st.UpsertUser(ctx, -900022)
		if err := st.SetWebDenied(ctx, -900022, true); err != nil {
			t.Fatal(err)
		}
		check(900022, true, false, false, false)

		link(900023, -900023, "link-gift@example.com")
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "past-gift-linked", MaxUses: 1, ExpiresAt: exp,
			Grant: model.InviteGrantGift, GiftState: model.GiftStateActivated,
			GiftRecipient: -900023, GiftActivatedAt: "2026-01-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		check(900023, false, false, false, true)

		// Чужая история без связи не влияет.
		_ = st.UpsertUser(ctx, 900031)
		_ = st.SetTrialUsed(ctx, 900031, "2025-01-01T00:00:00Z")
		_ = st.SetSubExpiry(ctx, 900031, "2025-01-01T00:00:00Z", "paid")
		check(900030, false, false, false, false)
	})
}
