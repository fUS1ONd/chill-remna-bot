package storage

import (
	"context"
	"path/filepath"
	"remnabot/internal/model"
	"testing"
)

func TestForkUpgradeFromF4(t *testing.T) {
	ctx := context.Background()
	st, err := Open(model.DBSQLite, filepath.Join(t.TempDir(), "f4.db"), testCrypter(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := baseOf(t, st)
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
	if err := st.CreateInvite(ctx, &model.Invite{Code: "keep", CreatedBy: 501, MaxUses: 1}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		inv, err := st.GetInvite(ctx, "keep")
		if err != nil || inv == nil || inv.CreatedBy != 501 {
			t.Fatalf("автор потерян: %+v %v", inv, err)
		}
		for _, q := range []string{"SELECT kind,traffic,link_key FROM plans LIMIT 0", "SELECT ext_id FROM traffic_invoices LIMIT 0", "SELECT captured_at FROM payments LIMIT 0", "SELECT state FROM receipts LIMIT 0"} {
			if _, err := b.db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
}
