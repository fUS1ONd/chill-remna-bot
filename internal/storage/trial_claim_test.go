package storage

import (
	"context"
	"sync"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Триал и подарок сериализуются общими держателями аккаунтов: занятый триал
// не даёт выдать подарок, занятый подарок — триал, а после успешного триала
// история закрывает подарок и остаётся видна связанным аккаунтам.
func TestTrialClaimReserveCompleteReleaseAndGiftCoordination(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)
		const (
			uid      = int64(971001)
			linkedT  = int64(971010)
			linkedW  = int64(-971010)
			otherUID = int64(971002)
		)
		gaCreate(t, st, "tc-gift-coord")
		gaCreate(t, st, "tc-gift-linked")
		if err := st.UpsertUser(ctx, uid); err != nil {
			t.Fatal(err)
		}

		res, err := st.ReserveTrial(ctx, uid, now)
		if err != nil || res.Status != TrialReserveOK {
			t.Fatalf("резерв триала: %+v err=%v", res, err)
		}
		claim := res.Claim
		if res, err := st.ReserveGiftAttempt(ctx, "tc-gift-coord", uid, now, gaExpire); err != nil || res.Status != GiftReserveBusy {
			t.Fatalf("подарок во время триала: %+v err=%v, ждали busy", res, err)
		}
		if att, err := st.GiftAttempt(ctx, "tc-gift-coord"); err != nil || att != nil {
			t.Fatalf("подарок оставил попытку во время триала: %+v err=%v", att, err)
		}
		if err := st.ReleaseTrial(ctx, claim); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "tc-gift-coord", uid, now, gaExpire); err != nil || res.Status != GiftReserveOK {
			t.Fatalf("подарок после освобождения триала: %+v err=%v", res, err)
		}
		if res, err := st.ReserveTrial(ctx, uid, now); err != nil || res.Status != TrialReserveBusy {
			t.Fatalf("триал во время подарка: %+v err=%v, ждали busy", res, err)
		}
		if err := st.ReleaseGiftAttempt(ctx, "tc-gift-coord", uid); err != nil {
			t.Fatal(err)
		}

		// Успешный триал записывает отметку, срок и снимает держатели; подарок
		// после него отклоняется по истории, а не остаётся вечно занятым.
		if res, err := st.ReserveTrial(ctx, uid, now); err != nil || res.Status != TrialReserveOK {
			t.Fatalf("повторный резерв триала: %+v err=%v", res, err)
		} else {
			claim = res.Claim
		}
		if err := st.CompleteTrial(ctx, claim, uid, gaNow, gaExpire); err != nil {
			t.Fatalf("фиксация триала: %v", err)
		}
		u, err := st.GetUser(ctx, uid)
		if err != nil || u == nil || u.TrialUsedAt != gaNow || u.SubExpireAt != gaExpire || u.NotifyKind != "trial" {
			t.Fatalf("пользователь после триала: %+v err=%v", u, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "tc-gift-coord", uid, now, gaExpire); err != nil || res.Status != GiftReserveTrial {
			t.Fatalf("подарок после триала: %+v err=%v, ждали trial_used", res, err)
		}
		// Второй триал тому же аккаунту уже недоступен по истории.
		if res, err := st.ReserveTrial(ctx, uid, now); err != nil || res.Status != TrialReserveUnavailable {
			t.Fatalf("второй триал: %+v err=%v, ждали unavailable", res, err)
		}

		// Связанные Telegram и почтовый аккаунт: держатель одного запирает
		// второй, а успех на втором виден первому как история.
		if err := st.CreateWebUser(ctx, &model.WebUser{
			TgID: linkedW, Email: "tc-link@example.com", PassHash: "x",
			CreatedAt: gaNow, VerifiedAt: gaNow,
		}); err != nil {
			t.Fatal(err)
		}
		b := baseOf(t, st)
		if _, err := b.db.ExecContext(ctx,
			"UPDATE web_users SET prev_tg_id = "+b.ph(1)+" WHERE tg_id = "+b.ph(2), linkedT, linkedW); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveTrial(ctx, linkedT, now); err != nil || res.Status != TrialReserveOK {
			t.Fatalf("резерв триала по Telegram: %+v err=%v", res, err)
		} else {
			claim = res.Claim
		}
		if res, err := st.ReserveTrial(ctx, linkedW, now); err != nil || res.Status != TrialReserveBusy {
			t.Fatalf("триал по связанной почте: %+v err=%v, ждали busy", res, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "tc-gift-linked", linkedW, now, gaExpire); err != nil || res.Status != GiftReserveBusy {
			t.Fatalf("подарок связанному аккаунту во время триала: %+v err=%v", res, err)
		}
		if err := st.ReleaseTrial(ctx, claim); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveTrial(ctx, linkedW, now); err != nil || res.Status != TrialReserveOK {
			t.Fatalf("триал по почте после освобождения: %+v err=%v", res, err)
		} else {
			claim = res.Claim
		}
		if err := st.UpsertUser(ctx, linkedW); err != nil {
			t.Fatal(err)
		}
		if err := st.CompleteTrial(ctx, claim, linkedW, gaNow, gaExpire); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveTrial(ctx, linkedT, now); err != nil || res.Status != TrialReserveUnavailable {
			t.Fatalf("второй триал по связанному Telegram: %+v err=%v, ждали unavailable", res, err)
		}
		if res, err := st.ReserveGiftAttempt(ctx, "tc-gift-linked", linkedT, now, gaExpire); err != nil || res.Status != GiftReserveTrial {
			t.Fatalf("подарок по связанному Telegram после триала: %+v err=%v", res, err)
		}
		if res, err := st.ReserveTrial(ctx, otherUID, now); err != nil || res.Status != TrialReserveOK {
			t.Fatalf("триал независимому человеку: %+v err=%v", res, err)
		} else {
			claim = res.Claim
		}
		if err := st.ReleaseTrial(ctx, claim); err != nil {
			t.Fatal(err)
		}
	})
}

// Одновременные триалы и конкуренция триала с подарком на настоящих SQLite и
// PostgreSQL: победитель ровно один, второй код/аккаунт не занят.
func TestTrialClaimConcurrentWithTrialAndGift(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)

		// Восемь одновременных триалов одного аккаунта.
		const sameID = int64(972001)
		results := make([]TrialReserveResult, 8)
		errs := make([]error, 8)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i], errs[i] = st.ReserveTrial(ctx, sameID, now)
			}(i)
		}
		wg.Wait()
		ok := 0
		winnerClaim := ""
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("гонка триалов: %v", errs[i])
			}
			if results[i].Status == TrialReserveOK {
				ok++
				winnerClaim = results[i].Claim
			}
		}
		if ok != 1 {
			t.Fatalf("один аккаунт: победителей триала %d, ждали 1: %+v", ok, results)
		}
		if err := st.ReleaseTrial(ctx, winnerClaim); err != nil {
			t.Fatal(err)
		}

		// Триал против подарка на одном аккаунте: либо один триал, либо один
		// резерв подарка; оба одновременно — нарушение.
		for i := 0; i < 8; i++ {
			code := "tc-race-gift-" + string(rune('a'+i))
			uid := int64(972100 + i)
			gaCreate(t, st, code)
			var tRes TrialReserveResult
			var gRes GiftReserveResult
			var tErr, gErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				tRes, tErr = st.ReserveTrial(ctx, uid, now)
			}()
			go func() {
				defer wg.Done()
				gRes, gErr = st.ReserveGiftAttempt(ctx, code, uid, now, gaExpire)
			}()
			wg.Wait()
			if tErr != nil || gErr != nil {
				t.Fatalf("гонка триал/подарок %s: trial=%v gift=%v", code, tErr, gErr)
			}
			trialWon := tRes.Status == TrialReserveOK
			giftWon := gRes.Status == GiftReserveOK
			if trialWon && giftWon {
				t.Fatalf("гонка %s: и триал, и подарок зарезервированы: trial=%+v gift=%+v", code, tRes, gRes)
			}
			if !trialWon && !giftWon {
				t.Fatalf("гонка %s: не выиграл никто: trial=%+v gift=%+v", code, tRes, gRes)
			}
			if trialWon {
				if res, err := st.ReserveGiftAttempt(ctx, code, uid, now, gaExpire); err != nil || res.Status != GiftReserveBusy {
					t.Fatalf("гонка %s: подарок не увидел держателя триала: %+v err=%v", code, res, err)
				}
				if err := st.ReleaseTrial(ctx, tRes.Claim); err != nil {
					t.Fatal(err)
				}
				if res, err := st.ReserveGiftAttempt(ctx, code, uid, now, gaExpire); err != nil || res.Status != GiftReserveOK {
					t.Fatalf("гонка %s: подарок после отказа триала: %+v err=%v", code, res, err)
				}
			} else {
				if res, err := st.ReserveTrial(ctx, uid, now); err != nil || res.Status != TrialReserveBusy {
					t.Fatalf("гонка %s: триал не увидел держателя подарка: %+v err=%v", code, res, err)
				}
			}
			if res, err := st.GiftAttempt(ctx, code); err != nil {
				t.Fatal(err)
			} else if res != nil {
				if err := st.ReleaseGiftAttempt(ctx, code, uid); err != nil {
					t.Fatal(err)
				}
			}
		}

		// Зависший держатель триала старше TTL не запирает TrialBlocked и снимается,
		// а свежий и подарочный — блокируют.
		const staleID = int64(973001)
		b := baseOf(t, st)
		realNow := time.Now().UTC()
		if _, err := b.db.ExecContext(ctx,
			"INSERT INTO gift_attempt_accounts (account_id, code) VALUES ("+b.ph(1)+", "+b.ph(2)+")",
			staleID, trialClaimCode(staleID, realNow.Add(-2*trialClaimTTL))); err != nil {
			t.Fatal(err)
		}
		if blocked, err := st.TrialBlocked(ctx, staleID); err != nil || blocked {
			t.Fatalf("протухший держатель не должен запирать TrialBlocked: blocked=%v err=%v", blocked, err)
		}
		if res, err := st.ReserveTrial(ctx, staleID, realNow); err != nil || res.Status != TrialReserveOK {
			t.Fatalf("зависший держатель не снят: %+v err=%v", res, err)
		} else {
			if blocked, err := st.TrialBlocked(ctx, staleID); err != nil || !blocked {
				t.Fatalf("свежий держатель должен блокировать TrialBlocked: blocked=%v err=%v", blocked, err)
			}
			if err := st.ReleaseTrial(ctx, res.Claim); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// CompleteTrial снимает держатели только своего получателя.
func TestTrialClaimCompleteIsolatedByAccount(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := gaTime(t, gaNow)
		const first, second = int64(974001), int64(974002)
		if err := st.UpsertUser(ctx, first); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertUser(ctx, second); err != nil {
			t.Fatal(err)
		}
		var firstClaim, secondClaim string
		for _, id := range []int64{first, second} {
			res, err := st.ReserveTrial(ctx, id, now)
			if err != nil || res.Status != TrialReserveOK {
				t.Fatalf("резерв %d: %+v err=%v", id, res, err)
			}
			if id == first {
				firstClaim = res.Claim
			} else {
				secondClaim = res.Claim
			}
		}
		if err := st.CompleteTrial(ctx, firstClaim, first, gaNow, gaExpire); err != nil {
			t.Fatal(err)
		}
		if res, err := st.ReserveTrial(ctx, second, now); err != nil || res.Status != TrialReserveBusy {
			t.Fatalf("чужой держатель снят: %+v err=%v", res, err)
		}
		if err := st.ReleaseTrial(ctx, secondClaim); err != nil {
			t.Fatal(err)
		}
		res, err := st.ReserveTrial(ctx, second, now)
		if err != nil || res.Status != TrialReserveOK {
			t.Fatalf("после освобождения: %+v err=%v", res, err)
		}
		if err := st.ReleaseTrial(ctx, res.Claim); err != nil {
			t.Fatal(err)
		}
	})
}
