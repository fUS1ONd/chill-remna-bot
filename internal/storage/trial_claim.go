package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Итог атомарного резервирования обычного триала.
const (
	// TrialReserveOK — аккаунты получателя заняты, триал можно выдавать.
	TrialReserveOK = "reserved"
	// TrialReserveUnavailable — у получателя или связанного аккаунта уже есть
	// триал, подписка или подарок: выдачи нет.
	TrialReserveUnavailable = "unavailable"
	// TrialReserveBusy — аккаунт уже занят другой незавершённой бесплатной
	// выдачей (триалом или подарком); выдачи нет.
	TrialReserveBusy = "busy"
)

// TrialReserveResult — итог резервирования обычного триала.
type TrialReserveResult struct {
	Status string
	// Claim — код держателя для точного снятия только своей попытки.
	Claim string
}

// Держатели аккаунтов незавершённых бесплатных выдач живут в общей таблице
// gift_attempt_accounts с уникальным account_id: так обычный триал и подарок
// сериализуются одной и той же строкой в SQLite и PostgreSQL. Код держателя
// триала начинается с trial:<tg_id>:<unix_nano>, чтобы его можно было отличить
// от кода подарка, освободить только свою попытку и убрать зависшие держатели.
const (
	trialClaimPrefix = "trial:"
	// Столько держатель триала считается живым без завершения. Панель отвечает
	// за секунды; зависший после падения процесса держатель не должен вечно
	// запирать подарок и повторную выдачу.
	trialClaimTTL = 10 * time.Minute
)

func trialClaimCode(tgID int64, now time.Time) string {
	return fmt.Sprintf("%s%d:%d", trialClaimPrefix, tgID, now.UTC().UnixNano())
}

// trialBlockedQ проверяет историю обычного триала по текущему и связанным
// аккаунтам: отметку триала, срок подписки или полученный подарок. Старые
// платежи сюда намеренно не входят: возврат неиспользованного триала снимает
// отметку в users, а запись о прежнем платеже остаётся и не должна запирать
// повторную выдачу.
func (b *base) trialBlockedQ(ctx context.Context, q giftQueryer, tgID int64) (bool, error) {
	ids, err := b.giftLinkedAccountsQ(ctx, q, tgID)
	if err != nil {
		return false, err
	}
	in, args := b.giftInList(1, ids)
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	rows, err := q.QueryContext(ctx,
		"SELECT trial_used_at, COALESCE(sub_expire_at, '') FROM users WHERE telegram_id IN ("+in+")",
		args...)
	if err != nil {
		return false, err
	}
	blocked := false
	for rows.Next() {
		var trial sql.NullString
		var sub string
		if err := rows.Scan(&trial, &sub); err != nil {
			_ = rows.Close()
			return false, err
		}
		if (trial.Valid && trial.String != "") || sub != "" {
			blocked = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	if blocked {
		return true, nil
	}
	var gifts int
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gift_invites WHERE gift_recipient IN ("+in+")", args...).Scan(&gifts); err != nil {
		return false, err
	}
	return gifts > 0, nil
}

func isStaleTrialClaim(code string, now time.Time) bool {
	if !strings.HasPrefix(code, trialClaimPrefix) {
		return false
	}
	rest := strings.TrimPrefix(code, trialClaimPrefix)
	idx := strings.LastIndexByte(rest, ':')
	if idx < 0 {
		return false
	}
	ts, err := strconv.ParseInt(rest[idx+1:], 10, 64)
	if err != nil {
		return false
	}
	return now.Sub(time.Unix(0, ts)) > trialClaimTTL
}

// TrialBlocked — публичная проверка для экранов доступности триала: история
// текущего и связанных аккаунтов плюс занятость любым незавершённым держателем.
func (b *base) TrialBlocked(ctx context.Context, tgID int64) (bool, error) {
	if tgID == 0 {
		return false, errors.New("storage: пустой получатель триала")
	}
	blocked, err := b.trialBlockedQ(ctx, b.db, tgID)
	if err != nil || blocked {
		return blocked, err
	}
	ids, err := b.giftLinkedAccounts(ctx, tgID)
	if err != nil {
		return false, err
	}
	in, args := b.giftInList(1, ids)
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	rows, err := b.db.QueryContext(ctx,
		"SELECT code FROM gift_attempt_accounts WHERE account_id IN ("+in+")", args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	now := time.Now().UTC()
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return false, err
		}
		if !isStaleTrialClaim(code, now) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// cleanupStaleTrialClaims удаляет держателей триала, переживших TTL. Активные
// держатели не трогаются: их timestamp моложе cutoff.
func (b *base) cleanupStaleTrialClaims(ctx context.Context, tx *sql.Tx, now time.Time) error {
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), шаблон передаётся биндовым параметром
	rows, err := tx.QueryContext(ctx,
		"SELECT account_id, code FROM gift_attempt_accounts WHERE code LIKE "+b.ph(1)+" ORDER BY account_id", trialClaimPrefix+"%")
	if err != nil {
		return err
	}
	type stale struct {
		accountID int64
		code      string
	}
	var old []stale
	for rows.Next() {
		var id int64
		var code string
		if err := rows.Scan(&id, &code); err != nil {
			_ = rows.Close()
			return err
		}
		if !isStaleTrialClaim(code, now) {
			continue
		}
		old = append(old, stale{accountID: id, code: code})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, s := range old {
		// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM gift_attempt_accounts WHERE account_id = "+b.ph(1)+" AND code = "+b.ph(2),
			s.accountID, s.code); err != nil {
			return err
		}
	}
	return nil
}

// ReserveTrial атомарно проверяет историю текущего и известных связанных
// аккаунтов и занимает их до выдачи обычного триала. Уникальный account_id
// держателей исключает вторую бесплатную выдачу — триал или подарок — как в
// одном процессе, так и между процессами на SQLite и PostgreSQL.
func (b *base) ReserveTrial(ctx context.Context, tgID int64, now time.Time) (TrialReserveResult, error) {
	var res TrialReserveResult
	if tgID == 0 {
		return res, errors.New("storage: пустой получатель триала")
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := b.cleanupStaleTrialClaims(ctx, tx, now); err != nil {
		return res, err
	}
	ids, err := b.giftLinkedAccountsQ(ctx, tx, tgID)
	if err != nil {
		return res, err
	}
	sortedIDs := append([]int64(nil), ids...)
	for i := 1; i < len(sortedIDs); i++ {
		for j := i; j > 0 && sortedIDs[j] < sortedIDs[j-1]; j-- {
			sortedIDs[j], sortedIDs[j-1] = sortedIDs[j-1], sortedIDs[j]
		}
	}
	code := trialClaimCode(tgID, now)
	for _, id := range sortedIDs {
		if id == 0 {
			continue
		}
		// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO gift_attempt_accounts (account_id, code) VALUES ("+b.ph(1)+", "+b.ph(2)+")",
			id, code); err != nil {
			if isUniqueViolation(err) {
				res.Status = TrialReserveBusy
				return res, nil
			}
			return res, err
		}
	}
	// Историю проверяем после захвата держателей: в PostgreSQL READ COMMITTED
	// вставка дождётся коммита параллельного CompleteTrial/CompleteGiftActivation,
	// и последующее чтение гарантированно увидит обновлённую историю.
	blocked, err := b.trialBlockedQ(ctx, tx, tgID)
	if err != nil {
		return res, err
	}
	if blocked {
		res.Status = TrialReserveUnavailable
		return res, nil
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Status = TrialReserveOK
	res.Claim = code
	return res, nil
}

// CompleteTrial фиксирует успешную выдачу обычного триала одной транзакцией:
// снимает держатели и записывает отметку об использовании и срок. Пока
// держатели не удалены в этой же транзакции, параллельный подарок ждёт и
// после коммита видит готовую историю.
func (b *base) CompleteTrial(ctx context.Context, claim string, tgID int64, usedAt, expireAt string) error {
	if tgID == 0 {
		return errors.New("storage: пустой получатель триала")
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if claim != "" {
		// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM gift_attempt_accounts WHERE code = "+b.ph(1), claim); err != nil {
			return err
		}
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	res, err := tx.ExecContext(ctx,
		"UPDATE users SET trial_used_at = "+b.ph(1)+", sub_expire_at = "+b.ph(2)+
			", notify_kind = "+b.ph(3)+", notify_sent = '' WHERE telegram_id = "+b.ph(4),
		usedAt, expireAt, "trial", tgID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("пользователь %d не найден", tgID)
	}
	return nil
}

// ReleaseTrial снимает держатели после доказанного отказа без выдачи или
// ошибки до панели. Активированный триал освобождается через CompleteTrial.
func (b *base) ReleaseTrial(ctx context.Context, claim string) error {
	if claim == "" {
		return nil
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), код передаётся биндовым параметром
	_, err := b.db.ExecContext(ctx,
		"DELETE FROM gift_attempt_accounts WHERE code = "+b.ph(1), claim)
	return err
}
