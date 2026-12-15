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

const (
	gaNow      = "2026-12-15T15:00:00Z"
	gaDeadline = "2027-01-14T15:00:00Z"
	gaExpire   = "2027-01-14T15:00:00Z"
)

func gaTime(t *testing.T, raw string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

func gaCreate(t *testing.T, st Storage, code string) {
	t.Helper()
	if err := st.CreateInvite(context.Background(), &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: gaDeadline,
		CreatedAt: gaNow, Grant: model.InviteGrantGift,
		GiftBatch: "b", GiftNumber: 0, GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatalf("CreateInvite(%s): %v", code, err)
	}
}

// Резервирование сохраняет попытку, исключает вторую выдачу по тому же
// подарку и по тому же/связанному аккаунту, а доказанный отказ освобождает
// подарок.
func TestGiftAttemptReserveCheckingRelease(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)
		gaCreate(t, st, "ga-reserve-one")
		gaCreate(t, st, "ga-reserve-two")

		res, err := st.ReserveGiftAttempt(ctx, "ga-reserve-one", 910001, now, gaExpire)
		if err != nil || res.Status != GiftReserveOK || res.Attempt == nil || res.Invite == nil {
			t.Fatalf("резервирование: %+v err=%v", res, err)
		}
		att, err := st.GiftAttempt(ctx, "ga-reserve-one")
		if err != nil || att == nil || att.State != model.GiftAttemptReserved ||
			att.TelegramID != 910001 || att.PlannedExpire != gaExpire || att.StartedAt == "" {
			t.Fatalf("сохранённая попытка: %+v err=%v", att, err)
		}

		// Тот же подарок другим человеком — ожидание сверки, не новая выдача.
		res2, err := st.ReserveGiftAttempt(ctx, "ga-reserve-one", 910002, now, gaExpire)
		if err != nil || res2.Status != GiftReserveChecking || res2.Attempt == nil || res2.Attempt.TelegramID != 910001 {
			t.Fatalf("повтор по тому же подарку: %+v err=%v", res2, err)
		}
		// Активная попытка важнее истечения срока: после expires_at подарок
		// остаётся в ожидании сверки, а не становится просроченным.
		resAfter, err := st.ReserveGiftAttempt(ctx, "ga-reserve-one", 910001,
			gaTime(t, "2027-02-01T00:00:00Z"), gaExpire)
		if err != nil || resAfter.Status != GiftReserveChecking {
			t.Fatalf("активная попытка после срока: %+v err=%v", resAfter, err)
		}
		// Другой подарок тому же аккаунту — занято; этот подарок остаётся
		// свободным для другого получателя.
		res3, err := st.ReserveGiftAttempt(ctx, "ga-reserve-two", 910001, now, gaExpire)
		if err != nil || res3.Status != GiftReserveBusy {
			t.Fatalf("второй подарок тому же аккаунту: %+v err=%v", res3, err)
		}
		res4, err := st.ReserveGiftAttempt(ctx, "ga-reserve-two", 910003, now, gaExpire)
		if err != nil || res4.Status != GiftReserveOK {
			t.Fatalf("второй подарок другому получателю: %+v err=%v", res4, err)
		}
		if err := st.ReleaseGiftAttempt(ctx, "ga-reserve-two", 910003); err != nil {
			t.Fatal(err)
		}

		// Связанный аккаунт (web_users/prev_tg_id) тоже исключает вторую выдачу.
		if err := st.CreateWebUser(ctx, &model.WebUser{
			TgID: 910010, Email: "ga-link@example.com", PassHash: "x",
			CreatedAt: gaNow, VerifiedAt: gaNow,
		}); err != nil {
			t.Fatal(err)
		}
		b := baseOf(t, st)
		if _, err := b.db.ExecContext(ctx,
			"UPDATE web_users SET prev_tg_id = "+b.ph(1)+" WHERE tg_id = "+b.ph(2), -910010, 910010); err != nil {
			t.Fatal(err)
		}
		gaCreate(t, st, "ga-reserve-linked")
		if res, err := st.ReserveGiftAttempt(ctx, "ga-reserve-linked", -910010, now, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("связанный аккаунт не зарезервировал подарок: %+v err=%v", res, err)
		}
		gaCreate(t, st, "ga-reserve-linked-2")
		if res, err := st.ReserveGiftAttempt(ctx, "ga-reserve-linked-2", 910010, now, gaExpire); err != nil || res.Status != GiftReserveBusy {
			t.Fatalf("связанный аккаунт не исключил второй подарок: %+v err=%v", res, err)
		}
		if err := st.ReleaseGiftAttempt(ctx, "ga-reserve-linked", -910010); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "ga-reserve-linked-2", 910010, now, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("после освобождения связанный аккаунт не смог зарезервировать: %+v err=%v", res, err)
		}

		// Прошлая история (триал/подписка/подарок) резервирование не проходит.
		if err := st.ReleaseGiftAttempt(ctx, "ga-reserve-one", 910001); err != nil {
			t.Fatal(err)
		}
		if a, _ := st.GiftAttempt(ctx, "ga-reserve-one"); a != nil {
			t.Fatalf("после освобождения попытка осталась: %+v", a)
		}
		if err := st.UpsertUser(ctx, 910020); err != nil {
			t.Fatal(err)
		}
		if err := st.SetTrialUsed(ctx, 910020, gaNow); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "ga-reserve-one", 910020, now, gaExpire); err != nil || res.Status != GiftReserveTrial {
			t.Fatalf("история триала не отклонила резервирование: %+v err=%v", res, err)
		}
	})
}

// Успешная фиксация записывает получателя, Доступ, срок и замену триала
// однократно; повтор идемпотентен; успех не создаёт платежей и не даёт
// второму подарку тому же аккаунту.
func TestGiftAttemptCompleteAndHistory(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)
		const code = "ga-complete"
		gaCreate(t, st, code)
		if err := st.UpsertUser(ctx, 920001); err != nil {
			t.Fatal(err)
		}
		if err := st.SetGiftEntry(ctx, 920001, true); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, code, 920001, now, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв: %+v err=%v", res, err)
		}
		inv, err := st.CompleteGiftActivation(ctx, code, 920001, gaNow, gaExpire)
		if err != nil || inv == nil {
			t.Fatalf("фиксация успеха: inv=%+v err=%v", inv, err)
		}
		if inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != 920001 ||
			inv.GiftActivatedAt != gaNow || inv.Used != 1 {
			t.Fatalf("подарок после успеха: %+v", inv)
		}
		att, err := st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
			att.ActivatedAt != gaNow || att.PlannedExpire != gaExpire {
			t.Fatalf("попытка после успеха: %+v err=%v", att, err)
		}
		b := baseOf(t, st)
		var holders int
		if err := b.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM gift_attempt_accounts WHERE code = "+b.ph(1), code).Scan(&holders); err != nil {
			t.Fatal(err)
		}
		if holders != 0 {
			t.Fatalf("после успеха занятые аккаунты не очищены: %d", holders)
		}
		u, err := st.GetUser(ctx, 920001)
		if err != nil || u == nil {
			t.Fatalf("пользователь: %+v err=%v", u, err)
		}
		if !u.Whitelisted || u.TrialUsedAt == "" || u.SubExpireAt != gaExpire ||
			u.NotifyKind != "gift" || u.GiftEntry {
			t.Fatalf("пользователь после успеха: %+v", u)
		}
		if pays, n, err := st.ListUserPayments(ctx, 920001, 10, 0); err != nil || n != 0 || len(pays) != 0 {
			t.Fatalf("успех создал платежи: n=%d err=%v", n, err)
		}
		if bal, _, _ := st.BalanceHeld(ctx); bal != 0 {
			t.Fatalf("успех начислил баланс: %d", bal)
		}

		// Повтор того же получателя идемпотентен и не меняет срок.
		again, err := st.CompleteGiftActivation(ctx, code, 920001, "2026-12-16T00:00:00Z", "2027-02-01T00:00:00Z")
		if err != nil || again == nil || again.GiftActivatedAt != gaNow {
			t.Fatalf("повтор успеха: %+v err=%v", again, err)
		}
		if u2, _ := st.GetUser(ctx, 920001); u2 == nil || u2.SubExpireAt != gaExpire || u2.TrialUsedAt != u.TrialUsedAt {
			t.Fatalf("повтор успеха изменил срок: %+v", u2)
		}
		// Другой получатель не может переписать активированный подарок.
		if _, err := st.CompleteGiftActivation(ctx, code, 920002, gaNow, gaExpire); err == nil {
			t.Fatal("чужой повтор зафиксировал успех")
		}
		// Второй подарок тому же аккаунту не резервируется: история уже есть.
		gaCreate(t, st, "ga-complete-2")
		if res, err := st.ReserveGiftAttempt(ctx, "ga-complete-2", 920001, now, gaExpire); err != nil ||
			res.Status != GiftReserveSubscribed {
			t.Fatalf("второй подарок после успеха: %+v err=%v", res, err)
		}
		if err := st.ReleaseGiftAttempt(ctx, code, 920001); err == nil {
			t.Fatal("активированная попытка освобождена")
		}
		h, err := st.GiftHistory(ctx, 920001)
		if err != nil || !h.GiftUsed || !h.Subscribed || !h.TrialUsed {
			t.Fatalf("история после успеха: %+v err=%v", h, err)
		}
	})
}

// Одновременные резервирования на настоящих SQLite и PostgreSQL: один
// подарок — один победитель; два разных подарка одному аккаунту — тоже один.
func TestGiftAttemptConcurrentReserve(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)

		// Один подарок, восемь претендентов.
		gaCreate(t, st, "ga-race-one")
		var wg sync.WaitGroup
		results := make([]GiftReserveResult, 8)
		errs := make([]error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i], errs[i] = st.ReserveGiftAttempt(ctx, "ga-race-one", int64(930100+i), now, gaExpire)
			}(i)
		}
		wg.Wait()
		ok := 0
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("гонка за один подарок: %v", errs[i])
			}
			if results[i].Status == GiftReserveOK {
				ok++
			}
		}
		if ok != 1 {
			t.Fatalf("один подарок: победителей %d, ждали 1: %+v", ok, results)
		}
		winner := int64(0)
		for i := range results {
			if results[i].Status == GiftReserveOK {
				winner = int64(930100 + i)
			}
		}
		if err := st.ReleaseGiftAttempt(ctx, "ga-race-one", winner); err != nil {
			t.Fatal(err)
		}

		// Четыре разных подарка одному и тому же аккаунту.
		for i := 0; i < 4; i++ {
			gaCreate(t, st, "ga-race-same-account-"+string(rune('a'+i)))
		}
		results = make([]GiftReserveResult, 4)
		errs = make([]error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i], errs[i] = st.ReserveGiftAttempt(ctx, "ga-race-same-account-"+string(rune('a'+i)), 930200, now, gaExpire)
			}(i)
		}
		wg.Wait()
		ok = 0
		winnerCode := ""
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("гонка подарков одного аккаунта: %v", errs[i])
			}
			if results[i].Status == GiftReserveOK {
				ok++
				winnerCode = "ga-race-same-account-" + string(rune('a'+i))
			}
		}
		if ok != 1 {
			t.Fatalf("два подарка одному аккаунту: победителей %d, ждали 1: %+v", ok, results)
		}
		// Неиспользованный подарок остаётся доступен другому человеку.
		for i := 0; i < 4; i++ {
			code := "ga-race-same-account-" + string(rune('a'+i))
			if code == winnerCode {
				continue
			}
			if res, err := st.ReserveGiftAttempt(ctx, code, 930201, now, gaExpire); err != nil || res.Status != GiftReserveOK {
				t.Fatalf("неиспользованный подарок %s недоступен другому: %+v err=%v", code, res, err)
			}
			if err := st.ReleaseGiftAttempt(ctx, code, 930201); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Активная попытка не даёт отозвать подарок; после освобождения отзыв
// проходит. Конкурентные резерв и отзыв дают согласованный исход.
func TestGiftAttemptRevokeCoordination(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)
		gaCreate(t, st, "ga-revoke-one")
		if res, err := st.ReserveGiftAttempt(ctx, "ga-revoke-one", 940001, now, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв: %+v err=%v", res, err)
		}
		if ok, err := st.RevokeGift(ctx, "ga-revoke-one"); err != nil || ok {
			t.Fatalf("отзыв во время активной попытки: ok=%v err=%v", ok, err)
		}
		if err := st.ReleaseGiftAttempt(ctx, "ga-revoke-one", 940001); err != nil {
			t.Fatal(err)
		}
		if ok, err := st.RevokeGift(ctx, "ga-revoke-one"); err != nil || !ok {
			t.Fatalf("отзыв после освобождения: ok=%v err=%v", ok, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "ga-revoke-one", 940002, now, gaExpire); err != nil || res.Status != GiftReserveRevoked {
			t.Fatalf("резерв отозванного подарка: %+v err=%v", res, err)
		}

		// Гонка: либо резерв побеждает и отзыв отклоняется, либо отзыв
		// побеждает и резерв получает «отозван».
		for i := 0; i < 6; i++ {
			code := "ga-revoke-race-" + string(rune('a'+i))
			gaCreate(t, st, code)
			var wg sync.WaitGroup
			var rres GiftReserveResult
			var rerr, reverr error
			var revoked bool
			wg.Add(2)
			go func() {
				defer wg.Done()
				rres, rerr = st.ReserveGiftAttempt(ctx, code, 940100+int64(i), now, gaExpire)
			}()
			go func() {
				defer wg.Done()
				revoked, reverr = st.RevokeGift(ctx, code)
			}()
			wg.Wait()
			if rerr != nil || reverr != nil {
				t.Fatalf("гонка отзыва %s: reserve=%v revoke=%v", code, rerr, reverr)
			}
			switch rres.Status {
			case GiftReserveOK:
				if revoked {
					t.Fatalf("гонка %s: и выдача, и отзыв прошли", code)
				}
				if err := st.ReleaseGiftAttempt(ctx, code, 940100+int64(i)); err != nil {
					t.Fatal(err)
				}
			case GiftReserveRevoked:
				if !revoked {
					t.Fatalf("гонка %s: резерв увидел отзыв, а отзыв не прошёл", code)
				}
			default:
				t.Fatalf("гонка %s: неожиданный исход резерва %+v (revoked=%v)", code, rres, revoked)
			}
		}
	})
}

// Миграции -010/-011 добавляют таблицы попыток, сохраняя старые подарки и
// пользователей в SQLite и PostgreSQL.
func TestGiftAttemptMigration(t *testing.T) {
	check := func(t *testing.T, st Storage) {
		t.Helper()
		ctx := context.Background()
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		inv, err := st.GetInvite(ctx, "ga-migrate-old")
		if err != nil || inv == nil || !inv.Gift() || inv.GiftRecipient != 0 {
			t.Fatalf("старый подарок после миграции: %+v err=%v", inv, err)
		}
		u, err := st.GetUser(ctx, 950001)
		if err != nil || u == nil || !u.Whitelisted {
			t.Fatalf("старый пользователь после миграции: %+v err=%v", u, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "ga-migrate-old", 950001, gaTime(t, gaNow), gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв после миграции: %+v err=%v", res, err)
		}
	}
	drop := func(t *testing.T, st Storage) {
		t.Helper()
		ctx := context.Background()
		b := baseOf(t, st)
		for _, q := range []string{
			"DROP TABLE IF EXISTS gift_attempt_accounts",
			"DROP TABLE IF EXISTS gift_attempts",
			"DELETE FROM schema_migrations WHERE version = -10",
			"DELETE FROM schema_migrations WHERE version = -11",
		} {
			if _, err := b.db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.UpsertUser(ctx, 950001); err != nil {
			t.Fatal(err)
		}
		if err := st.SetWhitelisted(ctx, 950001, true); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateInvite(ctx, &model.Invite{
			Code: "ga-migrate-old", MaxUses: 1, ExpiresAt: gaDeadline,
			CreatedAt: gaNow, Grant: model.InviteGrantGift,
			GiftBatch: "b", GiftNumber: 0, GiftState: model.GiftStateAvailable,
		}); err != nil {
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
		drop(t, st)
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
		drop(t, st)
		check(t, st)
	})
}

// Список ожидающих сверки попыток включает reserved и uncertain, но не
// активированные, и отдаёт их в порядке начала.
func TestGiftAttemptPendingList(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		const (
			first  = "ga-pending-first"
			second = "ga-pending-second"
			done   = "ga-pending-done"
		)
		gaCreate(t, st, first)
		gaCreate(t, st, second)
		gaCreate(t, st, done)
		t1 := gaTime(t, "2026-12-15T15:00:00Z")
		t2 := gaTime(t, "2026-12-15T15:01:00Z")
		if res, err := st.ReserveGiftAttempt(ctx, first, 960001, t1, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв first: %+v err=%v", res, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, second, 960002, t2, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв second: %+v err=%v", res, err)
		}
		if err := st.MarkGiftAttemptUncertain(ctx, second, 960002, t2.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, done, 960003, t1, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("резерв done: %+v err=%v", res, err)
		}
		if _, err := st.CompleteGiftActivation(ctx, done, 960003, gaNow, gaExpire); err != nil {
			t.Fatal(err)
		}

		list, err := st.PendingGiftAttempts(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 {
			t.Fatalf("ожидающих сверки попыток %d, ждали 2: %+v", len(list), list)
		}
		if list[0].Code != first || list[0].State != model.GiftAttemptReserved || list[0].TelegramID != 960001 {
			t.Fatalf("первая попытка: %+v", list[0])
		}
		if list[1].Code != second || list[1].State != model.GiftAttemptUncertain || list[1].TelegramID != 960002 {
			t.Fatalf("вторая попытка: %+v", list[1])
		}
		limited, err := st.PendingGiftAttempts(ctx, 1)
		if err != nil || len(limited) != 1 || limited[0].Code != first {
			t.Fatalf("лимит списка: %+v err=%v", limited, err)
		}

		// После TouchGiftAttempt застрявшая запись уходит в конец очереди и не
		// вызывает голодание более свежей попытки.
		t3 := gaTime(t, "2026-12-15T15:05:00Z")
		if err := st.TouchGiftAttempt(ctx, first, t3); err != nil {
			t.Fatal(err)
		}
		reordered, err := st.PendingGiftAttempts(ctx, 10)
		if err != nil || len(reordered) != 2 {
			t.Fatalf("очередь после TouchGiftAttempt: %+v err=%v", reordered, err)
		}
		if reordered[0].Code != second || reordered[1].Code != first {
			t.Fatalf("после TouchGiftAttempt first должен уйти в конец, получили: [%s, %s]", reordered[0].Code, reordered[1].Code)
		}
		if limited2, err := st.PendingGiftAttempts(ctx, 1); err != nil || len(limited2) != 1 || limited2[0].Code != second {
			t.Fatalf("лимит после TouchGiftAttempt: %+v err=%v", limited2, err)
		}
	})
}
