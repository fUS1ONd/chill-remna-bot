package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"remnabot/internal/model"
)

// Итог атомарного резервирования подарка.
const (
	GiftReserveOK         = "reserved"
	GiftReserveChecking   = "checking"
	GiftReserveActivated  = "activated"
	GiftReserveExpired    = "expired"
	GiftReserveRevoked    = "revoked"
	GiftReserveInvalid    = "invalid"
	GiftReserveBusy       = "busy"
	GiftReserveBlocked    = "blocked"
	GiftReserveTrial      = "trial_used"
	GiftReserveSubscribed = "subscribed"
)

// GiftReserveResult — итог резервирования попытки активации подарка.
// Attempt заполнен для созданной попытки и для уже активной попытки по тому
// же подарку; Invite — текущее состояние подарка.
type GiftReserveResult struct {
	Status  string
	Attempt *model.GiftAttempt
	Invite  *model.Invite
}

func scanGiftAttempt(sc interface{ Scan(...any) error }) (model.GiftAttempt, error) {
	var a model.GiftAttempt
	err := sc.Scan(&a.Code, &a.TelegramID, &a.State, &a.PlannedExpire, &a.ActivatedAt, &a.StartedAt, &a.UpdatedAt)
	return a, err
}

func (b *base) giftAttemptQ(ctx context.Context, q giftQueryer, code string) (*model.GiftAttempt, error) {
	a, err := scanGiftAttempt(q.QueryRowContext(ctx,
		"SELECT code, tg_id, state, planned_expire, activated_at, started_at, updated_at "+
			"FROM gift_attempts WHERE code = "+b.ph(1), code))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GiftAttempt читает сохранённую попытку активации подарка.
func (b *base) GiftAttempt(ctx context.Context, code string) (*model.GiftAttempt, error) {
	return b.giftAttemptQ(ctx, b.db, code)
}

// PendingGiftAttempts читает попытки в ожидании сверки с панелью. Коды
// подарков нужны вызывающему для сверки и в журнал не пишутся.
func (b *base) PendingGiftAttempts(ctx context.Context, limit int) ([]model.GiftAttempt, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), limit передаётся биндовым параметром
	rows, err := b.db.QueryContext(ctx,
		"SELECT code, tg_id, state, planned_expire, activated_at, started_at, updated_at "+
			"FROM gift_attempts WHERE state IN ('reserved', 'uncertain') "+
			"ORDER BY updated_at ASC, started_at ASC, code ASC LIMIT "+b.ph(1), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.GiftAttempt
	for rows.Next() {
		a, err := scanGiftAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// TouchGiftAttempt обновляет updated_at у ожидающей попытки, чтобы застрявшие
// записи уходили в конец очереди PendingGiftAttempts и не блокировали свежие.
func (b *base) TouchGiftAttempt(ctx context.Context, code string, now time.Time) error {
	at := now.UTC().Format(time.RFC3339)
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	_, err := b.db.ExecContext(ctx,
		"UPDATE gift_attempts SET updated_at = "+b.ph(1)+
			" WHERE code = "+b.ph(2)+" AND state IN ('reserved', 'uncertain')",
		at, code)
	return err
}

// HasActiveGiftAttempt сообщает, что по аккаунту идёт незавершённая попытка
// активации подарка или удерживается слот выдачи в gift_attempt_accounts.
func (b *base) HasActiveGiftAttempt(ctx context.Context, tgID int64) (bool, error) {
	if tgID == 0 {
		return false, nil
	}
	var n int
	if err := b.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gift_attempt_accounts WHERE account_id = "+b.ph(1), tgID).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := b.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gift_attempts WHERE tg_id = "+b.ph(1)+" AND state IN ('reserved', 'uncertain')", tgID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ReserveGiftAttempt атомарно проверяет доступность подарка, историю и
// занятость аккаунта, затем сохраняет попытку до обращения к панели.
// Уникальность строки попытки по подарку и строк-держателей по каждому
// известному идентификатору получателя (текущему и связанным) исключает
// параллельную выдачу в SQLite и PostgreSQL.
func (b *base) ReserveGiftAttempt(ctx context.Context, code string, tgID int64, now time.Time, plannedExpire string) (GiftReserveResult, error) {
	var res GiftReserveResult
	if tgID == 0 {
		return res, errors.New("storage: пустой получатель подарка")
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	// Зависший держатель триала не должен навсегда запирать подарок.
	if err := b.cleanupStaleTrialClaims(ctx, tx, now); err != nil {
		return res, err
	}

	// Захватываем строку приглашения тем же способом, что и отзыв: пока
	// попытка резервируется, отзыв ждёт, и наоборот.
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	lockRes, err := tx.ExecContext(ctx,
		"UPDATE invites SET used = used WHERE code = "+b.ph(1), code)
	if err != nil {
		return res, err
	}
	if n, _ := lockRes.RowsAffected(); n == 0 {
		res.Status = GiftReserveInvalid
		return res, nil
	}

	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	inv, err := scanInvite(tx.QueryRowContext(ctx,
		"SELECT "+inviteCols+inviteFrom+" WHERE i.code = "+b.ph(1), code))
	if errors.Is(err, sql.ErrNoRows) {
		res.Status = GiftReserveInvalid
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Invite = &inv
	if !inv.Gift() {
		res.Status = GiftReserveInvalid
		return res, nil
	}
	// Активная попытка проверяется раньше срока и отзыва: она могла начаться
	// до expires_at, и после его наступления исход всё ещё ждёт сверки.
	if att, err := b.giftAttemptQ(ctx, tx, code); err != nil {
		return res, err
	} else if att != nil {
		res.Attempt = att
		if att.State == model.GiftAttemptActivated {
			res.Status = GiftReserveActivated
		} else {
			res.Status = GiftReserveChecking
		}
		return res, nil
	}
	switch inv.GiftStatus(now) {
	case model.GiftStatusAvailable:
	case model.GiftStatusRevoked:
		res.Status = GiftReserveRevoked
		return res, nil
	case model.GiftStatusExpired:
		res.Status = GiftReserveExpired
		return res, nil
	case model.GiftStatusActivated:
		res.Status = GiftReserveActivated
		return res, nil
	default:
		res.Status = GiftReserveInvalid
		return res, nil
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
	started := now.UTC().Format(time.RFC3339)
	for _, id := range sortedIDs {
		if id == 0 {
			continue
		}
		// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
		_, err := tx.ExecContext(ctx,
			"INSERT INTO gift_attempt_accounts (account_id, code) VALUES ("+b.ph(1)+", "+b.ph(2)+")",
			id, code)
		if err != nil {
			if isUniqueViolation(err) {
				res.Status = GiftReserveBusy
				return res, nil
			}
			return res, err
		}
	}
	// История читается после захвата строк-держателей: успешная выдача
	// очищает их в той же транзакции, что и пишет историю, поэтому
	// параллельная попытка дождётся коммита и увидит готовую историю.
	hist, err := b.giftHistoryQ(ctx, tx, tgID)
	if err != nil {
		return res, err
	}
	if hist.Blocked {
		res.Status = GiftReserveBlocked
		return res, nil
	}
	if hist.Subscribed || hist.GiftUsed {
		res.Status = GiftReserveSubscribed
		return res, nil
	}
	if hist.TrialUsed {
		res.Status = GiftReserveTrial
		return res, nil
	}

	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO gift_attempts (code, tg_id, state, planned_expire, activated_at, started_at, updated_at) "+
			"VALUES ("+b.ph(1)+", "+b.ph(2)+", "+b.ph(3)+", "+b.ph(4)+", '', "+b.ph(5)+", "+b.ph(6)+")",
		code, tgID, model.GiftAttemptReserved, plannedExpire, started, started); err != nil {
		if isUniqueViolation(err) {
			res.Status = GiftReserveChecking
			return res, nil
		}
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Status = GiftReserveOK
	res.Attempt = &model.GiftAttempt{
		Code:          code,
		TelegramID:    tgID,
		State:         model.GiftAttemptReserved,
		PlannedExpire: plannedExpire,
		StartedAt:     started,
		UpdatedAt:     started,
	}
	return res, nil
}

// MarkGiftAttemptUncertain переводит попытку в ожидание сверки.
func (b *base) MarkGiftAttemptUncertain(ctx context.Context, code string, tgID int64, at string) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	lockRes, err := tx.ExecContext(ctx,
		"UPDATE invites SET used = used WHERE code = "+b.ph(1), code)
	if err != nil {
		return err
	}
	if n, _ := lockRes.RowsAffected(); n == 0 {
		return errors.New("storage: подарок не найден")
	}
	att, err := b.giftAttemptQ(ctx, tx, code)
	if err != nil {
		return err
	}
	if att == nil || att.TelegramID != tgID {
		return errors.New("storage: попытка активации не найдена")
	}
	if att.State == model.GiftAttemptActivated {
		return errors.New("storage: подарок уже активирован")
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"UPDATE gift_attempts SET state = "+b.ph(1)+", updated_at = "+b.ph(2)+
			" WHERE code = "+b.ph(3)+" AND tg_id = "+b.ph(4)+
			" AND state IN ('reserved', 'uncertain')",
		model.GiftAttemptUncertain, at, code, tgID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseGiftAttempt снимает резервирование после доказанного отказа без
// выдачи и освобождает занятые попыткой аккаунты. Активированный подарок не
// освобождается.
func (b *base) ReleaseGiftAttempt(ctx context.Context, code string, tgID int64) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	lockRes, err := tx.ExecContext(ctx,
		"UPDATE invites SET used = used WHERE code = "+b.ph(1), code)
	if err != nil {
		return err
	}
	if n, _ := lockRes.RowsAffected(); n == 0 {
		return nil
	}
	att, err := b.giftAttemptQ(ctx, tx, code)
	if err != nil {
		return err
	}
	if att == nil {
		return nil
	}
	if att.TelegramID != tgID {
		return errors.New("storage: попытка принадлежит другому получателю")
	}
	if att.State == model.GiftAttemptActivated {
		return errors.New("storage: активированный подарок не освобождается")
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM gift_attempts WHERE code = "+b.ph(1), code); err != nil {
		return err
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM gift_attempt_accounts WHERE code = "+b.ph(1), code); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteGiftActivation атомарно фиксирует успешную выдачу подарка:
// состояние подарка, получатель, попытка, Доступ и замена обычного триала.
// Повтор для того же получателя идемпотентен и не меняет срок.
func (b *base) CompleteGiftActivation(ctx context.Context, code string, tgID int64, activatedAt, expireAt string) (*model.Invite, error) {
	if tgID == 0 {
		return nil, errors.New("storage: пустой получатель подарка")
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	lockRes, err := tx.ExecContext(ctx,
		"UPDATE invites SET used = used WHERE code = "+b.ph(1), code)
	if err != nil {
		return nil, err
	}
	if n, _ := lockRes.RowsAffected(); n == 0 {
		return nil, errors.New("storage: подарок не найден")
	}
	att, err := b.giftAttemptQ(ctx, tx, code)
	if err != nil {
		return nil, err
	}
	if att == nil || att.TelegramID != tgID {
		return nil, errors.New("storage: попытка активации не найдена")
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	inv, err := scanInvite(tx.QueryRowContext(ctx,
		"SELECT "+inviteCols+inviteFrom+" WHERE i.code = "+b.ph(1), code))
	if err != nil {
		return nil, err
	}
	if !inv.Gift() {
		return nil, errors.New("storage: приглашение не является подарком")
	}
	if att.State == model.GiftAttemptActivated {
		if inv.GiftRecipient != tgID {
			return nil, errors.New("storage: подарок активирован другим получателем")
		}
		return &inv, nil
	}
	if inv.GiftRecipient != 0 && inv.GiftRecipient != tgID {
		return nil, errors.New("storage: подарок уже закреплён за другим получателем")
	}

	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"UPDATE gift_invites SET gift_state = "+b.ph(1)+", gift_recipient = "+b.ph(2)+", gift_activated_at = "+b.ph(3)+
			" WHERE code = "+b.ph(4)+" AND gift_state <> 'activated' AND gift_recipient = 0",
		model.GiftStateActivated, tgID, activatedAt, code); err != nil {
		return nil, err
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"UPDATE invites SET used = CASE WHEN used = 0 THEN 1 ELSE used END WHERE code = "+b.ph(1), code); err != nil {
		return nil, err
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"UPDATE gift_attempts SET state = "+b.ph(1)+", activated_at = "+b.ph(2)+", planned_expire = "+b.ph(3)+
			", updated_at = "+b.ph(4)+" WHERE code = "+b.ph(5)+" AND tg_id = "+b.ph(6),
		model.GiftAttemptActivated, activatedAt, expireAt, activatedAt, code, tgID); err != nil {
		return nil, err
	}
	// Успешная выдача снимает занятость аккаунтов: история подарка уже
	// записана в этой же транзакции, а временные держатели больше не нужны.
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM gift_attempt_accounts WHERE code = "+b.ph(1), code); err != nil {
		return nil, err
	}
	// Строка пользователя могла ещё не существовать (новичок или аккаунт по
	// почте): заводим её и фиксируем Доступ, замену триала и срок подписки.
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO users (telegram_id, p2p_approved, created_at) VALUES ("+b.ph(1)+", 0, "+b.ph(2)+
			") ON CONFLICT (telegram_id) DO NOTHING", tgID, activatedAt); err != nil {
		return nil, err
	}
	trialExpr := "CASE WHEN trial_used_at IS NULL THEN " + b.ph(1) + " ELSE trial_used_at END"
	if b.kind == model.DBSQLite {
		// В SQLite колонка добавлена как TEXT NOT NULL DEFAULT '', поэтому
		// пустая строка — тоже «триал ещё не отмечен».
		trialExpr = "CASE WHEN trial_used_at IS NULL OR trial_used_at = '' THEN " + b.ph(1) + " ELSE trial_used_at END"
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	if _, err := tx.ExecContext(ctx,
		"UPDATE users SET whitelisted = 1, trial_used_at = "+trialExpr+", "+
			"sub_expire_at = "+b.ph(2)+", notify_kind = "+b.ph(3)+", notify_sent = '', gift_entry = 0 "+
			"WHERE telegram_id = "+b.ph(4),
		activatedAt, expireAt, "gift", tgID); err != nil {
		return nil, err
	}
	// #nosec G202 -- b.ph выдаёт только placeholder драйвера ($1/?), значения передаются биндовыми параметрами
	done, err := scanInvite(tx.QueryRowContext(ctx,
		"SELECT "+inviteCols+inviteFrom+" WHERE i.code = "+b.ph(1), code))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &done, nil
}
