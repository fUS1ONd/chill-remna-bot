package app

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"remnabot/internal/model"
)

// Сценарная проверка тикета 02 по одобренному образцу
// mockups/02-03-owner.html: мастер количества, ошибка ввода, ожидание,
// готовая партия с UTF-8 TXT, сбой доставки и повтор той же партии.
func TestGiftBatch_MockupFlowAndRetry(t *testing.T) {
	a, fm, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	const admin int64 = 100

	// Вход из админского экрана «Доступ» — только у владельца.
	a.handleCallback(ctx, cb(admin, "menu:access"))
	entry := giftBatchFindCallback(fm, "Подарочные приглашения")
	if entry == "" {
		t.Fatalf("на экране «Доступ» нет кнопки выпуска подарков: %v", fm.allCallbackData())
	}
	a.handleCallback(ctx, cb(admin, entry))
	asked := strings.Join(fm.lastTexts(6), "\n")
	for _, want := range []string{
		"🎁 Подарочные приглашения",
		"Сколько подарков выпустить?",
		"На каждый подарок — две ссылки и одна активация. Ссылки действуют 30 дней.",
	} {
		if !strings.Contains(asked, want) {
			t.Fatalf("в мастере нет %q:\n%s", want, asked)
		}
	}
	if giftBatchFindCallback(fm, "Поиск по номеру") == "" {
		t.Fatal("в мастере нет кнопки «Поиск по номеру»")
	}
	if got := len(giftBatchInvites(fs)); got != 0 {
		t.Fatalf("открытие мастера уже создало подарки: %d", got)
	}

	// Ноль, отрицательное, дробное и нечисловое количество не создают партию.
	for _, bad := range []string{"0", "-3", "1.5", "abc"} {
		a.handleMessage(ctx, msgText(admin, bad))
		if !strings.Contains(strings.Join(fm.lastTexts(4), "\n"), "Введите целое число больше нуля.") {
			t.Fatalf("ввод %q не дал сообщение об ошибке: %v", bad, fm.lastTexts(4))
		}
		if got := len(giftBatchInvites(fs)); got != 0 {
			t.Fatalf("ввод %q создал подарки: %d", bad, got)
		}
	}

	// Партия из трёх подарков.
	fromTexts := fm.textCount()
	a.handleMessage(ctx, msgText(admin, "3"))
	texts := fm.lastTextsFrom(fromTexts)
	allText := strings.Join(texts, "\n")
	waitAt := indexContaining(texts, "Готовлю файл…")
	doneAt := indexContaining(texts, "Партия готова")
	if waitAt < 0 {
		t.Fatalf("нет экрана ожидания:\n%s", allText)
	}
	if !strings.Contains(texts[waitAt], "Подарков — 3") {
		t.Fatalf("экран ожидания без количества:\n%s", texts[waitAt])
	}
	if doneAt < 0 || doneAt < waitAt {
		t.Fatalf("нет экрана готовой партии после ожидания:\n%s", allText)
	}
	for _, want := range []string{
		"✅ Партия готова",
		"Подарков — 3 · № 001–003",
		"📄 gifts-001-003.txt",
		"Отправляйте одному покупателю один блок целиком.",
	} {
		if !strings.Contains(texts[doneAt], want) {
			t.Fatalf("на экране готовой партии нет %q:\n%s", want, texts[doneAt])
		}
	}
	if !strings.Contains(texts[doneAt], "Активировать до ") {
		t.Fatalf("на экране готовой партии нет срока активации:\n%s", texts[doneAt])
	}
	for _, want := range []string{"Поиск по номеру", "Ещё партия"} {
		if giftBatchFindCallback(fm, want) == "" {
			t.Fatalf("на экране готовой партии нет кнопки %q", want)
		}
	}

	batch := giftBatchInvites(fs)
	if len(batch) != 3 {
		t.Fatalf("подарков в базе %d, ожидалось 3: %+v", len(batch), batch)
	}
	codes := map[string]bool{}
	batchID := batch[0].GiftBatch
	if batchID == "" {
		t.Fatal("у подарков нет номера партии")
	}
	for i, inv := range batch {
		if inv.GiftNumber != i+1 {
			t.Fatalf("номер подарка %d: %d", i, inv.GiftNumber)
		}
		if !inv.Gift() || inv.GiftBatch != batchID || inv.MaxUses != 1 || inv.Used != 0 || inv.Revoked {
			t.Fatalf("поля подарка неверны: %+v", inv)
		}
		if inv.GiftState != model.GiftStateAvailable {
			t.Fatalf("состояние подарка: %q", inv.GiftState)
		}
		if len(inv.Code) < 12 || codes[inv.Code] {
			t.Fatalf("код подарка не уникален или короток: %q", inv.Code)
		}
		codes[inv.Code] = true
		createdAt, err1 := time.Parse(time.RFC3339, inv.CreatedAt)
		expiresAt, err2 := time.Parse(time.RFC3339, inv.ExpiresAt)
		if err1 != nil || err2 != nil {
			t.Fatalf("время подарка не разбирается: %q %q", inv.CreatedAt, inv.ExpiresAt)
		}
		if expiresAt.Sub(createdAt) != 30*24*time.Hour {
			t.Fatalf("срок активации не 30 суток: %v", expiresAt.Sub(createdAt))
		}
		if i > 0 {
			prevExp, _ := time.Parse(time.RFC3339, batch[0].ExpiresAt)
			if !expiresAt.Equal(prevExp) {
				t.Fatalf("сроки подарков одной партии различаются: %v и %v", expiresAt, prevExp)
			}
		}
	}

	fm.mu.Lock()
	txt := append([]byte(nil), fm.docs["gifts-001-003.txt"]...)
	fm.mu.Unlock()
	if len(txt) == 0 {
		t.Fatalf("TXT-документ gifts-001-003.txt не отправлен (документы: %v)", fm.docNames())
	}
	if !utf8.Valid(txt) {
		t.Fatal("TXT не читается как UTF-8")
	}
	txtStr := string(txt)
	if strings.Contains(txtStr, "250") {
		t.Fatalf("в TXT упомянуто денежное начисление:\n%s", txtStr)
	}
	if strings.Count(txtStr, "https://t.me/") != 3 ||
		strings.Count(txtStr, "https://vpn.example/cabinet/?inv=") != 3 {
		t.Fatalf("в TXT не шесть ссылок:\n%s", txtStr)
	}
	var expectedBlocks []string
	for _, inv := range batch {
		exp, _ := time.Parse(time.RFC3339, inv.ExpiresAt)
		deadline := formatGiftTestDeadline(exp)
		body := "🎁 Спасибо за покупку! Дарю 30 дней VPN без карты.\n\n" +
			"256 ГБ на два устройства, без обхода белых списков. Для тех, у кого ещё не было подписки или пробного периода у нас.\n\n" +
			"Выбери один способ. Активировать до " + deadline + "\n\n" +
			"Telegram\nhttps://t.me/example_bot?start=inv_" + inv.Code + "\n\n" +
			"Веб-кабинет\nhttps://vpn.example/cabinet/?inv=" + inv.Code
		// Обе ссылки проходят штатный разбор ссылок подарка.
		if code, ok := inviteParam("inv_" + inv.Code); !ok || code != inv.Code {
			t.Fatalf("ссылка Telegram не разбирается парсером приглашений: %q", inv.Code)
		}
		expectedBlocks = append(expectedBlocks, "── № "+giftNum(inv.GiftNumber)+" ──\n\n"+body)
	}
	wantTXT := strings.Join(expectedBlocks, "\n\n")
	if txtStr != wantTXT {
		t.Fatalf("TXT не совпадает с образцом.\nХотим:\n%s\nПолучили:\n%s", wantTXT, txtStr)
	}
	if len(fs.pays) != 0 {
		t.Fatalf("выпуск партии создал платежи/начисления: %+v", fs.pays)
	}
	for _, inv := range batch {
		if strings.Contains(logs.String(), inv.Code) || strings.Contains(logs.String(), "inv_"+inv.Code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	}

	// Вторая партия: сбой доставки TXT не теряет подарки, повтор не создаёт новых.
	more := giftBatchFindCallback(fm, "Ещё партия")
	if more == "" {
		t.Fatal("не найдена кнопка «Ещё партия»")
	}
	a.handleCallback(ctx, cb(admin, more))
	fm.fileErr = errGiftFileSend
	fromTexts = fm.textCount()
	a.handleMessage(ctx, msgText(admin, "2"))
	failTexts := fm.lastTextsFrom(fromTexts)
	failAt := indexContaining(failTexts, "Не удалось отправить TXT")
	if failAt < 0 {
		t.Fatalf("нет экрана сбоя доставки:\n%s", strings.Join(failTexts, "\n"))
	}
	if !strings.Contains(failTexts[failAt], "Партия сохранена. Можно получить тот же файл ещё раз.") {
		t.Fatalf("экран сбоя без пояснения:\n%s", failTexts[failAt])
	}
	retry := giftBatchFindCallback(fm, "Повторить отправку")
	if retry == "" || len(retry) > 64 {
		t.Fatalf("кнопка повтора без корректного callback_data: %q", retry)
	}
	afterFail := giftBatchInvites(fs)
	if len(afterFail) != 5 {
		t.Fatalf("после сбоя доставки в базе %d подарков, ожидалось 5", len(afterFail))
	}
	var batch2 []model.Invite
	for _, inv := range afterFail {
		if inv.GiftBatch != batchID {
			batch2 = append(batch2, inv)
		}
	}
	if len(batch2) != 2 || batch2[0].GiftNumber != 4 || batch2[1].GiftNumber != 5 {
		t.Fatalf("вторая партия не сохранилась целиком: %+v", batch2)
	}
	fm.mu.Lock()
	_, delivered := fm.docs["gifts-004-005.txt"]
	fm.mu.Unlock()
	if delivered {
		t.Fatal("TXT второй партии доставлен при сбое")
	}

	// Повтор отправляет ту же партию.
	fm.fileErr = nil
	a.handleCallback(ctx, cb(admin, retry))
	afterRetry := giftBatchInvites(fs)
	if len(afterRetry) != len(afterFail) {
		t.Fatalf("повтор создал новые подарки: было %d, стало %d", len(afterFail), len(afterRetry))
	}
	for i := range afterFail {
		if afterFail[i].Code != afterRetry[i].Code || afterFail[i].GiftNumber != afterRetry[i].GiftNumber ||
			afterFail[i].GiftBatch != afterRetry[i].GiftBatch {
			t.Fatalf("повтор изменил подарки: %+v -> %+v", afterFail[i], afterRetry[i])
		}
	}
	fm.mu.Lock()
	txt2 := append([]byte(nil), fm.docs["gifts-004-005.txt"]...)
	fm.mu.Unlock()
	if len(txt2) == 0 {
		t.Fatalf("повтор не отправил тот же файл (документы: %v)", fm.docNames())
	}
	for _, inv := range batch2 {
		if !strings.Contains(string(txt2), "https://t.me/example_bot?start=inv_"+inv.Code) ||
			!strings.Contains(string(txt2), "https://vpn.example/cabinet/?inv="+inv.Code) {
			t.Fatalf("в повторе нет обеих ссылок подарка № %d", inv.GiftNumber)
		}
	}
	for _, inv := range afterRetry {
		if strings.Contains(logs.String(), inv.Code) || strings.Contains(logs.String(), "inv_"+inv.Code) {
			t.Fatalf("код подарка попал в лог:\n%s", logs.String())
		}
	}
}

var errGiftFileSend = giftFileSendError("telegram sendDocument failed")

type giftFileSendError string

func (e giftFileSendError) Error() string { return string(e) }

// Защита прав владельца: ни прямой callback, ни ввод, ни повтор не работают
// для чужого аккаунта и не создают подарков.
func TestGiftBatch_OwnerOnly(t *testing.T) {
	a, fm, fs, _ := giftOpenTestApp(t)
	ctx := context.Background()
	// Публичный режим, чтобы чужой запрос дошёл до обработчика, а не упёрся
	// в общий отказ закрытого входа.
	a.setAccessMode(ctx, model.AccessPublic, false)
	const other int64 = 200
	const admin int64 = 100

	for _, data := range []string{"acc:gift", "giftadm:start", "giftadm:lookup", "giftadm:retry:fake"} {
		beforeTexts, beforeAnswers := fm.textCount(), fm.answerCount()
		a.handleCallback(ctx, cb(other, data))
		answers := strings.Join(fm.lastTextsFrom(beforeTexts), "\n") + "\n" +
			strings.Join(fm.lastAnswersFrom(beforeAnswers), "\n")
		if !strings.Contains(answers, "только владельцу") {
			t.Fatalf("чужой callback %q не получил отказ: %q", data, answers)
		}
		if hasCallbackData(fm, data) && giftBatchFindCallback(fm, "Повторить отправку") != "" {
			// Ничего страшного, если на отказе нет кнопок, но кнопки мастера
			// чужому показывать нельзя.
			for _, d := range fm.allCallbackData() {
				if strings.HasPrefix(d, "giftadm:") {
					t.Fatalf("чужому показана кнопка мастера %q", d)
				}
			}
		}
		if got := len(giftBatchInvites(fs)); got != 0 {
			t.Fatalf("чужой callback %q создал подарки: %d", data, got)
		}
	}

	beforeTexts := fm.textCount()
	// Прямой вызов ввода с взведённым ожиданием мастера всё равно отказывает.
	a.getUI(other).adminInput = "gift_qty"
	a.handleAdminText(ctx, other, "3")
	a.getUI(other).adminInput = ""
	if !strings.Contains(strings.Join(fm.lastTextsFrom(beforeTexts), "\n"), "только владельцу") {
		t.Fatalf("чужой ввод количества не получил отказ: %v", fm.lastTextsFrom(beforeTexts))
	}
	if got := len(giftBatchInvites(fs)); got != 0 {
		t.Fatalf("чужой ввод создал подарки: %d", got)
	}
	a.handleMessage(ctx, msgText(other, "3"))
	if got := len(giftBatchInvites(fs)); got != 0 {
		t.Fatalf("чужое сообщение создало подарки: %d", got)
	}

	// Владелец выпускает партию с ошибкой отправки, чужой не может повторить
	// и получить файл.
	a.handleCallback(ctx, cb(admin, "acc:gift"))
	fm.fileErr = errGiftFileSend
	a.handleMessage(ctx, msgText(admin, "1"))
	owned := giftBatchInvites(fs)
	if len(owned) != 1 || owned[0].GiftNumber != 1 {
		t.Fatalf("владелец не выпустил партию: %+v", owned)
	}
	retry := giftBatchFindCallback(fm, "Повторить отправку")
	if retry == "" {
		t.Fatal("нет кнопки повтора у владельца")
	}
	fm.fileErr = nil
	beforeTexts, beforeAnswers := fm.textCount(), fm.answerCount()
	a.handleCallback(ctx, cb(other, retry))
	answers := strings.Join(fm.lastTextsFrom(beforeTexts), "\n") + "\n" +
		strings.Join(fm.lastAnswersFrom(beforeAnswers), "\n")
	if !strings.Contains(answers, "только владельцу") {
		t.Fatalf("чужой повтор не получил отказ: %q", answers)
	}
	if len(fm.docNames()) != 0 {
		t.Fatalf("чужой повтор получил TXT: %v", fm.docNames())
	}
	if got := len(giftBatchInvites(fs)); got != 1 {
		t.Fatalf("чужой повтор изменил число подарков: %d", got)
	}
}

func giftBatchInvites(fs *fakeStore) []model.Invite {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var out []model.Invite
	for _, inv := range fs.invites {
		if inv.Gift() {
			out = append(out, *inv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GiftNumber < out[j].GiftNumber })
	return out
}

func giftBatchFindCallback(fm *fakeMsg, labelPart string) string {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	for _, row := range fm.lastKB {
		for _, b := range row {
			if b.CallbackData != "" && strings.Contains(b.Text, labelPart) {
				return b.CallbackData
			}
		}
	}
	return ""
}

func hasCallbackData(fm *fakeMsg, want string) bool {
	for _, d := range fm.allCallbackData() {
		if d == want {
			return true
		}
	}
	return false
}

func (f *fakeMsg) textCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.texts)
}

func (f *fakeMsg) lastTextsFrom(from int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if from < 0 || from > len(f.texts) {
		return nil
	}
	out := make([]string, len(f.texts)-from)
	copy(out, f.texts[from:])
	return out
}

func (f *fakeMsg) lastTexts(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > len(f.texts) {
		n = len(f.texts)
	}
	out := make([]string, n)
	copy(out, f.texts[len(f.texts)-n:])
	return out
}

func (f *fakeMsg) answerCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.cbTexts)
}

func (f *fakeMsg) lastAnswersFrom(from int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if from < 0 || from > len(f.cbTexts) {
		return nil
	}
	out := make([]string, len(f.cbTexts)-from)
	copy(out, f.cbTexts[from:])
	return out
}

func (f *fakeMsg) docNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name := range f.docs {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func indexContaining(list []string, sub string) int {
	for i, s := range list {
		if strings.Contains(s, sub) {
			return i
		}
	}
	return -1
}

func giftNum(n int) string {
	const digits = "0123456789"
	if n <= 0 {
		return "000"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	out := string(b[i:])
	for len(out) < 3 {
		out = "0" + out
	}
	return out
}
