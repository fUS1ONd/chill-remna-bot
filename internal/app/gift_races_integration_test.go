package app

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/storage"
)

// Интеграционная проверка тикета 09 на настоящих SQLite и PostgreSQL:
// конкурентные активации по одной паре из Telegram и веба, два подарка одному
// аккаунту (включая связку Telegram ↔ почта), гонка отзыва с активацией и
// конкуренция обычного триала с подарком на всех точках выдачи.

var giftRaceUniqSeq atomic.Int64

func giftRaceUID() int64 {
	return 3_000_000_000_000 + (time.Now().UnixNano()/1000+giftRaceUniqSeq.Add(1))%900_000_000
}

func giftRaceCode(prefix string) string {
	return prefix + giftRaceUnix()
}

func giftRaceUnix() string {
	return strconv.FormatInt(time.Now().UnixNano()/1000+giftRaceUniqSeq.Add(1), 10)
}

// giftRaceWriteGate держит первый запрос на запись в панели на границе
// имитатора, пока тест запускает и проверяет второго участника гонки.
type giftRaceWriteGate struct {
	hits    atomic.Int32
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGiftRaceWriteGate(t *testing.T) *giftRaceWriteGate {
	t.Helper()
	g := &giftRaceWriteGate{
		reached: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	t.Cleanup(g.open)
	return g
}

func (g *giftRaceWriteGate) beforeWrite() {
	if g.hits.Add(1) == 1 {
		g.reached <- struct{}{}
	}
	<-g.release
}

func (g *giftRaceWriteGate) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(10 * time.Second):
		g.open()
		t.Fatal("запись не дошла до границы панели")
	}
}

func (g *giftRaceWriteGate) open() {
	g.once.Do(func() { close(g.release) })
}

func (g *giftRaceWriteGate) count() int {
	return int(g.hits.Load())
}

func giftRaceAwait[T any](t *testing.T, ch <-chan T, timeout time.Duration, gate *giftRaceWriteGate) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		if gate != nil {
			gate.open()
		}
		t.Fatal("второй участник гонки не завершился, пока первый ждал запись в панель")
		var zero T
		return zero
	}
}

func giftRaceSeedWebAccount(t *testing.T, st storage.Storage, id int64, email string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	ts := now.UTC().Format(time.RFC3339)
	if err := st.CreateWebUser(ctx, &model.WebUser{
		TgID: id, Email: email, PassHash: "x", CreatedAt: ts, VerifiedAt: ts,
	}); err != nil {
		t.Fatalf("создание веб-аккаунта %d: %v", id, err)
	}
	if err := st.UpsertUser(ctx, id); err != nil {
		t.Fatalf("создание пользователя %d: %v", id, err)
	}
}

// giftRaceSeedLinked создаёт известную связку Telegram ↔ почтовый аккаунт:
// переезд оставляет prev_tg_id, а второй web_users нужен, чтобы старый
// синтетический номер тоже мог пройти веб-активацию.
func giftRaceSeedLinked(t *testing.T, st storage.Storage, tgID, webID int64, email string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	giftRaceSeedWebAccount(t, st, webID, email, now)
	if err := st.UpsertUser(ctx, tgID); err != nil {
		t.Fatalf("создание Telegram-пользователя %d: %v", tgID, err)
	}
	if err := st.MoveAccount(ctx, webID, tgID); err != nil {
		t.Fatalf("привязка Telegram %d к %d: %v", tgID, webID, err)
	}
	ts := now.UTC().Format(time.RFC3339)
	if err := st.CreateWebUser(ctx, &model.WebUser{
		TgID: webID, Email: "prev-" + email, PassHash: "x", CreatedAt: ts, VerifiedAt: ts,
	}); err != nil {
		t.Fatalf("старый веб-вход %d: %v", webID, err)
	}
}

type giftRaceOpResult struct {
	Outcome  string
	State    string
	ExpireAt string
}

func giftRaceGiftOp(a *App, channel string, actor int64, code string) giftRaceOpResult {
	ctx := context.Background()
	if channel == "web" {
		dto := a.CabinetGiftActivate(ctx, actor, code)
		return giftRaceOpResult{Outcome: dto.Outcome, State: dto.State}
	}
	res := a.ActivateGift(ctx, actor, code)
	return giftRaceOpResult{Outcome: res.Outcome, ExpireAt: res.ExpireAt}
}

type giftRaceTrialResult struct {
	OK    bool
	Error string
}

func giftRaceTrialOp(a *App, point string, actor int64) giftRaceTrialResult {
	ctx := context.Background()
	if point == "miniapp" {
		res := a.MiniTrial(ctx, actor)
		return giftRaceTrialResult{OK: res.OK, Error: res.Error}
	}
	a.activateTrial(ctx, actor)
	return giftRaceTrialResult{OK: true}
}

// Одна пара — два человека из разных каналов (Telegram и веб). Первый
// доходит до записи в панель и удерживается на границе: второй получает
// только ожидание сверки, без второй записи, второго получателя и второго
// срока. Повтор победителя безопасен, чужой повтор не даёт VPN и данных.
func TestGiftRaces_RealStoreSameGiftTwoChannels(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)

		for _, firstChannel := range []string{"telegram", "web"} {
			t.Run("первым "+firstChannel, func(t *testing.T) {
				panel := newGiftActivationPanel()
				gate := newGiftRaceWriteGate(t)
				panel.setBeforeWrite(gate.beforeWrite)
				appA, _, logsA := giftRecoveryStoreApp(t, st, panel, now)
				appB, _, logsB := giftRecoveryStoreApp(t, st, panel, now)
				code := giftRaceCode("raceone")
				giftRecoveryCreateInvite(t, st, code, now, deadline)

				tgID := giftRaceUID()
				webID := -giftRaceUID()
				giftRaceSeedWebAccount(t, st, webID, "race-one-"+giftRaceUnix()+"@example.com", now)

				firstActor, secondActor := tgID, webID
				firstChannelActual, secondChannelActual := "telegram", "web"
				if firstChannel == "web" {
					firstActor, secondActor = webID, tgID
					firstChannelActual, secondChannelActual = "web", "telegram"
				}

				firstDone := make(chan giftRaceOpResult, 1)
				go func() {
					firstDone <- giftRaceGiftOp(appA, firstChannelActual, firstActor, code)
				}()
				gate.waitReached(t)

				att, err := st.GiftAttempt(ctx, code)
				if err != nil || att == nil || att.State != model.GiftAttemptReserved || att.TelegramID != firstActor {
					t.Fatalf("попытка первого до записи в панель: %+v err=%v", att, err)
				}
				if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftRecipient != 0 || inv.GiftState != model.GiftStateAvailable || inv.Used != 0 {
					t.Fatalf("подарок до ответа панели уже изменён: %+v", inv)
				}

				secondDone := make(chan giftRaceOpResult, 1)
				go func() {
					secondDone <- giftRaceGiftOp(appB, secondChannelActual, secondActor, code)
				}()
				second := giftRaceAwait(t, secondDone, 10*time.Second, gate)
				if second.Outcome != GiftOutcomeChecking {
					t.Fatalf("второй участник во время выдачи получил %+v, ждали только ожидание", second)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
					t.Fatalf("второй участник затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				if u, _ := st.GetUser(ctx, secondActor); u != nil && (u.Whitelisted || u.SubExpireAt != "" || u.TrialUsedAt != "") {
					t.Fatalf("второй участник получил Доступ/подписку: %+v", u)
				}

				gate.open()
				panel.setBeforeWrite(nil)
				first := giftRaceAwait(t, firstDone, 10*time.Second, nil)
				if first.Outcome != GiftOutcomeActivated {
					t.Fatalf("первый участник не активировал подарок: %+v", first)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("итог панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				inv, err := st.GetInvite(ctx, code)
				if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
					inv.GiftRecipient != firstActor || inv.Used != 1 || inv.GiftActivatedAt != now.Format(time.RFC3339) {
					t.Fatalf("подарок после гонки: %+v err=%v", inv, err)
				}
				u, err := st.GetUser(ctx, firstActor)
				if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire ||
					u.TrialUsedAt == "" || u.NotifyKind != "gift" {
					t.Fatalf("победитель после гонки: %+v err=%v", u, err)
				}
				if u, _ := st.GetUser(ctx, secondActor); u != nil && (u.Whitelisted || u.SubExpireAt != "" || u.TrialUsedAt != "") {
					t.Fatalf("второй участник после завершения получил доступ: %+v", u)
				}
				// Победитель повторно нажимает кнопку: тот же срок, без второй
				// записи в панель и без изменения момента активации.
				repeat := giftRaceGiftOp(appB, firstChannelActual, firstActor, code)
				if repeat.Outcome != GiftOutcomeAlreadyOwn {
					t.Fatalf("повтор победителя: %+v, ждали already_owned", repeat)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("повтор победителя затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				inv2, _ := st.GetInvite(ctx, code)
				u2, _ := st.GetUser(ctx, firstActor)
				if inv2 == nil || inv2.GiftActivatedAt != inv.GiftActivatedAt || u2 == nil || u2.SubExpireAt != wantExpire {
					t.Fatalf("повтор победителя изменил срок/активацию: %+v %+v", inv2, u2)
				}
				// Запоздалый чужой повтор не даёт вторую подписку и не раскрывает данные.
				foreign := giftRaceGiftOp(appA, secondChannelActual, secondActor, code)
				if foreign.Outcome == GiftOutcomeActivated || foreign.Outcome == GiftOutcomeAlreadyOwn {
					t.Fatalf("чужой повтор получил успешный исход: %+v", foreign)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("чужой повтор изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				hWinner, err := st.GiftHistory(ctx, firstActor)
				if err != nil || !hWinner.GiftUsed || !hWinner.Subscribed || !hWinner.TrialUsed {
					t.Fatalf("история победителя: %+v err=%v", hWinner, err)
				}
				hLoser, err := st.GiftHistory(ctx, secondActor)
				if err != nil || hLoser.GiftUsed || hLoser.Subscribed || hLoser.TrialUsed {
					t.Fatalf("история второго участника: %+v err=%v", hLoser, err)
				}
				if pays, n, err := st.ListUserPayments(ctx, firstActor, 10, 0); err != nil || n != 0 || len(pays) != 0 {
					t.Fatalf("подарок создал платёж: n=%d err=%v", n, err)
				}
				if strings.Contains(logsA.String(), code) || strings.Contains(logsB.String(), code) {
					t.Fatalf("код подарка попал в лог")
				}
				if gate.count() != 1 {
					t.Fatalf("запись в панель прошла через гейт %d раз(а)", gate.count())
				}
			})
		}
	})
}

// Два разных подарка одному человеку через Telegram и связанный почтовый
// аккаунт: выдаётся только один, второй код остаётся свободным и достаётся
// другому получателю.
func TestGiftRaces_RealStoreTwoGiftsOneLinkedAccount(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)

		panel := newGiftActivationPanel()
		gate := newGiftRaceWriteGate(t)
		panel.setBeforeWrite(gate.beforeWrite)
		appA, _, logsA := giftRecoveryStoreApp(t, st, panel, now)
		appB, _, logsB := giftRecoveryStoreApp(t, st, panel, now)

		tgID := giftRaceUID()
		webID := -giftRaceUID()
		giftRaceSeedLinked(t, st, tgID, webID, "race-linked-"+giftRaceUnix()+"@example.com", now)
		codeTG := giftRaceCode("racelinktg")
		codeWeb := giftRaceCode("racelinkweb")
		giftRecoveryCreateInvite(t, st, codeTG, now, deadline)
		giftRecoveryCreateInvite(t, st, codeWeb, now, deadline)

		firstDone := make(chan giftRaceOpResult, 1)
		go func() {
			firstDone <- giftRaceGiftOp(appA, "telegram", tgID, codeTG)
		}()
		gate.waitReached(t)

		secondDone := make(chan giftRaceOpResult, 1)
		go func() {
			secondDone <- giftRaceGiftOp(appB, "web", webID, codeWeb)
		}()
		second := giftRaceAwait(t, secondDone, 10*time.Second, gate)
		if second.Outcome != GiftOutcomeChecking {
			t.Fatalf("второй подарок связанному аккаунту: %+v, ждали ожидание", second)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
			t.Fatalf("второй подарок затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if att, _ := st.GiftAttempt(ctx, codeWeb); att != nil {
			t.Fatalf("второй подарок оставил попытку: %+v", att)
		}

		gate.open()
		panel.setBeforeWrite(nil)
		first := giftRaceAwait(t, firstDone, 10*time.Second, nil)
		if first.Outcome != GiftOutcomeActivated {
			t.Fatalf("первый подарок не выдан: %+v", first)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
			t.Fatalf("после первого подарка: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		inv1, _ := st.GetInvite(ctx, codeTG)
		inv2, _ := st.GetInvite(ctx, codeWeb)
		if inv1 == nil || inv1.GiftState != model.GiftStateActivated || inv1.GiftRecipient != tgID || inv1.Used != 1 {
			t.Fatalf("первый подарок: %+v", inv1)
		}
		if inv2 == nil || inv2.GiftState != model.GiftStateAvailable || inv2.GiftRecipient != 0 || inv2.Used != 0 || inv2.Revoked {
			t.Fatalf("второй подарок обязан остаться доступным: %+v", inv2)
		}
		u, err := st.GetUser(ctx, tgID)
		if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire || u.NotifyKind != "gift" {
			t.Fatalf("получатель первого подарка: %+v err=%v", u, err)
		}
		for _, id := range []int64{tgID, webID} {
			h, err := st.GiftHistory(ctx, id)
			if err != nil || !h.GiftUsed || !h.Subscribed || !h.TrialUsed {
				t.Fatalf("история связанного аккаунта %d: %+v err=%v", id, h, err)
			}
		}

		// Неиспользованный второй код забирает другой человек.
		stranger := giftRaceUID()
		done := giftRaceGiftOp(appA, "telegram", stranger, codeWeb)
		if done.Outcome != GiftOutcomeActivated {
			t.Fatalf("второй код другому получателю: %+v", done)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 2 || writes != 2 || users != 2 {
			t.Fatalf("после второго получателя: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		inv2, _ = st.GetInvite(ctx, codeWeb)
		if inv2 == nil || inv2.GiftRecipient != stranger || inv2.GiftState != model.GiftStateActivated {
			t.Fatalf("второй подарок после другого получателя: %+v", inv2)
		}
		hs, err := st.GiftHistory(ctx, stranger)
		if err != nil || !hs.GiftUsed {
			t.Fatalf("история второго получателя: %+v err=%v", hs, err)
		}
		uStranger, _ := st.GetUser(ctx, stranger)
		if uStranger == nil || !uStranger.Whitelisted || uStranger.SubExpireAt != wantExpire {
			t.Fatalf("второй получатель: %+v", uStranger)
		}
		if strings.Contains(logsA.String(), codeTG) || strings.Contains(logsA.String(), codeWeb) ||
			strings.Contains(logsB.String(), codeTG) || strings.Contains(logsB.String(), codeWeb) {
			t.Fatalf("код подарка попал в лог")
		}
		if gate.count() != 1 {
			t.Fatalf("первый подарок прошёл через гейт %d раз(а)", gate.count())
		}
	})
}

// Гонка отзыва с активацией: пока попытка активна, отзыв не проходит и
// выдачу не отменяет; после победы отзыва активация получает отказ без
// записи в панель. Промежуточный ответ второму получателю — только ожидание.
func TestGiftRaces_RealStoreRevokeVsActivation(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)

		t.Run("отзыв во время активации", func(t *testing.T) {
			panel := newGiftActivationPanel()
			gate := newGiftRaceWriteGate(t)
			panel.setBeforeWrite(gate.beforeWrite)
			appA, _, logsA := giftRecoveryStoreApp(t, st, panel, now)
			appB, _, logsB := giftRecoveryStoreApp(t, st, panel, now)
			code := giftRaceCode("racerevokeact")
			giftRecoveryCreateInvite(t, st, code, now, deadline)
			uid := giftRaceUID()
			other := giftRaceUID()

			actDone := make(chan giftRaceOpResult, 1)
			go func() {
				actDone <- giftRaceGiftOp(appA, "telegram", uid, code)
			}()
			gate.waitReached(t)

			revoked, err := st.RevokeGift(ctx, code)
			if err != nil || revoked {
				t.Fatalf("отзыв во время активной попытки: ok=%v err=%v, ждали отказ", revoked, err)
			}
			inv, _ := st.GetInvite(ctx, code)
			if inv == nil || inv.Revoked || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
				t.Fatalf("подарок после отклонённого отзыва: %+v", inv)
			}

			otherDone := make(chan giftRaceOpResult, 1)
			go func() {
				otherDone <- giftRaceGiftOp(appB, "telegram", other, code)
			}()
			otherRes := giftRaceAwait(t, otherDone, 10*time.Second, gate)
			if otherRes.Outcome != GiftOutcomeChecking {
				t.Fatalf("второй получатель во время выдачи: %+v, ждали ожидание", otherRes)
			}
			if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
				t.Fatalf("второй получатель затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
			}

			gate.open()
			panel.setBeforeWrite(nil)
			act := giftRaceAwait(t, actDone, 10*time.Second, nil)
			if act.Outcome != GiftOutcomeActivated {
				t.Fatalf("активация после отклонённого отзыва: %+v", act)
			}
			if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
				t.Fatalf("итог панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
			}
			inv, _ = st.GetInvite(ctx, code)
			if inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid || inv.Revoked {
				t.Fatalf("подарок после победы активации: %+v", inv)
			}
			u, err := st.GetUser(ctx, uid)
			if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire {
				t.Fatalf("победитель активации: %+v err=%v", u, err)
			}
			if u, _ := st.GetUser(ctx, other); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
				t.Fatalf("второй получатель получил доступ: %+v", u)
			}
			if revoked, err := st.RevokeGift(ctx, code); err != nil || revoked {
				t.Fatalf("отзыв уже выданного подарка: ok=%v err=%v", revoked, err)
			}
			if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
				t.Fatalf("повторный отзыв изменил панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
			}
			if strings.Contains(logsA.String(), code) || strings.Contains(logsB.String(), code) {
				t.Fatalf("код подарка попал в лог")
			}
		})

		t.Run("отзыв первым", func(t *testing.T) {
			panel := newGiftActivationPanel()
			app, _, logs := giftRecoveryStoreApp(t, st, panel, now)
			code := giftRaceCode("racerevokewin")
			giftRecoveryCreateInvite(t, st, code, now, deadline)
			uid := giftRaceUID()

			revoked, err := st.RevokeGift(ctx, code)
			if err != nil || !revoked {
				t.Fatalf("первый отзыв: ok=%v err=%v", revoked, err)
			}
			got := giftRaceGiftOp(app, "telegram", uid, code)
			if got.Outcome != model.GiftStatusRevoked {
				t.Fatalf("активация отозванного подарка: %+v, ждали revoked", got)
			}
			if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
				t.Fatalf("отозванный подарок записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
			}
			inv, _ := st.GetInvite(ctx, code)
			if inv == nil || inv.GiftState != model.GiftStateRevoked || inv.GiftRecipient != 0 || inv.Used != 0 {
				t.Fatalf("подарок после отзыва: %+v", inv)
			}
			if att, _ := st.GiftAttempt(ctx, code); att != nil {
				t.Fatalf("отозванный подарок оставил попытку: %+v", att)
			}
			if u, _ := st.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "" || u.TrialUsedAt != "") {
				t.Fatalf("отозванный подарок выдал Доступ: %+v", u)
			}
			if h, err := st.GiftHistory(ctx, uid); err != nil || h.GiftUsed || h.Subscribed || h.TrialUsed {
				t.Fatalf("история после отзыва: %+v err=%v", h, err)
			}
			if revoked, err := st.RevokeGift(ctx, code); err != nil || revoked {
				t.Fatalf("повторный отзыв: ok=%v err=%v", revoked, err)
			}
			if strings.Contains(logs.String(), code) {
				t.Fatalf("код подарка попал в лог")
			}
		})
	})
}

type giftRaceTrialCase struct {
	name        string
	account     string // telegram | web | linked
	trialPoint  string // telegram | miniapp
	giftChannel string // telegram | web
}

// Конкуренция обычного триала с подарком на всех точках выдачи (Telegram и
// мини-апп/кабинет) и обоих каналах подарка. Оба порядка на границе панели:
// первый получает одну подписку, второй — отказ без второй записи; итоговые
// права и история соответствуют одной бесплатной подписке.
func TestGiftRaces_RealStoreGiftVsTrial(t *testing.T) {
	cases := []giftRaceTrialCase{
		{name: "Telegram-триал против Telegram-подарка", account: "telegram", trialPoint: "telegram", giftChannel: "telegram"},
		{name: "мини-апп-триал против веб-подарка", account: "web", trialPoint: "miniapp", giftChannel: "web"},
		{name: "Telegram-триал против веб-подарка по связке", account: "linked", trialPoint: "telegram", giftChannel: "web"},
		{name: "мини-апп-триал против Telegram-подарка по связке", account: "linked", trialPoint: "miniapp", giftChannel: "telegram"},
	}
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
		wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)

		for _, tc := range cases {
			for _, trialFirst := range []bool{true, false} {
				order := "первым подарок"
				if trialFirst {
					order = "первым триал"
				}
				t.Run(tc.name+"/"+order, func(t *testing.T) {
					panel := newGiftActivationPanel()
					gate := newGiftRaceWriteGate(t)
					panel.setBeforeWrite(gate.beforeWrite)
					appA, _, logsA := giftRecoveryStoreApp(t, st, panel, now)
					appB, _, logsB := giftRecoveryStoreApp(t, st, panel, now)

					code := giftRaceCode("racetrialgift")
					giftRecoveryCreateInvite(t, st, code, now, deadline)

					var trialActor, giftActor int64
					switch tc.account {
					case "telegram":
						trialActor = giftRaceUID()
						giftActor = trialActor
					case "web":
						webID := -giftRaceUID()
						giftRaceSeedWebAccount(t, st, webID, "race-trial-"+giftRaceUnix()+"@example.com", now)
						trialActor = webID
						giftActor = webID
					case "linked":
						tgID := giftRaceUID()
						webID := -giftRaceUID()
						giftRaceSeedLinked(t, st, tgID, webID, "race-trial-link-"+giftRaceUnix()+"@example.com", now)
						if tc.trialPoint == "telegram" {
							trialActor, giftActor = tgID, webID
						} else {
							trialActor, giftActor = webID, tgID
						}
					}

					runTrial := func(a *App) giftRaceTrialResult {
						return giftRaceTrialOp(a, tc.trialPoint, trialActor)
					}
					runGift := func(a *App) giftRaceOpResult {
						return giftRaceGiftOp(a, tc.giftChannel, giftActor, code)
					}

					if trialFirst {
						trialDone := make(chan giftRaceTrialResult, 1)
						go func() { trialDone <- runTrial(appA) }()
						gate.waitReached(t)

						giftDone := make(chan giftRaceOpResult, 1)
						go func() { giftDone <- runGift(appB) }()
						giftRes := giftRaceAwait(t, giftDone, 10*time.Second, gate)
						if giftRes.Outcome != GiftOutcomeChecking {
							t.Fatalf("подарок во время триала: %+v, ждали ожидание", giftRes)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
							t.Fatalf("подарок во время триала затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						gate.open()
						panel.setBeforeWrite(nil)
						trialRes := giftRaceAwait(t, trialDone, 10*time.Second, nil)
						if !trialRes.OK || trialRes.Error != "" {
							t.Fatalf("первый триал не выдался: %+v", trialRes)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
							t.Fatalf("итог панели после триала: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						uTrial, err := st.GetUser(ctx, trialActor)
						if err != nil || uTrial == nil || uTrial.TrialUsedAt == "" || uTrial.SubExpireAt == "" || uTrial.NotifyKind != "trial" {
							t.Fatalf("пользователь после триала: %+v err=%v", uTrial, err)
						}
						inv, _ := st.GetInvite(ctx, code)
						if inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 || inv.Used != 0 {
							t.Fatalf("подарок после отказа по триалу: %+v", inv)
						}
						if att, _ := st.GiftAttempt(ctx, code); att != nil {
							t.Fatalf("подарок после отказа по триалу оставил попытку: %+v", att)
						}
						// Повтор подарка после завершения триала отклоняется по истории.
						retry := runGift(appA)
						if retry.Outcome != GiftCheckTrial {
							t.Fatalf("повтор подарка после триала: %+v, ждали trial_used", retry)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
							t.Fatalf("повтор подарка после триала затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						if blocked, _ := st.TrialBlocked(ctx, trialActor); !blocked {
							t.Fatal("после триала обычный триал остался доступен")
						}
					} else {
						giftDone := make(chan giftRaceOpResult, 1)
						go func() { giftDone <- runGift(appA) }()
						gate.waitReached(t)

						trialDone := make(chan giftRaceTrialResult, 1)
						go func() { trialDone <- runTrial(appB) }()
						trialRes := giftRaceAwait(t, trialDone, 10*time.Second, gate)
						if tc.trialPoint == "miniapp" && trialRes.OK {
							t.Fatalf("триал во время подарка выдался: %+v", trialRes)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
							t.Fatalf("триал во время подарка затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						gate.open()
						panel.setBeforeWrite(nil)
						giftRes := giftRaceAwait(t, giftDone, 10*time.Second, nil)
						if giftRes.Outcome != GiftOutcomeActivated {
							t.Fatalf("подарок не выдался: %+v", giftRes)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
							t.Fatalf("итог панели после подарка: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						uGift, err := st.GetUser(ctx, giftActor)
						if err != nil || uGift == nil || !uGift.Whitelisted || uGift.SubExpireAt != wantExpire ||
							uGift.TrialUsedAt == "" || uGift.NotifyKind != "gift" {
							t.Fatalf("получатель подарка: %+v err=%v", uGift, err)
						}
						if trialActor != giftActor {
							if uTrial, _ := st.GetUser(ctx, trialActor); uTrial != nil &&
								(uTrial.Whitelisted || uTrial.SubExpireAt != "" || uTrial.TrialUsedAt != "") {
								t.Fatalf("триал во время подарка записал связанного пользователя: %+v", uTrial)
							}
						} else if uTrial, _ := st.GetUser(ctx, trialActor); uTrial == nil ||
							uTrial.NotifyKind != "gift" || uTrial.SubExpireAt != wantExpire {
							t.Fatalf("триал переписал подарок того же аккаунта: %+v", uTrial)
						}
						if pays, n, err := st.ListUserPayments(ctx, trialActor, 10, 0); err != nil || n != 0 || len(pays) != 0 {
							t.Fatalf("триал во время подарка создал платёж: n=%d err=%v", n, err)
						}
						// Повтор триала после подарка закрыт историей.
						retry := runTrial(appA)
						if tc.trialPoint == "miniapp" && retry.OK {
							t.Fatalf("повтор триала после подарка выдался: %+v", retry)
						}
						if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
							t.Fatalf("повтор триала после подарка затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
						}
						h, err := st.GiftHistory(ctx, giftActor)
						if err != nil || !h.GiftUsed || !h.Subscribed || !h.TrialUsed {
							t.Fatalf("история подарка: %+v err=%v", h, err)
						}
						if pays, n, err := st.ListUserPayments(ctx, giftActor, 10, 0); err != nil || n != 0 || len(pays) != 0 {
							t.Fatalf("подарок создал платёж: n=%d err=%v", n, err)
						}
					}
					if strings.Contains(logsA.String(), code) || strings.Contains(logsB.String(), code) {
						t.Fatalf("код подарка попал в лог")
					}
					if gate.count() != 1 {
						t.Fatalf("запись в панель прошла через гейт %d раз(а)", gate.count())
					}
				})
			}
		}
	})
}

// Две точки выдачи обычного триала (Telegram и мини-апп/кабинет) на одном
// аккаунте: даже между разными экземплярами приложения выигрывает ровно одна,
// вторая запись в панель не проходит, платёж и срок не удваиваются.
func TestGiftRaces_RealStoreTrialPoints(t *testing.T) {
	giftRecoveryEachStore(t, func(t *testing.T, st storage.Storage) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)

		for _, firstPoint := range []string{"telegram", "miniapp"} {
			t.Run("первым "+firstPoint, func(t *testing.T) {
				panel := newGiftActivationPanel()
				gate := newGiftRaceWriteGate(t)
				panel.setBeforeWrite(gate.beforeWrite)
				appA, _, _ := giftRecoveryStoreApp(t, st, panel, now)
				appB, _, _ := giftRecoveryStoreApp(t, st, panel, now)
				uid := giftRaceUID()
				secondPoint := "miniapp"
				if firstPoint == "miniapp" {
					secondPoint = "telegram"
				}
				firstDone := make(chan giftRaceTrialResult, 1)
				go func() { firstDone <- giftRaceTrialOp(appA, firstPoint, uid) }()
				gate.waitReached(t)

				secondDone := make(chan giftRaceTrialResult, 1)
				go func() { secondDone <- giftRaceTrialOp(appB, secondPoint, uid) }()
				second := giftRaceAwait(t, secondDone, 10*time.Second, gate)
				if secondPoint == "miniapp" && second.OK {
					t.Fatalf("второй триал из мини-аппа выдался: %+v", second)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 0 || users != 0 {
					t.Fatalf("второй триал затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}

				gate.open()
				panel.setBeforeWrite(nil)
				first := giftRaceAwait(t, firstDone, 10*time.Second, nil)
				if firstPoint == "miniapp" && (!first.OK || first.Error != "") {
					t.Fatalf("первый триал из мини-аппа не выдался: %+v", first)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("итог панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				u, err := st.GetUser(ctx, uid)
				if err != nil || u == nil || u.TrialUsedAt == "" || u.SubExpireAt == "" || u.NotifyKind != "trial" {
					t.Fatalf("пользователь после триала: %+v err=%v", u, err)
				}
				pays, n, err := st.ListUserPayments(ctx, uid, 10, 0)
				if err != nil || n != 1 || len(pays) != 1 || pays[0].Method != model.PayMethodTrial || pays[0].Months != 0 {
					t.Fatalf("платежи триала: n=%d pays=%+v err=%v", n, pays, err)
				}
				// Повтор с обеих точек после успеха не пишет в панель и не
				// создаёт второй срок/платёж.
				rep := giftRaceTrialOp(appA, secondPoint, uid)
				if secondPoint == "miniapp" && rep.OK {
					t.Fatalf("повтор триала из мини-аппа выдался: %+v", rep)
				}
				if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
					t.Fatalf("повтор триала затронул панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
				}
				if _, n2, _ := st.ListUserPayments(ctx, uid, 10, 0); n2 != 1 {
					t.Fatalf("повтор триала создал платёж: n=%d", n2)
				}
				if gate.count() != 1 {
					t.Fatalf("запись в панель прошла через гейт %d раз(а)", gate.count())
				}
			})
		}
	})
}
