package app

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
)

// Сценарная проверка тикета 06 по одобренному образцу
// mockups/05-06-08-10-11.html: ожидание сверки, повторная проверка,
// восстановленный успех, подтверждённый отказ и истёкший срок. До
// установления исхода повторной выдачи, возврата в свободные и чужого
// получения подарка нет.

func seedGiftRecoveryPanelUser(panel *giftActivationPanel, uid int64, expireAt string) {
	panel.mu.Lock()
	defer panel.mu.Unlock()
	panel.nextID++
	username := fmt.Sprintf("tg_%d", uid)
	hwid := 2
	panel.users[username] = &giftPanelUser{
		UUID:       fmt.Sprintf("uuid-%s", username),
		ID:         panel.nextID,
		Username:   username,
		TelegramID: uid,
		Tag:        "CHILLBOT",
		Status:     "ACTIVE",
		ExpireAt:   expireAt,
		Traffic:    int64(256) << 30,
		Strategy:   "NO_RESET",
		HWID:       &hwid,
		Squads:     []string{acUsersSquadUUID},
		CreatedAt:  "2026-12-15T00:00:00Z",
		SubURL:     "https://sub.example/" + username,
	}
}

func seedFakeGiftAttempt(fs *fakeStore, code string, uid int64, state string, started time.Time, plannedExpire string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.giftAttempts == nil {
		fs.giftAttempts = map[string]*model.GiftAttempt{}
	}
	if fs.giftAttemptAccounts == nil {
		fs.giftAttemptAccounts = map[int64]string{}
	}
	st := started.UTC().Format(time.RFC3339)
	fs.giftAttempts[code] = &model.GiftAttempt{
		Code:          code,
		TelegramID:    uid,
		State:         state,
		PlannedExpire: plannedExpire,
		StartedAt:     st,
		UpdatedAt:     st,
	}
	if state != model.GiftAttemptActivated {
		fs.giftAttemptAccounts[uid] = code
	}
}

func giftRecoveryAppFor(t *testing.T, panel *giftActivationPanel, fs *fakeStore, now time.Time) (*App, *fakeMsg, *bytes.Buffer) {
	t.Helper()
	a, fm, _, logs := giftActivateTestApp(t, panel)
	a.store = fs
	a.now = func() time.Time { return now }
	return a, fm, logs
}

// Потеря ответа после записи в панели: «Проверить статус» сверяет попытку с
// панелью, восстанавливает исходный срок, получателя и Доступ без второй
// записи в панель и без удвоения срока. Повторная сверка безопасна.
func TestGiftRecovery_StatusCheckFindsLostResponseAndRestoresOnce(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteMode("drop")
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000010001)
	const code = "recoverlost"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Проверяем активацию", "Ответ задерживается. Проверьте статус через пару минут.")
	if !containsString(giftKeyboardLabels(fm.lastKB), "Проверить статус") {
		t.Fatalf("на ожидании сверки нет кнопки проверки статуса: %v", fm.lastKB)
	}

	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"Проверяем, появилась ли подписка в вашем аккаунте.",
		"✅ Подарок активирован",
		"Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)),
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
		t.Fatalf("на восстановленном успехе нет кнопки подключения: %v", fm.lastKB)
	}

	att, err := fs.GiftAttempt(ctx, code)
	if err != nil || att == nil || att.State != model.GiftAttemptActivated ||
		att.TelegramID != uid || att.PlannedExpire != wantExpire {
		t.Fatalf("попытка после сверки: %+v err=%v", att, err)
	}
	inv, err := fs.GetInvite(ctx, code)
	if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated ||
		inv.GiftRecipient != uid || inv.GiftActivatedAt == "" {
		t.Fatalf("подарок после сверки: %+v err=%v", inv, err)
	}
	u, err := fs.GetUser(ctx, uid)
	if err != nil || u == nil || !u.Whitelisted || u.TrialUsedAt == "" ||
		u.SubExpireAt != wantExpire || u.NotifyKind != "gift" || u.NotifySent != "" {
		t.Fatalf("пользователь после сверки: %+v err=%v", u, err)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("сверка повторно записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	// Повторная сверка не добавляет срок и не пишет в панель второй раз.
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":status:"+code))
	repeat := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, repeat, "✅ Подарок активирован", "Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)))
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("повторная сверка изменила панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if u2, _ := fs.GetUser(ctx, uid); u2 == nil || u2.SubExpireAt != wantExpire {
		t.Fatalf("повторная сверка изменила срок: %+v", u2)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// При недоступной панели ожидание переживает перезапуск: попытка не
// освобождается, другой получатель не может забрать подарок, а повторная
// проверка после возврата панели восстанавливает успех.
func TestGiftRecovery_PanelUnavailableKeepsWaitingAcrossRestart(t *testing.T) {
	panel := newGiftActivationPanel()
	panel.setWriteMode("drop")
	a1, fm1, fs, logs1 := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000010101)
	const other = int64(1000010102)
	const code = "recoverdown"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a1.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)

	got := pressGiftActivate(t, a1, fm1, uid, code)
	requireGiftScreenText(t, got, "Проверяем активацию")
	panel.setDown(true)

	// Перезапуск: новый экземпляр приложения с тем же хранилищем и панелью.
	a2, fm2, logs2 := giftRecoveryAppFor(t, panel, fs, now)
	opened := openGiftScreenFor(t, a2, fm2, uid, code)
	requireGiftScreenText(t, opened, "Проверяем активацию",
		"Ответ задерживается. Проверьте статус через пару минут.")
	if strings.Contains(opened, "Попробовать снова") || strings.Contains(opened, "🎁 Активировать") {
		t.Fatalf("при неизвестном исходе обещана повторная выдача:\n%s", opened)
	}
	if !containsString(giftKeyboardLabels(fm2.lastKB), "Проверить статус") {
		t.Fatalf("после перезапуска нет кнопки проверки статуса: %v", fm2.lastKB)
	}

	check := pressGiftButtonFor(t, a2, fm2, uid, "Проверить статус")
	requireGiftScreenText(t, check,
		"Уточняем статус…",
		"Проверяем активацию",
		"Ответ задерживается. Проверьте статус через пару минут.",
	)
	if strings.Contains(check, "Подарок не использован") || strings.Contains(check, "✅ Подарок активирован") {
		t.Fatalf("при недоступной панели исход установлен преждевременно:\n%s", check)
	}
	if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptUncertain || att.TelegramID != uid {
		t.Fatalf("попытка при недоступной панели: %+v", att)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
		t.Fatalf("подарок при недоступной панели: %+v", inv)
	}
	if u, _ := fs.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("при недоступной панели выдан Доступ: %+v", u)
	}

	foreign := openGiftScreenFor(t, a2, fm2, other, code)
	requireGiftScreenText(t, foreign, "Проверяем активацию")
	for _, label := range giftKeyboardLabels(fm2.lastKB) {
		if label == "🎁 Активировать" || label == "Попробовать снова" {
			t.Fatalf("другому получателю при сверке показана кнопка %q", label)
		}
	}
	if strings.Contains(logs1.String(), code) || strings.Contains(logs2.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s\n%s", logs1.String(), logs2.String())
	}

	// Панель вернулась — проверка статуса доводит прежнюю попытку до успеха
	// без второй записи в панель.
	panel.setDown(false)
	recovered := pressGiftButtonFor(t, a2, fm2, uid, "Проверить статус")
	requireGiftScreenText(t, recovered, "Уточняем статус…", "✅ Подарок активирован")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("после возврата панели: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("подарок после возврата панели: %+v", inv)
	}
}

// Подтверждённое отсутствие выдачи освобождает попытку в пределах срока:
// экран «Не выдан», кнопка возвращает к подарку, повторная активация выдаёт
// подписку. При истёкшем сроке успешная выдача сохраняется, а свободный
// просроченный подарок заново не выдаётся.
func TestGiftRecovery_ConfirmedAbsenceReleasesWithinDeadline(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000010201)
	const other = int64(1000010202)
	const code = "recoverabsent"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, now, now.Add(acGiftExpiry).Format(time.RFC3339))

	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, "Проверяем активацию")
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"Подарок не использован",
		"Подписка не была выдана. Можно повторить активацию по этой же ссылке.",
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Вернуться к подарку") {
		t.Fatalf("на подтверждённом отказе нет кнопки возврата к подарку: %v", fm.lastKB)
	}
	if att, _ := fs.GiftAttempt(ctx, code); att != nil {
		t.Fatalf("подтверждённый отказ не освободил попытку: %+v", att)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 || inv.Used != 0 {
		t.Fatalf("подтверждённый отказ изменил подарок: %+v", inv)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("подтверждённый отказ записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}

	back := pressGiftButtonFor(t, a, fm, uid, "Вернуться к подарку")
	requireGiftScreenText(t, back, "🎁 30 дней VPN в подарок", formatGiftTestDeadline(deadline))
	if !containsString(giftKeyboardLabels(fm.lastKB), "🎁 Активировать") {
		t.Fatalf("после возврата к свободному подарку нет кнопки активации: %v", fm.lastKB)
	}
	// Другой подходящий получатель тоже может забрать освобождённый подарок.
	assertGiftAvailableForOther(t, a, fm, code, other)

	done := pressGiftButtonFor(t, a, fm, uid, "🎁 Активировать")
	requireGiftScreenText(t, done, "🎁 Подарок активирован", "Подписка до "+formatGiftTestDeadline(now.Add(acGiftExpiry)))
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("повтор после подтверждённого отказа не активировал подарок: %+v", inv)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("повтор после отказа: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

func TestGiftRecovery_ConfirmedAbsenceAfterDeadlineDoesNotReissue(t *testing.T) {
	panel := newGiftActivationPanel()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	const uid = int64(1000010301)
	const other = int64(1000010302)
	const code = "recoverexpired"
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	now := deadline.Add(time.Hour)
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, started, started.Add(acGiftExpiry).Format(time.RFC3339))

	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, "Проверяем активацию")
	if strings.Contains(opened, "Срок активации истёк") {
		t.Fatalf("после срока показано истечение вместо сверки:\n%s", opened)
	}
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"Срок активации истёк",
		"Подписка не была выдана. Срок действия ссылки закончился.",
	)
	if att, _ := fs.GiftAttempt(ctx, code); att != nil {
		t.Fatalf("истёкший срок не освободил попытку: %+v", att)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
		t.Fatalf("истёкший подарок изменил состояние: %+v", inv)
	}
	if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusExpired {
		t.Fatalf("предпросмотр после истечения: %+v, ждали expired", dto)
	}

	// Свободный просроченный подарок заново не выдаётся ни этому, ни другому.
	again := openGiftScreenFor(t, a, fm, other, code)
	requireGiftScreenText(t, again, "Срок активации истёк", "Забрать подарок можно было до "+formatGiftTestDeadline(deadline))
	if containsString(giftKeyboardLabels(fm.lastKB), "🎁 Активировать") {
		t.Fatalf("у просроченного подарка есть кнопка активации: %v", fm.lastKB)
	}
	before := len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":act:"+code))
	reply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, reply, "Срок активации истёк")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 0 {
		t.Fatalf("просроченный подарок записал в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if a.accessGranted(ctx, other) {
		t.Fatal("просроченный подарок выдал Доступ другому")
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Если срок активации истёк, а выдача в панели всё же подтверждена,
// успешная выдача сохраняется с исходным сроком, без второго начисления и
// без возможности забрать подарок другим человеком.
func TestGiftRecovery_SuccessAfterDeadlineKeepsOriginalGrant(t *testing.T) {
	panel := newGiftActivationPanel()
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
	deadline := time.Date(2027, 1, 10, 15, 0, 0, 0, time.UTC)
	now := time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC)
	const uid = int64(1000010401)
	const other = int64(1000010402)
	const code = "recoverlatesuccess"
	seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	a.now = func() time.Time { return now }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, started, plannedExpire)

	opened := openGiftScreenFor(t, a, fm, uid, code)
	requireGiftScreenText(t, opened, "Проверяем активацию")
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"✅ Подарок активирован",
		"Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)),
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
		t.Fatalf("на восстановленном успехе после срока нет подключения: %v", fm.lastKB)
	}
	att, _ := fs.GiftAttempt(ctx, code)
	if att == nil || att.State != model.GiftAttemptActivated || att.PlannedExpire != plannedExpire || att.TelegramID != uid {
		t.Fatalf("попытка после позднего восстановления: %+v", att)
	}
	inv, _ := fs.GetInvite(ctx, code)
	if inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("подарок после позднего восстановления: %+v", inv)
	}
	u, _ := fs.GetUser(ctx, uid)
	if u == nil || !u.Whitelisted || u.TrialUsedAt == "" || u.SubExpireAt != plannedExpire || u.NotifyKind != "gift" {
		t.Fatalf("пользователь после позднего восстановления: %+v", u)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
		t.Fatalf("позднее восстановление записало в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	// Повторная сверка не удваивает срок.
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":status:"+code))
	repeat := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, repeat, "✅ Подарок активирован", "Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)))
	if u2, _ := fs.GetUser(ctx, uid); u2 == nil || u2.SubExpireAt != plannedExpire || u2.TrialUsedAt != u.TrialUsedAt {
		t.Fatalf("повторная сверка удвоила срок: %+v", u2)
	}
	// Другой получатель не может забрать уже выданный подарок.
	foreign := openGiftScreenFor(t, a, fm, other, code)
	requireGiftScreenText(t, foreign, "Подарок уже активирован")
	if containsString(giftKeyboardLabels(fm.lastKB), "🎁 Активировать") {
		t.Fatalf("чужому после позднего восстановления показана активация: %v", fm.lastKB)
	}
	before = len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":confirm:"+code))
	foreignReply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, foreignReply, "Подарок уже активирован")
	if a.accessGranted(ctx, other) {
		t.Fatal("позднее восстановление выдало Доступ другому")
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Сбой отправки уведомления о восстановленном успехе не добавляет срок и не
// приводит к повторной записи в панель: повторная сверка безопасна.
func TestGiftRecovery_NotificationFailureDoesNotExtendTerm(t *testing.T) {
	panel := newGiftActivationPanel()
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const uid = int64(1000010501)
	const code = "recovernotifyfail"
	seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	a.now = func() time.Time { return started }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, started, plannedExpire)

	openGiftScreenFor(t, a, fm, uid, code)
	fm.kbFail = true
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status, "✅ Подарок активирован", "Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)))
	if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptActivated || att.PlannedExpire != plannedExpire {
		t.Fatalf("попытка после сбоя уведомления: %+v", att)
	}
	if u, _ := fs.GetUser(ctx, uid); u == nil || u.SubExpireAt != plannedExpire || !u.Whitelisted {
		t.Fatalf("пользователь после сбоя уведомления: %+v", u)
	}

	fm.kbFail = false
	before := len(fm.texts)
	a.handleCallback(ctx, cb(uid, cbGift+":status:"+code))
	reply := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, reply, "✅ Подарок активирован", "Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)))
	if u2, _ := fs.GetUser(ctx, uid); u2 == nil || u2.SubExpireAt != plannedExpire {
		t.Fatalf("повтор после сбоя уведомления изменил срок: %+v", u2)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
		t.Fatalf("сверка после сбоя уведомления записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Чужая подписка с неверным составом не считается ни успехом, ни
// подтверждённым отсутствием: попытка остаётся в ожидании сверки.
func TestGiftRecovery_CompositionMismatchStaysPending(t *testing.T) {
	panel := newGiftActivationPanel()
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const uid = int64(1000010601)
	const code = "recoverwrongcomp"
	seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
	panel.mu.Lock()
	panel.users[fmt.Sprintf("tg_%d", uid)].Squads = []string{acUsersSquadUUID, acWLSquadUUID}
	panel.mu.Unlock()
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	a.now = func() time.Time { return started }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, started, plannedExpire)

	openGiftScreenFor(t, a, fm, uid, code)
	status := pressGiftButtonFor(t, a, fm, uid, "Проверить статус")
	requireGiftScreenText(t, status, "Уточняем статус…", "Проверяем активацию")
	if strings.Contains(status, "✅ Подарок активирован") || strings.Contains(status, "Подарок не использован") {
		t.Fatalf("неверный состав подписки установил исход:\n%s", status)
	}
	if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptUncertain {
		t.Fatalf("попытка при неверном составе: %+v", att)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
		t.Fatalf("подарок при неверном составе: %+v", inv)
	}
	if a.accessGranted(ctx, uid) {
		t.Fatal("неверный состав подписки выдал Доступ")
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Фоновая (стартовая) сверка сама доводит сохранённую попытку до успеха и
// уведомляет получателя; сбой отправки уведомления не добавляет срок, а
// повторный проход не выдаёт второй подписки и не шлёт повторных сообщений.
func TestGiftRecovery_BackgroundPassAndNotificationFailure(t *testing.T) {
	ctx := context.Background()
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)

	t.Run("уведомление доставлено", func(t *testing.T) {
		panel := newGiftActivationPanel()
		const uid = int64(1000010701)
		const code = "recoverbackground"
		seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
		a, fm, fs, logs := giftActivateTestApp(t, panel)
		a.now = func() time.Time { return started }
		createGift(t, fs, code, deadline, nil)
		seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptReserved, started, plannedExpire)

		a.recoverGiftAttempts(ctx)
		joined := fm.joined()
		requireGiftScreenText(t, joined,
			"✅ Подарок активирован",
			"Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)),
		)
		if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
			t.Fatalf("фоновая сверка не предложила подключение: %v", fm.lastKB)
		}
		if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptActivated ||
			att.TelegramID != uid || att.PlannedExpire != plannedExpire {
			t.Fatalf("попытка после фоновой сверки: %+v", att)
		}
		if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("подарок после фоновой сверки: %+v", inv)
		}
		if u, _ := fs.GetUser(ctx, uid); u == nil || !u.Whitelisted || u.SubExpireAt != plannedExpire || u.TrialUsedAt == "" {
			t.Fatalf("пользователь после фоновой сверки: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
			t.Fatalf("фоновая сверка записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}

		before := len(fm.texts)
		a.recoverGiftAttempts(ctx)
		if len(fm.texts) != before {
			t.Fatalf("повторный проход фоновой сверки отправил лишние сообщения: %d -> %d", before, len(fm.texts))
		}
		if u, _ := fs.GetUser(ctx, uid); u == nil || u.SubExpireAt != plannedExpire {
			t.Fatalf("повторный проход изменил срок: %+v", u)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})

	t.Run("сбой отправки уведомления", func(t *testing.T) {
		panel := newGiftActivationPanel()
		const uid = int64(1000010702)
		const code = "recovernotifybg"
		seedGiftRecoveryPanelUser(panel, uid, plannedExpire)
		a, fm, fs, logs := giftActivateTestApp(t, panel)
		a.now = func() time.Time { return started }
		createGift(t, fs, code, deadline, nil)
		seedFakeGiftAttempt(fs, code, uid, model.GiftAttemptUncertain, started, plannedExpire)

		fm.kbFail = true
		a.recoverGiftAttempts(ctx)
		if att, _ := fs.GiftAttempt(ctx, code); att == nil || att.State != model.GiftAttemptActivated ||
			att.TelegramID != uid || att.PlannedExpire != plannedExpire {
			t.Fatalf("попытка после сбоя уведомления: %+v", att)
		}
		if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
			t.Fatalf("подарок после сбоя уведомления: %+v", inv)
		}
		if u, _ := fs.GetUser(ctx, uid); u == nil || !u.Whitelisted || u.SubExpireAt != plannedExpire {
			t.Fatalf("пользователь после сбоя уведомления: %+v", u)
		}

		fm.kbFail = false
		a.recoverGiftAttempts(ctx)
		if u, _ := fs.GetUser(ctx, uid); u == nil || u.SubExpireAt != plannedExpire {
			t.Fatalf("повтор после сбоя уведомления изменил срок: %+v", u)
		}
		if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
			t.Fatalf("фоновая сверка записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
		}
		if strings.Contains(logs.String(), code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	})
}

// Если сверку первым запустил другой пользователь, победитель всё равно
// получает проактивное уведомление о восстановленном успехе.
func TestGiftRecovery_OtherStatusCheckNotifiesWinner(t *testing.T) {
	panel := newGiftActivationPanel()
	started := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	plannedExpire := started.Add(acGiftExpiry).Format(time.RFC3339)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const winner = int64(1000010801)
	const other = int64(1000010802)
	const code = "recoverotherstatus"
	seedGiftRecoveryPanelUser(panel, winner, plannedExpire)
	a, fm, fs, logs := giftActivateTestApp(t, panel)
	ctx := context.Background()
	a.now = func() time.Time { return started }
	createGift(t, fs, code, deadline, nil)
	seedFakeGiftAttempt(fs, code, winner, model.GiftAttemptUncertain, started, plannedExpire)

	openGiftScreenFor(t, a, fm, other, code)
	status := pressGiftButtonFor(t, a, fm, other, "Проверить статус")
	requireGiftScreenText(t, status,
		"Уточняем статус…",
		"Подарок уже активирован",
		"✅ Подарок активирован",
		"Подписка до "+formatGiftTestDeadline(started.Add(acGiftExpiry)),
	)
	if !containsString(giftKeyboardLabels(fm.lastKB), "Подключить VPN") {
		t.Fatalf("победителю не отправлен экран восстановленного успеха: %v", fm.lastKB)
	}
	if inv, _ := fs.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != winner {
		t.Fatalf("подарок после чужой сверки: %+v", inv)
	}
	if u, _ := fs.GetUser(ctx, winner); u == nil || !u.Whitelisted || u.SubExpireAt != plannedExpire {
		t.Fatalf("победитель после чужой сверки: %+v", u)
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 0 || writes != 0 || users != 1 {
		t.Fatalf("чужая сверка записала в панель: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}
