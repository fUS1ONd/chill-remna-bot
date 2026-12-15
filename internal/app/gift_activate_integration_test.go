package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/remnawave"
	"remnabot/internal/storage"
)

// Интеграционная проверка с настоящей SQLite: попытка сохраняется до запроса
// в панель, параллельная выдача по тому же подарку исключена, а при
// доказанном отказе резервирование снимается.
func TestGiftActivate_RealStoreReservesBeforePanelAndBlocksSameGift(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(model.DBSQLite, filepath.Join(t.TempDir(), "gift.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	panel := newGiftActivationPanel()
	a, fm, _, logs := giftOpenTestApp(t)
	a.store = st
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.mu.Unlock()

	const uid = int64(1000005801)
	const other = int64(1000005802)
	const code = "actgiftrealrace"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	wantExpire := now.Add(acGiftExpiry).Format(time.RFC3339)
	a.now = func() time.Time { return now }
	if err := st.CreateInvite(ctx, &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339), Grant: model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}

	openGiftScreenFor(t, a, fm, uid, code)

	gate := make(chan struct{})
	attemptCh := make(chan *model.GiftAttempt, 1)
	errCh := make(chan error, 1)
	panel.setBeforeWrite(func() {
		att, err := st.GiftAttempt(ctx, code)
		if err != nil {
			errCh <- err
			return
		}
		attemptCh <- att
		<-gate
	})

	done := make(chan struct{})
	go func() {
		a.handleCallback(ctx, cb(uid, cbGift+":act:"+code))
		close(done)
	}()

	var att *model.GiftAttempt
	select {
	case att = <-attemptCh:
	case err := <-errCh:
		t.Fatalf("чтение попытки в обработчике панели: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("запрос в панель не дошёл: попытка не сохранена до обращения")
	}
	if att == nil || att.State != model.GiftAttemptReserved || att.TelegramID != uid ||
		att.PlannedExpire != wantExpire || att.StartedAt == "" {
		t.Fatalf("попытка до запроса в панель: %+v, ждали reserved/%s", att, wantExpire)
	}
	if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftRecipient != 0 || inv.GiftState == model.GiftStateActivated {
		t.Fatalf("до ответа панели подарок уже активирован: %+v", inv)
	}

	// Пока первая выдача ждёт ответа панели, другой человек не получает
	// бесплатный VPN и видит только ожидание сверки.
	beforeTexts := len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":confirm:"+code))
	foreign := strings.Join(fm.texts[beforeTexts:], "\n")
	requireGiftScreenText(t, foreign, "Проверяем активацию")
	if strings.Contains(foreign, "🎁 Подарок активирован") {
		t.Fatalf("чужой запрос во время резервирования показал успех:\n%s", foreign)
	}
	if u, _ := st.GetUser(ctx, other); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("чужой запрос во время резервирования изменил пользователя: %+v", u)
	}

	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("активация не завершилась после ответа панели")
	}
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("панель после успеха: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	inv, err := st.GetInvite(ctx, code)
	if err != nil || inv == nil || inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != uid {
		t.Fatalf("подарок после успеха: %+v err=%v", inv, err)
	}
	u, err := st.GetUser(ctx, uid)
	if err != nil || u == nil || !u.Whitelisted || u.SubExpireAt != wantExpire || u.TrialUsedAt == "" {
		t.Fatalf("пользователь после успеха: %+v err=%v", u, err)
	}
	att, err = st.GiftAttempt(ctx, code)
	if err != nil || att == nil || att.State != model.GiftAttemptActivated || att.PlannedExpire != wantExpire {
		t.Fatalf("попытка после успеха: %+v err=%v", att, err)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Доказанный отказ панели снимает резервирование в настоящей базе: попытка
// удаляется, подарок снова доступен другому получателю.
func TestGiftActivate_RealStoreRefusalReleasesAttempt(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(model.DBSQLite, filepath.Join(t.TempDir(), "gift.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	panel := newGiftActivationPanel()
	panel.setWriteStatus(500)
	a, fm, _, logs := giftOpenTestApp(t)
	a.store = st
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.mu.Unlock()

	const uid = int64(1000005811)
	const code = "actgiftrealrefuse"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if err := st.CreateInvite(ctx, &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339), Grant: model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Не удалось активировать подарок")
	if att, err := st.GiftAttempt(ctx, code); err != nil || att != nil {
		t.Fatalf("после доказанного отказа попытка осталась: %+v err=%v", att, err)
	}
	if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftRecipient != 0 || inv.GiftState != model.GiftStateAvailable {
		t.Fatalf("после доказанного отказа подарок не свободен: %+v", inv)
	}
	if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusAvailable {
		t.Fatalf("предпросмотр после доказанного отказа: %+v, ждали available", dto)
	}
	if u, _ := st.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("после доказанного отказа выдан Доступ: %+v", u)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Потеря ответа сохраняет попытку в ожидании сверки в настоящей базе:
// подарок не освобождается, повтор не выдаёт вторую подписку.
func TestGiftActivate_RealStoreUncertainPersistsForReconcile(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(model.DBSQLite, filepath.Join(t.TempDir(), "gift.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	panel := newGiftActivationPanel()
	panel.setWriteMode("drop")
	a, fm, _, logs := giftOpenTestApp(t)
	a.store = st
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.mu.Unlock()

	const uid = int64(1000005821)
	const other = int64(1000005822)
	const code = "actgiftrealuncertain"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if err := st.CreateInvite(ctx, &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339), Grant: model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	got := pressGiftActivate(t, a, fm, uid, code)
	requireGiftScreenText(t, got, "Проверяем активацию")
	att, err := st.GiftAttempt(ctx, code)
	if err != nil || att == nil || att.State != model.GiftAttemptUncertain || att.TelegramID != uid {
		t.Fatalf("попытка после потери ответа: %+v err=%v", att, err)
	}
	if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState != model.GiftStateAvailable || inv.GiftRecipient != 0 {
		t.Fatalf("подарок после потери ответа: %+v", inv)
	}
	if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusChecking {
		t.Fatalf("предпросмотр во время сверки: %+v, ждали checking", dto)
	}
	// Другой получатель не может занять подарок во время сверки и не пишет
	// вторую подписку в панель.
	before := len(fm.texts)
	a.handleCallback(ctx, cb(other, cbGift+":confirm:"+code))
	foreign := strings.Join(fm.texts[before:], "\n")
	requireGiftScreenText(t, foreign, "Проверяем активацию")
	if attempts, writes, users, _ := panel.snapshot(); attempts != 1 || writes != 1 || users != 1 {
		t.Fatalf("во время сверки панель изменилась: попыток %d, записей %d, пользователей %d", attempts, writes, users)
	}
	if u, _ := st.GetUser(ctx, other); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("во время сверки другой получил Доступ: %+v", u)
	}
	if att2, _ := st.GiftAttempt(ctx, code); att2 == nil || att2.State != model.GiftAttemptUncertain || att2.TelegramID != uid {
		t.Fatalf("сохранённая попытка изменилась от чужого запроса: %+v", att2)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Отмена контекста запроса во время обращения к панели не мешает
// финализирующим записям в БД: попытка сохраняется в ожидании сверки.
func TestGiftActivate_RealStoreFinalizesAfterContextCancel(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(model.DBSQLite, filepath.Join(t.TempDir(), "gift.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	panel := newGiftActivationPanel()
	a, fm, _, logs := giftOpenTestApp(t)
	a.store = st
	client := remnawave.New(model.PanelConfig{BaseURL: panel.serve(t).URL})
	client.SetEmailResolver(a.panelEmailFor)
	client.SetAccountEmail(a.accountEmailFor)
	a.mu.Lock()
	a.panel = client
	a.mu.Unlock()

	const uid = int64(1000005831)
	const code = "actgiftrealcancel"
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if err := st.CreateInvite(ctx, &model.Invite{
		Code: code, MaxUses: 1, ExpiresAt: deadline.Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339), Grant: model.InviteGrantGift,
		GiftState: model.GiftStateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	reqCtx, cancel := context.WithCancel(ctx)
	panel.setBeforeWrite(cancel)
	openGiftScreenFor(t, a, fm, uid, code)
	a.handleCallback(reqCtx, cb(uid, cbGift+":act:"+code))

	att, err := st.GiftAttempt(ctx, code)
	if err != nil || att == nil || att.State != model.GiftAttemptUncertain || att.TelegramID != uid {
		t.Fatalf("попытка после отмены контекста: %+v err=%v", att, err)
	}
	if inv, _ := st.GetInvite(ctx, code); inv == nil || inv.GiftState == model.GiftStateActivated || inv.GiftRecipient != 0 {
		t.Fatalf("отмена контекста преждевременно активировала подарок: %+v", inv)
	}
	if u, _ := st.GetUser(ctx, uid); u != nil && (u.Whitelisted || u.SubExpireAt != "") {
		t.Fatalf("отмена контекста выдала Доступ: %+v", u)
	}
	if dto := a.GiftPreview(ctx, code); dto.State != model.GiftStatusChecking {
		t.Fatalf("предпросмотр после отмены контекста: %+v, ждали checking", dto)
	}
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}
