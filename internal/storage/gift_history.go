package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"remnabot/internal/model"
)

// GiftHistory — следы аккаунта для проверки допуска к подарку: сам аккаунт и
// все известные связанные с ним идентификаторы, блокировки, прежние подписки,
// триалы и подарки. Ошибка чтения — не «истории нет»: вызывающий обязан
// показать повторяемый отказ.
type GiftHistory struct {
	// IDs — текущий идентификатор и связанные с ним (web_users/перенос).
	IDs []int64
	// Blocked — Blocked или WebDenied хотя бы у одного из известных аккаунтов.
	Blocked bool
	// TrialUsed — отметка trial_used_at или запись о выданном триале.
	TrialUsed bool
	// Subscribed — срок подписки, снимок условий или платёж за подписку
	// (включая истёкшую подписку и выданную администратором).
	Subscribed bool
	// GiftUsed — уже активированный подарок в gift_invites.
	GiftUsed bool
}

// maxGiftLinkedAccounts ограничивает обход связей web_users: история одного
// человека не может разрастись бесконечно, а молча отбросить часть связей
// нельзя — тогда отказ по истории превратился бы в разрешение.
const maxGiftLinkedAccounts = 64

// GiftHistory собирает историю текущего аккаунта и всех известных связанных
// аккаунтов. Совпадения по IP или устройству здесь намеренно не ищутся.
func (b *base) GiftHistory(ctx context.Context, tgID int64) (GiftHistory, error) {
	return b.giftHistoryQ(ctx, b.db, tgID)
}

// InviteGiftHold — запрет на создание приглашений до первой успешной
// покупки подписки после активации подарка. Учитывает текущий и известные
// связанные аккаунты: подарок мог быть получен в веб-кабинете, а оплата —
// в Telegram, и наоборот. Ошибка чтения не означает «можно приглашать».
func (b *base) InviteGiftHold(ctx context.Context, tgID int64) (bool, error) {
	if tgID == 0 {
		return false, errors.New("invite gift hold: пустой идентификатор аккаунта")
	}
	ids, err := b.giftLinkedAccounts(ctx, tgID)
	if err != nil {
		return false, err
	}
	in, args := b.giftInList(1, ids)
	var gifts int
	if err := b.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gift_invites WHERE gift_recipient IN ("+in+")", args...).Scan(&gifts); err != nil {
		return false, err
	}
	if gifts == 0 {
		return false, nil
	}
	// Успешная покупка подписки: оплаченный платёж с положительным сроком,
	// кроме бесплатной выдачи (grant), триала, импорта старой истории и
	// трафик-тарифов. Пополнения и пакеты трафика имеют months = 0, отмены и
	// возвраты — другой статус, поэтому сюда не попадают.
	n := len(args)
	var bought int
	if err := b.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM payments WHERE telegram_id IN ("+in+")"+
			" AND status = "+b.ph(n+1)+
			" AND months > 0"+
			" AND method <> "+b.ph(n+2)+
			" AND method <> "+b.ph(n+3)+
			" AND comment <> "+b.ph(n+4)+
			" AND plan_snapshot NOT LIKE "+b.ph(n+5),
		append(args, model.PaymentPaid, model.PayMethodTrial, model.PayMethodGrant,
			"remnashop", trafficSnapLike)...).Scan(&bought); err != nil {
		return false, err
	}
	return bought == 0, nil
}

// giftQueryer — общий знаменатель *sql.DB и *sql.Tx: историю и связи можно
// читать как в обычном запросе, так и внутри транзакции резервирования.
type giftQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (b *base) giftHistoryQ(ctx context.Context, q giftQueryer, tgID int64) (GiftHistory, error) {
	var h GiftHistory
	if tgID == 0 {
		return h, errors.New("gift history: пустой идентификатор аккаунта")
	}
	ids, err := b.giftLinkedAccountsQ(ctx, q, tgID)
	if err != nil {
		return h, err
	}
	h.IDs = ids
	in, args := b.giftInList(1, ids)

	urows, err := q.QueryContext(ctx,
		"SELECT COALESCE(blocked, 0), COALESCE(web_denied, 0), trial_used_at, "+
			"COALESCE(sub_expire_at, ''), COALESCE(notify_kind, ''), COALESCE(plan_snapshot, '') "+
			"FROM users WHERE telegram_id IN ("+in+")",
		args...)
	if err != nil {
		return h, err
	}
	for urows.Next() {
		var blocked, webDenied int
		var trial sql.NullString
		var sub, subKind, snap string
		if err := urows.Scan(&blocked, &webDenied, &trial, &sub, &subKind, &snap); err != nil {
			_ = urows.Close()
			return h, err
		}
		if blocked != 0 || webDenied != 0 {
			h.Blocked = true
		}
		if trial.Valid && trial.String != "" {
			h.TrialUsed = true
		}
		if sub != "" {
			if subKind == "trial" {
				h.TrialUsed = true
			} else {
				h.Subscribed = true
			}
		}
		if snap != "" {
			h.Subscribed = true
		}
	}
	if err := urows.Err(); err != nil {
		_ = urows.Close()
		return h, err
	}
	_ = urows.Close()

	prows, err := q.QueryContext(ctx,
		"SELECT method, months, status FROM payments WHERE telegram_id IN ("+in+")",
		args...)
	if err != nil {
		return h, err
	}
	for prows.Next() {
		var method, status string
		var months int
		if err := prows.Scan(&method, &months, &status); err != nil {
			_ = prows.Close()
			return h, err
		}
		if status != model.PaymentPaid && status != model.PaymentRefunded {
			continue
		}
		if method == model.PayMethodTrial {
			h.TrialUsed = true
			continue
		}
		if months > 0 {
			h.Subscribed = true
		}
	}
	if err := prows.Err(); err != nil {
		_ = prows.Close()
		return h, err
	}
	_ = prows.Close()

	var gifts int
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gift_invites WHERE gift_recipient IN ("+in+")", args...).Scan(&gifts); err != nil {
		return h, err
	}
	if gifts > 0 {
		h.GiftUsed = true
	}
	return h, nil
}

// giftLinkedAccounts — текущий идентификатор и все известные связанные:
// аккаунт кабинета с тем же tg_id, перенесённый prev_tg_id и обратная связь
// «кто переехал с этого номера». Обход в ширину с защитой от повторов.
func (b *base) giftLinkedAccounts(ctx context.Context, root int64) ([]int64, error) {
	return b.giftLinkedAccountsQ(ctx, b.db, root)
}

func (b *base) giftLinkedAccountsQ(ctx context.Context, q giftQueryer, root int64) ([]int64, error) {
	ids := []int64{root}
	seen := map[int64]bool{root: true}
	frontier := []int64{root}
	for len(frontier) > 0 {
		n := len(frontier)
		marks := make([]string, 2*n)
		args := make([]any, 0, 2*n)
		for i, id := range frontier {
			marks[i] = b.ph(1 + i)
			args = append(args, id)
		}
		for i, id := range frontier {
			marks[n+i] = b.ph(1 + n + i)
			args = append(args, id)
		}
		rows, err := q.QueryContext(ctx,
			"SELECT tg_id, COALESCE(prev_tg_id, 0) FROM web_users WHERE tg_id IN ("+
				strings.Join(marks[:n], ", ")+") OR prev_tg_id IN ("+
				strings.Join(marks[n:], ", ")+")",
			args...)
		if err != nil {
			return nil, err
		}
		var next []int64
		for rows.Next() {
			var cur, prev int64
			if err := rows.Scan(&cur, &prev); err != nil {
				_ = rows.Close()
				return nil, err
			}
			for _, id := range []int64{cur, prev} {
				if id == 0 || seen[id] {
					continue
				}
				if len(ids) >= maxGiftLinkedAccounts {
					_ = rows.Close()
					return nil, errors.New("gift history: слишком много связанных аккаунтов")
				}
				seen[id] = true
				ids = append(ids, id)
				next = append(next, id)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		frontier = next
	}
	return ids, nil
}

// giftInList собирает список плейсхолдеров и аргументов для IN (...) в
// диалекте текущей СУБД.
func (b *base) giftInList(start int, ids []int64) (string, []any) {
	marks := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		marks[i] = b.ph(start + i)
		args[i] = id
	}
	return strings.Join(marks, ", "), args
}
