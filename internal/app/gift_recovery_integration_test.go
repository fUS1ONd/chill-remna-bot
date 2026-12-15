package app

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
	_ "remnabot/internal/storage/drivers"
)

// Интеграционная проверка тикета 06 на настоящих SQLite и PostgreSQL:
// отказ до записи, потеря ответа после записи, рестарт между успехом панели
// и локальной фиксацией, ожидание при недоступной панели и освобождение с
// учётом срока активации.

var giftRecoveryUniqSeq atomic.Int64

func giftRecoveryUniq() int64 {
	return time.Now().UnixNano()/1000 + giftRecoveryUniqSeq.Add(1)
}

func giftRecoveryCode(prefix string) string {
	return fmt.Sprintf("%s%d", prefix, giftRecoveryUniq())
}

func giftRecoveryUID() int64 {
	return 2_000_000_000_000 + giftRecoveryUniq()%900_000_000
}

// giftRecoveryPGSchema создаёт отдельную схему для интеграционного прогона
// приложения: тесты хранилища в соседнем пакете чистят общие таблицы, и без
// изоляции прогоны мешали бы друг другу. Схема удаляется после теста.
func giftRecoveryPGSchema(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("подключение к PostgreSQL: %v", err)
	}
	schema := fmt.Sprintf("gift_recovery_%d", giftRecoveryUniq())
	if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = db.Close()
		t.Fatalf("создание схемы PostgreSQL: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = db.Close()
	})
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("разбор TEST_POSTGRES_DSN: %v", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return dsn + " search_path=" + schema
}

func giftRecoveryEachStore(t *testing.T, fn func(t *testing.T, st storage.Storage)) {
	t.Helper()
	run := func(t *testing.T, kind, dsn string) {
		t.Helper()
		st, err := storage.Open(kind, dsn, nil)
		if err != nil {
			t.Fatalf("открытие БД %s: %v", kind, err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if err := st.Migrate(context.Background()); err != nil {
			t.Fatalf("миграции %s: %v", kind, err)
		}
		fn(t, st)
	}
	t.Run("sqlite", func(t *testing.T) {
		run(t, model.DBSQLite, filepath.Join(t.TempDir(), "gift-recovery.db"))
	})
	if dsn := os.Getenv("TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			run(t, model.DBPostgres, giftRecoveryPGSchema(t, dsn))
		})
	}
}

func giftRecoveryStoreApp(t *testing.T, st storage.Storage, panel *giftActivationPanel, now time.Time) (*App, *fakeMsg, *bytes.Buffer) {
	t.Helper()
	a, fm, _, logs := giftOpenTestApp(t)
	a.store = st
	a.now = func() time.Time { return now }
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.botCfg.Trial.Enabled = true
	a.botCfg.Trial.Days = 3
	a.botCfg.Trial.TrafficGB = 5
	a.botCfg.Plan.ActiveInternalSquads = []string{acWLSquadUUID}
	a.botCfg.Plan.ExternalSquadUUID = "ext-wl"
	a.mu.Unlock()
	return a, fm, logs
}

func giftRecoveryCreateInvite(t *testing.T, st storage.Storage, code string, created, deadline time.Time) {
	t.Helper()
	if err := st.CreateInvite(context.Background(), &model.Invite{
		Code:       code,
		MaxUses:    1,
		ExpiresAt:  deadline.Format(time.RFC3339),
		CreatedAt:  created.Format(time.RFC3339),
		Grant:      model.InviteGrantGift,
		GiftState:  model.GiftStateAvailable,
		GiftNumber: 0,
	}); err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
}

// Отказ панели до записи освобождает попытку: подарок остаётся свободным,
// Доступ и срок не выдаются, повтор после восстановления панели проходит.
func TestGiftRecovery_RealStoreRefusalBeforeWrite(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("recrefuse")
		giftRecoveryCreateInvite(t, st, code, now, deadline)

		panel := newGiftActivationPanel()
		panel.setWriteStatus(500)
		a, fm, logs := giftRecoveryStoreApp(t, st, panel, now)

		got := pressGiftActivate(t, a, fm, uid, code)
		requireGiftScreenText(t, got,
			"Не удалось активировать подарок",
			"Подписка не выдана. Подарок можно забрать по этой же ссылке до окончания срока активации.",
		)
		if att, err := st.GiftAttempt(ctx, code); err != nil || att != nil {
			t.Fatalf("после отказа до записи попытка осталась: %+v err=%v", att, err)
		}
		inv, err := st.GetInvite(ctx, code)
		if err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 || inv.Used != 0 {
			t.Fatalf("после отказа до записи подарок не свободен: %+v err=%v", inv, err)
		}
		if u, _ := st.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("после отказа до записи выдан Доступ: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts == 0 || writes != 0 || users != 0 {
			t.Fatalf("отказ до записи: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		// Перезапуск с восстановленной панелью: подарок можно забрать.
		panel.setWriteStatus(0)
		a2, fm2, logs2 := giftRecoveryStoreApp(t, st, panel, now)
		done := pressGiftActivate(t, a2, fm2, uid, code)
		requireGiftScreenText(t, done, "🎁 Подарок активирован", "Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)))
		if u, _ := st.GetUser(ctx, uid); u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire {
			t.Fatalf("повтор после отказа: пользователь %+v", u)
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("повтор после отказа: подарок %+v", inv)
		}
		if strings.Contains(logs.String(), code) || strings.Contains(logs2.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s\n%s", logs.String(), logs2.String())
		}
	})
}

// Потеря ответа после записи и рестарт: сохранённая попытка переживает
// перезапуск, проверка статуса восстанавливает подписку с исходным сроком,
// Доступом и получателем без второй записи в панель.
func TestGiftRecovery_RealStoreLostResponseAndRestart(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("reclost")
		giftRecoveryCreateInvite(t, st, code, now, deadline)

		panel := newGiftActivationPanel()
		panel.setWriteMode("drop")
		a1, fm1, logs1 := giftRecoveryStoreApp(t, st, panel, now)
		got := pressGiftActivate(t, a1, fm1, uid, code)
		requireGiftScreenText(t, got, "Проверяем активацию")
		att, err := st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.State != model.GiftAttemptUncertain || att.TelegramID != uid {
			t.Fatalf("попытка после потери ответа: %+v err=%v", att, err)
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("подарок после потери ответа: %+v", inv)
		}

		// Рестарт: свежее приложение на той же базе и панели.
		a2, fm2, logs2 := giftRecoveryStoreApp(t, st, panel, now)
		opened := openGiftScreenFor(t, a2, fm2, uid, code)
		requireGiftScreenText(t, opened, "Проверяем активацию", "Ответ задерживается. Проверьте статус через пару минут.")
		if strings.Contains(opened, "🎁 Активировать") || strings.Contains(opened, "Попробовать снова") {
			t.Fatalf("после рестарта при неизвестном исходе обещана выдача:\n%s", opened)
		}
		status := pressGiftButtonFor(t, a2, fm2, uid, "Проверить статус")
		requireGiftScreenText(t, status,
			"Уточняем статус…",
			"✅ Подарок активирован",
			"Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)),
		)
		att, err = st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
			att.TelegramID != uid || att.PlannedExpire != wantExpire {
			t.Fatalf("попытка после сверки: %+v err=%v", att, err)
		}
		inv, err := st.GetInvite(ctx, code)
		if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("подарок после сверки: %+v err=%v", inv, err)
		}
		u, err := st.GetUser(ctx, uid)
		if err != nil || u == nil || !u.Whitelisted || u.TrialUsedAt == "" ||
			u.SubExpireAt != wantExpire || u.NotifyKind != "gift" {
			t.Fatalf("пользователь после сверки: %+v err=%v", u, err)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("сверка повторно записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		// Повторная проверка безопасна и не добавляет срок.
		before := len(fm2.texts)
		a2.handleCallback(ctx, cb(uid, cbGift+":status:"+code))
		repeat := strings.Join(fm2.texts[before:], "\n")
		requireGiftScreenText(t, repeat, "✅ Подарок активирован", "Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)))
		if u2, _ := st.GetUser(ctx, uid); u2 == nil || u2.SubExpireAt != wantExpire {
			t.Fatalf("повторная сверка изменила срок: %+v", u2)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("повторная сверка изменила панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs1.String(), code) || strings.Contains(logs2.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s\n%s", logs1.String(), logs2.String())
		}
	})
}

// Рестарт между успехом панели и локальной фиксацией: попытка осталась
// reserved, панель уже содержит выданную подписку. После перезапуска сверка
// фиксирует успех с исходным сроком без новой записи в панель.
func TestGiftRecovery_RealStoreRestartBeforeLocalCommit(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("reccommit")
		giftRecoveryCreateInvite(t, st, code, started, deadline)

		panel := newGiftActivationPanel()
		seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
		res, err := st.ReserveGiftAttempt(ctx, code, uid, started, plannedExpire)
		if err != nil || res.Status != storage.GiftReserveOK {
			t.Fatalf("подготовка reserved-попытки: %+v err=%v", res, err)
		}
		if att, _ := st.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptReserved {
			t.Fatalf("попытка до рестарта: %+v", att)
		}

		// Рестарт: локальная фиксация не выполнялась.
		a, fm, logs := giftRecoveryStoreApp(t, st, panel, started)
		opened := openGiftScreenFor(t, a, fm, uid, code)
		requireGiftScreenText(t, opened, "Проверяем активацию")
		status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
		requireGiftScreenText(t, status,
			"Уточняем статус…",
			"✅ Подарок активирован",
			"Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)),
		)

		att, err := st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
			att.TelegramID != uid || att.PlannedExpire != plannedExpire {
			t.Fatalf("попытка после сверки: %+v err=%v", att, err)
		}
		inv, err := st.GetInvite(ctx, code)
		if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
			inv.GiftRecipient != uid || inv.GiftActivatedAt != started.Format(time.RFC3339) {
			t.Fatalf("подарок после сверки: %+v err=%v", inv, err)
		}
		u, err := st.GetUser(ctx, uid)
		if err != nil || u == nil || !u.Whitelisted || u.TrialUsedAt == "" ||
			u.SubExpireAt != plannedExpire || u.NotifyKind != "gift" {
			t.Fatalf("пользователь после сверки: %+v err=%v", u, err)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
			t.Fatalf("сверка записала в панель поверх успеха: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}

// Подтверждённое отсутствие выдачи освобождает попытку с учётом срока:
// в пределах срока подарок снова доступен, после срока остаётся
// просроченным и заново не выдаётся.
func TestGiftRecovery_RealStoreAbsenceRespectsDeadline(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)

		t.Run("в пределах срока", func(t *testing.T) {
			panel := newGiftActivationPanel()
			uid := giftRecoveryUID()
			code := giftRecoveryCode("recabs")
			giftRecoveryCreateInvite(t, st, code, started, deadline)
			if res, err := st.ReserveGiftAttempt(ctx, code, uid, started, plannedExpire); err != nil || res.Status != storage.GiftReserveOK {
				t.Fatalf("резерв: %+v err=%v", res, err)
			}
			if err := st.MarkGiftAttemptUncertain(ctx, code, uid, started.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			a, fm, logs := giftRecoveryStoreApp(t, st, panel, started)
			opened := openGiftScreenFor(t, a, fm, uid, code)
			requireGiftScreenText(t, opened, "Проверяем активацию")
			status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
			requireGiftScreenText(t, status, "Уточняем статус…", "Подарок не использован",
				"Подписка не была выдана. Можно повторить активацию по этой же ссылке.")

			a2, fm2, logs2 := giftRecoveryStoreApp(t, st, panel, started)
			done := pressGiftActivate(t, a2, fm2, uid, code)
			requireGiftScreenText(t, done, "🎁 Подарок активирован")
			if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
				t.Fatalf("повтор после освобождения: %+v", inv)
			}
			if strings.Contains(logs.String(), code) || strings.Contains(logs2.String(), code) {
				t.Fatalf("код подарка попал в лог:\n%s\n%s", logs.String(), logs2.String())
			}
		})

		t.Run("после срока", func(t *testing.T) {
			panel := newGiftActivationPanel()
			uid := giftRecoveryUID()
			code := giftRecoveryCode("recexp")
			giftRecoveryCreateInvite(t, st, code, started, deadline)
			if res, err := st.ReserveGiftAttempt(ctx, code, uid, started, plannedExpire); err != nil || res.Status != storage.GiftReserveOK {
				t.Fatalf("резерв: %+v err=%v", res, err)
			}
			if err := st.MarkGiftAttemptUncertain(ctx, code, uid, started.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			now := deadline.Add(time.Hour)
			a, fm, logs := giftRecoveryStoreApp(t, st, panel, now)
			opened := openGiftScreenFor(t, a, fm, uid, code)
			requireGiftScreenText(t, opened, "Проверяем активацию")
			status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
			requireGiftScreenText(t, status, "Уточняем статус…", "Срок активации истёк",
				"Подписка не была выдана. Срок действия ссылки закончился.")
			if att, _ := st.GiftAttempt(ctx, code); att != nil {
				t.Fatalf("истёкшая попытка осталась: %+v", att)
			}
			if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusExpired {
				t.Fatalf("предпросмотр после истечения: %+v", dto)
			}
			other := giftRecoveryUID()
			a2, fm2, logs2 := giftRecoveryStoreApp(t, st, panel, now)
			foreign := openGiftScreenFor(t, a2, fm2, other, code)
			requireGiftScreenText(t, foreign, "Срок активации истёк",
				"Забрать подарок можно было до "+formatGiftTestDeadline(deadline))
			if containsString(giftKeyboardLabels(fm2.lastKB), "🎁 Активировать") {
				t.Fatalf("у просроченного подарка есть кнопка активации: %v", fm2.lastKB)
			}
			before := len(fm2.texts)
			a2.handleCallback(ctx, cb(other, cbGift+":act:"+code))
			requireGiftScreenText(t, strings.Join(fm2.texts[before:], "\n"), "Срок активации истёк")
			if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
				t.Fatalf("просроченный подарок записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
			}
			if strings.Contains(logs.String(), code) || strings.Contains(logs2.String(), code) {
				t.Fatalf("код подарка попал в лог:\n%s\n%s", logs.String(), logs2.String())
			}
		})
	})
}

// Недоступная панель сохраняет ожидание после рестарта; после возврата
// панели проверка статуса восстанавливает успех без второй записи.
func TestGiftRecovery_RealStorePanelUnavailableSurvivesRestart(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("recpaneldown")
		giftRecoveryCreateInvite(t, st, code, now, deadline)

		panel := newGiftActivationPanel()
		panel.setWriteMode("drop")
		a1, fm1, logs1 := giftRecoveryStoreApp(t, st, panel, now)
		got := pressGiftActivate(t, a1, fm1, uid, code)
		requireGiftScreenText(t, got, "Проверяем активацию")
		panel.setDown(true)

		a2, fm2, logs2 := giftRecoveryStoreApp(t, st, panel, now)
		opened := openGiftScreenFor(t, a2, fm2, uid, code)
		requireGiftScreenText(t, opened, "Проверяем активацию",
			"Ответ задерживается. Проверьте статус через пару минут.")
		check := pressGiftButtonFor(t, a2, fm2, uid, "Проверить статус")
		requireGiftScreenText(t, check, "Уточняем статус…", "Проверяем активацию")
		if att, _ := st.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptUncertain || att.TelegramID != uid {
			t.Fatalf("попытка при недоступной панели: %+v", att)
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			t.Fatalf("подарок при недоступной панели: %+v", inv)
		}
		if u, _ := st.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
			t.Fatalf("при недоступной панели выдан Доступ: %+v", u)
		}

		panel.setDown(false)
		recovered := pressGiftButtonFor(t, a2, fm2, uid, "Проверить статус")
		requireGiftScreenText(t, recovered, "Уточняем статус…", "✅ Подарок активирован")
		u, err := st.GetUser(ctx, uid)
		if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire {
			t.Fatalf("пользователь после возврата панели: %+v err=%v", u, err)
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("подарок после возврата панели: %+v", inv)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("после возврата панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs1.String(), code) || strings.Contains(logs2.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s\n%s", logs1.String(), logs2.String())
		}
	})
}

// Стартовая (фоновая) сверка после перезапуска сама находит успех панели,
// фиксирует его с исходным сроком и уведомляет получателя; повторный проход
// идемпотентен.
func TestGiftRecovery_RealStoreStartupPass(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("recstartup")
		giftRecoveryCreateInvite(t, st, code, started, deadline)

		panel := newGiftActivationPanel()
		seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
		res, err := st.ReserveGiftAttempt(ctx, code, uid, started, plannedExpire)
		if err != nil || res.Status != storage.GiftReserveOK {
			t.Fatalf("подготовка reserved-попытки: %+v err=%v", res, err)
		}

		// Рестарт: локальная фиксация не выполнялась, панель уже содержит
		// выданную подписку.
		a, fm, logs := giftRecoveryStoreApp(t, st, panel, started)
		a.recoverGiftAttempts(ctx)
		requireGiftScreenText(t, fm.joined(),
			"✅ Подарок активирован",
			"Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)),
		)
		if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
			t.Fatalf("стартовая сверка не предложила подключение: %v", fm.lastKB)
		}
		att, err := st.GiftAttempt(ctx, code)
		if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
			att.TelegramID != uid || att.PlannedExpire != plannedExpire {
			t.Fatalf("попытка после стартовой сверки: %+v err=%v", att, err)
		}
		inv, err := st.GetInvite(ctx, code)
		if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
			inv.GiftRecipient != uid || inv.GiftActivatedAt != started.Format(time.RFC3339) {
			t.Fatalf("подарок после стартовой сверки: %+v err=%v", inv, err)
		}
		u, err := st.GetUser(ctx, uid)
		if err != nil || u == nil || !u.Whitelisted || u.TrialUsedAt == "" ||
			u.SubExpireAt != plannedExpire || u.NotifyKind != "gift" {
			t.Fatalf("пользователь после стартовой сверки: %+v err=%v", u, err)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
			t.Fatalf("стартовая сверка записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		before := len(fm.texts)
		a.recoverGiftAttempts(ctx)
		if len(fm.texts) != before {
			t.Fatalf("повторный стартовый проход отправил лишние сообщения: %d -> %d", before, len(fm.texts))
		}
		if u2, _ := st.GetUser(ctx, uid); u2 == nil || u2.SubExpireAt != plannedExpire {
			t.Fatalf("повторный стартовый проход изменил срок: %+v", u2)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}

// Сверка не освобождает подарок, пока выдача ещё выполняется в панели:
// иначе отсутствие записи до её появления было бы принято за отказ.
func TestGiftRecovery_RealStoreDoesNotReleaseInFlightAttempt(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
		uid := giftRecoveryUID()
		code := giftRecoveryCode("recinflight")
		giftRecoveryCreateInvite(t, st, code, now, deadline)

		panel := newGiftActivationPanel()
		a, fm, logs := giftRecoveryStoreApp(t, st, panel, now)
		openGiftScreenFor(t, a, fm, uid, code)

		entered := make(chan struct{})
		gate := make(chan struct{})
		var once bool
		panel.setBeforeWrite(func() {
			if !once {
				once = true
				close(entered)
			}
			<-gate
		})
		done := make(chan struct{})
		go func() {
			a.handleCallback(ctx, cb(uid, cbGift+":act:"+code))
			close(done)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("запрос активации не дошёл до панели")
		}

		recovered := make(chan struct{})
		go func() {
			a.recoverGiftAttempts(ctx)
			close(recovered)
		}()
		select {
		case <-recovered:
		case <-time.After(5 * time.Second):
			close(gate)
			t.Fatal("сверка во время идущей выдачи зависла")
		}
		if att, _ := st.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptReserved || att.TelegramID != uid {
			close(gate)
			t.Fatalf("сверка изменила идущую попытку: %+v", att)
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
			close(gate)
			t.Fatalf("сверка изменила подарок во время выдачи: %+v", inv)
		}
		if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusChecking {
			close(gate)
			t.Fatalf("предпросмотр во время выдачи: %+v", dto)
		}

		close(gate)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("активация не завершилась")
		}
		if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("подарок после идущей выдачи: %+v", inv)
		}
		if u, _ := st.GetUser(ctx, uid); u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire {
			t.Fatalf("пользователь после идущей выдачи: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("панель после идущей выдачи: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}
