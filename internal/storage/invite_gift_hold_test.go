package storage

import (
	"context"
	"testing"

	"remnabot/internal/model"
)

// InviteGiftHold закрывает создание приглашений после активации подарка до
// первой успешной покупки подписки, учитывает связанные аккаунты и не
// принимает пополнение, отказ, возврат, бесплатную выдачу и трафик-тариф за
// покупку подписки.
func TestInviteGiftHoldStore(t *testing.T) {
	eachStore(t, func(t *testing.T, st Storage) {
		ctx := context.Background()
		hold := func(id int64) bool {
			t.Helper()
			got, err := st.InviteGiftHold(ctx, id)
			if err != nil {
				t.Fatalf("InviteGiftHold(%d): %v", id, err)
			}
			return got
		}
		seq := 0
		pay := func(id int64, p model.Payment) {
			t.Helper()
			p.TelegramID = id
			if p.ExtID == "" {
				seq++
				p.ExtID = "ext-" + itoa64(id) + "-" + itoa64(int64(seq))
			}
			if err := st.AddPayment(ctx, &p); err != nil {
				t.Fatal(err)
			}
		}
		gift := func(code string, recipient int64) {
			t.Helper()
			if err := st.CreateInvite(ctx, &model.Invite{
				Code: code, MaxUses: 1, ExpiresAt: "2027-01-14T15:00:00Z",
				CreatedAt: "2026-12-15T15:00:00Z", Grant: model.InviteGrantGift,
				GiftState: model.GiftStateActivated, GiftRecipient: recipient,
				GiftActivatedAt: "2026-12-15T15:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Без подарка ограничения нет.
		if hold(910001) {
			t.Fatal("без подарка создание закрыто")
		}
		// Активированный подарок закрывает создание, даже если срок подарка
		// давно вышел (здесь создан с прошедшей датой активации).
		gift("hold-gift-1", 910001)
		if !hold(910001) {
			t.Fatal("после подарка создание открыто")
		}

		// пополнение, отказ, возврат, бесплатная выдача, импорт и трафик-тариф
		// покупкой подписки не считаются.
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 0, Status: model.PaymentPaid, Comment: "topup"})
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentRejected})
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentRefunded})
		pay(910001, model.Payment{Method: model.PayMethodGrant, Months: 1, Status: model.PaymentPaid})
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid, Comment: "remnashop"})
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid,
			Snapshot: &model.PlanSnapshot{Kind: model.PlanKindTraffic}})
		if !hold(910001) {
			t.Fatal("неоплаченные операции открыли создание")
		}

		// Внешняя успешная покупка подписки открывает создание.
		pay(910001, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid})
		if hold(910001) {
			t.Fatal("внешняя покупка подписки не открыла создание")
		}

		// Покупка с баланса тоже открывает.
		gift("hold-gift-2", 910002)
		pay(910002, model.Payment{Method: model.PayMethodBalance, Months: 3, Status: model.PaymentPaid})
		if hold(910002) {
			t.Fatal("покупка с баланса не открыла создание")
		}

		// Связанные аккаунты: подарок на связанном закрывает основной, оплата
		// на связанном открывает основной (и обратно).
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
		link(910010, -910010, "hold-linked-gift@example.com")
		gift("hold-gift-3", -910010)
		if !hold(910010) || !hold(-910010) {
			t.Fatal("подарок на связанном аккаунте не закрыл создание")
		}
		pay(910010, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid})
		if hold(-910010) || hold(910010) {
			t.Fatal("оплата связанного аккаунта не открыла создание")
		}

		link(910011, -910011, "hold-linked-pay@example.com")
		gift("hold-gift-4", 910011)
		pay(-910011, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid})
		if hold(910011) {
			t.Fatal("оплата на связанном аккаунте не открыла создание")
		}

		// Чужая история без связи не влияет.
		gift("hold-gift-5", 910012)
		pay(910013, model.Payment{Method: model.PayMethodYooKassa, Months: 1, Status: model.PaymentPaid})
		if !hold(910012) {
			t.Fatal("чужая оплата открыла создание")
		}
		if _, err := st.InviteGiftHold(ctx, 0); err == nil {
			t.Fatal("пустой идентификатор принят")
		}
	})
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
