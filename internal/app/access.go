package app

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"remnabot/internal/assets"
	"remnabot/internal/i18n"
	"remnabot/internal/model"
)

// Режимы публичности бота: публично / по приглашениям / белый список.
//
// «По приглашениям» — это одноразовые (или на N регистраций) ссылки вида
// t.me/<bot>?start=inv_<код>, которые генерит админ, задавая срок жизни и
// количество регистраций. Активировавший ссылку пользователь получает
// постоянный доступ (тот же флаг whitelisted, что и в белом списке), поэтому
// переключение режима туда-обратно никого не выкидывает.

// inviteCodeLen — длина кода приглашения в символах base32 (без паддинга).
const inviteCodeLen = 12

// accessMode возвращает текущий режим публичности. Только читает: конфиг
// нормализуется при загрузке и при смене режима, иначе каждое входящее
// сообщение писало бы в общий botCfg параллельно с его сохранением.
func (a *App) accessMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.botCfg == nil {
		return model.AccessPublic
	}
	switch a.botCfg.AccessMode {
	case model.AccessPublic, model.AccessInvite, model.AccessWhitelist:
		return a.botCfg.AccessMode
	}
	if a.botCfg.WhitelistMode {
		return model.AccessWhitelist
	}
	return model.AccessPublic
}

// setAccessMode переключает режим публичности и сохраняет конфиг. Доступ уже
// зарегистрированным при закрытии бота сохраняется только по явному согласию
// админа (grandfather). Раньше это делалось молча — и на базе, куда только что
// залили импорт, закрытие бота открывало его сразу всей импортированной базе.
func (a *App) setAccessMode(ctx context.Context, mode string, grandfather bool) int64 {
	a.mu.Lock()
	wasPublic := true
	if a.botCfg != nil {
		wasPublic = !a.botCfg.AccessClosed()
		a.botCfg.AccessMode = mode
		// Legacy-флаг выставляем явно: NormalizeAccess при расхождении верит
		// именно ему (расхождение означает, что конфиг писала старая версия).
		a.botCfg.WhitelistMode = mode != model.AccessPublic
		a.botCfg.NormalizeAccess()
	}
	a.mu.Unlock()
	_ = a.saveBotConfig(ctx)

	var granted int64
	if grandfather && wasPublic && mode != model.AccessPublic && a.store != nil {
		n, err := a.store.WhitelistAllUsers(ctx)
		if err != nil {
			a.log.Warn("access: выдача доступа существующим пользователям", "err", err)
		} else {
			granted = n
			a.log.Info("access: доступ сохранён существующим пользователям", "count", n, "mode", mode)
		}
	}
	return granted
}

// pendingGrandfather — сколько зарегистрированных останутся без доступа, если
// закрыть бота прямо сейчас. Это число админ и видит в вопросе при закрытии.
func (a *App) pendingGrandfather(ctx context.Context) int {
	if a.store == nil {
		return 0
	}
	_, total, err := a.store.ListUsers(ctx, 1, 0)
	if err != nil {
		return 0
	}
	granted, err := a.store.CountWhitelisted(ctx)
	if err != nil {
		return 0
	}
	if n := total - granted; n > 0 {
		return n
	}
	return 0
}

// askCloseMode спрашивает, что делать с уже зарегистрированными, прежде чем
// закрыть публичного бота.
func (a *App) askCloseMode(ctx context.Context, chatID int64, mode string) {
	lang := a.lang(chatID)
	n := a.pendingGrandfather(ctx)
	text := i18n.T(lang, "access.close_ask", i18n.T(lang, "access.mode_"+mode), n)
	rows := [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "access.btn_close_keep", n), "acc:close:"+mode+":keep")},
		{btn(i18n.T(lang, "access.btn_close_all"), "acc:close:"+mode+":all")},
		{btn(i18n.T(lang, "btn.back"), "menu:access")},
	}
	a.sendKBSection(ctx, chatID, assets.SectionReferral, text, rows)
}

// accessGranted сообщает, есть ли у пользователя персональный доступ: он в
// белом списке (в т.ч. после активации приглашения) или добавлен по ID заранее.
//
// Аккаунт кабинета по почте (отрицательный синтетический id) получает Доступ
// Приглашением или одобрением владельца в модерации кабинета (WebApproved);
// отказ владельца (WebDenied) перекрывает и то и другое — иначе отозванный
// доступ действовал бы до истечения выданного пропуска.
func (a *App) accessGranted(ctx context.Context, chatID int64) bool {
	if a.store == nil {
		return true
	}
	u, _ := a.store.GetUser(ctx, chatID)
	if chatID < 0 {
		return u != nil && !u.WebDenied && (u.Whitelisted || u.WebApproved)
	}
	if u != nil && u.Whitelisted {
		return true
	}
	ok, _ := a.store.IsWhitelistID(ctx, chatID)
	return ok
}

// MiniAccessDenied — тот же гейт, что и denyAccess, для мини-аппа и веб-кабинета
// (они ходят мимо обработчиков чата, поэтому проверку надо повторить). Админ и
// публичный режим проходят всегда; сообщений пользователю тут не шлём —
// интерфейс сам покажет отказ.
func (a *App) MiniAccessDenied(ctx context.Context, tgID int64) bool {
	if tgID == a.cfg.AdminID {
		return false
	}
	if a.accessMode() == model.AccessPublic {
		return false
	}
	if a.store == nil {
		return false
	}
	// Аккаунт кабинета по почте без Доступа здесь получает отказ, а не
	// очередь: в очередь на одобрение его ставит CabinetGate на входе.
	return !a.accessGranted(ctx, tgID)
}

// newInviteCode генерит непредсказуемый код приглашения.
func newInviteCode() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Практически недостижимо; лучше вернуть время, чем пустую строку.
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	code := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
	if len(code) > inviteCodeLen {
		code = code[:inviteCodeLen]
	}
	return strings.ToLower(code)
}

// inviteLink собирает ссылку-приглашение для кода. Пустая строка — если бот не
// смог узнать свой @username (тогда карточка показывает подсказку, а не огрызок
// ссылки, который админ по ошибке отправит клиенту).
func (a *App) inviteLink(ctx context.Context, code string) string {
	if u := a.botUsername(ctx); u != "" {
		return "https://t.me/" + u + "?start=inv_" + code
	}
	return ""
}

// redeemInvite активирует приглашение по коду из /start. Возвращает текст для
// пользователя (пустой — если делать нечего) и признак успеха. username и
// firstName записываются новичку сразу после создания строки, чтобы
// уведомления об активации назвали его по имени.
func (a *App) redeemInvite(ctx context.Context, chatID int64, code, username, firstName string) (string, bool) {
	lang := a.lang(chatID)
	code = strings.ToLower(strings.TrimSpace(code))
	if a.store == nil || code == "" {
		return "", false
	}
	switch a.accessMode() {
	case model.AccessInvite:
	case model.AccessPublic:
		a.markOpenInvite(ctx, chatID, code)
		return "", true
	default:
		// В белом списке приглашение не действует: иначе старая ссылка тихо
		// открывала бы вход в закрытый бот.
		return "", false
	}
	// Два кода одним человеком подряд: второй видит уже выданный Доступ и не
	// тратится.
	lk := &a.redeemLk[extLockIndex(strconv.FormatInt(chatID, 10))]
	lk.Lock()
	defer lk.Unlock()
	inv, err := a.store.GetInvite(ctx, code)
	if err == nil && inv != nil && inv.Gift() {
		// Подарок не расходуется обычным входом и Доступ не выдаёт.
		return "", false
	}
	// Забаненный не должен сжигать активацию чужого приглашения.
	if a.userBlocked(ctx, chatID) {
		return "", false
	}
	// Почтовый аккаунт, отклонённый владельцем, Доступа не получит и по
	// Приглашению (отказ перекрывает его, см. accessGranted): тратить чужую
	// активацию и слать Автору «пришёл» незачем.
	if chatID < 0 {
		if u, _ := a.store.GetUser(ctx, chatID); u != nil && u.WebDenied {
			return "", false
		}
	}
	if a.accessGranted(ctx, chatID) {
		// Доступ уже есть — обычное приглашение не тратим. Безлимит-приглашение
		// тратится и повышает до Бессрочной, если её ещё нет.
		if err != nil || !inv.Perpetual() || a.subPerpetual(ctx, chatID) {
			return "", true
		}
		if ok, uerr := a.store.UseInvite(ctx, code, chatID, false); uerr != nil || !ok {
			if uerr != nil {
				a.log.Warn("invite: активация", "err", uerr)
			}
			return i18n.T(lang, "inv.bad"), true
		}
		return a.grantPerpetualByInvite(ctx, chatID, code), true
	}
	author := int64(0)
	if inv != nil {
		author = inv.CreatedBy
	}
	// Отказ по Приглашению от пользователя (и по неизвестному коду, пока
	// приглашают пользователи) зовёт к другу, а не к администратору.
	bad := "inv.bad"
	if author != 0 || (inv == nil && a.userInvitesOn()) {
		bad = "uinv.bad"
	}
	if err != nil {
		a.log.Warn("invite: чтение", "err", err)
		return i18n.T(lang, bad), false
	}
	// Пауза: тумблер выключен, Автор заблокирован или лишён Доступа.
	if author != 0 && !a.canInviteFriends(ctx, author) {
		return i18n.T(lang, bad), false
	}
	ok, err := a.store.UseInvite(ctx, code, chatID, false)
	if err != nil {
		a.log.Warn("invite: активация", "err", err)
		return i18n.T(lang, bad), false
	}
	if !ok {
		return i18n.T(lang, bad), false
	}
	// Автор становится Пригласившим через логику рефералки, как при
	// ref_<Автор>. Строго ДО UpsertUser: bindReferrer привязывает только
	// новичка без строки в базе.
	// Аккаунту по почте разовые бонусы — только после его оплаты, как при
	// ref_ по ссылке на кабинет: адреса заводятся бесплатно.
	if author != 0 {
		a.bindReferrer(ctx, chatID, refPayload(author), chatID < 0)
	}
	_ = a.newUserRow(ctx, chatID)
	a.rememberUser(ctx, chatID, username, firstName)
	if err := a.store.SetWhitelisted(ctx, chatID, true); err != nil {
		// Активация уже списана, но доступа нет — честно говорим об этом и
		// зовём в поддержку, а не рисуем «добро пожаловать».
		a.log.Error("invite: выдача доступа", "tg_id", chatID, "err", err)
		return i18n.T(lang, "inv.grant_failed"), false
	}
	a.log.Info("invite: доступ выдан", "tg_id", chatID, "author", author)
	if inv.Perpetual() {
		return a.grantPerpetualByInvite(ctx, chatID, code), true
	}
	if author != 0 {
		a.notifyUserInviteUsed(ctx, author, chatID)
	} else {
		alang := a.lang(a.cfg.AdminID)
		a.notify(ctx, a.cfg.AdminID, i18n.T(alang, "inv.used_admin", code, a.userLabelByID(ctx, chatID)))
	}
	return i18n.T(lang, "inv.ok"), true
}

// inviteParam — код Приглашения из параметра ссылки inv_<код> (/start в чате,
// старт мини-аппа, ссылка на кабинет).
func inviteParam(param string) (string, bool) {
	code, ok := strings.CutPrefix(strings.TrimSpace(param), "inv_")
	return code, ok && code != ""
}

// refAccessOn — включена ли настройка «реферальная ссылка открывает доступ».
func (a *App) refAccessOn() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.botCfg != nil && a.botCfg.RefAccess
}

// setRefAccess переключает настройку и сохраняет конфиг.
func (a *App) setRefAccess(ctx context.Context, on bool) {
	a.mu.Lock()
	if a.botCfg != nil {
		a.botCfg.RefAccess = on
	}
	a.mu.Unlock()
	_ = a.saveBotConfig(ctx)
}

// referrerHasAccess — может ли пригласивший открывать доступ своей ссылкой:
// у него самого доступ есть и он не заблокирован.
//
// Ссылка админа вход НЕ открывает: реф-ссылка — это просто числовой ID, а ID
// админа обычно известен (он же поддержка), и ref_<ID админа> стал бы
// мастер-ключом от закрытого бота. Для своих у админа есть приглашения.
func (a *App) referrerHasAccess(ctx context.Context, ref int64, rr *model.User) bool {
	if ref == a.cfg.AdminID {
		return false
	}
	if rr == nil || rr.Blocked {
		return false
	}
	if ref < 0 {
		// Аккаунт кабинета по почте: доступ ему даёт одобрение админа.
		return rr.WebApproved && !rr.WebDenied
	}
	return a.accessGranted(ctx, ref)
}

// refAccessActive — реф-ссылка действительно открывает вход: бот «по
// приглашениям», настройка включена И реферальная программа работает. Без
// рефералки пригласившего некому засчитать, а ссылки ref_<id> собираются
// руками — открывать по ним вход незачем.
func (a *App) refAccessActive() bool {
	return !a.userInvitesOn() && a.accessMode() == model.AccessInvite && a.refAccessOn() && a.referralCfg().Enabled
}

// redeemRefAccess — вход в бота «по приглашениям» по реферальной ссылке, если
// это разрешено настройкой. Доступ получает только новичок (бот его ещё не
// знает): кому админ доступ не сохранил или отозвал, чужая ссылка его не
// вернёт. Пригласивший записывается тут же — после выдачи доступа строка
// новичка уже есть, и обычная привязка по /start его бы пропустила.
// Возвращает текст для пользователя ("" — молчать) и признак успеха.
func (a *App) redeemRefAccess(ctx context.Context, chatID int64, payload string) (string, bool) {
	if a.store == nil || !a.refAccessActive() {
		return "", false
	}
	if !strings.HasPrefix(payload, "ref_") || a.accessGranted(ctx, chatID) {
		return "", false
	}
	if u, _ := a.store.GetUser(ctx, chatID); u != nil {
		return "", false
	}
	ref, rr := a.payloadReferrer(ctx, chatID, payload)
	if rr == nil || !a.referrerHasAccess(ctx, ref, rr) {
		return "", false
	}
	lang := a.lang(chatID)
	if err := a.newUserRow(ctx, chatID); err != nil {
		a.log.Error("ref-access: запись пользователя", "tg_id", chatID, "err", err)
		return i18n.T(lang, "inv.grant_failed"), false
	}
	if err := a.store.SetWhitelisted(ctx, chatID, true); err != nil {
		a.log.Error("ref-access: выдача доступа", "tg_id", chatID, "err", err)
		return i18n.T(lang, "inv.grant_failed"), false
	}
	a.attachReferrer(ctx, chatID, ref, false)
	a.log.Info("ref-access: доступ выдан по реферальной ссылке", "tg_id", chatID, "ref", ref)
	// Ссылка — публичный ID, утечь может у любого: админ видит каждый вход и
	// одним нажатием открывает карточку, где доступ отзывается.
	alang := a.lang(a.cfg.AdminID)
	a.notifyKB(ctx, a.cfg.AdminID, i18n.T(alang, "inv.ref_used_admin", a.userLabelByID(ctx, chatID), a.userLabelByID(ctx, ref)),
		[][]models.InlineKeyboardButton{
			{btn(i18n.T(alang, "inv.btn_ref_newcomer"), "usr:view:"+strconv.FormatInt(chatID, 10)), btn(i18n.T(alang, "inv.btn_ref_referrer"), "usr:view:"+strconv.FormatInt(ref, 10))},
		})
	return i18n.T(lang, "inv.ok"), true
}

// markOpenInvite — открытый бот: приглашение ничего не выдаёт, только
// помечает новичка, пришедшего по ссылке. Уже знакомых бот не записывает.
func (a *App) markOpenInvite(ctx context.Context, chatID int64, code string) {
	u, err := a.store.GetUser(ctx, chatID)
	if err != nil || u != nil {
		return
	}
	if _, err := a.store.UseInvite(ctx, code, chatID, true); err != nil {
		a.log.Warn("invite: запись пришедшего", "err", err)
	}
}

// showAccess — админский экран «Доступ»: режим публичности + приглашения.
func (a *App) showAccess(ctx context.Context, chatID int64) {
	lang := a.lang(chatID)
	mode := a.accessMode()
	modeName := i18n.T(lang, "access.mode_"+mode)
	active, total := a.inviteStats(ctx)
	// Два числа, а не одно: у кого доступ уже есть и сколько ID лежит
	// предзаполненными. Раньше они складывались, и экран «список вайтлиста»
	// (там только предзаполненные) противоречил этому счётчику.
	granted, ids := 0, 0
	if a.store != nil {
		if n, err := a.store.CountWhitelisted(ctx); err == nil {
			granted = n
		}
		if list, err := a.store.ListWhitelistIDs(ctx); err == nil {
			ids = len(list)
		}
	}
	text := i18n.T(lang, "access.title", modeName, i18n.T(lang, "access.hint_"+mode), active, total, granted, ids)
	if mode == model.AccessInvite && !a.userInvitesOn() {
		text += "\n\n" + i18n.T(lang, "access.ref_hint")
		if a.refAccessOn() && !a.referralCfg().Enabled {
			text += "\n\n" + i18n.T(lang, "access.ref_needs_referral")
		}
	}

	pick := func(m, key string) models.InlineKeyboardButton {
		label := i18n.T(lang, key)
		if mode == m {
			label = "✅ " + label
		}
		return btn(label, "acc:mode:"+m)
	}
	rows := [][]models.InlineKeyboardButton{
		{pick(model.AccessPublic, "access.btn_public")},
		{pick(model.AccessInvite, "access.btn_invite")},
		{pick(model.AccessWhitelist, "access.btn_whitelist")},
	}
	if mode == model.AccessInvite {
		mark := "❌"
		if a.userInvitesToggle() {
			mark = "✅"
		}
		rows = append(rows,
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "access.btn_user_invites", mark), "acc:uinv")},
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "access.btn_user_invite_list"), "acc:ulist")},
			// Безлимит-приглашение — только в закрытом режиме: в открытом
			// приглашение ничего не выдаёт.
			[]models.InlineKeyboardButton{btn(i18n.T(lang, "inv.btn_new_perpetual"), "acc:newp")},
		)
	}
	if mode != model.AccessWhitelist {
		rows = append(rows, []models.InlineKeyboardButton{
			btn(i18n.T(lang, "inv.btn_new"), "acc:new"),
			btn(i18n.T(lang, "inv.btn_list"), "acc:list"),
		})
		if mode == model.AccessInvite && !a.userInvitesOn() {
			key := "access.btn_ref_off"
			if a.refAccessOn() {
				key = "access.btn_ref_on"
			}
			rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, key), "acc:ref")})
		}
	} else {
		rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, "inv.btn_list"), "acc:list")})
	}
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "giftadm.entry"), "acc:gift"),
	})
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "btn.wl_add_id"), "usr:wladd"),
		btn(i18n.T(lang, "btn.wl_list"), "usr:wllist"),
	})
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "btn.back"), "menu:users"), btn(i18n.T(lang, "btn.home"), "menu:home"),
	})
	a.sendKBSection(ctx, chatID, assets.SectionReferral, text, rows)
}

// inviteStats — сколько приглашений владельца сейчас действует и сколько
// всего; Приглашения пользователей считаются в своём списке.
func (a *App) inviteStats(ctx context.Context) (active, total int) {
	if a.store == nil {
		return 0, 0
	}
	list, err := a.store.ListInvitesBy(ctx, 0)
	if err != nil {
		return 0, 0
	}
	now := time.Now().UTC()
	for i := range list {
		if list[i].Active(now) {
			active++
		}
	}
	return active, len(list)
}

// invitesPageSize — сколько приглашений показываем на одной странице.
const invitesPageSize = 10

// showInvites — список приглашений владельца с состоянием и кнопками
// отзыва/удаления. Приглашения пользователей — в showOwnerUserInvites.
func (a *App) showInvites(ctx context.Context, chatID int64, page int) {
	lang := a.lang(chatID)
	if a.store == nil {
		return
	}
	list, err := a.store.ListInvitesBy(ctx, 0)
	if err != nil {
		a.sendHome(ctx, chatID, "❌ "+err.Error())
		return
	}
	if page < 0 {
		page = 0
	}
	pages := (len(list) + invitesPageSize - 1) / invitesPageSize
	if page >= pages && pages > 0 {
		page = pages - 1
	}
	from := page * invitesPageSize
	to := from + invitesPageSize
	if to > len(list) {
		to = len(list)
	}
	if from > len(list) {
		from = len(list)
	}
	rows := [][]models.InlineKeyboardButton{
		{btn(i18n.T(lang, "inv.btn_new"), "acc:new")},
	}
	now := time.Now().UTC()
	for i := from; i < to; i++ {
		inv := list[i]
		state := i18n.T(lang, "inv.state_active")
		switch {
		case inv.Revoked:
			state = i18n.T(lang, "inv.state_revoked")
		case !inv.Active(now):
			state = i18n.T(lang, "inv.state_done")
		}
		uses := strconv.Itoa(inv.Used)
		if inv.MaxUses > 0 {
			uses += "/" + strconv.Itoa(inv.MaxUses)
		} else {
			uses += "/∞"
		}
		label := state + " " + inv.Code + " · " + uses
		if inv.Perpetual() {
			label = state + " ♾ " + inv.Code + " · " + uses
		}
		if inv.ExpiresAt != "" {
			label += " · " + shortDate(inv.ExpiresAt)
		}
		rows = append(rows, []models.InlineKeyboardButton{btn(label, "acc:show:"+inv.Code)})
	}
	if nav := paginationRow("acc:page:", page, pages, i18n.T(lang, "btn.prev"), i18n.T(lang, "btn.next")); len(nav) > 0 {
		rows = append(rows, nav)
	}
	title := i18n.T(lang, "inv.list_title", len(list))
	if len(list) == 0 {
		title = i18n.T(lang, "inv.list_empty")
	}
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "btn.back"), "menu:access"), btn(i18n.T(lang, "btn.home"), "menu:home"),
	})
	a.sendKBSection(ctx, chatID, assets.SectionReferral, title, rows)
}

// showInvite — карточка одного приглашения: ссылка + кнопки отзыва/удаления.
func (a *App) showInvite(ctx context.Context, chatID int64, code string) {
	lang := a.lang(chatID)
	if a.store == nil {
		return
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil || inv == nil {
		a.showInvites(ctx, chatID, 0)
		return
	}
	if inv.Gift() {
		if inv.GiftNumber > 0 {
			a.showGiftCard(ctx, chatID, inv)
		} else {
			a.showGiftAdminStart(ctx, chatID, false, 0)
		}
		return
	}
	link := a.inviteLink(ctx, inv.Code)
	if link == "" {
		link = i18n.T(lang, "inv.no_link", inv.Code)
	}
	uses := strconv.Itoa(inv.Used)
	if inv.MaxUses > 0 {
		uses += " / " + strconv.Itoa(inv.MaxUses)
	} else {
		uses += " / ∞"
	}
	exp := i18n.T(lang, "inv.no_expiry")
	if inv.ExpiresAt != "" {
		exp = formatExpire(inv.ExpiresAt, lang)
	}
	state := i18n.T(lang, "inv.state_active")
	switch {
	case inv.Revoked:
		state = i18n.T(lang, "inv.state_revoked")
	case !inv.Active(time.Now().UTC()):
		state = i18n.T(lang, "inv.state_done")
	}
	text := i18n.T(lang, "inv.card", state, link, uses, exp)
	if inv.Perpetual() {
		text += "\n" + i18n.T(lang, "inv.card_perpetual")
	}
	// Приглашение пользователя: вместо подсказки владельцу — Автор; удалить
	// нельзя (пропали бы записи, кто по нему пришёл, и счётчики), только отозвать.
	userInv := inv.FromUser()
	back := "acc:list"
	if userInv {
		text += "\n" + i18n.T(lang, "inv.card_author", a.userLabelByID(ctx, inv.CreatedBy))
		back = "acc:ulist"
	} else {
		text += "\n\n" + i18n.T(lang, "inv.card_hint_"+a.accessMode())
	}
	rows := [][]models.InlineKeyboardButton{}
	if _, joined, err := a.store.InviteUses(ctx, inv.Code, 0, 0); err == nil && (joined > 0 || inv.Used > 0) {
		rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, "inv.btn_who", joined), "acc:who:"+inv.Code+":0")})
	}
	if !inv.Revoked {
		rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, "inv.btn_revoke"), "acc:revoke:"+inv.Code)})
	}
	if !userInv {
		rows = append(rows, []models.InlineKeyboardButton{btn(i18n.T(lang, "inv.btn_del"), "acc:del:"+inv.Code)})
	}
	rows = append(rows,
		[]models.InlineKeyboardButton{btn(i18n.T(lang, "btn.back"), back), btn(i18n.T(lang, "btn.home"), "menu:home")},
	)
	a.sendKBSection(ctx, chatID, assets.SectionReferral, text, rows)
}

// inviteUsesPageSize — сколько пришедших показываем на одной странице.
const inviteUsesPageSize = 10

// showInviteUses — кто пришёл по приглашению: кнопки ведут в карточки людей.
func (a *App) showInviteUses(ctx context.Context, chatID int64, code string, page int) {
	lang := a.lang(chatID)
	if a.store == nil {
		return
	}
	inv, err := a.store.GetInvite(ctx, code)
	if err != nil || inv == nil {
		a.showInvites(ctx, chatID, 0)
		return
	}
	if inv.Gift() {
		if inv.GiftNumber > 0 {
			a.showGiftCard(ctx, chatID, inv)
		} else {
			a.showGiftAdminStart(ctx, chatID, false, 0)
		}
		return
	}
	if page < 0 {
		page = 0
	}
	list, total, err := a.store.InviteUses(ctx, inv.Code, inviteUsesPageSize, page*inviteUsesPageSize)
	if err != nil {
		a.sendHome(ctx, chatID, "❌ "+err.Error())
		return
	}
	pages := (total + inviteUsesPageSize - 1) / inviteUsesPageSize
	if page >= pages && pages > 0 {
		page = pages - 1
		list, _, err = a.store.InviteUses(ctx, inv.Code, inviteUsesPageSize, page*inviteUsesPageSize)
		if err != nil {
			a.sendHome(ctx, chatID, "❌ "+err.Error())
			return
		}
	}
	text := i18n.T(lang, "inv.who_title", inv.Code, total) + "\n\n" + i18n.T(lang, "users.legend")
	if total == 0 {
		text = i18n.T(lang, "inv.who_empty", inv.Code)
	}
	if extra := inv.Used - total; extra > 0 {
		text += i18n.T(lang, "inv.who_untracked", extra)
	}
	rows := [][]models.InlineKeyboardButton{}
	now := time.Now().UTC()
	for _, use := range list {
		when := " · " + shortDate(use.CreatedAt)
		if u, _ := a.store.GetUser(ctx, use.TelegramID); u != nil {
			b := userListBtn(u, a.userButtonLabel(ctx, u)+when, now)
			rows = append(rows, []models.InlineKeyboardButton{b})
			continue
		}
		id := strconv.FormatInt(use.TelegramID, 10)
		rows = append(rows, []models.InlineKeyboardButton{btn(id+when, "usr:view:"+id)})
	}
	if nav := paginationRow("acc:who:"+inv.Code+":", page, pages, i18n.T(lang, "btn.prev"), i18n.T(lang, "btn.next")); len(nav) > 0 {
		rows = append(rows, nav)
	}
	rows = append(rows, []models.InlineKeyboardButton{
		btn(i18n.T(lang, "btn.back"), "acc:show:"+inv.Code), btn(i18n.T(lang, "btn.home"), "menu:home"),
	})
	a.sendKBSection(ctx, chatID, assets.SectionReferral, text, rows)
}

// onAccess обрабатывает кнопки экрана «Доступ» (только админ).
func (a *App) onAccess(ctx context.Context, chatID int64, val string) {
	action, arg, _ := strings.Cut(val, ":")
	lang := a.lang(chatID)
	switch action {
	case "show":
		a.showInvite(ctx, chatID, arg)
	case "who":
		code, p, _ := strings.Cut(arg, ":")
		page, _ := strconv.Atoi(p)
		a.showInviteUses(ctx, chatID, code, page)
	case "mode":
		switch arg {
		case model.AccessInvite, model.AccessWhitelist:
			// Закрываем публичного бота — сначала спрашиваем, сохранять ли
			// доступ тем, кто уже зарегистрирован.
			if a.accessMode() == model.AccessPublic {
				a.askCloseMode(ctx, chatID, arg)
				return
			}
			a.setAccessMode(ctx, arg, false)
		case model.AccessPublic:
			a.setAccessMode(ctx, arg, false)
		}
		a.showAccess(ctx, chatID)
	case "close":
		mode, keep, _ := strings.Cut(arg, ":")
		switch mode {
		case model.AccessInvite, model.AccessWhitelist:
			if n := a.setAccessMode(ctx, mode, keep == "keep"); n > 0 {
				a.notify(ctx, chatID, i18n.T(lang, "access.grandfathered", n))
			}
		}
		a.showAccess(ctx, chatID)
	case "ref":
		a.setRefAccess(ctx, !a.refAccessOn())
		a.showAccess(ctx, chatID)
	case "uinv":
		a.toggleUserInvites(ctx)
		a.showAccess(ctx, chatID)
	case "new", "newp":
		ui := a.getUI(chatID)
		ui.inviteGrant = model.InviteGrantAccess
		if action == "newp" {
			ui.inviteGrant = model.InviteGrantPerpetual
		}
		ui.adminInput = "inv_days"
		a.askInput(ctx, chatID, i18n.T(lang, "inv.ask_days"), "menu:access")
	case "list":
		a.showInvites(ctx, chatID, 0)
	case "page":
		p, _ := strconv.Atoi(arg)
		a.showInvites(ctx, chatID, p)
	case "ulist":
		a.showOwnerUserInvites(ctx, chatID, 0)
	case "upage":
		p, _ := strconv.Atoi(arg)
		a.showOwnerUserInvites(ctx, chatID, p)
	case "revoke":
		if a.store != nil && arg != "" {
			// Отзыв Приглашения пользователя возвращает в их список; подарки
			// отзываются только через раздел подарков.
			inv, _ := a.store.GetInvite(ctx, arg)
			if inv != nil && inv.Gift() {
				a.showGiftAdminStart(ctx, chatID, false, 0)
				return
			}
			_ = a.store.RevokeInvite(ctx, arg)
			if inv != nil && inv.FromUser() {
				a.showOwnerUserInvites(ctx, chatID, 0)
				return
			}
		}
		a.showInvites(ctx, chatID, 0)
	case "del":
		if a.store != nil && arg != "" {
			if inv, _ := a.store.GetInvite(ctx, arg); inv != nil && inv.Gift() {
				a.showGiftAdminStart(ctx, chatID, false, 0)
				return
			}
			_ = a.store.DeleteInvite(ctx, arg)
		}
		a.showInvites(ctx, chatID, 0)
	case "gift":
		a.showGiftAdminStart(ctx, chatID, false, 0)
	}
}

// createInviteDays — первый шаг мастера создания приглашения: срок жизни.
func (a *App) createInviteDays(ctx context.Context, chatID int64, text string) {
	lang := a.lang(chatID)
	days, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || days < 0 {
		a.getUI(chatID).adminInput = "inv_days"
		a.askInput(ctx, chatID, i18n.T(lang, "inv.ask_days"), "menu:access")
		return
	}
	ui := a.getUI(chatID)
	ui.inviteDays = days
	ui.adminInput = "inv_uses"
	a.askInput(ctx, chatID, i18n.T(lang, "inv.ask_uses"), "menu:access")
}

// createInviteUses — второй шаг: число регистраций; создаёт приглашение.
func (a *App) createInviteUses(ctx context.Context, chatID int64, text string) {
	lang := a.lang(chatID)
	uses, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || uses < 0 {
		a.getUI(chatID).adminInput = "inv_uses"
		a.askInput(ctx, chatID, i18n.T(lang, "inv.ask_uses"), "menu:access")
		return
	}
	ui := a.getUI(chatID)
	days, grant := ui.inviteDays, ui.inviteGrant
	ui.inviteDays, ui.inviteGrant = 0, ""
	if a.store == nil {
		return
	}
	inv := &model.Invite{Code: newInviteCode(), MaxUses: uses, Grant: grant}
	if days > 0 {
		inv.ExpiresAt = time.Now().UTC().AddDate(0, 0, days).Format(time.RFC3339)
	}
	if err := a.store.CreateInvite(ctx, inv); err != nil {
		a.sendHome(ctx, chatID, "❌ "+err.Error())
		return
	}
	a.showInvite(ctx, chatID, inv.Code)
}

// shortDate печатает дату (без времени) из RFC3339 для компактных кнопок.
func shortDate(raw string) string {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Add(3 * time.Hour).Format("02.01.2006")
	}
	return raw
}
