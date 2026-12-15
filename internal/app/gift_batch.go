package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/model"
)

const (
	// giftBatchTTL — срок активации подарка с момента выпуска: ровно 30 суток.
	giftBatchTTL = 30 * 24 * time.Hour
	// giftBatchMax — потолок партии за один раз: защищает от случайного ввода
	// огромного числа и слишком большого файла.
	giftBatchMax = 100
)

// giftNumberText печатает номер подарка как в одобренном образце: № 001.
func giftNumberText(n int) string {
	return fmt.Sprintf("%03d", n)
}

// giftTXTMessage — текст одного подарка для TXT строго по образцу
// mockups/02-03-owner.html.
func giftTXTMessage(tgLink, webLink, deadline string) string {
	return "🎁 Спасибо за покупку! Дарю 30 дней VPN без карты.\n\n" +
		"256 ГБ на два устройства, без обхода белых списков. Для тех, у кого ещё не было подписки или пробного периода у нас.\n\n" +
		"Выбери один способ. Активировать до " + deadline + "\n\n" +
		"Telegram\n" + tgLink + "\n\n" +
		"Веб-кабинет\n" + webLink
}

// giftBatchTXT собирает имя файла и содержимое TXT партии. Ссылки берутся
// теми же функциями, что и экран открытия подарка, поэтому гарантированно
// проходят штатный разбор ссылок.
func (a *App) giftBatchTXT(ctx context.Context, invites []model.Invite) (string, string, error) {
	if len(invites) == 0 {
		return "", "", errors.New("пустая партия подарков")
	}
	blocks := make([]string, 0, len(invites))
	for _, inv := range invites {
		tg := a.inviteLink(ctx, inv.Code)
		web := a.inviteCabinetLink(inv.Code)
		if tg == "" || web == "" {
			return "", "", errors.New("не удалось собрать обе ссылки подарка")
		}
		body := "── № " + giftNumberText(inv.GiftNumber) + " ──\n\n" +
			giftTXTMessage(tg, web, formatGiftDeadline(inv.ExpiresAt))
		blocks = append(blocks, body)
	}
	filename := fmt.Sprintf("gifts-%s-%s.txt",
		giftNumberText(invites[0].GiftNumber),
		giftNumberText(invites[len(invites)-1].GiftNumber))
	return filename, strings.Join(blocks, "\n\n"), nil
}

// redactGiftSecrets убирает коды подарков из текста ошибки перед записью в
// журнал: секреты не должны попадать в логи даже в сообщении драйвера.
func redactGiftSecrets(text string, secrets []string) string {
	for _, sec := range secrets {
		if len(sec) >= 4 {
			text = strings.ReplaceAll(text, sec, "[код]")
		}
	}
	return text
}

func inviteSecrets(invites []model.Invite) []string {
	out := make([]string, 0, len(invites))
	for _, inv := range invites {
		out = append(out, inv.Code)
	}
	return out
}

// sendGiftDenied отказывает не-владельцу при прямом вызове действия или ввода.
func (a *App) sendGiftDenied(ctx context.Context, chatID int64, cqID string) {
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.denied")
	if cqID != "" {
		a.msg.AnswerCallbackText(ctx, cqID, text)
	}
	a.sendKB(ctx, chatID, text, nil)
}

// showGiftAdminStart показывает шаг ввода количества. bad добавляет строку
// ошибки ввода, tooMany — сообщение о превышении потолка партии.
func (a *App) showGiftAdminStart(ctx context.Context, chatID int64, bad bool, tooMany int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.ask")
	if bad {
		text += "\n\n" + i18n.T(lang, "giftadm.bad_qty")
	}
	if tooMany > 0 {
		text += "\n\n" + i18n.T(lang, "giftadm.too_many", tooMany)
	}
	ui := a.getUI(chatID)
	ui.torAwait = false
	ui.inputBack = "menu:access"
	ui.adminInput = "gift_qty"
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_lookup"), cbGiftAdm+":lookup")},
		{btn(i18n.T(lang, "btn.cancel"), "inp:cancel")},
	})
}

// onGiftAdmin разбирает callback-кнопки мастера подарков.
func (a *App) onGiftAdmin(ctx context.Context, chatID int64, val, cqID string) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, cqID)
		return
	}
	if cqID != "" {
		a.msg.AnswerCallback(ctx, cqID)
	}
	action, arg, _ := strings.Cut(val, ":")
	ui := a.getUI(chatID)
	ui.adminInput = ""
	ui.inputBack = ""
	switch action {
	case "start", "new":
		a.showGiftAdminStart(ctx, chatID, false, 0)
	case "lookup":
		a.showGiftLookup(ctx, chatID, false)
	case "card":
		if n, ok := parseGiftNumber(arg); ok {
			a.showGiftCardByNumber(ctx, chatID, n)
		} else {
			a.showGiftLookup(ctx, chatID, true)
		}
	case "copy":
		if n, ok := parseGiftNumber(arg); ok {
			a.showGiftCopy(ctx, chatID, n)
		} else {
			a.showGiftLookup(ctx, chatID, true)
		}
	case "revoke":
		if n, ok := parseGiftNumber(arg); ok {
			a.showGiftRevokeConfirm(ctx, chatID, n)
		} else {
			a.showGiftLookup(ctx, chatID, true)
		}
	case "revoke_yes":
		if n, ok := parseGiftNumber(arg); ok {
			a.applyGiftRevoke(ctx, chatID, n)
		} else {
			a.showGiftLookup(ctx, chatID, true)
		}
	case "retry":
		a.retryGiftBatch(ctx, chatID, arg)
	default:
		a.showGiftAdminStart(ctx, chatID, false, 0)
	}
}

// applyGiftQuantity проверяет количество и запускает выпуск партии.
func (a *App) applyGiftQuantity(ctx context.Context, chatID int64, text string) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < 1 {
		a.showGiftAdminStart(ctx, chatID, true, 0)
		return
	}
	if n > giftBatchMax {
		a.showGiftAdminStart(ctx, chatID, false, giftBatchMax)
		return
	}
	ui := a.getUI(chatID)
	ui.adminInput = ""
	ui.inputBack = ""
	a.issueGiftBatch(ctx, chatID, n)
}

// newGiftBatchID генерирует короткий идентификатор партии для кнопки повтора:
// вместе с префиксом callback_data укладывается в лимит Telegram.
func newGiftBatchID() string {
	return "b" + newInviteCode()
}

// newGiftCodes создаёт count уникальных криптостойких кодов в пределах партии.
func newGiftCodes(count int) []string {
	out := make([]string, count)
	seen := make(map[string]bool, count)
	for i := 0; i < count; i++ {
		for {
			code := newInviteCode()
			if code == "" || seen[code] {
				continue
			}
			seen[code] = true
			out[i] = code
			break
		}
	}
	return out
}

// issueGiftBatch сохраняет партию целиком и отправляет TXT.
func (a *App) issueGiftBatch(ctx context.Context, chatID int64, count int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	if a.store == nil {
		a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.save_fail"), [][]models.InlineKeyboardButton{
			{btn(i18n.T(lang, "giftadm.btn_more"), "acc:gift")},
		})
		return
	}
	if a.inviteLink(ctx, "probe") == "" || a.inviteCabinetLink("probe") == "" {
		a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.no_links"), [][]models.InlineKeyboardButton{
			{btn(i18n.T(lang, "giftadm.btn_more"), "acc:gift")},
			{btn(i18n.T(lang, "btn.back"), "menu:access")},
		})
		return
	}

	a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.wait", count), nil)

	now := time.Now().UTC()
	createdAt := now.Format(time.RFC3339)
	expiresAt := now.Add(giftBatchTTL).Format(time.RFC3339)

	var (
		invites   []model.Invite
		batchID   string
		secretErr string
		err       error
	)
	for attempt := 0; attempt < 3; attempt++ {
		batchID = newGiftBatchID()
		codes := newGiftCodes(count)
		invites, err = a.store.CreateGiftBatch(ctx, batchID, count, createdAt, expiresAt, codes)
		if err == nil && len(invites) == count {
			break
		}
		if err == nil {
			err = errors.New("сохранено не всё количество подарков")
		}
		secretErr = redactGiftSecrets(err.Error(), codes)
	}
	if err != nil || len(invites) != count {
		a.log.Warn("gift batch: сохранение партии", "count", count, "err", secretErr)
		a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.save_fail"), [][]models.InlineKeyboardButton{
			{btn(i18n.T(lang, "giftadm.btn_more"), "acc:gift")},
			{btn(i18n.T(lang, "btn.back"), "menu:access")},
		})
		return
	}
	a.deliverGiftBatch(ctx, chatID, invites, batchID)
}

// deliverGiftBatch отправляет TXT уже сохранённой партии. При сбое доставки
// партия остаётся в базе, а экран предлагает повторить отправку той же партии.
func (a *App) deliverGiftBatch(ctx context.Context, chatID int64, invites []model.Invite, batchID string) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	filename, txt, err := a.giftBatchTXT(ctx, invites)
	if err != nil {
		a.log.Warn("gift batch: сборка TXT", "count", len(invites))
		a.showGiftSendFailed(ctx, chatID, batchID)
		return
	}
	first := giftNumberText(invites[0].GiftNumber)
	numbers := first
	if len(invites) > 1 {
		numbers += "–" + giftNumberText(invites[len(invites)-1].GiftNumber)
	}
	deadline := formatGiftDeadline(invites[0].ExpiresAt)
	caption := i18n.T(lang, "giftadm.done", len(invites), numbers, deadline, filename)
	rows := [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_lookup"), cbGiftAdm+":lookup")},
		{btn(i18n.T(lang, "giftadm.btn_more"), "acc:gift")},
	}
	if _, err := a.msg.SendFile(ctx, chatID, filename, []byte(txt), caption, rows); err != nil {
		a.log.Warn("gift batch: отправка TXT", "count", len(invites),
			"err", redactGiftSecrets(err.Error(), inviteSecrets(invites)))
		a.showGiftSendFailed(ctx, chatID, batchID)
		return
	}
	a.dropGiftScreen(ctx, chatID)
}

// showGiftSendFailed — экран отказа доставки TXT с кнопкой повтора.
func (a *App) showGiftSendFailed(ctx context.Context, chatID int64, batchID string) {
	lang := a.lang(chatID)
	a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.fail_send"), [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_retry"), cbGiftAdm+":retry:"+batchID)},
	})
}

// retryGiftBatch повторяет отправку той же партии, не создавая новых подарков.
func (a *App) retryGiftBatch(ctx context.Context, chatID int64, batchID string) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	if a.store == nil || batchID == "" {
		a.showGiftBatchLost(ctx, chatID)
		return
	}
	invites, err := a.store.ListGiftBatch(ctx, batchID)
	if err != nil {
		a.log.Warn("gift batch: чтение партии для повтора", "err", err)
		a.showGiftBatchLost(ctx, chatID)
		return
	}
	if len(invites) == 0 {
		a.showGiftBatchLost(ctx, chatID)
		return
	}
	a.deliverGiftBatch(ctx, chatID, invites, batchID)
}

func (a *App) showGiftBatchLost(ctx context.Context, chatID int64) {
	lang := a.lang(chatID)
	a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.batch_lost"), [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_more"), "acc:gift")},
		{btn(i18n.T(lang, "btn.back"), "menu:access")},
	})
}

// dropGiftScreen убирает служебный экран ожидания/ошибки после доставки TXT:
// в чате остаётся сам файл с кнопками, а не висящее «Готовлю файл…».
func (a *App) dropGiftScreen(ctx context.Context, chatID int64) {
	id := a.screenMsgID(chatID)
	a.scrMu.Lock()
	if a.screen != nil {
		delete(a.screen, chatID)
	}
	a.scrMu.Unlock()
	if id != 0 {
		a.msg.Delete(ctx, chatID, id)
	}
	if a.store != nil {
		_ = a.store.SetScreenMsg(ctx, chatID, 0)
	}
}
