package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"remnabot/internal/model"
)

// Отметка входа по подарку хранится, видна в следах аккаунта и переживает
// Export/Import (смена движка базы).
func TestGiftEntryStore(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		const id = int64(-1001)
		if err := st.UpsertUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		u, err := st.GetUser(ctx, id)
		if err != nil || u == nil || u.GiftEntry {
			t.Fatalf("до отметки: %+v err=%v", u, err)
		}
		if err := st.SetGiftEntry(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		u, _ = st.GetUser(ctx, id)
		if u == nil || !u.GiftEntry {
			t.Fatalf("отметка не сохранилась: %+v", u)
		}
		if fp, err := st.AccountFootprint(ctx, id); err != nil || !fp.Active {
			t.Fatalf("аккаунт с отметкой подарка не считается занятым: %+v err=%v", fp, err)
		}
		snap, err := st.Export(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, su := range snap.Users {
			if su.TelegramID == id {
				found = su.GiftEntry
			}
		}
		if !found {
			t.Fatal("отметки подарка нет в снимке")
		}
		if err := st.SetGiftEntry(ctx, id, false); err != nil {
			t.Fatal(err)
		}
		if err := st.Import(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if u, _ := st.GetUser(ctx, id); u == nil || !u.GiftEntry {
			t.Fatalf("отметка не пережила импорт: %+v", u)
		}
	})
}

// Миграция -009 добавляет колонку отметки подарка, сохраняя старых
// пользователей и их права в SQLite и PostgreSQL.
func TestGiftEntryMigration(t *testing.T) {
	check := func(t *testing.T, st Storage, id int64) {
		t.Helper()
		ctx := context.Background()
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		u, err := st.GetUser(ctx, id)
		if err != nil || u == nil || u.GiftEntry || !u.Whitelisted {
			t.Fatalf("старый пользователь после миграции: %+v err=%v", u, err)
		}
		if err := st.SetGiftEntry(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		if u, _ := st.GetUser(ctx, id); u == nil || !u.GiftEntry || !u.Whitelisted {
			t.Fatalf("отметка после миграции: %+v", u)
		}
	}
	drop := func(t *testing.T, st Storage, id int64) {
		t.Helper()
		ctx := context.Background()
		b := baseOf(t, st)
		if _, err := b.db.ExecContext(ctx, "ALTER TABLE users DROP COLUMN gift_entry"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = -9"); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertUser(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := st.SetWhitelisted(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		st, err := Open(model.DBSQLite, filepath.Join(t.TempDir(), "old.db"), testCrypter(t))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		const id = int64(-1002)
		drop(t, st, id)
		check(t, st, id)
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
		const id = int64(-1002)
		drop(t, st, id)
		check(t, st, id)
	})
}
