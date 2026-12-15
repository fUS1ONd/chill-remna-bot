package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"remnabot/internal/model"
	"remnabot/internal/web"
)

// smtpCapture — изолированный почтовый сервер стенда: принимает письмо и
// сохраняет его содержимое, чтобы проверить ссылку подтверждения и повтор
// письма без внешней сети.
type smtpCapture struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []string
	wg   sync.WaitGroup
}

func startSMTPCapture(t *testing.T) *smtpCapture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &smtpCapture{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer c.Close()
				s.serve(c)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *smtpCapture) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *smtpCapture) Messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

func (s *smtpCapture) serve(c net.Conn) {
	r := bufio.NewReader(c)
	_, _ = io.WriteString(c, "220 localhost ESMTP\r\n")
	var data strings.Builder
	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if inData {
			if line == ".\r\n" || line == ".\n" {
				inData = false
				s.mu.Lock()
				s.msgs = append(s.msgs, data.String())
				s.mu.Unlock()
				data.Reset()
				_, _ = io.WriteString(c, "250 OK\r\n")
				continue
			}
			data.WriteString(line)
			continue
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			_, _ = io.WriteString(c, "250-localhost\r\n250 OK\r\n")
		case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
			_, _ = io.WriteString(c, "250 OK\r\n")
		case cmd == "DATA":
			data.Reset()
			inData = true
			_, _ = io.WriteString(c, "354 End data with <CR><LF>.<CR><LF>\r\n")
		case cmd == "QUIT":
			_, _ = io.WriteString(c, "221 Bye\r\n")
			return
		default:
			_, _ = io.WriteString(c, "250 OK\r\n")
		}
	}
}

// verifyTokenFromMail достаёт значение ?verify= из письма, раскодировав
// base64-части MIME.
func verifyTokenFromMail(t *testing.T, raw string) string {
	t.Helper()
	const marker = "Content-Transfer-Encoding: base64\r\n\r\n"
	re := regexp.MustCompile(`verify=([A-Za-z0-9_-]+)`)
	for _, part := range strings.Split(raw, marker)[1:] {
		body := part
		if i := strings.Index(body, "\r\n--"); i >= 0 {
			body = body[:i]
		}
		body = strings.ReplaceAll(body, "\r\n", "")
		body = strings.ReplaceAll(body, "\n", "")
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
		if err != nil {
			continue
		}
		if m := re.FindStringSubmatch(string(dec)); m != nil {
			return m[1]
		}
	}
	t.Fatalf("в письме нет ссылки подтверждения:\n%s", raw)
	return ""
}

func latestMailFor(t *testing.T, s *smtpCapture, email string) string {
	t.Helper()
	msgs := s.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.Contains(msgs[i], "To: "+email+"\r\n") {
			return msgs[i]
		}
	}
	t.Fatalf("нет письма для %s (всего писем %d)", email, len(msgs))
	return ""
}

func giftWebScenarioApp(t *testing.T) (*App, *fakeMsg, *fakeStore, *smtpCapture, *syncLog) {
	t.Helper()
	a, fm, fs := newTestApp(t)
	logs := &syncLog{}
	a.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a.store = fs
	a.cfg.BotToken = "123456:TESTTOKEN"
	a.botCfg = &model.BotConfig{
		Installed:     true,
		Language:      "ru",
		AccessMode:    model.AccessInvite,
		WhitelistMode: true,
	}
	a.botCfg.NormalizeAccess()
	a.botCfg.NormalizeCabinet()
	a.botCfg.Cabinet.Enabled = true
	a.botCfg.Cabinet.Path = "/cabinet/"
	a.botCfg.Webhook.PublicBaseURL = "https://vpn.example"
	mail := startSMTPCapture(t)
	a.botCfg.Mail = model.MailConfig{
		Enabled: true,
		Mode:    model.MailModeSMTP,
		From:    "noreply@example.com",
		Host:    "127.0.0.1",
		Port:    mail.Port(),
		TLS:     model.MailTLSNone,
	}
	a.botCfg.NormalizeMail()
	a.botUser = "example_bot"
	return a, fm, fs, mail, logs
}

func ageVerifyTokens(fs *fakeStore, id int64) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	old := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	for _, tok := range fs.mailTokens {
		if tok.TgID == id && tok.Purpose == model.EmailPurposeVerify {
			tok.CreatedAt = old
		}
	}
}

func assertGiftUntouched(t *testing.T, fs *fakeStore, code string) {
	t.Helper()
	inv, err := fs.GetInvite(context.Background(), code)
	if err != nil || inv == nil {
		t.Fatalf("подарок %q не читается: %+v err=%v", code, inv, err)
	}
	if inv.Used != 0 || inv.Revoked || inv.GiftState != model.GiftStateAvailable ||
		inv.GiftRecipient != 0 || inv.GiftActivatedAt != "" {
		t.Fatalf("подарок %q изменился до активации: %+v", code, inv)
	}
}

func assertNoAccess(t *testing.T, a *App, fs *fakeStore, id int64, where string) {
	t.Helper()
	u, _ := fs.GetUser(context.Background(), id)
	if u != nil && (u.Whitelisted || u.WebApproved || u.SubExpireAt != "" || u.TrialUsedAt != "") {
		t.Fatalf("%s: у новичка без активации появились права: %+v", where, u)
	}
	if !a.MiniAccessDenied(context.Background(), id) {
		t.Fatalf("%s: закрытый вход пускает новичка без активации", where)
	}
	if a.CabinetGate(context.Background(), id, true) == nil {
		t.Fatalf("%s: CabinetGate открыл полный кабинет до активации", where)
	}
}

// Сценарий тикета 07: новичок без Telegram регистрируется по ссылке подарка,
// получает и переотправляет письмо, подтверждает почту по ссылке, возвращается
// к подарку и может просить активацию. До подтверждения почты активация
// запрещена. Подарок не расходуется и не закрепляется за человеком.
func TestGiftWebEntry_NewAccountWithoutTelegram(t *testing.T) {
	a, _, fs, mail, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const code = "zestgiftone"
	createGift(t, fs, code, deadline, nil)

	id, err := a.CabinetEmailRegister(ctx, "new@example.com", "password1", "inv_"+code)
	if err != nil {
		t.Fatalf("регистрация по подарку: %v", err)
	}
	if id >= 0 {
		t.Fatalf("почтовый аккаунт получил не отрицательный id: %d", id)
	}
	a.waitMail()
	if len(mail.Messages()) != 1 {
		t.Fatalf("после регистрации писем: %d", len(mail.Messages()))
	}
	assertGiftUntouched(t, fs, code)
	assertNoAccess(t, a, fs, id, "после регистрации")
	if !a.GiftEntryAllowed(ctx, id) {
		t.Fatal("аккаунт, пришедший по подарку, не пускают в ограниченный путь")
	}
	if u, _ := fs.GetUser(ctx, id); u == nil || !u.GiftEntry {
		t.Fatalf("аккаунт, пришедший по подарку, не отмечен: %+v", u)
	}
	if a.MiniAccessDenied(ctx, id) != true {
		t.Fatal("подарок не должен выдавать Доступ до активации")
	}

	// Неподтверждённая почта не позволяет активировать.
	dto := a.CabinetGiftActivate(ctx, id, code)
	if dto.Error == "" || dto.Verified {
		t.Fatalf("активация с неподтверждённой почтой: %+v", dto)
	}
	assertGiftUntouched(t, fs, code)
	assertNoAccess(t, a, fs, id, "попытка активации без почты")

	// Повтор письма: письма два, подарок по-прежнему свободен.
	ageVerifyTokens(fs, id)
	if err := a.CabinetSendVerify(ctx, id); err != nil {
		t.Fatalf("повтор письма: %v", err)
	}
	a.waitMail()
	if len(mail.Messages()) != 2 {
		t.Fatalf("после повтора писем: %d", len(mail.Messages()))
	}
	assertGiftUntouched(t, fs, code)

	// Возврат по ссылке из письма подтверждает почту и не расходует подарок.
	tok := verifyTokenFromMail(t, latestMailFor(t, mail, "new@example.com"))
	if err := a.CabinetVerifyEmail(ctx, tok); err != nil {
		t.Fatalf("подтверждение почты по ссылке: %v", err)
	}
	wu, _ := fs.GetWebUserByEmail(ctx, "new@example.com")
	if wu == nil || wu.VerifiedAt == "" {
		t.Fatalf("почта не подтверждена: %+v", wu)
	}
	assertGiftUntouched(t, fs, code)
	assertNoAccess(t, a, fs, id, "после подтверждения почты")
	if a.CabinetGate(ctx, id, true) == nil {
		t.Fatal("подтверждение почты не должно открывать полный кабинет до активации")
	}
	if !a.GiftEntryAllowed(ctx, id) {
		t.Fatal("после подтверждения почты ограниченный путь закрылся")
	}

	// После подтверждённой почты активация доходит до общей операции выдачи;
	// без панели она не может выдать VPN и не расходует подарок.
	dto = a.CabinetGiftActivate(ctx, id, code)
	if dto.Error != "" || !dto.Verified || dto.State != model.GiftStatusAvailable ||
		dto.Outcome != GiftCheckRetry {
		t.Fatalf("активация после подтверждения почты: %+v", dto)
	}
	assertGiftUntouched(t, fs, code)
	assertNoAccess(t, a, fs, id, "после попытки активации")

	// Выход и вход заново, а также открытие другой ссылки ничего не меняют.
	id2, err := a.CabinetEmailLogin(ctx, "new@example.com", "password1", "")
	if err != nil || id2 != id {
		t.Fatalf("вход заново: id=%d err=%v", id2, err)
	}
	assertGiftUntouched(t, fs, code)
	const other = "zestgifttwo"
	createGift(t, fs, other, deadline, nil)
	if got := a.GiftPreview(ctx, other); got.State != model.GiftStatusAvailable {
		t.Fatalf("второй подарок: %+v", got)
	}
	if id3, err := a.CabinetEmailRegister(ctx, "new@example.com", "password1", "inv_"+other); err != nil || id3 != id {
		t.Fatalf("открытие другой ссылки: id=%d err=%v", id3, err)
	}
	assertGiftUntouched(t, fs, code)
	assertGiftUntouched(t, fs, other)
	inv1, _ := fs.GetInvite(ctx, code)
	inv2, _ := fs.GetInvite(ctx, other)
	if inv1 == nil || inv2 == nil || inv1.GiftRecipient != 0 || inv2.GiftRecipient != 0 {
		t.Fatalf("подарок закреплён за человеком: %+v %+v", inv1, inv2)
	}

	for _, c := range []string{code, other} {
		if strings.Contains(logs.String(), c) {
			t.Fatalf("код подарка %q попал в лог:\n%s", c, logs.String())
		}
	}
}

// Существующий пользователь с Доступом не теряет права; обычная регистрация
// без подарка сохраняет прежнюю механику (очередь на одобрение).
func TestGiftWebEntry_ExistingAccountWithAccessKeepsRights(t *testing.T) {
	a, _, fs, mail, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const code = "zestgiftthree"
	createGift(t, fs, code, deadline, nil)

	if err := fs.CreateInvite(ctx, &model.Invite{Code: "accessinv", MaxUses: 1}); err != nil {
		t.Fatal(err)
	}
	id, err := a.CabinetEmailRegister(ctx, "old@example.com", "password1", "inv_accessinv")
	if err != nil {
		t.Fatalf("регистрация существующего пользователя: %v", err)
	}
	a.waitMail()
	if a.MiniAccessDenied(ctx, id) || a.CabinetGate(ctx, id, true) != nil {
		t.Fatal("пользователь с Доступом не пущен в кабинет")
	}
	if err := fs.SetSubExpiry(ctx, id, "2030-01-01T00:00:00Z", "paid"); err != nil {
		t.Fatal(err)
	}
	tok := verifyTokenFromMail(t, latestMailFor(t, mail, "old@example.com"))
	if err := a.CabinetVerifyEmail(ctx, tok); err != nil {
		t.Fatal(err)
	}
	before, _ := fs.GetUser(ctx, id)

	if got := a.GiftPreview(ctx, code); got.State != model.GiftStatusAvailable {
		t.Fatalf("подарок для существующего пользователя: %+v", got)
	}
	if _, err := a.CabinetEmailLogin(ctx, "old@example.com", "password1", ""); err != nil {
		t.Fatalf("вход существующего пользователя: %v", err)
	}
	dto := a.CabinetGiftActivate(ctx, id, code)
	if dto.Error != "" || !dto.Verified || dto.State != model.GiftStatusAvailable ||
		dto.Outcome != GiftCheckRetry {
		t.Fatalf("активация существующим пользователем: %+v", dto)
	}
	after, _ := fs.GetUser(ctx, id)
	if after == nil || !after.Whitelisted || after.SubExpireAt != before.SubExpireAt || after.NotifyKind != before.NotifyKind {
		t.Fatalf("права существующего пользователя изменились: было %+v, стало %+v", before, after)
	}
	assertGiftUntouched(t, fs, code)

	// Обычная регистрация без подарка в закрытом боте — прежняя очередь.
	if _, err := a.CabinetEmailRegister(ctx, "plain@example.com", "password1", ""); err == nil ||
		!strings.Contains(err.Error(), "ожидает одобрения") {
		t.Fatalf("обычная регистрация без подарка изменилась: %v", err)
	}
	a.waitMail()
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Отзыв, истечение или активация подарка за время входа показываются
// актуальным состоянием без выдачи и без изменения подарка.
func TestGiftWebEntry_GiftChangesDuringLoginShowActualState(t *testing.T) {
	a, _, fs, mail, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	cases := []struct {
		code, email string
		change      func(code string)
		want        string
	}{
		{
			code: "zestgiftrevoked", email: "revoked@example.com",
			change: func(code string) { _, _ = fs.RevokeGift(ctx, code) },
			want:   model.GiftStatusRevoked,
		},
		{
			code: "zestgiftexpired", email: "expired@example.com",
			change: func(code string) {
				fs.mu.Lock()
				fs.invites[code].ExpiresAt = past
				fs.mu.Unlock()
			},
			want: model.GiftStatusExpired,
		},
		{
			code: "zestgiftclaimed", email: "claimed@example.com",
			change: func(code string) {
				fs.mu.Lock()
				fs.invites[code].GiftState = model.GiftStateActivated
				fs.invites[code].GiftRecipient = 1000000999
				fs.invites[code].GiftActivatedAt = time.Now().UTC().Format(time.RFC3339)
				fs.mu.Unlock()
			},
			want: model.GiftStatusActivated,
		},
	}
	for _, c := range cases {
		createGift(t, fs, c.code, deadline, nil)
		id, err := a.CabinetEmailRegister(ctx, c.email, "password1", "inv_"+c.code)
		if err != nil {
			t.Fatalf("%s: регистрация: %v", c.code, err)
		}
		a.waitMail()
		tok := verifyTokenFromMail(t, latestMailFor(t, mail, c.email))
		if err := a.CabinetVerifyEmail(ctx, tok); err != nil {
			t.Fatalf("%s: подтверждение почты: %v", c.code, err)
		}
		c.change(c.code)
		if got := a.GiftPreview(ctx, c.code); got.State != c.want {
			t.Fatalf("%s: предпросмотр после изменения: %+v, ждали %s", c.code, got, c.want)
		}
		dto := a.CabinetGiftActivate(ctx, id, c.code)
		if dto.State != c.want || dto.Outcome != c.want {
			t.Fatalf("%s: активация после изменения: %+v, ждали состояние %s", c.code, dto, c.want)
		}
		assertNoAccess(t, a, fs, id, "после изменения подарка "+c.code)
		if c.want == model.GiftStatusActivated {
			inv, _ := fs.GetInvite(ctx, c.code)
			if inv == nil || inv.GiftRecipient != 1000000999 || inv.Used != 0 {
				t.Fatalf("%s: чужой активированный подарок изменён: %+v", c.code, inv)
			}
		} else {
			inv, _ := fs.GetInvite(ctx, c.code)
			if inv == nil || inv.GiftRecipient != 0 || inv.Used != 0 {
				t.Fatalf("%s: подарок выдан при актуальном состоянии %s: %+v", c.code, c.want, inv)
			}
		}
		if strings.Contains(logs.String(), c.code) {
			t.Fatalf("код подарка %q попал в лог:\n%s", c.code, logs.String())
		}
	}
}

// Существующий Telegram-пользователь кабинета (tgID > 0 без почты) не должен
// требовать подтверждения почты: его личность подтверждена Telegram. Почтовый
// аккаунт и привязанный к Telegram неподтверждённый адрес по-прежнему обязаны
// подтвердить почту.
func TestGiftWebEntry_TelegramAccountInCabinet(t *testing.T) {
	a, _, fs, _, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	const code = "zestgifttelegram"
	createGift(t, fs, code, time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC), nil)

	const tgID = int64(1000000777)
	if err := fs.UpsertUser(ctx, tgID); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetWhitelisted(ctx, tgID, true); err != nil {
		t.Fatal(err)
	}
	acct := a.CabinetAccount(ctx, tgID)
	if !acct.TgLinked || acct.Email != "" {
		t.Fatalf("состояние Telegram-аккаунта: %+v", acct)
	}
	dto := a.CabinetGiftActivate(ctx, tgID, code)
	if dto.Error != "" || !dto.Verified || dto.State != model.GiftStatusAvailable ||
		dto.Outcome != GiftCheckRetry {
		t.Fatalf("активация Telegram-пользователем кабинета: %+v", dto)
	}
	assertGiftUntouched(t, fs, code)

	// Почтовый аккаунт с неподтверждённой почтой, даже привязанный к Telegram,
	// активировать подарок не может.
	const boundID = int64(1000000778)
	if err := fs.CreateWebUser(ctx, &model.WebUser{TgID: boundID, Email: "bound@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := fs.UpsertUser(ctx, boundID); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetWhitelisted(ctx, boundID, true); err != nil {
		t.Fatal(err)
	}
	dto = a.CabinetGiftActivate(ctx, boundID, code)
	if dto.Error == "" {
		t.Fatalf("привязанный неподтверждённый адрес прошёл активацию: %+v", dto)
	}
	assertGiftUntouched(t, fs, code)
	if strings.Contains(logs.String(), code) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Повторный вход GiftEntry-аккаунта не шлёт админу ложную заявку; вход
// существующего pending-аккаунта по валидной ссылке подарка открывает ему
// ограниченный путь.
func TestGiftWebEntry_NoFalseAdminRequestAndLoginStart(t *testing.T) {
	a, fm, fs, _, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	const code = "zestgiftnoreq"
	createGift(t, fs, code, time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC), nil)

	id, err := a.CabinetEmailRegister(ctx, "repeat@example.com", "password1", "inv_"+code)
	if err != nil {
		t.Fatalf("регистрация по подарку: %v", err)
	}
	a.waitMail()
	before := len(fm.texts)

	if got, err := a.CabinetEmailLogin(ctx, "repeat@example.com", "password1", ""); err != nil || got != id {
		t.Fatalf("повторный вход GiftEntry-аккаунта: id=%d err=%v", got, err)
	}
	if len(fm.texts) != before {
		t.Fatalf("повторный вход послал админу заявку:\n%s", fm.joined())
	}
	if got, err := a.CabinetEmailRegister(ctx, "repeat@example.com", "password1", ""); err != nil || got != id {
		t.Fatalf("повторная регистрация (вход) GiftEntry-аккаунта: id=%d err=%v", got, err)
	}
	if len(fm.texts) != before {
		t.Fatalf("повторная регистрация послала админу заявку:\n%s", fm.joined())
	}
	assertGiftUntouched(t, fs, code)

	// Существующий pending-аккаунт входит по валидной ссылке подарка.
	const other = "zestgiftpending"
	createGift(t, fs, other, time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC), nil)
	if _, err := a.CabinetEmailRegister(ctx, "pending@example.com", "password1", ""); err == nil ||
		!strings.Contains(err.Error(), "ожидает одобрения") {
		t.Fatalf("обычная регистрация без подарка: %v", err)
	}
	a.waitMail()
	before = len(fm.texts)
	if _, err := a.CabinetEmailLogin(ctx, "pending@example.com", "password1", ""); err == nil ||
		!strings.Contains(err.Error(), "ожидает одобрения") {
		t.Fatalf("вход pending-аккаунта без подарка должен упереться в одобрение: %v", err)
	}
	pendingID, err := a.CabinetEmailLogin(ctx, "pending@example.com", "password1", "inv_"+other)
	if err != nil {
		t.Fatalf("вход pending-аккаунта по подарку: %v", err)
	}
	if !a.GiftEntryAllowed(ctx, pendingID) {
		t.Fatal("вход по подарку не открыл ограниченный путь")
	}
	if len(fm.texts) != before {
		t.Fatalf("вход по подарку послал админу заявку:\n%s", fm.joined())
	}
	assertGiftUntouched(t, fs, other)
	if strings.Contains(logs.String(), code) || strings.Contains(logs.String(), other) {
		t.Fatalf("код подарка попал в лог:\n%s", logs.String())
	}
}

// Прямой POST регистрации с недоступным подарком (истёкшим, отозванным или
// активированным) в закрытом режиме не открывает ограниченный путь, не шлёт
// письмо, не выдаёт JWT и не проваливается в обычное приглашение.
func TestGiftWebEntry_InactiveGiftRegisterOverHTTP(t *testing.T) {
	a, fm, fs, mail, logs := giftWebScenarioApp(t)
	ctx := context.Background()
	base := startGiftWebServer(t, a, a.log)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	cases := []struct {
		code, email string
		mutate      func(code string)
	}{
		{
			code: "zestgiftexpiredhttp", email: "expired-http@example.com",
			mutate: func(code string) {
				fs.mu.Lock()
				fs.invites[code].ExpiresAt = past
				fs.mu.Unlock()
			},
		},
		{
			code: "zestgiftrevokedhttp", email: "revoked-http@example.com",
			mutate: func(code string) { _, _ = fs.RevokeGift(ctx, code) },
		},
		{
			code: "zestgiftclaimedhttp", email: "claimed-http@example.com",
			mutate: func(code string) {
				fs.mu.Lock()
				fs.invites[code].GiftState = model.GiftStateActivated
				fs.invites[code].GiftRecipient = 1000000998
				fs.invites[code].GiftActivatedAt = time.Now().UTC().Format(time.RFC3339)
				fs.mu.Unlock()
			},
		},
	}
	for _, c := range cases {
		createGift(t, fs, c.code, deadline, nil)
		c.mutate(c.code)
		before, _ := fs.GetInvite(ctx, c.code)
		adminBefore := len(fm.texts)
		status, resp := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/auth/register", "",
			fmt.Sprintf(`{"email":%q,"password":"password1","start":"inv_%s"}`, c.email, c.code), http.StatusUnauthorized)
		if status != http.StatusUnauthorized || resp["token"] != nil {
			t.Fatalf("%s: прямой POST регистрации выдал пропуск: код %d ответ %v", c.code, status, resp)
		}
		after, _ := fs.GetInvite(ctx, c.code)
		if before == nil || after == nil || *before != *after {
			t.Fatalf("%s: недоступный подарок изменился: было %+v, стало %+v", c.code, before, after)
		}
		if _, n, _ := fs.InviteUses(ctx, c.code, 0, 0); n != 0 {
			t.Fatalf("%s: записан приход по подарку: %d", c.code, n)
		}
		if len(fm.texts) != adminBefore {
			t.Fatalf("%s: отправлена заявка админу:\n%s", c.code, fm.joined())
		}
		if wu, _ := fs.GetWebUserByEmail(ctx, c.email); wu != nil {
			t.Fatalf("%s: недоступный подарок завёл аккаунт: %+v", c.code, wu)
		}
		if strings.Contains(logs.String(), c.code) {
			t.Fatalf("%s: код подарка попал в лог:\n%s", c.code, logs.String())
		}
	}
	a.waitMail()
	if len(mail.Messages()) != 0 {
		t.Fatalf("по недоступным подаркам ушли письма: %d", len(mail.Messages()))
	}
}

func startGiftWebServer(t *testing.T, a *App, log *slog.Logger) string {
	t.Helper()
	t.Setenv("ALLOW_PLAIN_HTTP", "1")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	srv := web.New(addr, a, log)
	srv.SetMiniApp(a)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = srv.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	base := "http://" + addr
	until := time.Now().Add(3 * time.Second)
	for {
		resp, err := http.Get(base + "/api/cabinet/config")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base
			}
		}
		if time.Now().After(until) {
			t.Fatalf("веб-сервер не поднялся: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func giftHTTPJSON(t *testing.T, method, url, token, body string, want int) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if want > 0 && resp.StatusCode != want {
		t.Fatalf("%s %s: код %d, ждали %d, тело %s", method, url, resp.StatusCode, want, raw)
	}
	return resp.StatusCode, out
}

// Сценарная проверка прямого HTTP-запроса: регистрация по подарку через
// кабинет не открывает полный кабинет, активация с неподтверждённой почтой
// отвергается сервером, а после подтверждения почты возвращается к подарку.
func TestGiftWebEntry_ActivationHTTPRequiresVerifiedEmail(t *testing.T) {
	a, _, fs, mail, logs := giftWebScenarioApp(t)
	deadline := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC)
	const code = "zestgifthttp"
	createGift(t, fs, code, deadline, nil)
	base := startGiftWebServer(t, a, a.log)

	status, reg := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/auth/register", "",
		fmt.Sprintf(`{"email":"http@example.com","password":"password1","start":"inv_%s"}`, code), http.StatusOK)
	_ = status
	token, _ := reg["token"].(string)
	if token == "" {
		t.Fatalf("регистрация по подарку через HTTP не дала пропуск: %v", reg)
	}
	a.waitMail()

	// Полный кабинет до активации закрыт.
	codeMe, me := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/me", token, "", http.StatusForbidden)
	if codeMe != http.StatusForbidden || me["access_denied"] != true {
		t.Fatalf("полный кабинет открыт без Доступа: %v", me)
	}
	// Статус и повтор письма доступны.
	_, acct := giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/account", token, "", http.StatusOK)
	if acct["email"] != "http@example.com" || acct["email_verified"] != false {
		t.Fatalf("состояние аккаунта до подтверждения: %v", acct)
	}

	// Прямой запрос активации с неподтверждённой почтой отвергнут, подарок цел.
	status, actErr := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/gift/activate", token,
		fmt.Sprintf(`{"code":"%s"}`, code), http.StatusForbidden)
	if status != http.StatusForbidden || !strings.Contains(fmt.Sprint(actErr["error"]), "почт") {
		t.Fatalf("активация без подтверждения почты: код %d ответ %v", status, actErr)
	}
	assertGiftUntouched(t, fs, code)

	// Подтверждение почты по ссылке из письма и возврат к подарку.
	tok := verifyTokenFromMail(t, latestMailFor(t, mail, "http@example.com"))
	giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/email/verify", "",
		fmt.Sprintf(`{"token":"%s"}`, tok), http.StatusOK)
	_, acct = giftHTTPJSON(t, http.MethodGet, base+"/api/cabinet/account", token, "", http.StatusOK)
	if acct["email_verified"] != true {
		t.Fatalf("почта не подтвердилась: %v", acct)
	}
	_, act := giftHTTPJSON(t, http.MethodPost, base+"/api/cabinet/gift/activate", token,
		fmt.Sprintf(`{"code":"%s"}`, code), http.StatusOK)
	if act["state"] != model.GiftStatusAvailable || act["verified"] != true || act["outcome"] != GiftCheckRetry {
		t.Fatalf("активация после подтверждения почты: %v", act)
	}
	assertGiftUntouched(t, fs, code)
	// Обычные разделы кабинета по-прежнему закрыты до активации.
	_, plans := giftHTTPJSON(t, http.MethodGet, base+"/api/miniapp/plans", token, "", http.StatusForbidden)
	if plans["access_denied"] != true {
		t.Fatalf("витрина открыта без активации: %v", plans)
	}

	text := logs.String()
	if strings.Contains(text, code) {
		t.Fatalf("код подарка попал в лог:\n%s", text)
	}
}

// syncLog — потокобезопасный журнал теста: фоновые письма и HTTP-запросы
// пишут в него одновременно с проверками.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
