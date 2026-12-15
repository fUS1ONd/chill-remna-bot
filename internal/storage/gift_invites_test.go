package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Подарочное приглашение хранит партию, номер, состояние, получателя и момент
// активации; обычное расходование его не трогает.
func TestGiftInvitesStore(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		exp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
		gift := &model.Invite{
			Code:       "gift1",
			MaxUses:    1,
			ExpiresAt:  exp,
			Grant:      model.InviteGrantGift,
			GiftBatch:  "batch-1",
			GiftNumber: 24,
		}
		if err := st.CreateInvite(ctx, gift); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetInvite(ctx, "gift1")
		if err != nil || got == nil {
			t.Fatalf("чтение подарка: %+v err=%v", got, err)
		}
		if !got.Gift() || got.GiftBatch != "batch-1" || got.GiftNumber != 24 ||
			got.GiftState != model.GiftStateAvailable || got.GiftRecipient != 0 || got.GiftActivatedAt != "" {
			t.Fatalf("поля подарка не сохранились: %+v", got)
		}
		if got.GiftStatus(time.Now().UTC()) != model.GiftStatusAvailable {
			t.Fatalf("состояние доступного подарка: %q", got.GiftStatus(time.Now().UTC()))
		}

		// Ни закрытый, ни открытый старый вход не расходует подарок.
		for _, open := range []bool{false, true} {
			ok, err := st.UseInvite(ctx, "gift1", 1000000001, open)
			if err != nil || ok {
				t.Fatalf("UseInvite(open=%v) по подарку: ok=%v err=%v", open, ok, err)
			}
		}
		if inv, _ := st.GetInvite(ctx, "gift1"); inv == nil || inv.Used != 0 {
			t.Fatalf("подарок потрачен: %+v", inv)
		}
		if _, n, _ := st.InviteUses(ctx, "gift1", 0, 0); n != 0 {
			t.Fatalf("по подарку записан приход: %d", n)
		}

		list, err := st.ListInvites(ctx)
		if err != nil || len(list) != 1 || list[0].GiftBatch != "batch-1" || list[0].GiftNumber != 24 {
			t.Fatalf("список приглашений: %+v err=%v", list, err)
		}

		// Обычные списки и операции отзыва/удаления приглашений не видят и не
		// трогают подарки: для отзыва подарка используется только RevokeGift.
		if byOwner, err := st.ListInvitesBy(ctx, 0); err != nil || len(byOwner) != 0 {
			t.Fatalf("ListInvitesBy(0) вернул подарок: %+v err=%v", byOwner, err)
		}
		if err := st.RevokeInvite(ctx, "gift1"); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "gift1"); inv == nil || inv.GiftStatus(time.Now().UTC()) != model.GiftStatusAvailable {
			t.Fatalf("RevokeInvite не должен отзывать подарок: %+v", inv)
		}
		if err := st.DeleteInvite(ctx, "gift1"); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "gift1"); inv == nil || inv.GiftNumber != 24 {
			t.Fatalf("DeleteInvite не должен удалять подарок: %+v", inv)
		}

		// Отзыв подарка через RevokeGift и активация отражаются состоянием; просрочка — по сроку.
		if ok, err := st.RevokeGift(ctx, "gift1"); err != nil || !ok {
			t.Fatalf("RevokeGift: ok=%v err=%v", ok, err)
		}
		if inv, _ := st.GetInvite(ctx, "gift1"); inv.GiftStatus(time.Now().UTC()) != model.GiftStatusRevoked {
			t.Fatalf("отозванный подарок: %q", inv.GiftStatus(time.Now().UTC()))
		}
		claimed := &model.Invite{
			Code: "gift2", MaxUses: 1, ExpiresAt: exp, Grant: model.InviteGrantGift,
			GiftBatch: "batch-1", GiftNumber: 25, GiftState: model.GiftStateActivated,
			GiftRecipient: 777, GiftActivatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if err := st.CreateInvite(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		if err := st.RevokeInvite(ctx, "gift2"); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteInvite(ctx, "gift2"); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "gift2"); inv == nil || inv.GiftStatus(time.Now().UTC()) != model.GiftStatusActivated ||
			inv.Revoked || inv.GiftRecipient != 777 || inv.GiftActivatedAt == "" {
			t.Fatalf("активированный подарок после RevokeInvite/DeleteInvite: %+v", inv)
		}
		past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		if err := st.CreateInvite(ctx, &model.Invite{Code: "gift3", MaxUses: 1, ExpiresAt: past, Grant: model.InviteGrantGift}); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "gift3"); inv == nil || inv.GiftStatus(time.Now().UTC()) != model.GiftStatusExpired {
			t.Fatalf("просроченный подарок: %+v", inv)
		}

		// Подарок в активной сверке также защищён от RevokeInvite и DeleteInvite.
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "gift4", MaxUses: 1, ExpiresAt: exp, Grant: model.InviteGrantGift,
			GiftBatch: "batch-1", GiftNumber: 26,
		}); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		res, err := st.ReserveGiftAttempt(ctx, "gift4", 888, now, now.Add(30*24*time.Hour).Format(time.RFC3339))
		if err != nil || res.Status != GiftReserveOK {
			t.Fatalf("ReserveGiftAttempt: %+v err=%v", res, err)
		}
		if err := st.RevokeInvite(ctx, "gift4"); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteInvite(ctx, "gift4"); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "gift4"); inv == nil || inv.Revoked {
			t.Fatalf("подарок в сверке изменён через RevokeInvite/DeleteInvite: %+v", inv)
		}
		if att, _ := st.GiftAttempt(ctx, "gift4"); att == nil || att.State != model.GiftAttemptReserved {
			t.Fatalf("попытка подарка в сверке пострадала: %+v", att)
		}

		// Обычное приглашение работает как прежде и попадает в ListInvitesBy(0).
		if err := st.CreateInvite(ctx, &model.Invite{Code: "plain", MaxUses: 1}); err != nil {
			t.Fatal(err)
		}
		if byOwner, err := st.ListInvitesBy(ctx, 0); err != nil || len(byOwner) != 1 || byOwner[0].Code != "plain" {
			t.Fatalf("ListInvitesBy(0) должен вернуть только обычное приглашение: %+v err=%v", byOwner, err)
		}
		if ok, err := st.UseInvite(ctx, "plain", 1000000002, false); err != nil || !ok {
			t.Fatalf("обычное приглашение: ok=%v err=%v", ok, err)
		}
		if err := st.DeleteInvite(ctx, "plain"); err != nil {
			t.Fatal(err)
		}
		if inv, _ := st.GetInvite(ctx, "plain"); inv != nil {
			t.Fatalf("удалённое обычное приглашение читается: %+v", inv)
		}
		// Удаление обычного приглашения не затронуло подарки.
		if inv, _ := st.GetInvite(ctx, "gift1"); inv == nil || inv.GiftNumber != 24 {
			t.Fatalf("подарок исчез после удаления обычного приглашения: %+v", inv)
		}
	})
}

// Миграция -005 создаёт таблицу подарков и сохраняет старые приглашения и их
// историю в обеих СУБД.
func TestGiftInvitesMigrationPreservesOldInvites(t *testing.T) {
	check := func(t *testing.T, st Storage) {
		t.Helper()
		ctx := context.Background()
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		old, err := st.GetInvite(ctx, "old")
		if err != nil || old == nil || old.Grant != model.InviteGrantAccess || old.CreatedBy != 0 ||
			old.GiftBatch != "" || old.GiftNumber != 0 || old.GiftState != "" || old.GiftRecipient != 0 || old.GiftActivatedAt != "" {
			t.Fatalf("старое приглашение после миграции: %+v err=%v", old, err)
		}
		if _, n, err := st.InviteUses(ctx, "old", 0, 0); err != nil || n != 1 {
			t.Fatalf("история старого приглашения потеряна: n=%d err=%v", n, err)
		}
		exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		if err := st.CreateInvite(ctx, &model.Invite{Code: "giftafter", MaxUses: 1, ExpiresAt: exp,
			Grant: model.InviteGrantGift, GiftBatch: "b", GiftNumber: 1}); err != nil {
			t.Fatalf("подарок после миграции: %v", err)
		}
		if inv, _ := st.GetInvite(ctx, "giftafter"); inv == nil || inv.GiftBatch != "b" || inv.GiftNumber != 1 {
			t.Fatalf("подарок после миграции не читается: %+v", inv)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		st, err := Open(model.DBSQLite, filepath.Join(t.TempDir(), "old.db"), testCrypter(t))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		b := baseOf(t, st)
		ctx := context.Background()
		migrateUpTo(t, b, 77)
		for i, name := range []string{"-001_receipts.sql", "-002_payments_captured_at.sql", "-003_invites_created_by.sql", "-004_invites_grant_kind.sql"} {
			stmt, err := migrationsFS.ReadFile("migrations/sqlite/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if err := applyMigration(ctx, b, "sqlite", name, 78+i, string(stmt)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.db.ExecContext(ctx,
			"INSERT INTO invites (code, max_uses, used, expires_at, created_at, revoked, note) VALUES ('old', 5, 1, '', '2026-10-01T00:00:00Z', 0, '')"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.ExecContext(ctx,
			"INSERT INTO invite_uses (code, telegram_id, created_at) VALUES ('old', 1000000001, '2026-10-01T00:00:00Z')"); err != nil {
			t.Fatal(err)
		}
		check(t, st)
	})

	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		return
	}
	t.Run("postgres", func(t *testing.T) {
		st, err := Open(model.DBPostgres, dsn, testCrypter(t))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		ctx := context.Background()
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		cleanPGData(t, dsn)
		b := baseOf(t, st)
		for _, q := range []string{
			"DROP TABLE gift_invites",
			"DROP TABLE IF EXISTS gift_counters",
			"DELETE FROM schema_migrations WHERE version IN (-5, -6, -7, -8)",
		} {
			if _, err := b.db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.db.ExecContext(ctx,
			"INSERT INTO invites (code, max_uses, used, expires_at, created_at, revoked, note) VALUES ('old', 5, 1, '', '2026-10-01T00:00:00Z', 0, '')"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.ExecContext(ctx,
			"INSERT INTO invite_uses (code, telegram_id, created_at) VALUES ('old', 1000000001, '2026-10-01T00:00:00Z')"); err != nil {
			t.Fatal(err)
		}
		check(t, st)
	})
}
