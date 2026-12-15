package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"remnabot/internal/model"
	"remnabot/internal/storage"
)

// Сквозная приёмка тикета 15: полный путь партии из трёх подарков через
// изолированные имитаторы Telegram, Remnawave, почты, ЮKassa и «Мой налог»
// на настоящих SQLite и PostgreSQL 16 (при заданном TEST_POSTGRES_DSN),
// плюс отрицательные проверки восстановления (06+08) и связанного аккаунта.

type giftAcceptanceEnv struct {
	app   *App
	fm    *fakeMsg
	st    storage.Storage
	panel *giftActivationPanel
	prov  *fakeYooKassaProvider
	fns   *fakeFNS
	mail  *smtpCapture
	logs  *syncLog
	base  string

	clockMu sync.RWMutex
	curNow  time.Time
}

func newGiftAcceptanceEnv(t *testing.T, st storage.Storage, start time.Time) *giftAcceptanceEnv {
	t.Helper()
	panel, panelURL := newGiftExternalPanel(t)
	prov := newFakeYooKassaProvider(t)
	fns := &fakeFNS{}
	mail := startSMTPCapture(t)
	logs := &syncLog{}

	env := &giftAcceptanceEnv{
		st:     st,
		panel:  panel,
		prov:   prov,
		fns:    fns,
		mail:   mail,
		logs:   logs,
		curNow: start,
	}
	nowFn := env.now

	a, fm := newGiftExternalApp(t, st, panelURL, fns, nowFn)
	a.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a.panel.SetNow(a.serverNow)
	a.mu.Lock()
	a.botUser = "example_bot"
	a.botCfg.UserInvites = true
	a.botCfg.Mail = model.MailConfig{
		Enabled: true,
		Mode:    model.MailModeSMTP,
		From:    "noreply@example.com",
		Host:    "127.0.0.1",
		Port:    mail.Port(),
		TLS:     model.MailTLSNone,
	}
	a.botCfg.NormalizeMail()
	a.mu.Unlock()

	env.app = a
	env.fm = fm
	env.base = startGiftWebServer(t, a, a.log)
	return env
}

func (e *giftAcceptanceEnv) now() time.Time {
	e.clockMu.RLock()
	defer e.clockMu.RUnlock()
	return e.curNow
}

func (e *giftAcceptanceEnv) setNow(tm time.Time) {
	e.clockMu.Lock()
	e.curNow = tm
	e.clockMu.Unlock()
}

func (e *giftAcceptanceEnv) setWebDesign(design string) {
	e.app.mu.Lock()
	e.app.botCfg.WebUI.Design = design
	e.app.mu.Unlock()
}

func giftHTTPGetText(t *testing.T, rawURL string) string {
	t.Helper()
	resp, err := http.Get(rawURL) // #nosec G107 -- локальный тестовый сервер
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: статус %d, тело %q", rawURL, resp.StatusCode, string(body))
	}
	return string(body)
}

func requireNoWL(t *testing.T, pu *giftPanelUser, where string) {
	t.Helper()
	if pu == nil {
		t.Fatalf("%s: пользователь отсутствует в панели", where)
	}
	if len(pu.Squads) != 1 || pu.Squads[0] != acUsersSquadUUID {
		t.Fatalf("%s: ожидался только обычный сквад [%s] без БС, получено %v", where, acUsersSquadUUID, pu.Squads)
	}
	if slices.Contains(pu.Squads, acWLSquadUUID) || pu.External != "" {
		t.Fatalf("%s: в подарочной подписке обнаружен БС/внешний сквад: squads=%v ext=%q", where, pu.Squads, pu.External)
	}
}

func requireHasWL(t *testing.T, pu *giftPanelUser, where string) {
	t.Helper()
	if pu == nil {
		t.Fatalf("%s: пользователь отсутствует в панели", where)
	}
	if !slices.Contains(pu.Squads, acWLSquadUUID) {
		t.Fatalf("%s: после покупки тарифа не включился БС (%s): squads=%v", where, acWLSquadUUID, pu.Squads)
	}
}

func TestGiftAcceptance_BatchEndToEnd(t *testing.T) {
	giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
		ctx := context.Background()
		st := open()

		issueAt := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
		env := newGiftAcceptanceEnv(t, st, issueAt)
		a, fm, panel, prov, fns := env.app, env.fm, env.panel, env.prov, env.fns
		const admin int64 = 100

		// 1. Защита выпуска: чужой пользователь и неверное количество не создают партию.
		stranger := giftRecoveryUID()
		a.handleCallback(ctx, cb(stranger, "acc:gift"))
		invs, err := st.ListInvites(ctx)
		if err != nil || len(invs) != 0 {
			t.Fatalf("не-владелец создал приглашения: len=%d err=%v", len(invs), err)
		}

		a.handleCallback(ctx, cb(admin, "acc:gift"))
		for _, bad := range []string{"0", "-2", "abc"} {
			a.handleMessage(ctx, msgText(admin, bad))
			invs, err := st.ListInvites(ctx)
			if err != nil || len(invs) != 0 {
				t.Fatalf("неверное количество %q создало подарки: len=%d err=%v", bad, len(invs), err)
			}
		}

		// 2. Выпуск партии из 3 подарков владельцем + проверка TXT и повторного копирования №2.
		a.handleMessage(ctx, msgText(admin, "3"))
		fm.mu.Lock()
		txt := append([]byte(nil), fm.docs["gifts-001-003.txt"]...)
		fm.mu.Unlock()
		if len(txt) == 0 || !utf8.Valid(txt) {
			t.Fatalf("TXT партии отсутствует или не UTF-8 (docs=%v)", fm.docNames())
		}
		if strings.Contains(string(txt), "250") {
			t.Fatalf("в TXT упомянута сумма 250:\n%s", string(txt))
		}
		blocks := parseGiftLinksTXT(t, txt)
		if len(blocks) != 3 {
			t.Fatalf("ожидалось 3 блока в TXT, получено %d", len(blocks))
		}
		codes := make([]string, 4) // 1..3
		for n := 1; n <= 3; n++ {
			b, ok := blocks[n]
			if !ok {
				t.Fatalf("в TXT нет блока № %d", n)
			}
			tgStart, webCode := giftLinkCodes(t, b.tg, b.web)
			if tgStart != "inv_"+webCode || len(webCode) < 12 {
				t.Fatalf("несогласованные ссылки блока № %d: tg=%q web=%q", n, tgStart, webCode)
			}
			codes[n] = webCode
		}
		code1, code2, code3 := codes[1], codes[2], codes[3]

		// Повторное копирование подарка №2: те же ссылки, количество подарков не растёт.
		lookupBtn := giftBatchFindCallback(fm, "Поиск по номеру")
		if lookupBtn == "" {
			t.Fatal("нет кнопки «Поиск по номеру» после выпуска партии")
		}
		a.handleCallback(ctx, cb(admin, lookupBtn))
		a.handleMessage(ctx, msgText(admin, "2"))
		copyBtn := giftBatchFindCallback(fm, "Показать обе ссылки")
		if copyBtn == "" {
			t.Fatal("в карточке № 002 нет кнопки «Показать обе ссылки»")
		}
		beforeCopy := fm.textCount()
		a.handleCallback(ctx, cb(admin, copyBtn))
		copiedText := strings.Join(fm.lastTextsFrom(beforeCopy), "\n")
		if !strings.Contains(copiedText, blocks[2].tg) || !strings.Contains(copiedText, blocks[2].web) {
			t.Fatalf("повторное копирование № 002 не вернуло пару из TXT:\n%s", copiedText)
		}
		if allInvs, err := st.ListInvites(ctx); err != nil || len(allInvs) != 3 {
			t.Fatalf("повторное копирование изменило число подарков: len=%d err=%v", len(allInvs), err)
		}

		// 3. Подарок №1: предпросмотр (TG + веб в обеих темах) без активации, затем отзыв владельцем.
		previewTG := openGiftScreenFor(t, a, fm, stranger, code1)
		requireGiftScreenText(t, previewTG, "🎁 30 дней VPN в подарок", "256 ГБ", "Обход белых списков не входит.")
		previewWeb := giftWebPreview(t, env.base, "", code1)
		if previewWeb["state"] != model.GiftStatusAvailable {
			t.Fatalf("веб-предпросмотр подарка №1: %v", previewWeb)
		}
		for _, design := range []string{model.WebDesignClassic, model.WebDesignMinimal} {
			env.setWebDesign(design)
			html := giftHTTPGetText(t, env.base+"/cabinet/?inv="+code1)
			for _, marker := range []string{"/api/cabinet/gift", "Активировать", "Привязать Telegram"} {
				if !strings.Contains(html, marker) {
					t.Fatalf("тема %s: в HTML кабинета нет %q", design, marker)
				}
			}
		}
		// Незнакомец не получил Доступ, а подарок №1 всё ещё свободен.
		if a.accessGranted(ctx, stranger) {
			t.Fatal("предпросмотр подарка №1 выдал Доступ незнакомцу")
		}
		if inv1, err := st.GetInvite(ctx, code1); err != nil || inv1 == nil || inv1.GiftState != model.GiftStateAvailable || inv1.Used != 0 {
			t.Fatalf("предпросмотр изменил подарок №1: %+v err=%v", inv1, err)
		}

		// Владелец отзывает подарок №1.
		a.handleCallback(ctx, cb(admin, "acc:gift"))
		a.handleCallback(ctx, cb(admin, giftBatchFindCallback(fm, "Поиск по номеру")))
		a.handleMessage(ctx, msgText(admin, "1"))
		revokeBtn := giftBatchFindCallback(fm, "Отозвать подарок")
		if revokeBtn == "" {
			t.Fatal("в карточке № 001 нет кнопки «Отозвать подарок»")
		}
		a.handleCallback(ctx, cb(admin, revokeBtn))
		confirmRevoke := giftBatchFindCallback(fm, "Да, отозвать")
		if confirmRevoke == "" {
			t.Fatal("на экране подтверждения отзыва № 001 нет кнопки «Да, отозвать»")
		}
		a.handleCallback(ctx, cb(admin, confirmRevoke))

		// После отзыва обе ссылки подарка №1 не активируются (включая старую кнопку).
		revTG := openGiftScreenFor(t, a, fm, stranger, code1)
		requireGiftScreenText(t, revTG, "отозван")
		beforeRevAct := fm.textCount()
		a.handleCallback(ctx, cb(stranger, cbGift+":act:"+code1))
		requireGiftScreenText(t, strings.Join(fm.lastTextsFrom(beforeRevAct), "\n"), "отозван")
		revWebPrev := giftWebPreview(t, env.base, "", code1)
		if revWebPrev["state"] != model.GiftStatusRevoked {
			t.Fatalf("веб-предпросмотр отозванного подарка №1: %v", revWebPrev)
		}
		if res := a.CabinetGiftActivate(ctx, stranger, code1); res.State != model.GiftStatusRevoked || res.Outcome == GiftOutcomeActivated {
			t.Fatalf("веб-активация отозванного подарка №1: %+v", res)
		}
		if _, _, users, _ := panel.snapshot(); users != 0 {
			t.Fatalf("отозванный подарок создал пользователя в панели: %d", users)
		}

		// 4. Подарок №2: активация через Telegram → отсутствие БС → покупка «Семейного» → появление БС, перенос 28 дней, снятие запрета, идемпотентность вебхука.
		uid2 := giftRecoveryUID()
		gift2Expire := issueAt.Add(giftDuration).Format(time.RFC3339) // 2027-01-14T15:00:00Z
		openGiftScreenFor(t, a, fm, uid2, code2)
		act2 := pressGiftButtonFor(t, a, fm, uid2, "🎁 Активировать")
		requireGiftScreenText(t, act2, "🎁 Подарок активирован")

		// Вторая (веб) ссылка подарка №2 не выдаёт подписку другому пользователю.
		other2 := giftRecoveryUID()
		if res := a.CabinetGiftActivate(ctx, other2, code2); res.Outcome == GiftOutcomeActivated || res.State != model.GiftStatusActivated {
			t.Fatalf("вторая ссылка подарка №2 сработала для чужого: %+v", res)
		}

		// Фактическое отсутствие БС и точные лимиты подарка в Remnawave.
		pu2 := panel.userByTelegram(uid2)
		requireNoWL(t, pu2, "подарок №2 сразу после TG-активации")
		if pu2.ExpireAt != gift2Expire || pu2.Traffic != int64(256)<<30 ||
			pu2.Strategy != "NO_RESET" || pu2.HWID == nil || *pu2.HWID != 2 {
			t.Fatalf("параметры подарочной подписки №2 в панели: %+v", pu2)
		}
		requireGiftExternalPaymentCount(t, st, uid2, 0)
		if len(fns.calls()) != 0 {
			t.Fatalf("бесплатный подарок №2 отправил чек в ФНС: %d", len(fns.calls()))
		}
		if a.trialAvailable(ctx, uid2) {
			t.Fatal("после подарка №2 остался доступен обычный триал")
		}
		if locked, err := st.InviteGiftHold(ctx, uid2); err != nil || !locked {
			t.Fatalf("после подарка №2 нет запрета на приглашения: locked=%v err=%v", locked, err)
		}
		if cr := a.MiniInviteCreate(ctx, uid2); cr.OK || !cr.NotCreated {
			t.Fatalf("создание приглашения прошло до покупки у uid2: %+v", cr)
		}

		// Через 2 дня (осталось 28 суток): расход трафика и покупка «Семейного» на 1 месяц через ЮKassa.
		upgradeAt := issueAt.Add(2 * 24 * time.Hour) // 2026-12-17T15:00:00Z
		env.setNow(upgradeAt)
		panel.setUsed(uid2, int64(43)<<30)

		payID, _ := startGiftExternalPayment(t, a, fm, prov, uid2, "family", 1)
		prov.confirm(payID, upgradeAt.Format(time.RFC3339))
		sendYKWebhook(t, a, "payment.succeeded", payID)

		wantUpgradeExpire := "2027-02-14T15:00:00Z" // 28 оставшихся суток подарка + 1 месяц
		pu2After := panel.userByTelegram(uid2)
		requireHasWL(t, pu2After, "подарок №2 после покупки «Семейного»")
		if !slices.Contains(pu2After.Squads, acUsersSquadUUID) || !slices.Contains(pu2After.Squads, "sq-family") {
			t.Fatalf("сквады «Семейного» после покупки: %v", pu2After.Squads)
		}
		if pu2After.ExpireAt != wantUpgradeExpire || pu2After.Traffic != int64(1024)<<30 ||
			pu2After.HWID == nil || *pu2After.HWID != 8 || panel.resetCount(uid2) == 0 {
			t.Fatalf("параметры после покупки «Семейного»: %+v resets=%d", pu2After, panel.resetCount(uid2))
		}
		if locked, err := st.InviteGiftHold(ctx, uid2); err != nil || locked {
			t.Fatalf("после покупки тарифа запрет приглашений не снят: locked=%v err=%v", locked, err)
		}
		if cr := a.MiniInviteCreate(ctx, uid2); !cr.OK || cr.NotCreated {
			t.Fatalf("после покупки тарифа создание приглашения не работает: %+v", cr)
		}
		requireGiftExternalPaymentCount(t, st, uid2, 1)
		fnsAfterUpgrade := len(fns.calls())
		if fnsAfterUpgrade != 1 {
			t.Fatalf("после покупки ожидался 1 чек ФНС, получено %d", fnsAfterUpgrade)
		}

		// Повтор уведомления о платеже не продлевает срок и не дублирует чек/платёж.
		sendYKWebhook(t, a, "payment.succeeded", payID)
		if pu2Dup := panel.userByTelegram(uid2); pu2Dup == nil || pu2Dup.ExpireAt != wantUpgradeExpire {
			t.Fatalf("повтор вебхука изменил срок подписки: %+v", pu2Dup)
		}
		requireGiftExternalPaymentCount(t, st, uid2, 1)
		if len(fns.calls()) != fnsAfterUpgrade {
			t.Fatalf("повтор вебхука создал второй чек ФНС: %d", len(fns.calls()))
		}

		// 5. Подарок №3: веб-активация (почта + обе темы) → расход трафика → привязка Telegram → истечение 30 суток → поздняя покупка.
		// Возвращаемся к моменту активации в пределах 30-дневного окна подарка №3.
		webActAt := issueAt.Add(2 * 24 * time.Hour) // 2026-12-17T15:00:00Z
		env.setNow(webActAt)
		gift3Expire := webActAt.Add(giftDuration).Format(time.RFC3339) // 2027-01-16T15:00:00Z

		for _, design := range []string{model.WebDesignClassic, model.WebDesignMinimal} {
			env.setWebDesign(design)
			cabHTML := giftHTTPGetText(t, env.base+"/cabinet/?inv="+code3)
			miniHTML := giftHTTPGetText(t, env.base+"/miniapp/")
			for _, page := range []string{cabHTML, miniHTML} {
				for _, marker := range []string{"🎁 Подарок", "Обычные серверы без обхода белых списков."} {
					if !strings.Contains(page, marker) {
						t.Fatalf("тема %s: отсутствует маркер экрана подарка %q", design, marker)
					}
				}
			}
		}

		email3 := fmt.Sprintf("gift3-%d@example.com", giftRecoveryUID())
		tok3 := giftWebActivateRegister(t, env.base, email3, code3)
		// До подтверждения почты активация запрещена и не расходует подарок №3.
		statusUnv, _ := giftHTTPJSON(t, http.MethodPost, env.base+"/api/cabinet/gift/activate", tok3,
			fmt.Sprintf(`{"code":%q}`, code3), http.StatusForbidden)
		if statusUnv != http.StatusForbidden {
			t.Fatalf("ожидался 403 до подтверждения почты, получено %d", statusUnv)
		}
		if inv3, err := st.GetInvite(ctx, code3); err != nil || inv3 == nil || inv3.GiftState != model.GiftStateAvailable {
			t.Fatalf("подарок №3 изменился до подтверждения почты: %+v err=%v", inv3, err)
		}

		giftWebActivateVerify(t, a, env.mail, env.base, email3)
		act3 := giftWebActivateHTTP(t, env.base, tok3, code3)
		if act3["outcome"] != GiftOutcomeActivated {
			t.Fatalf("веб-активация подарка №3: %v", act3)
		}
		id3Before := mustWebID(t, st, email3)
		if id3Before >= 0 {
			t.Fatalf("почтовый аккаунт №3 не отрицательный: %d", id3Before)
		}
		oldUsername3 := fmt.Sprintf("tg_%d", id3Before)
		pu3Before := giftBindPanelState(t, panel, oldUsername3)
		requireNoWL(t, &pu3Before, "подарок №3 после веб-активации")
		if pu3Before.ExpireAt != gift3Expire || pu3Before.Traffic != int64(256)<<30 ||
			pu3Before.Strategy != "NO_RESET" || pu3Before.HWID == nil || *pu3Before.HWID != 2 {
			t.Fatalf("параметры подарка №3 в панели: %+v", pu3Before)
		}
		if len(fns.calls()) != fnsAfterUpgrade {
			t.Fatalf("бесплатная веб-активация №3 создала чек ФНС: %d", len(fns.calls()))
		}

		// Расход части трафика и 1 устройство, затем привязка Telegram.
		const used3 = int64(43) << 30
		panel.setUsage(oldUsername3, used3, 1)
		uid3 := giftRecoveryUID()
		bindResp := giftBindHTTP(t, env.base, tok3, uid3)
		tok3Bound, _ := bindResp["token"].(string)
		if tok3Bound == "" {
			t.Fatalf("привязка Telegram не вернула новый токен: %v", bindResp)
		}
		giftHTTPJSON(t, http.MethodGet, env.base+"/api/cabinet/account", tok3, "", http.StatusUnauthorized)

		// В панели ровно 2 пользователя (uid2 и uid3) — дубль для uid3 не создан;
		// срок, расход, устройства и сквады без БС сохранились.
		if _, _, totalUsers, _ := panel.snapshot(); totalUsers != 2 {
			t.Fatalf("после привязки в панели пользователей %d, ожидалось 2 (uid2 + uid3)", totalUsers)
		}
		pu3Bound := giftBindPanelState(t, panel, oldUsername3)
		requireNoWL(t, &pu3Bound, "подарок №3 после привязки Telegram")
		if pu3Bound.TelegramID != uid3 || pu3Bound.UUID != pu3Before.UUID ||
			pu3Bound.ExpireAt != gift3Expire || pu3Bound.TrafficUsed != used3 ||
			pu3Bound.Devices != 1 || pu3Bound.Traffic != int64(256)<<30 {
			t.Fatalf("после привязки Telegram подписка №3 изменилась: %+v", pu3Bound)
		}

		// Проверка обеих ссылок подарка №3 после привязки: у владельца повтор
		// без новой записи в панель, у чужого — недоступно.
		_, writesBeforeRepeat, _, _ := panel.snapshot()
		if repWeb := a.CabinetGiftActivate(ctx, uid3, code3); repWeb.Outcome != GiftOutcomeAlreadyOwn {
			t.Fatalf("повтор веб-ссылки №3 владельцем: %+v", repWeb)
		}
		beforeRepTG := fm.textCount()
		a.handleCallback(ctx, cb(uid3, cbGift+":act:"+code3))
		requireGiftScreenText(t, strings.Join(fm.lastTextsFrom(beforeRepTG), "\n"), "Вы уже получили подарок")
		if _, writesAfterRepeat, _, _ := panel.snapshot(); writesAfterRepeat != writesBeforeRepeat {
			t.Fatalf("повтор ссылок №3 сделал лишнюю запись в панель: %d -> %d", writesBeforeRepeat, writesAfterRepeat)
		}
		other3 := giftRecoveryUID()
		if repOther := a.CabinetGiftActivate(ctx, other3, code3); repOther.Outcome == GiftOutcomeActivated {
			t.Fatalf("подарок №3 активировался повторно у чужого: %+v", repOther)
		}

		// Согласованность отображения подписки в кабинете и Telegram-боте.
		_, sub3 := giftHTTPJSON(t, http.MethodGet, env.base+"/api/miniapp/subscription", tok3Bound, "", http.StatusOK)
		if sub3["active"] != true || numberInt64(sub3["traffic_used"]) != used3 || numberInt64(sub3["devices_used"]) != 1 {
			t.Fatalf("подписка №3 в кабинете после привязки: %v", sub3)
		}
		beforeBotSub := fm.textCount()
		a.handleCallback(ctx, cb(uid3, cbGift+":sub"))
		requireGiftScreenText(t, strings.Join(fm.lastTextsFrom(beforeBotSub), "\n"),
			"🎁 Подарок", "43 из 256 ГБ", "1 из 2", "Обычные серверы без обхода белых списков.")

		// Истечение 30 суток без оплаты: VPN отключён, автосписаний нет, Доступ и
		// витрина сохранены, триал/новый подарок/приглашения закрыты.
		expiredAt := webActAt.Add(giftDuration + 3*24*time.Hour) // 2027-01-19T15:00:00Z
		env.setNow(expiredAt)
		requireGiftExternalPaymentCount(t, st, uid3, 0)
		if ap := a.MiniAutoPay(ctx, uid3); ap.On {
			t.Fatalf("у истёкшего подарка №3 включено автопродление: %+v", ap)
		}
		if !a.accessGranted(ctx, uid3) {
			t.Fatal("после истечения подарка №3 пропал Доступ")
		}
		giftHTTPJSON(t, http.MethodGet, env.base+"/api/miniapp/me", tok3Bound, "", http.StatusOK)
		_, plansExp := giftHTTPJSON(t, http.MethodGet, env.base+"/api/miniapp/plans", tok3Bound, "", http.StatusOK)
		giftExpCard := mapField(t, plansExp, "gift", "plans истёкшего подарка №3")
		if giftExpCard["active"] == true || giftExpCard["expired"] != true {
			t.Fatalf("карточка истёкшего подарка №3 в витрине: %v", giftExpCard)
		}
		if a.trialAvailable(ctx, uid3) || a.MiniTrial(ctx, uid3).OK {
			t.Fatal("после истечения подарка №3 открылся триал")
		}
		if locked, err := st.InviteGiftHold(ctx, uid3); err != nil || !locked {
			t.Fatalf("после истечения подарка №3 снялся запрет приглашений: locked=%v err=%v", locked, err)
		}
		if cr := a.MiniInviteCreate(ctx, uid3); cr.OK || !cr.NotCreated {
			t.Fatalf("после истечения подарка №3 удалось создать приглашение: %+v", cr)
		}
		extraCode := giftRecoveryCode("expdeny")
		giftExternalInvite(t, st, extraCode, expiredAt)
		if res := a.ActivateGift(ctx, uid3, extraCode); res.Outcome != GiftCheckSubscribed {
			t.Fatalf("новый подарок после истёкшего не отклонён по истории: %+v", res)
		}
		if invExtra, err := st.GetInvite(ctx, extraCode); err != nil || invExtra == nil || invExtra.GiftState != model.GiftStateAvailable || invExtra.Used != 0 {
			t.Fatalf("отказ по новому подарку израсходовал его: %+v err=%v", invExtra, err)
		}

		// Поздняя покупка с баланса через витрину: срок начинается от покупки,
		// появляются БС и полные лимиты, возвращается право приглашать.
		if err := st.AddBalance(ctx, uid3, 25000); err != nil {
			t.Fatalf("AddBalance uid3: %v", err)
		}
		a.handleCallback(ctx, cb(uid3, "menu:buy"))
		a.handleCallback(ctx, cb(uid3, "plo:personal"))
		a.handleCallback(ctx, cb(uid3, "plb:personal:1"))
		a.handleCallback(ctx, cb(uid3, "method:bal"))
		wantLateExpire := expiredAt.AddDate(0, 1, 0).Format(time.RFC3339) // 2027-02-19T15:00:00Z
		pu3Late := panel.userByTelegram(uid3)
		requireHasWL(t, pu3Late, "подарок №3 после поздней покупки «Личного»")
		if pu3Late.ExpireAt != wantLateExpire || pu3Late.Traffic != int64(256)<<30 ||
			pu3Late.HWID == nil || *pu3Late.HWID != 2 || panel.resetCount(uid3) == 0 {
			t.Fatalf("параметры после поздней покупки №3: %+v resets=%d", pu3Late, panel.resetCount(uid3))
		}
		if locked, err := st.InviteGiftHold(ctx, uid3); err != nil || locked {
			t.Fatalf("после поздней покупки запрет приглашений не снят: locked=%v err=%v", locked, err)
		}
		if cr := a.MiniInviteCreate(ctx, uid3); !cr.OK || cr.NotCreated {
			t.Fatalf("после поздней покупки приглашение не создаётся: %+v", cr)
		}

		// Коды подарков не должны утекать в журналы приложения.
		logDump := env.logs.String()
		for _, c := range []string{code1, code2, code3} {
			if strings.Contains(logDump, c) {
				t.Fatalf("код подарка %q попал в журнал приложения", c)
			}
		}
	})
}

// Отдельные отрицательные проверки на свежих данных: совместное поведение
// восстановления после сбоев панели (тикет 06) через веб-активацию (тикет 08)
// и отказ при повторном подарке связанному аккаунту без расходования кода.
func TestGiftAcceptance_NegativeAndRecovery(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)

	t.Run("recovery_06_with_web_08", func(t *testing.T) {
		giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
			st := open()
			env := newGiftAcceptanceEnv(t, st, now)
			a, panel := env.app, env.panel
			wantExpire := now.Add(giftDuration).Format(time.RFC3339)

			// 1) Сбой панели до записи при веб-активации: попытка освобождается,
			// после восстановления панели веб-активация проходит успешно.
			codeRefuse := giftRecoveryCode("webrec500")
			giftExternalInvite(t, st, codeRefuse, now)
			emailRefuse := fmt.Sprintf("rec500-%d@example.com", giftRecoveryUID())
			tokRefuse := giftWebActivateRegister(t, env.base, emailRefuse, codeRefuse)
			giftWebActivateVerify(t, a, env.mail, env.base, emailRefuse)

			panel.setWriteStatus(http.StatusInternalServerError)
			resFail := giftWebActivateHTTP(t, env.base, tokRefuse, codeRefuse)
			if resFail["outcome"] == GiftOutcomeActivated {
				t.Fatalf("активация прошла при 500 от панели: %v", resFail)
			}
			if inv, err := st.GetInvite(ctx, codeRefuse); err != nil || inv == nil || inv.GiftState != model.GiftStateAvailable || inv.Used != 0 {
				t.Fatalf("сбой до записи не освободил подарок: %+v err=%v", inv, err)
			}

			panel.setWriteStatus(0)
			resOK := giftWebActivateHTTP(t, env.base, tokRefuse, codeRefuse)
			if resOK["outcome"] != GiftOutcomeActivated {
				t.Fatalf("повтор веб-активации после восстановления панели: %v", resOK)
			}
			idRefuse := mustWebID(t, st, emailRefuse)
			puRefuse := giftBindPanelState(t, panel, fmt.Sprintf("tg_%d", idRefuse))
			requireNoWL(t, &puRefuse, "веб-активация после 500")
			if puRefuse.ExpireAt != wantExpire {
				t.Fatalf("срок после повтора 500: %q, ждали %q", puRefuse.ExpireAt, wantExpire)
			}

			// 2) Потеря ответа панели после записи при веб-активации: подарок не
			// отдаётся другому получателю во время сверки, а повтор победителя
			// фиксирует ровно одну подписку с исходным сроком.
			codeDrop := giftRecoveryCode("webrecdrop")
			giftExternalInvite(t, st, codeDrop, now)
			emailDrop := fmt.Sprintf("recdrop-%d@example.com", giftRecoveryUID())
			tokDrop := giftWebActivateRegister(t, env.base, emailDrop, codeDrop)
			giftWebActivateVerify(t, a, env.mail, env.base, emailDrop)

			panel.setWriteMode("drop")
			resChecking := giftWebActivateHTTP(t, env.base, tokDrop, codeDrop)
			if resChecking["outcome"] != GiftOutcomeChecking {
				t.Fatalf("ожидалось состояние сверки после потери ответа, получено: %v", resChecking)
			}
			// Чужой пользователь во время сверки не получает подарок.
			rival := giftRecoveryUID()
			if resRival := a.ActivateGift(ctx, rival, codeDrop); resRival.Outcome == GiftOutcomeActivated {
				t.Fatalf("чужой забрал подарок во время сверки: %+v", resRival)
			}

			panel.setWriteMode("")
			env.setNow(now.Add(2 * time.Hour))
			// Фоновая сверка (тикет 06) подтверждает веб-попытку (тикет 08) по панели,
			// не продлевая срок повторно; повтор победителя в вебе ведёт к его подписке.
			a.recoverGiftAttempts(ctx)
			resReconciled := giftWebActivateHTTP(t, env.base, tokDrop, codeDrop)
			if resReconciled["outcome"] != GiftOutcomeAlreadyOwn || resReconciled["state"] != model.GiftStatusActivated {
				t.Fatalf("повтор веб-активации после сверки 06+08: %v", resReconciled)
			}
			idDrop := mustWebID(t, st, emailDrop)
			puDrop := giftBindPanelState(t, panel, fmt.Sprintf("tg_%d", idDrop))
			requireNoWL(t, &puDrop, "веб-активация после сверки")
			if puDrop.ExpireAt != wantExpire {
				t.Fatalf("сверка продлила срок повторно: %q, ждали исходный %q", puDrop.ExpireAt, wantExpire)
			}
		})
	})

	t.Run("repeat_gift_to_linked_account", func(t *testing.T) {
		giftExternalEachDB(t, func(t *testing.T, open func() storage.Storage) {
			st := open()
			env := newGiftAcceptanceEnv(t, st, now)
			a, fm := env.app, env.fm

			// Свежий аккаунт: веб-подарок A → привязка Telegram.
			codeA := giftRecoveryCode("linka")
			codeB := giftRecoveryCode("linkb")
			giftExternalInvite(t, st, codeA, now)
			giftExternalInvite(t, st, codeB, now)

			emailLinked := fmt.Sprintf("linked-%d@example.com", giftRecoveryUID())
			tokLinked := giftWebActivateRegister(t, env.base, emailLinked, codeA)
			giftWebActivateVerify(t, a, env.mail, env.base, emailLinked)
			if actA := giftWebActivateHTTP(t, env.base, tokLinked, codeA); actA["outcome"] != GiftOutcomeActivated {
				t.Fatalf("активация подарка A: %v", actA)
			}
			uidLinked := giftRecoveryUID()
			bindResp := giftBindHTTP(t, env.base, tokLinked, uidLinked)
			tokAfterBind, _ := bindResp["token"].(string)

			// Повторный подарок B связанному аккаунту (через веб и через Telegram)
			// отклоняется по истории и не расходует код B.
			resWebB := giftWebActivateHTTP(t, env.base, tokAfterBind, codeB)
			if resWebB["outcome"] != GiftCheckSubscribed {
				t.Fatalf("веб-отказ по подарку B для связанного аккаунта: %v", resWebB)
			}
			tgOut := pressGiftActivate(t, a, fm, uidLinked, codeB)
			if strings.Contains(tgOut, "Подарок активирован") {
				t.Fatalf("Telegram выдал повторный подарок B связанному аккаунту:\n%s", tgOut)
			}
			if invB, err := st.GetInvite(ctx, codeB); err != nil || invB == nil ||
				invB.GiftState != model.GiftStateAvailable || invB.GiftRecipient != 0 || invB.Used != 0 {
				t.Fatalf("отказ по подарку B израсходовал его: %+v err=%v", invB, err)
			}

			// Чистый получатель успешно забирает нетронутый подарок B.
			cleanUID := giftRecoveryUID()
			if resClean := a.ActivateGift(ctx, cleanUID, codeB); resClean.Outcome != GiftOutcomeActivated {
				t.Fatalf("чистый получатель не смог забрать подарок B после отказа связанному: %+v", resClean)
			}
		})
	})
}
