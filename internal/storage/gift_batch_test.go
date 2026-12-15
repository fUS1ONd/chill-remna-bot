package storage

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Партия подарков сохраняется целиком: последовательные номера не
// сбрасываются между партиями, коды и номера уникальны, ошибка откатывает
// всю партию и выданные номера.
func TestGiftBatchNumbersAndRollback(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		createdAt := now.Format(time.RFC3339)
		expiresAt := now.Add(30 * 24 * time.Hour).Format(time.RFC3339)

		b1, err := st.CreateGiftBatch(ctx, "batch-1", 3, createdAt, expiresAt, []string{"b1c1", "b1c2", "b1c3"})
		if err != nil {
			t.Fatalf("первая партия: %v", err)
		}
		if len(b1) != 3 {
			t.Fatalf("в первой партии %d подарков", len(b1))
		}
		for i, inv := range b1 {
			if inv.GiftNumber != i+1 || inv.GiftBatch != "batch-1" || inv.Code != []string{"b1c1", "b1c2", "b1c3"}[i] {
				t.Fatalf("подарок %d первой партии: %+v", i, inv)
			}
			if !inv.Gift() || inv.MaxUses != 1 || inv.Used != 0 || inv.Revoked ||
				inv.ExpiresAt != expiresAt || inv.CreatedAt != createdAt ||
				inv.GiftState != model.GiftStateAvailable {
				t.Fatalf("поля подарка %d: %+v", i, inv)
			}
			got, err := st.GetInvite(ctx, inv.Code)
			if err != nil || got == nil || got.GiftNumber != inv.GiftNumber || got.GiftBatch != "batch-1" ||
				got.ExpiresAt != expiresAt || !got.Gift() {
				t.Fatalf("чтение подарка %q: %+v err=%v", inv.Code, got, err)
			}
		}

		// Вторая партия продолжает нумерацию, а не начинает с единицы.
		b2, err := st.CreateGiftBatch(ctx, "batch-2", 2, createdAt, expiresAt, []string{"b2c1", "b2c2"})
		if err != nil {
			t.Fatalf("вторая партия: %v", err)
		}
		if b2[0].GiftNumber != 4 || b2[1].GiftNumber != 5 {
			t.Fatalf("номера второй партии: %d, %d", b2[0].GiftNumber, b2[1].GiftNumber)
		}

		// Сбой на втором коде откатывает и первый подарок, и выданные номера.
		if _, err := st.CreateGiftBatch(ctx, "batch-bad", 2, createdAt, expiresAt, []string{"badc1", "b1c2"}); err == nil {
			t.Fatal("партия с занятым кодом сохранилась")
		}
		if got, _ := st.GetInvite(ctx, "badc1"); got != nil {
			t.Fatalf("откат не удалил первый подарок неудачной партии: %+v", got)
		}
		b3, err := st.CreateGiftBatch(ctx, "batch-3", 2, createdAt, expiresAt, []string{"b3c1", "b3c2"})
		if err != nil {
			t.Fatalf("партия после отката: %v", err)
		}
		if b3[0].GiftNumber != 6 || b3[1].GiftNumber != 7 {
			t.Fatalf("номера после отката: %d, %d — ожидались 6, 7", b3[0].GiftNumber, b3[1].GiftNumber)
		}

		// Номер уникален на уровне базы: прямой дубль номера отклоняется.
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "dupnum", MaxUses: 1, ExpiresAt: expiresAt,
			Grant: model.InviteGrantGift, GiftBatch: "manual", GiftNumber: 1,
		}); err == nil {
			t.Fatal("база приняла подарок с уже занятым номером")
		}
		if got, _ := st.GetInvite(ctx, "dupnum"); got != nil {
			t.Fatalf("неудачная вставка дубля номера оставила приглашение: %+v", got)
		}

		// Чтение партии возвращает подарки по возрастанию номера и не
		// задевает чужие партии.
		list1, err := st.ListGiftBatch(ctx, "batch-1")
		if err != nil || len(list1) != 3 || list1[0].GiftNumber != 1 || list1[2].GiftNumber != 3 {
			t.Fatalf("ListGiftBatch(batch-1): %+v err=%v", list1, err)
		}
		list2, err := st.ListGiftBatch(ctx, "batch-2")
		if err != nil || len(list2) != 2 || list2[0].GiftNumber != 4 || list2[1].GiftNumber != 5 {
			t.Fatalf("ListGiftBatch(batch-2): %+v err=%v", list2, err)
		}
		if list, err := st.ListGiftBatch(ctx, "no-such-batch"); err != nil || len(list) != 0 {
			t.Fatalf("ListGiftBatch(no-such-batch): %+v err=%v", list, err)
		}
		if list, err := st.ListInvites(ctx); err != nil || len(list) != 7 {
			t.Fatalf("всего приглашений %d, ожидалось 7: %v", len(list), err)
		}
	})
}

// Одновременный выпуск партий не выдаёт один номер дважды и не оставляет
// дыр: счётчик растёт атомарно в транзакции (важно для PostgreSQL с
// несколькими соединениями).
func TestGiftBatchConcurrentNumbersUnique(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		createdAt := now.Format(time.RFC3339)
		expiresAt := now.Add(30 * 24 * time.Hour).Format(time.RFC3339)

		const workers, perBatch = 5, 4
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				codes := make([]string, perBatch)
				for i := range codes {
					codes[i] = "w" + itoaTest(w) + "c" + itoaTest(i)
				}
				if _, err := st.CreateGiftBatch(ctx, "cw"+itoaTest(w), perBatch, createdAt, expiresAt, codes); err != nil {
					errs <- err
				}
			}(w)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("параллельная партия: %v", err)
		}

		list, err := st.ListInvites(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != workers*perBatch {
			t.Fatalf("сохранено %d подарков, ожидалось %d", len(list), workers*perBatch)
		}
		seen := map[int]bool{}
		for _, inv := range list {
			if !inv.Gift() {
				t.Fatalf("не подарок в списке: %+v", inv)
			}
			if inv.GiftNumber < 1 || inv.GiftNumber > workers*perBatch {
				t.Fatalf("номер вне диапазона 1..%d: %d", workers*perBatch, inv.GiftNumber)
			}
			if seen[inv.GiftNumber] {
				t.Fatalf("номер %d выдан дважды", inv.GiftNumber)
			}
			seen[inv.GiftNumber] = true
		}
		for n := 1; n <= workers*perBatch; n++ {
			if !seen[n] {
				t.Fatalf("пропущен номер %d", n)
			}
		}
	})
}

// Повторный прогон seed-миграции счётчика и восстановление бэкапа не падают,
// когда строка gift_counters(id=1) уже существует, и не сбрасывают счётчик.
func TestGiftBatchSeedMigrationReplayAndRestore(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		createdAt := now.Format(time.RFC3339)
		expiresAt := now.Add(30 * 24 * time.Hour).Format(time.RFC3339)
		if err := st.SaveConfig(ctx, sampleConfig()); err != nil {
			t.Fatal(err)
		}
		b1, err := st.CreateGiftBatch(ctx, "seed-batch", 2, createdAt, expiresAt, []string{"seedc1", "seedc2"})
		if err != nil {
			t.Fatalf("первая партия: %v", err)
		}
		if b1[0].GiftNumber != 1 || b1[1].GiftNumber != 2 {
			t.Fatalf("номера первой партии: %d, %d", b1[0].GiftNumber, b1[1].GiftNumber)
		}
		b := baseOf(t, st)
		counter := func() int64 {
			t.Helper()
			var last int64
			if err := b.db.QueryRowContext(ctx, "SELECT last_number FROM gift_counters WHERE id = 1").Scan(&last); err != nil {
				t.Fatalf("чтение gift_counters(id=1): %v", err)
			}
			return last
		}
		if got := counter(); got != 2 {
			t.Fatalf("счётчик после первой партии: %d", got)
		}

		// Миграция -007 уже применена, строка счётчика существует: повторный
		// прогон (например, после отката отметки) не должен падать на PK.
		if _, err := b.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = -7"); err != nil {
			t.Fatal(err)
		}
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("повторный прогон seed-миграции при существующей строке: %v", err)
		}
		if got := counter(); got != 2 {
			t.Fatalf("повторный прогон миграции сбросил счётчик: %d", got)
		}

		// Бэкап с существующей строкой счётчика восстанавливается и сохраняет
		// продолжение нумерации.
		data := backupBytes(t, st)
		if err := st.RestoreBackup(ctx, opener(data), nil); err != nil {
			t.Fatalf("восстановление бэкапа с gift_counters(id=1): %v", err)
		}
		if got := counter(); got != 2 {
			t.Fatalf("после восстановления счётчик равен %d", got)
		}
		b2, err := st.CreateGiftBatch(ctx, "after-restore", 1, createdAt, expiresAt, []string{"seedc3"})
		if err != nil {
			t.Fatalf("партия после восстановления: %v", err)
		}
		if b2[0].GiftNumber != 3 {
			t.Fatalf("номер после восстановления: %d, ожидался 3", b2[0].GiftNumber)
		}
	})
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	out := ""
	for n > 0 {
		out = string(rune('0'+n%10)) + out
		n /= 10
	}
	return out
}

// Миграция расширений на существующей базе сохраняет обычные и бессрочные
// приглашения, авторов, сроки, историю использований и ранее сохранённые
// подарки, а счётчик номеров и уникальный индекс создаёт поверх них.
func TestGiftBatchMigrationPreservesExistingData(t *testing.T) {
	check := func(t *testing.T, st Storage) {
		t.Helper()
		ctx := context.Background()
		b := baseOf(t, st)
		// Имитируем базу до миграций -006..-008: снимаем новые объекты и
		// отметки о них, сохраняя все данные и остальные миграции.
		for _, q := range []string{
			"DROP INDEX IF EXISTS gift_invites_number_uniq",
			"DROP TABLE IF EXISTS gift_counters",
			"DELETE FROM schema_migrations WHERE version IN (-6, -7, -8)",
		} {
			if _, err := b.db.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		exp := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
		normal := &model.Invite{
			Code: "old-access", MaxUses: 5, ExpiresAt: exp, CreatedBy: 777, Grant: model.InviteGrantAccess,
		}
		if err := st.CreateInvite(ctx, normal); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.UseInvite(ctx, "old-access", 1000000101, false); err != nil || !ok {
			t.Fatalf("использование старого приглашения: ok=%v err=%v", ok, err)
		}
		perpetual := &model.Invite{
			Code: "old-perpetual", MaxUses: 3, CreatedBy: 0, Grant: model.InviteGrantPerpetual,
		}
		if err := st.CreateInvite(ctx, perpetual); err != nil {
			t.Fatal(err)
		}
		for _, g := range []*model.Invite{
			{Code: "old-gift-7", MaxUses: 1, ExpiresAt: exp, Grant: model.InviteGrantGift,
				GiftBatch: "old-batch", GiftNumber: 7, GiftState: model.GiftStateAvailable},
			{Code: "old-gift-8", MaxUses: 1, ExpiresAt: exp, Grant: model.InviteGrantGift,
				GiftBatch: "old-batch", GiftNumber: 8, GiftState: model.GiftStateActivated,
				GiftRecipient: 1000000102, GiftActivatedAt: "2026-12-01T00:00:00Z"},
		} {
			if err := st.CreateInvite(ctx, g); err != nil {
				t.Fatalf("старый подарок %s: %v", g.Code, err)
			}
		}

		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("миграция существующей базы: %v", err)
		}

		gotNormal, err := st.GetInvite(ctx, "old-access")
		if err != nil || gotNormal == nil || gotNormal.Grant != model.InviteGrantAccess ||
			gotNormal.CreatedBy != 777 || gotNormal.MaxUses != 5 || gotNormal.ExpiresAt != exp || gotNormal.Used != 1 {
			t.Fatalf("обычное приглашение после миграции: %+v err=%v", gotNormal, err)
		}
		if _, n, err := st.InviteUses(ctx, "old-access", 0, 0); err != nil || n != 1 {
			t.Fatalf("история использований потеряна: n=%d err=%v", n, err)
		}
		gotPerp, err := st.GetInvite(ctx, "old-perpetual")
		if err != nil || gotPerp == nil || !gotPerp.Perpetual() || gotPerp.MaxUses != 3 || gotPerp.CreatedBy != 0 {
			t.Fatalf("бессрочное приглашение после миграции: %+v err=%v", gotPerp, err)
		}
		gotGift7, err := st.GetInvite(ctx, "old-gift-7")
		if err != nil || gotGift7 == nil || gotGift7.GiftBatch != "old-batch" || gotGift7.GiftNumber != 7 ||
			gotGift7.GiftState != model.GiftStateAvailable {
			t.Fatalf("старый подарок № 7: %+v err=%v", gotGift7, err)
		}
		gotGift8, err := st.GetInvite(ctx, "old-gift-8")
		if err != nil || gotGift8 == nil || gotGift8.GiftNumber != 8 ||
			gotGift8.GiftState != model.GiftStateActivated || gotGift8.GiftRecipient != 1000000102 ||
			gotGift8.GiftActivatedAt != "2026-12-01T00:00:00Z" {
			t.Fatalf("старый подарок № 8: %+v err=%v", gotGift8, err)
		}

		// Новая партия продолжает нумерацию с максимального старого номера.
		createdAt := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
		batch, err := st.CreateGiftBatch(ctx, "new-batch", 1, createdAt, exp, []string{"new-code"})
		if err != nil {
			t.Fatalf("новая партия после миграции: %v", err)
		}
		if batch[0].GiftNumber != 9 {
			t.Fatalf("номер новой партии %d, ожидался 9", batch[0].GiftNumber)
		}
		// Уникальный индекс создан заново.
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "dup-after-migrate", MaxUses: 1, ExpiresAt: exp,
			Grant: model.InviteGrantGift, GiftBatch: "x", GiftNumber: 9,
		}); err == nil {
			t.Fatal("после миграции база приняла дубль номера подарка")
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
		if err := st.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		cleanPGData(t, dsn)
		check(t, st)
	})
}
