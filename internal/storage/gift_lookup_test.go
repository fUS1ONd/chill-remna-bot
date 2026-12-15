package storage

import (
	"context"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Поиск подарка по номеру и отзыв доступного подарка: SQLite и PostgreSQL.
// Отзыв идемпотентен, активированный подарок не отзывается, остальная партия
// не меняется, а после истечения ожидаемый статус — просрочен.
func TestGiftLookupAndRevoke(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		createdAt := now.Format(time.RFC3339)
		expiresAt := now.Add(30 * 24 * time.Hour).Format(time.RFC3339)

		batch, err := st.CreateGiftBatch(ctx, "lookup-batch", 3, createdAt, expiresAt,
			[]string{"lookupc1", "lookupc2", "lookupc3"})
		if err != nil {
			t.Fatalf("создание партии: %v", err)
		}
		for i, inv := range batch {
			got, err := st.GetGiftByNumber(ctx, inv.GiftNumber)
			if err != nil || got == nil {
				t.Fatalf("поиск № %d: %+v err=%v", inv.GiftNumber, got, err)
			}
			if got.Code != inv.Code || got.GiftBatch != "lookup-batch" ||
				got.GiftNumber != inv.GiftNumber || got.ExpiresAt != expiresAt ||
				got.GiftStatus(now) != model.GiftStatusAvailable {
				t.Fatalf("найден не тот подарок № %d: %+v", i+1, got)
			}
		}
		for _, missing := range []int{0, 4, 99, -1} {
			got, err := st.GetGiftByNumber(ctx, missing)
			if err != nil || got != nil {
				t.Fatalf("поиск отсутствующего № %d: %+v err=%v", missing, got, err)
			}
		}

		// Активированный подарок готовим тестовыми данными: после окончания
		// срока активации и VPN история активации сохраняется.
		activated := &model.Invite{
			Code: "lookup-activated", MaxUses: 1, ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339),
			Grant: model.InviteGrantGift, GiftBatch: "lookup-other", GiftNumber: 4,
			GiftState: model.GiftStateActivated, GiftRecipient: 777,
			GiftActivatedAt: now.Add(-40 * 24 * time.Hour).Format(time.RFC3339),
		}
		if err := st.CreateInvite(ctx, activated); err != nil {
			t.Fatalf("активированный подарок: %v", err)
		}
		// Просроченный доступный подарок.
		expired := &model.Invite{
			Code: "lookup-expired", MaxUses: 1, ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339),
			Grant: model.InviteGrantGift, GiftBatch: "lookup-other", GiftNumber: 5,
			GiftState: model.GiftStateAvailable,
		}
		if err := st.CreateInvite(ctx, expired); err != nil {
			t.Fatalf("просроченный подарок: %v", err)
		}
		// Обычное приглашение не должно отзываться как подарок.
		plain := &model.Invite{Code: "lookup-plain", MaxUses: 1, ExpiresAt: expiresAt}
		if err := st.CreateInvite(ctx, plain); err != nil {
			t.Fatalf("обычное приглашение: %v", err)
		}

		gotActivated, err := st.GetGiftByNumber(ctx, 4)
		if err != nil || gotActivated == nil || gotActivated.GiftRecipient != 777 ||
			gotActivated.GiftStatus(now) != model.GiftStatusActivated {
			t.Fatalf("поиск активированного: %+v err=%v", gotActivated, err)
		}
		gotExpired, err := st.GetGiftByNumber(ctx, 5)
		if err != nil || gotExpired == nil || gotExpired.GiftStatus(now) != model.GiftStatusExpired {
			t.Fatalf("поиск просроченного: %+v err=%v", gotExpired, err)
		}

		// Отзыв первого подарка: обе записи (invites и gift_invites) помечены,
		// остальные подарки партии не изменились.
		changed, err := st.RevokeGift(ctx, "lookupc1")
		if err != nil || !changed {
			t.Fatalf("отзыв первого подарка: changed=%v err=%v", changed, err)
		}
		revoked, err := st.GetInvite(ctx, "lookupc1")
		if err != nil || revoked == nil || !revoked.Revoked ||
			revoked.GiftState != model.GiftStateRevoked ||
			revoked.GiftStatus(now) != model.GiftStatusRevoked {
			t.Fatalf("отозванный подарок: %+v err=%v", revoked, err)
		}
		for _, code := range []string{"lookupc2", "lookupc3"} {
			inv, err := st.GetInvite(ctx, code)
			if err != nil || inv == nil || inv.Revoked ||
				inv.GiftState != model.GiftStateAvailable ||
				inv.GiftStatus(now) != model.GiftStatusAvailable ||
				inv.ExpiresAt != expiresAt || inv.GiftBatch != "lookup-batch" {
				t.Fatalf("отзыв изменил соседний %s: %+v err=%v", code, inv, err)
			}
		}
		list, err := st.ListGiftBatch(ctx, "lookup-batch")
		if err != nil || len(list) != 3 || list[0].Code != "lookupc1" ||
			list[1].Code != "lookupc2" || list[2].Code != "lookupc3" {
			t.Fatalf("партия после отзыва: %+v err=%v", list, err)
		}
		found, err := st.GetGiftByNumber(ctx, 1)
		if err != nil || found == nil || !found.Revoked || found.GiftStatus(now) != model.GiftStatusRevoked {
			t.Fatalf("поиск отозванного после отзыва: %+v err=%v", found, err)
		}

		// Повторный отзыв безопасен и ничего не меняет.
		changed, err = st.RevokeGift(ctx, "lookupc1")
		if err != nil || changed {
			t.Fatalf("повторный отзыв: changed=%v err=%v", changed, err)
		}
		again, err := st.GetInvite(ctx, "lookupc1")
		if err != nil || again == nil || !again.Revoked ||
			again.GiftState != model.GiftStateRevoked {
			t.Fatalf("подарок после повторного отзыва: %+v err=%v", again, err)
		}

		// Активированный подарок отозвать нельзя.
		changed, err = st.RevokeGift(ctx, "lookup-activated")
		if err != nil || changed {
			t.Fatalf("отзыв активированного: changed=%v err=%v", changed, err)
		}
		stillActivated, err := st.GetInvite(ctx, "lookup-activated")
		if err != nil || stillActivated == nil || stillActivated.Revoked ||
			stillActivated.GiftState != model.GiftStateActivated ||
			stillActivated.GiftRecipient != 777 ||
			stillActivated.GiftActivatedAt != activated.GiftActivatedAt {
			t.Fatalf("активированный после попытки отзыва: %+v err=%v", stillActivated, err)
		}

		// Просроченный подарок отозвать нельзя: статус остаётся expired.
		changed, err = st.RevokeGift(ctx, "lookup-expired")
		if err != nil || changed {
			t.Fatalf("отзыв просроченного: changed=%v err=%v", changed, err)
		}
		stillExpired, err := st.GetInvite(ctx, "lookup-expired")
		if err != nil || stillExpired == nil || stillExpired.Revoked ||
			stillExpired.GiftState != model.GiftStateAvailable ||
			stillExpired.GiftStatus(now) != model.GiftStatusExpired {
			t.Fatalf("просроченный после попытки отзыва: %+v err=%v", stillExpired, err)
		}

		// Обычное приглашение не отзывается подарочной операцией.
		changed, err = st.RevokeGift(ctx, "lookup-plain")
		if err != nil || changed {
			t.Fatalf("отзыв обычного приглашения подарком: changed=%v err=%v", changed, err)
		}
		if inv, _ := st.GetInvite(ctx, "lookup-plain"); inv == nil || inv.Revoked {
			t.Fatalf("обычное приглашение изменилось: %+v", inv)
		}
		changed, err = st.RevokeGift(ctx, "no-such-gift")
		if err != nil || changed {
			t.Fatalf("отзыв неизвестного подарка: changed=%v err=%v", changed, err)
		}
	})
}
