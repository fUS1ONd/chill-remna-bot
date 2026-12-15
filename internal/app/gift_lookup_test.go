package app

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/storage"
)

// Сценарная проверка тикета 03 по одобренному образцу
// mockups/02-03-owner.html: поиск по номеру, пустой результат, карточка,
// повторное копирование пары ссылок, подтверждение и отзыв, обе ссылки
// отклоняются, остальные подарки партии неизменны.
func TestGiftLookupRevoke_MockupFlowAndBothLinks(t *testing.T) {
	a, fm, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	const admin int64 = 100

	// Выпускаем партию из трёх подарков через мастер владельца.
	a.handleCallback(ctx, cb(admin, "acc:gift"))
	a.handleMessage(ctx, msgText(admin, "3"))
	batch := giftBatchInvites(fs)
	if len(batch) != 3 {
		t.Fatalf("в партии %d подарков, ожидалось 3", len(batch))
	}
	fm.mu.Lock()
	txt := append([]byte(nil), fm.docs["gifts-001-003.txt"]...)
	fm.mu.Unlock()
	blocks := parseGiftLinksTXT(t, txt)
	if len(blocks) != 3 {
		t.Fatalf("в TXT %d блоков", len(blocks))
	}
	for _, inv := range batch {
		block, ok := blocks[inv.GiftNumber]
		if !ok {
			t.Fatalf("в TXT нет блока подарка № %d", inv.GiftNumber)
		}
		start, webCode := giftLinkCodes(t, block.tg, block.web)
		if start != "inv_"+inv.Code || webCode != inv.Code {
			t.Fatalf("ссылки № %d не совпадают с кодом: start=%q web=%q code=%q",
				inv.GiftNumber, start, webCode, inv.Code)
		}
	}

	// Поиск открывается кнопкой «Поиск по номеру» из готовой партии.
	lookupBtn := giftBatchFindCallback(fm, "Поиск по номеру")
	if lookupBtn == "" {
		t.Fatal("нет кнопки «Поиск по номеру»")
	}
	a.handleCallback(ctx, cb(admin, lookupBtn))
	lookupText := fm.last()
	for _, want := range []string{"🔎 Найти подарок", "Введите номер из TXT."} {
		if !strings.Contains(lookupText, want) {
			t.Fatalf("на экране поиска нет %q:\n%s", want, lookupText)
		}
	}
	if giftBatchFindCallback(fm, "Назад") == "" {
		t.Fatal("на экране поиска нет кнопки «Назад»")
	}

	// Несуществующий и неверный номер дают пустой результат и не раскрывают ссылки.
	for _, bad := range []string{"999", "0", "-2", "abc"} {
		before := fm.textCount()
		a.handleMessage(ctx, msgText(admin, bad))
		out := strings.Join(fm.lastTextsFrom(before), "\n")
		for _, want := range []string{"🔎 Найти подарок", "Введите номер из TXT.", "Подарок не найден. Проверьте номер."} {
			if !strings.Contains(out, want) {
				t.Fatalf("пустой поиск %q: нет %q:\n%s", bad, want, out)
			}
		}
		if strings.Contains(out, "https://") {
			t.Fatalf("пустой поиск %q показал ссылки:\n%s", bad, out)
		}
	}

	// Карточка доступного подарка № 001.
	a.handleMessage(ctx, msgText(admin, "001"))
	card := fm.last()
	deadline1 := formatGiftTestDeadline(mustParseRFC3339(t, batch[0].ExpiresAt))
	for _, want := range []string{
		"🎁 Подарок № 001",
		"Доступен",
		"Активировать до " + deadline1 + ".",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("в карточке № 001 нет %q:\n%s", want, card)
		}
	}
	for _, label := range []string{"Показать обе ссылки", "Отозвать подарок", "Найти другой"} {
		if giftBatchFindCallback(fm, label) == "" {
			t.Fatalf("в карточке доступного подарка нет кнопки %q", label)
		}
	}

	// Повторное копирование второго подарка даёт ту же пару ссылок и ничего не меняет.
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Найти другой")))
	a.handleMessage(ctx, msgText(admin, "2"))
	if !strings.Contains(fm.last(), "🎁 Подарок № 002") {
		t.Fatalf("поиск № 002 открыл не ту карточку:\n%s", fm.last())
	}
	beforeCopy := giftBatchInvites(fs)
	for attempt := 1; attempt <= 2; attempt++ {
		copyBtn := giftBatchFindCallback(fm, "Показать обе ссылки")
		if copyBtn == "" {
			t.Fatalf("попытка копирования %d: нет кнопки «Показать обе ссылки»", attempt)
		}
		before := fm.textCount()
		a.handleCallback(ctx, cb(admin, copyBtn))
		copied := strings.Join(fm.lastTextsFrom(before), "\n")
		block := blocks[2]
		for _, want := range []string{
			"Сообщение · № 002",
			block.tg,
			block.web,
			block.body,
		} {
			if !strings.Contains(copied, want) {
				t.Fatalf("копирование %d: нет %q:\n%s", attempt, want, copied)
			}
		}
		if giftBatchFindCallback(fm, "К карточке") == "" {
			t.Fatalf("после копирования %d нет кнопки «К карточке»", attempt)
		}
		if afterCopy := giftBatchInvites(fs); !reflect.DeepEqual(beforeCopy, afterCopy) {
			t.Fatalf("копирование %d изменило партию:\nдо:   %+v\nпосле: %+v", attempt, beforeCopy, afterCopy)
		}
		if attempt == 1 {
			a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "К карточке")))
			if !strings.Contains(fm.last(), "🎁 Подарок № 002") {
				t.Fatalf("возврат к карточке № 002 не сработал:\n%s", fm.last())
			}
		}
	}

	// Отзыв первого подарка: подтверждение, отмена, затем подтверждённый отзыв.
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Найти другой")))
	a.handleMessage(ctx, msgText(admin, "1"))
	revokeBtn := giftBatchFindCallback(fm, "Отозвать подарок")
	if revokeBtn == "" {
		t.Fatal("в карточке № 001 нет кнопки отзыва")
	}
	a.handleCallback(ctx, cb(admin, revokeBtn))
	confirm := fm.last()
	for _, want := range []string{
		"Отозвать подарок № 001?",
		"Обе ссылки перестанут работать. Другие подарки останутся доступны.",
	} {
		if !strings.Contains(confirm, want) {
			t.Fatalf("в подтверждении отзыва нет %q:\n%s", want, confirm)
		}
	}
	if giftBatchFindCallback(fm, "Да, отозвать") == "" || giftBatchFindCallback(fm, "Отмена") == "" {
		t.Fatal("в подтверждении отзыва нет кнопок «Да, отозвать» и «Отмена»")
	}

	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отмена")))
	if !strings.Contains(fm.last(), "Доступен") {
		t.Fatalf("отмена отзыва не вернула доступную карточку:\n%s", fm.last())
	}
	if got := giftBatchInvites(fs); !reflect.DeepEqual(beforeCopy, got) {
		t.Fatalf("отмена отзыва изменила партию: %+v", got)
	}

	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отозвать подарок")))
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Да, отозвать")))
	revokedCard := fm.last()
	for _, want := range []string{"🎁 Подарок № 001", "Отозван", "Обе ссылки отключены."} {
		if !strings.Contains(revokedCard, want) {
			t.Fatalf("в карточке отозванного подарка нет %q:\n%s", want, revokedCard)
		}
	}
	if giftBatchFindCallback(fm, "Показать обе ссылки") != "" || giftBatchFindCallback(fm, "Отозвать подарок") != "" {
		t.Fatalf("у отозванного подарка остались кнопки действий: %v", fm.allCallbackData())
	}
	if giftBatchFindCallback(fm, "Найти другой") == "" {
		t.Fatal("у отозванного подарка нет кнопки «Найти другой»")
	}

	afterRevoke := giftBatchInvites(fs)
	if len(afterRevoke) != 3 {
		t.Fatalf("отзыв изменил размер партии: %d", len(afterRevoke))
	}
	if !afterRevoke[0].Revoked || afterRevoke[0].GiftState != model.GiftStateRevoked {
		t.Fatalf("первый подарок не отозван: %+v", afterRevoke[0])
	}
	for i := 1; i < 3; i++ {
		if !reflect.DeepEqual(beforeCopy[i], afterRevoke[i]) {
			t.Fatalf("отзыв первого изменил подарок № %d:\nдо:    %+v\nпосле: %+v",
				beforeCopy[i].GiftNumber, beforeCopy[i], afterRevoke[i])
		}
	}
	if afterRevoke[0].Code != beforeCopy[0].Code || afterRevoke[0].ExpiresAt != beforeCopy[0].ExpiresAt ||
		afterRevoke[0].GiftBatch != beforeCopy[0].GiftBatch || afterRevoke[0].GiftNumber != beforeCopy[0].GiftNumber {
		t.Fatalf("отзыв изменил код/срок/партию/номер первого подарка: %+v", afterRevoke[0])
	}

	// Обе ссылки первого подарка отклоняются и не раскрывают чужих данных.
	const recipient int64 = 1000000801
	block1 := blocks[1]
	start1, webCode1 := giftLinkCodes(t, block1.tg, block1.web)
	before := fm.textCount()
	a.handleMessage(ctx, msgText(recipient, "/start "+start1))
	tgRevoked := strings.Join(fm.lastTextsFrom(before), "\n")
	for _, want := range []string{"Подарок отозван", "Эта ссылка больше не действует. Свяжитесь с тем, кто отправил подарок."} {
		if !strings.Contains(tgRevoked, want) {
			t.Fatalf("Telegram-ссылка отозванного подарка: нет %q:\n%s", want, tgRevoked)
		}
	}
	if strings.Contains(tgRevoked, batch[0].Code) || strings.Contains(tgRevoked, "https://") {
		t.Fatalf("Telegram-ссылка отозванного подарка раскрыла код/ссылку:\n%s", tgRevoked)
	}
	if a.accessGranted(ctx, recipient) {
		t.Fatal("отозванная Telegram-ссылка выдала Доступ")
	}
	webRevoked := a.GiftPreview(ctx, webCode1)
	if webRevoked.State != model.GiftStatusRevoked || webRevoked.Invite {
		t.Fatalf("web-предпросмотр отозванного подарка: %+v", webRevoked)
	}
	if strings.Contains(fmt.Sprintf("%+v", webRevoked), batch[0].Code) {
		t.Fatalf("web-предпросмотр вернул код: %+v", webRevoked)
	}
	if a.accessGranted(ctx, recipient) {
		t.Fatal("отозванная web-ссылка выдала Доступ")
	}

	// Второй и третий подарки неизменны, обе их ссылки работают.
	for _, idx := range []int{2, 3} {
		inv := batch[idx-1]
		block := blocks[idx]
		start, webCode := giftLinkCodes(t, block.tg, block.web)
		deadline := formatGiftTestDeadline(mustParseRFC3339(t, inv.ExpiresAt))

		before = fm.textCount()
		a.handleMessage(ctx, msgText(recipient+int64(idx), "/start "+start))
		tgAvailable := strings.Join(fm.lastTextsFrom(before), "\n")
		for _, want := range []string{"🎁 30 дней VPN в подарок", "Активировать до " + deadline + "."} {
			if !strings.Contains(tgAvailable, want) {
				t.Fatalf("Telegram-ссылка № %d: нет %q:\n%s", idx, want, tgAvailable)
			}
		}
		if a.accessGranted(ctx, recipient+int64(idx)) {
			t.Fatalf("открытие Telegram-ссылки № %d выдало Доступ", idx)
		}
		web := a.GiftPreview(ctx, webCode)
		if web.State != model.GiftStatusAvailable || web.Deadline != deadline || web.Invite {
			t.Fatalf("web-предпросмотр № %d: %+v", idx, web)
		}
	}

	// Коды и ссылки не попадают в журнал.
	logText := logs.String()
	for _, inv := range batch {
		block := blocks[inv.GiftNumber]
		for _, secret := range []string{inv.Code, "inv_" + inv.Code, block.tg, block.web} {
			if strings.Contains(logText, secret) {
				t.Fatalf("секрет %q попал в журнал:\n%s", secret, logText)
			}
		}
	}
}

// Четыре состояния карточки, устаревшая кнопка и ошибка отзыва по образцу.
func TestGiftLookupRevoke_FourStatesStaleAndError(t *testing.T) {
	a, fm, fs, logs := giftOpenTestApp(t)
	ctx := context.Background()
	const admin int64 = 100
	const recipient int64 = 1000000999
	availableDeadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	expiredAt := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

	// Тестовые данные для всех состояний; активированные подарки не имеют
	// отметки в обычном приглашении, кроме сохранённой истории активации.
	createGift(t, fs, "stateavailable", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "states", 1, model.GiftStateAvailable
	})
	createGift(t, fs, "staterevoked", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber = "states", 2
		inv.Revoked, inv.GiftState = true, model.GiftStateRevoked
	})
	createGift(t, fs, "stateexpired", expiredAt, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "states", 3, model.GiftStateAvailable
	})
	createGift(t, fs, "stateactivated", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber = "states", 4
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = recipient
		inv.GiftActivatedAt = "2026-12-16T09:00:00Z"
	})
	// После окончания VPN история активации сохраняется.
	createGift(t, fs, "stateactivatedpast", expiredAt, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber = "states", 5
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = recipient
		inv.GiftActivatedAt = "2026-11-01T09:00:00Z"
	})
	createGift(t, fs, "statestalebtn", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "states", 6, model.GiftStateAvailable
	})
	createGift(t, fs, "statestaleconfirm", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "states", 7, model.GiftStateAvailable
	})
	createGift(t, fs, "stateerror", availableDeadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "states", 8, model.GiftStateAvailable
	})

	// Вход в поиск.
	a.handleCallback(ctx, cb(admin, "giftadm:lookup"))
	if !strings.Contains(fm.last(), "🔎 Найти подарок") {
		t.Fatalf("экран поиска не открылся:\n%s", fm.last())
	}

	search := func(number string) string {
		t.Helper()
		other := giftBatchFindCallback(fm, "Найти другой")
		if other == "" {
			other = giftBatchFindCallback(fm, "Поиск по номеру")
		}
		if other != "" {
			a.handleCallback(ctx, cb(admin, other))
			if !strings.Contains(fm.last(), "Введите номер из TXT.") {
				t.Fatalf("экран поиска не вернулся:\n%s", fm.last())
			}
		} else if !strings.Contains(fm.last(), "Введите номер из TXT.") {
			t.Fatalf("нет кнопки перехода к поиску: %v", fm.allCallbackData())
		}
		before := fm.textCount()
		a.handleMessage(ctx, msgText(admin, number))
		return strings.Join(fm.lastTextsFrom(before), "\n")
	}

	// Доступен.
	card := search("001")
	for _, want := range []string{
		"🎁 Подарок № 001",
		"Доступен",
		"Активировать до 14 января 2027, 18:00 МСК.",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("доступен: нет %q:\n%s", want, card)
		}
	}
	for _, label := range []string{"Показать обе ссылки", "Отозвать подарок", "Найти другой"} {
		if giftBatchFindCallback(fm, label) == "" {
			t.Fatalf("доступен: нет кнопки %q", label)
		}
	}

	// Отозван.
	card = search("002")
	for _, want := range []string{"🎁 Подарок № 002", "Отозван", "Обе ссылки отключены."} {
		if !strings.Contains(card, want) {
			t.Fatalf("отозван: нет %q:\n%s", want, card)
		}
	}
	if giftBatchFindCallback(fm, "Показать обе ссылки") != "" || giftBatchFindCallback(fm, "Отозвать подарок") != "" {
		t.Fatal("у отозванного подарка есть кнопки действий")
	}
	if strings.Contains(card, "staterevoked") || strings.Contains(card, "https://") {
		t.Fatalf("карточка отозванного подарка раскрыла ссылку/код:\n%s", card)
	}

	// Просрочен.
	card = search("003")
	for _, want := range []string{"🎁 Подарок № 003", "Просрочен", "Срок активации истёк 10 декабря 2026."} {
		if !strings.Contains(card, want) {
			t.Fatalf("просрочен: нет %q:\n%s", want, card)
		}
	}
	if giftBatchFindCallback(fm, "Показать обе ссылки") != "" || giftBatchFindCallback(fm, "Отозвать подарок") != "" {
		t.Fatal("у просроченного подарка есть кнопки действий")
	}

	// Активирован (и после окончания VPN).
	card = search("004")
	for _, want := range []string{
		"🎁 Подарок № 004",
		"Активирован",
		"Получен 16 декабря 2026. Ссылки уже использованы.",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("активирован: нет %q:\n%s", want, card)
		}
	}
	if giftBatchFindCallback(fm, "Показать обе ссылки") != "" || giftBatchFindCallback(fm, "Отозвать подарок") != "" {
		t.Fatal("у активированного подарка есть кнопки действий")
	}
	for _, secret := range []string{"stateactivated", strconv.FormatInt(recipient, 10), "https://"} {
		if strings.Contains(card, secret) {
			t.Fatalf("карточка активированного подарка раскрыла %q:\n%s", secret, card)
		}
	}
	card = search("005")
	for _, want := range []string{
		"🎁 Подарок № 005",
		"Активирован",
		"Получен 1 ноября 2026. Ссылки уже использованы.",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("активирован после окончания VPN: нет %q:\n%s", want, card)
		}
	}
	if dto := a.GiftPreview(ctx, "stateactivatedpast"); dto.State != model.GiftStatusActivated {
		t.Fatalf("web-предпросмотр после окончания VPN: %+v", dto)
	}

	// Устаревшая кнопка отзыва: подарок уже активировали между карточкой и нажатием.
	card = search("006")
	if !strings.Contains(card, "Доступен") {
		t.Fatalf("№ 006 не доступен перед устаревшей кнопкой:\n%s", card)
	}
	staleRevoke := giftBatchFindCallback(fm, "Отозвать подарок")
	setGiftInvite(fs, "statestalebtn", func(inv *model.Invite) {
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = recipient
		inv.GiftActivatedAt = "2026-12-15T10:00:00Z"
	})
	a.handleCallback(ctx, cb(admin, staleRevoke))
	stale := fm.last()
	for _, want := range []string{"Подарок уже активирован", "Отозвать его больше нельзя."} {
		if !strings.Contains(stale, want) {
			t.Fatalf("устаревшая кнопка: нет %q:\n%s", want, stale)
		}
	}
	toCard := giftBatchFindCallback(fm, "К карточке")
	if toCard == "" {
		t.Fatal("на экране устаревшей кнопки нет кнопки «К карточке»")
	}
	a.handleCallback(ctx, cb(admin, toCard))
	if !strings.Contains(fm.last(), "Активирован") || !strings.Contains(fm.last(), "Подарок № 006") {
		t.Fatalf("«К карточке» не открыла активированный подарок:\n%s", fm.last())
	}
	if inv, _ := fs.GetInvite(ctx, "statestalebtn"); inv == nil || inv.Revoked ||
		inv.GiftState != model.GiftStateActivated || inv.GiftRecipient != recipient {
		t.Fatalf("устаревшая кнопка изменила активированный подарок: %+v", inv)
	}

	// Устаревшее подтверждение: активировали после открытия подтверждения.
	card = search("007")
	if !strings.Contains(card, "Доступен") {
		t.Fatalf("№ 007 не доступен перед подтверждением:\n%s", card)
	}
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отозвать подарок")))
	yesStale := giftBatchFindCallback(fm, "Да, отозвать")
	if yesStale == "" {
		t.Fatal("нет подтверждения отзыва № 007")
	}
	setGiftInvite(fs, "statestaleconfirm", func(inv *model.Invite) {
		inv.GiftState = model.GiftStateActivated
		inv.GiftRecipient = recipient
		inv.GiftActivatedAt = "2026-12-15T10:05:00Z"
	})
	a.handleCallback(ctx, cb(admin, yesStale))
	if !strings.Contains(fm.last(), "Подарок уже активирован") {
		t.Fatalf("устаревшее подтверждение не показало отказ:\n%s", fm.last())
	}
	if inv, _ := fs.GetInvite(ctx, "statestaleconfirm"); inv == nil || inv.Revoked ||
		inv.GiftState != model.GiftStateActivated {
		t.Fatalf("устаревшее подтверждение изменило активированный подарок: %+v", inv)
	}
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "К карточке")))
	if !strings.Contains(fm.last(), "Активирован") || !strings.Contains(fm.last(), "Подарок № 007") {
		t.Fatalf("«К карточке» не открыла активированный подарок № 007:\n%s", fm.last())
	}

	// Ошибка отзыва: подарок не меняется, кнопка обновления возвращает карточку,
	// журнал не содержит кода подарка.
	card = search("008")
	if !strings.Contains(card, "Доступен") {
		t.Fatalf("№ 008 не доступен перед ошибкой:\n%s", card)
	}
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отозвать подарок")))
	fs.mu.Lock()
	fs.revokeGiftErr = fmt.Errorf("не удалось отозвать код stateerror")
	fs.mu.Unlock()
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Да, отозвать")))
	errText := fm.last()
	for _, want := range []string{
		"Не удалось проверить отзыв",
		"Обновите карточку, чтобы узнать состояние подарка.",
	} {
		if !strings.Contains(errText, want) {
			t.Fatalf("экран ошибки: нет %q:\n%s", want, errText)
		}
	}
	if giftBatchFindCallback(fm, "Обновить") == "" {
		t.Fatal("на экране ошибки нет кнопки «Обновить»")
	}
	if inv, _ := fs.GetInvite(ctx, "stateerror"); inv == nil || inv.Revoked ||
		inv.GiftState != model.GiftStateAvailable {
		t.Fatalf("ошибка отзыва изменила подарок: %+v", inv)
	}
	if strings.Contains(logs.String(), "stateerror") || strings.Contains(logs.String(), "statestale") {
		t.Fatalf("код подарка попал в журнал:\n%s", logs.String())
	}
	fs.mu.Lock()
	fs.revokeGiftErr = nil
	fs.mu.Unlock()
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Обновить")))
	if !strings.Contains(fm.last(), "Доступен") || !strings.Contains(fm.last(), "Подарок № 008") {
		t.Fatalf("«Обновить» не вернула карточку № 008:\n%s", fm.last())
	}
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отозвать подарок")))
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Да, отозвать")))
	if !strings.Contains(fm.last(), "Отозван") {
		t.Fatalf("повторный отзыв № 008 не сработал:\n%s", fm.last())
	}

	// Повторное нажатие на отзыв уже отозванного подарка безопасно.
	a.handleCallback(ctx, cb(admin, "giftadm:revoke_yes:8"))
	if !strings.Contains(fm.last(), "Отозван") || !strings.Contains(fm.last(), "Подарок № 008") {
		t.Fatalf("повторный отзыв № 008 показал не карточку:\n%s", fm.last())
	}
	if inv, _ := fs.GetInvite(ctx, "stateerror"); inv == nil || !inv.Revoked ||
		inv.GiftState != model.GiftStateRevoked {
		t.Fatalf("повторный отзыв изменил состояние: %+v", inv)
	}
}

// Все действия поиска, карточки, копирования и отзыва защищены правами
// владельца: чужой callback или текст не раскрывает ссылки и не меняет подарки.
func TestGiftLookupRevoke_OwnerOnly(t *testing.T) {
	a, fm, fs, _ := giftOpenTestApp(t)
	ctx := context.Background()
	a.setAccessMode(ctx, model.AccessPublic, false)
	const admin int64 = 100
	const other int64 = 200
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	createGift(t, fs, "ownersecretgift", deadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "owner", 1, model.GiftStateAvailable
	})
	secretCode := "ownersecretgift"
	block := giftTXTBlock{
		tg:  "https://t.me/example_bot?start=inv_" + secretCode,
		web: "https://vpn.example/cabinet/?inv=" + secretCode,
	}

	for _, data := range []string{
		"giftadm:lookup",
		"giftadm:card:1",
		"giftadm:copy:1",
		"giftadm:revoke:1",
		"giftadm:revoke_yes:1",
	} {
		beforeTexts, beforeAnswers := fm.textCount(), fm.answerCount()
		a.handleCallback(ctx, cb(other, data))
		out := strings.Join(fm.lastTextsFrom(beforeTexts), "\n") + "\n" +
			strings.Join(fm.lastAnswersFrom(beforeAnswers), "\n")
		if !strings.Contains(out, "только владельцу") {
			t.Fatalf("чужой callback %q не получил отказ: %q", data, out)
		}
		for _, secret := range []string{secretCode, "inv_" + secretCode, block.tg, block.web} {
			if strings.Contains(out, secret) {
				t.Fatalf("чужой callback %q раскрыл %q: %q", data, secret, out)
			}
		}
		if inv, _ := fs.GetInvite(ctx, secretCode); inv == nil || inv.Revoked ||
			inv.GiftState != model.GiftStateAvailable {
			t.Fatalf("чужой callback %q изменил подарок: %+v", data, inv)
		}
	}

	// Прямой вызов текстового ввода с взведённым ожиданием поиска тоже отказывает.
	beforeTexts := fm.textCount()
	a.getUI(other).adminInput = "gift_lookup"
	a.handleAdminText(ctx, other, "1")
	a.getUI(other).adminInput = ""
	out := strings.Join(fm.lastTextsFrom(beforeTexts), "\n")
	if !strings.Contains(out, "только владельцу") {
		t.Fatalf("чужой ввод номера не получил отказ: %q", out)
	}
	if strings.Contains(out, secretCode) || strings.Contains(out, "https://") {
		t.Fatalf("чужой ввод номера раскрыл ссылки: %q", out)
	}
	beforeTexts = fm.textCount()
	a.handleMessage(ctx, msgText(other, "1"))
	if out := strings.Join(fm.lastTextsFrom(beforeTexts), "\n"); strings.Contains(out, secretCode) ||
		strings.Contains(out, "https://") {
		t.Fatalf("чужое сообщение раскрыло ссылки: %q", out)
	}
	if inv, _ := fs.GetInvite(ctx, secretCode); inv == nil || inv.Revoked {
		t.Fatalf("чужой запрос изменил подарок: %+v", inv)
	}

	// Владелец по-прежнему может найти, скопировать и отозвать подарок.
	a.handleCallback(ctx, cb(admin, "giftadm:lookup"))
	a.handleMessage(ctx, msgText(admin, "1"))
	if !strings.Contains(fm.last(), "Подарок № 001") {
		t.Fatalf("владелец не нашёл подарок:\n%s", fm.last())
	}
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Отозвать подарок")))
	a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Да, отозвать")))
	if inv, _ := fs.GetInvite(ctx, secretCode); inv == nil || !inv.Revoked {
		t.Fatalf("владелец не смог отозвать подарок: %+v", inv)
	}
}

type giftTXTBlock struct {
	number int
	tg     string
	web    string
	body   string
}

// parseGiftLinksTXT разбирает TXT партии по номерам блоков, чтобы тест
// сверял карточку и копирование с реальным файлом образца.
func parseGiftLinksTXT(t *testing.T, data []byte) map[int]giftTXTBlock {
	t.Helper()
	txt := string(data)
	parts := strings.Split(txt, "── № ")
	out := map[int]giftTXTBlock{}
	for _, part := range parts[1:] {
		header, body, ok := strings.Cut(part, " ──\n\n")
		if !ok {
			t.Fatalf("блок TXT без заголовка: %q", part)
		}
		n, err := strconv.Atoi(strings.TrimSpace(header))
		if err != nil {
			t.Fatalf("номер блока TXT: %q", header)
		}
		lines := strings.Split(body, "\n")
		var tg, web string
		for i, line := range lines {
			if line == "Telegram" && i+1 < len(lines) {
				tg = lines[i+1]
			}
			if line == "Веб-кабинет" && i+1 < len(lines) {
				web = lines[i+1]
			}
		}
		if tg == "" || web == "" {
			t.Fatalf("в блоке № %d нет обеих ссылок:\n%s", n, body)
		}
		body = strings.TrimSuffix(body, "\n\n")
		out[n] = giftTXTBlock{number: n, tg: tg, web: web, body: body}
	}
	return out
}

func giftLinkCodes(t *testing.T, tg, web string) (start, inv string) {
	t.Helper()
	tu, err := url.Parse(tg)
	if err != nil {
		t.Fatalf("Telegram-ссылка не разбирается: %q: %v", tg, err)
	}
	wu, err := url.Parse(web)
	if err != nil {
		t.Fatalf("web-ссылка не разбирается: %q: %v", web, err)
	}
	return tu.Query().Get("start"), wu.Query().Get("inv")
}

func mustParseRFC3339(t *testing.T, raw string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("время %q: %v", raw, err)
	}
	return v
}

func setGiftInvite(fs *fakeStore, code string, mutate func(*model.Invite)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	inv := fs.invites[code]
	if inv == nil {
		panic("нет приглашения " + code)
	}
	mutate(inv)
}

// Подарок в состоянии uncertain (идёт сверка) в админской карточке не должен
// отображаться как Доступен и не должен позволять копировать ссылки или отзывать.
func TestGiftLookup_UncertainShowsCheckingAndBlocksRevoke(t *testing.T) {
	a, fm, fs, _ := giftOpenTestApp(t)
	ctx := context.Background()
	const admin int64 = 100
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	deadline := now.Add(30 * 24 * time.Hour)

	createGift(t, fs, "stateuncertain", deadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "chk", 42, model.GiftStateAvailable
	})
	if res, err := fs.ReserveGiftAttempt(ctx, "stateuncertain", 1000007777, now, now.Add(30*24*time.Hour).Format(time.RFC3339)); err != nil || res.Status != storage.GiftReserveOK {
		t.Fatalf("ReserveGiftAttempt: %+v err=%v", res, err)
	}
	if err := fs.MarkGiftAttemptUncertain(ctx, "stateuncertain", 1000007777, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	// Карточка показывает статус проверки, а не Доступен; кнопок копирования и отзыва нет.
	a.handleCallback(ctx, cb(admin, "giftadm:card:42"))
	card := fm.last()
	if !strings.Contains(card, "Проверяется активация") {
		t.Fatalf("карточка uncertain должна показывать статус проверки:\n%s", card)
	}
	if strings.Contains(card, "Доступен") {
		t.Fatalf("карточка uncertain не должна показывать Доступен:\n%s", card)
	}
	if giftBatchFindCallback(fm, "Отозвать подарок") != "" || giftBatchFindCallback(fm, "Показать обе ссылки") != "" {
		t.Fatalf("у карточки uncertain не должно быть кнопок отзыва/копирования")
	}

	// Попытка скопировать ссылки возвращает на карточку проверки без ссылок.
	a.handleCallback(ctx, cb(admin, "giftadm:copy:42"))
	if strings.Contains(fm.last(), "stateuncertain") || !strings.Contains(fm.last(), "Проверяется активация") {
		t.Fatalf("copy для uncertain не должен отдавать ссылки:\n%s", fm.last())
	}

	// Попытка отзыва (и подтверждения отзыва) объясняет, что идёт проверка активации, и не отзывает подарок.
	a.handleCallback(ctx, cb(admin, "giftadm:revoke:42"))
	if !strings.Contains(fm.last(), "Идёт проверка активации") {
		t.Fatalf("revoke для uncertain должен объяснять проверку активации:\n%s", fm.last())
	}
	a.handleCallback(ctx, cb(admin, "giftadm:revoke_yes:42"))
	if !strings.Contains(fm.last(), "Идёт проверка активации") {
		t.Fatalf("revoke_yes для uncertain должен объяснять проверку активации:\n%s", fm.last())
	}
	if inv, _ := fs.GetInvite(ctx, "stateuncertain"); inv == nil || inv.Revoked {
		t.Fatalf("подарок в uncertain был отозван: %+v", inv)
	}
}

// Обычный раздел acc:list / acc:show / acc:revoke / acc:del изолирован от подарков.
func TestGiftIsolationFromAccessInvites(t *testing.T) {
	a, fm, fs, _ := giftOpenTestApp(t)
	ctx := context.Background()
	const admin int64 = 100
	deadline := time.Now().UTC().Add(30 * 24 * time.Hour)

	createGift(t, fs, "isolatedgift", deadline, func(inv *model.Invite) {
		inv.GiftBatch, inv.GiftNumber, inv.GiftState = "iso", 55, model.GiftStateAvailable
	})
	if err := fs.CreateInvite(ctx, &model.Invite{Code: "plaininv", MaxUses: 1}); err != nil {
		t.Fatal(err)
	}

	// В обычном списке acc:list подарок не появляется.
	a.handleCallback(ctx, cb(admin, "acc:list"))
	if strings.Contains(fm.last(), "isolatedgift") {
		t.Fatalf("подарок попал в acc:list:\n%s", fm.last())
	}
	if giftBatchFindCallback(fm, "isolatedgift") != "" {
		t.Fatal("кнопка подарка попала в acc:list")
	}

	// acc:show для подарка не показывает обычные кнопки acc:revoke / acc:del.
	a.handleCallback(ctx, cb(admin, "acc:show:isolatedgift"))
	if giftBatchFindCallback(fm, "acc:revoke") != "" || giftBatchFindCallback(fm, "acc:del") != "" {
		t.Fatal("acc:show показал обычные кнопки отзыва/удаления для подарка")
	}

	// acc:revoke и acc:del не трогают подарок и ведут в раздел подарков.
	a.handleCallback(ctx, cb(admin, "acc:revoke:isolatedgift"))
	if !strings.Contains(fm.last(), "Подарочные приглашения") {
		t.Fatalf("acc:revoke по подарку должен вести в раздел подарков:\n%s", fm.last())
	}
	a.handleCallback(ctx, cb(admin, "acc:del:isolatedgift"))
	if !strings.Contains(fm.last(), "Подарочные приглашения") {
		t.Fatalf("acc:del по подарку должен вести в раздел подарков:\n%s", fm.last())
	}
	if inv, _ := fs.GetInvite(ctx, "isolatedgift"); inv == nil || inv.Revoked || inv.GiftState != model.GiftStateAvailable {
		t.Fatalf("подарок пострадал от acc:revoke / acc:del: %+v", inv)
	}
}
