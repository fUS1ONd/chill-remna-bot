package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/i18n"
	"remnabot/internal/model"
)

// formatGiftDate печатает дату по Москве для карточки владельца, как в
// одобренном образце: «16 декабря 2026».
func formatGiftDate(raw string) string {
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return ""
	}
	t = t.In(displayTZ)
	return fmt.Sprintf("%d %s %d", t.Day(), giftMonths[t.Month()-1], t.Year())
}

// parseGiftNumber разбирает номер подарка из TXT (допускаются ведущие нули).
func parseGiftNumber(text string) (int, bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// showGiftLookup показывает шаг ввода номера. bad добавляет строку пустого
// результата, как в макете.
func (a *App) showGiftLookup(ctx context.Context, chatID int64, bad bool) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.lookup")
	if bad {
		text += "\n\n" + i18n.T(lang, "giftadm.lookup_bad")
	}
	ui := a.getUI(chatID)
	ui.torAwait = false
	ui.inputBack = ""
	ui.adminInput = "gift_lookup"
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "btn.back"), cbGiftAdm+":start")},
	})
}

// applyGiftLookup проверяет введённый номер и открывает карточку подарка.
func (a *App) applyGiftLookup(ctx context.Context, chatID int64, text string) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	n, ok := parseGiftNumber(text)
	if !ok {
		a.showGiftLookup(ctx, chatID, true)
		return
	}
	ui := a.getUI(chatID)
	ui.adminInput = ""
	ui.inputBack = ""
	a.showGiftCardByNumber(ctx, chatID, n)
}

func (a *App) loadGiftByNumber(ctx context.Context, chatID int64, n int) (*model.Invite, bool) {
	if a.store == nil {
		a.showGiftLookup(ctx, chatID, true)
		return nil, false
	}
	inv, err := a.store.GetGiftByNumber(ctx, n)
	if err != nil {
		// Номер не секрет, но код и ссылки в журнал не пишем.
		a.log.Warn("gift lookup: чтение подарка по номеру", "number", n, "err", err)
		a.showGiftLookup(ctx, chatID, true)
		return nil, false
	}
	if inv == nil || !inv.Gift() {
		a.showGiftLookup(ctx, chatID, true)
		return nil, false
	}
	return inv, true
}

func (a *App) showGiftCardByNumber(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	inv, ok := a.loadGiftByNumber(ctx, chatID, n)
	if !ok {
		return
	}
	a.showGiftCard(ctx, chatID, inv)
}

// showGiftCard показывает карточку подарка в одном из четырёх состояний.
func (a *App) showGiftCard(ctx context.Context, chatID int64, inv *model.Invite) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	num := giftNumberText(inv.GiftNumber)
	title := i18n.T(lang, "giftadm.card_title", num)
	status := a.giftDisplayStatus(ctx, inv)
	var stateText, body string
	rows := make([][]models.InlineKeyboardButton, 0, 3)
	switch status {
	case model.GiftStatusAvailable:
		stateText = i18n.T(lang, "giftadm.state_available")
		if deadline := formatGiftDeadline(inv.ExpiresAt); deadline != "" {
			body = i18n.T(lang, "giftadm.card_available", deadline)
		} else {
			body = i18n.T(lang, "giftadm.avail_nodate")
		}
		rows = append(rows,
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "giftadm.btn_copy"), cbGiftAdm+":copy:"+strconv.Itoa(inv.GiftNumber))},
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "giftadm.btn_revoke"), cbGiftAdm+":revoke:"+strconv.Itoa(inv.GiftNumber))},
		)
	case model.GiftStatusChecking:
		stateText = i18n.T(lang, "giftadm.state_checking")
		body = i18n.T(lang, "giftadm.card_checking")
		rows = append(rows,
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "giftadm.btn_refresh"), cbGiftAdm+":card:"+strconv.Itoa(inv.GiftNumber))},
		)
	case model.GiftStatusActivated:
		stateText = i18n.T(lang, "giftadm.state_activated")
		if date := formatGiftDate(inv.GiftActivatedAt); date != "" {
			body = i18n.T(lang, "giftadm.card_activated", date)
		} else {
			body = i18n.T(lang, "giftadm.act_nodate")
		}
	case model.GiftStatusRevoked:
		stateText = i18n.T(lang, "giftadm.state_revoked")
		body = i18n.T(lang, "giftadm.card_revoked")
	case model.GiftStatusExpired:
		stateText = i18n.T(lang, "giftadm.state_expired")
		if date := formatGiftDate(inv.ExpiresAt); date != "" {
			body = i18n.T(lang, "giftadm.card_expired", date)
		} else {
			body = i18n.T(lang, "giftadm.exp_nodate")
		}
	default:
		a.showGiftLookup(ctx, chatID, true)
		return
	}
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "giftadm.btn_other"), cbGiftAdm+":lookup"),
	})
	a.sendKB(ctx, chatID, title+"\n\n"+stateText+"\n\n"+body, rows)
}

// showGiftCopy повторяет исходную пару ссылок доступного подарка и ничего не
// меняет в базе. Для уже отозванного, просроченного или активированного
// подарка показывает актуальную карточку без ссылок.
func (a *App) showGiftCopy(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	inv, ok := a.loadGiftByNumber(ctx, chatID, n)
	if !ok {
		return
	}
	if a.giftDisplayStatus(ctx, inv) != model.GiftStatusAvailable {
		a.showGiftCard(ctx, chatID, inv)
		return
	}
	lang := a.lang(chatID)
	num := giftNumberText(inv.GiftNumber)
	toCard := cbGiftAdm + ":card:" + strconv.Itoa(inv.GiftNumber)
	tg := a.inviteLink(ctx, inv.Code)
	web := a.inviteCabinetLink(inv.Code)
	if tg == "" || web == "" {
		a.log.Warn("gift copy: не удалось собрать обе ссылки", "number", inv.GiftNumber)
		a.sendKB(ctx, chatID, i18n.T(lang, "giftadm.no_links"), [][]models.InlineKeyboardButton{
			{btn(i18n.T(lang, "giftadm.btn_card"), toCard)},
		})
		return
	}
	text := i18n.T(lang, "giftadm.copy_title", num) + "\n\n" +
		giftTXTMessage(tg, web, formatGiftDeadline(inv.ExpiresAt))
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_card"), toCard)},
		{btn(i18n.T(lang, "giftadm.btn_other"), cbGiftAdm+":lookup")},
	})
}

// showGiftRevokeConfirm спрашивает подтверждение отзыва только для
// доступного подарка; устаревшая кнопка показывает актуальное состояние.
func (a *App) showGiftRevokeConfirm(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	inv, ok := a.loadGiftByNumber(ctx, chatID, n)
	if !ok {
		return
	}
	switch a.giftDisplayStatus(ctx, inv) {
	case model.GiftStatusAvailable:
	case model.GiftStatusActivated:
		a.showGiftRevokeStale(ctx, chatID, inv.GiftNumber)
		return
	case model.GiftStatusChecking:
		a.showGiftRevokeChecking(ctx, chatID, inv.GiftNumber)
		return
	default:
		a.showGiftCard(ctx, chatID, inv)
		return
	}
	lang := a.lang(chatID)
	num := giftNumberText(inv.GiftNumber)
	text := i18n.T(lang, "giftadm.confirm_title", num) + "\n\n" +
		i18n.T(lang, "giftadm.confirm_body")
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_revoke_yes"), cbGiftAdm+":revoke_yes:"+strconv.Itoa(inv.GiftNumber))},
		{btn(i18n.T(lang, "btn.cancel"), cbGiftAdm+":card:"+strconv.Itoa(inv.GiftNumber))},
	})
}

func (a *App) showGiftRevokeStale(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.stale_title") + "\n\n" + i18n.T(lang, "giftadm.stale_body")
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_card"), cbGiftAdm+":card:"+strconv.Itoa(n))},
	})
}

func (a *App) showGiftRevokeChecking(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.checking_title") + "\n\n" + i18n.T(lang, "giftadm.checking_body")
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_refresh"), cbGiftAdm+":card:"+strconv.Itoa(n))},
	})
}

func (a *App) showGiftRevokeError(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	lang := a.lang(chatID)
	text := i18n.T(lang, "giftadm.error_title") + "\n\n" + i18n.T(lang, "giftadm.error_body")
	a.sendKB(ctx, chatID, text, [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "giftadm.btn_refresh"), cbGiftAdm+":card:"+strconv.Itoa(n))},
	})
}

func (a *App) giftInviteSecrets(ctx context.Context, inv *model.Invite) []string {
	out := []string{"inv_" + inv.Code, inv.Code}
	if link := a.inviteLink(ctx, inv.Code); link != "" {
		out = append([]string{link}, out...)
	}
	if link := a.inviteCabinetLink(inv.Code); link != "" {
		out = append([]string{link}, out...)
	}
	return out
}

// applyGiftRevoke отзывает доступный подарок. Повтор и устаревшая кнопка
// безопасны: состояние перечитывается и показывается карточка.
func (a *App) applyGiftRevoke(ctx context.Context, chatID int64, n int) {
	if chatID != a.cfg.AdminID {
		a.sendGiftDenied(ctx, chatID, "")
		return
	}
	inv, ok := a.loadGiftByNumber(ctx, chatID, n)
	if !ok {
		return
	}
	switch a.giftDisplayStatus(ctx, inv) {
	case model.GiftStatusActivated:
		a.showGiftRevokeStale(ctx, chatID, inv.GiftNumber)
		return
	case model.GiftStatusChecking:
		a.showGiftRevokeChecking(ctx, chatID, inv.GiftNumber)
		return
	case model.GiftStatusAvailable:
	default:
		a.showGiftCard(ctx, chatID, inv)
		return
	}
	if a.store == nil {
		a.showGiftRevokeError(ctx, chatID, n)
		return
	}
	if _, err := a.store.RevokeGift(ctx, inv.Code); err != nil {
		a.log.Warn("gift revoke: отзыв подарка",
			"err", redactGiftSecrets(err.Error(), a.giftInviteSecrets(ctx, inv)))
		a.showGiftRevokeError(ctx, chatID, n)
		return
	}
	updated, err := a.store.GetGiftByNumber(ctx, n)
	if err != nil {
		a.log.Warn("gift revoke: повторное чтение подарка",
			"number", n, "err", redactGiftSecrets(err.Error(), a.giftInviteSecrets(ctx, inv)))
		a.showGiftRevokeError(ctx, chatID, n)
		return
	}
	if updated == nil || !updated.Gift() {
		a.showGiftRevokeError(ctx, chatID, n)
		return
	}
	switch a.giftDisplayStatus(ctx, updated) {
	case model.GiftStatusActivated:
		a.showGiftRevokeStale(ctx, chatID, updated.GiftNumber)
		return
	case model.GiftStatusChecking:
		a.showGiftRevokeChecking(ctx, chatID, updated.GiftNumber)
		return
	}
	a.showGiftCard(ctx, chatID, updated)
}
