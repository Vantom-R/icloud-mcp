package main

// End to end: a real Dovecot IMAP server, a fake SMTP server and Claude's sign-in, against the built program.
// Needs root, openssl and dovecot-imapd 2.3; skipped when they are missing.

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	me       = "me@icloud.com"
	appPass  = "app-pass"
	linkPass = "correct horse battery"
	callback = "https://claude.ai/api/mcp/auth_callback"
	base     = "http://localhost:18791"
	imapPort = 10993
	smtpPort = 10465
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type sentMail struct {
	rcpt []string
	raw  string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startDovecot(t *testing.T, dir string) tls.Certificate {
	at := func(f string) string { return filepath.Join(dir, f) }
	must(t, exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", at("key.pem"), "-out", at("cert.pem"), "-days", "2", "-subj", "/CN=localhost").Run())
	must(t, os.Chmod(dir, 0o755))
	must(t, os.Mkdir(at("mail"), 0o700))
	must(t, os.Chown(at("mail"), 65534, 65534))
	var boxes strings.Builder
	for _, b := range [][2]string{{"Drafts", "Drafts"}, {"Sent Messages", "Sent"}, {"Deleted Messages", "Trash"}, {"Archive", "Archive"}} {
		fmt.Fprintf(&boxes, "  mailbox \"%s\" {\n    auto = create\n    special_use = \\%s\n  }\n", b[0], b[1])
	}
	// Like iCloud, this server offers UIDPLUS but not MOVE.
	conf := fmt.Sprintf(`protocols = imap
listen = 127.0.0.1
base_dir = %[1]s/run
log_path = %[1]s/dovecot.log
ssl = required
ssl_cert = <%[1]s/cert.pem
ssl_key = <%[1]s/key.pem
mail_location = maildir:%[1]s/mail/%%u
first_valid_uid = 1
first_valid_gid = 1
imap_capability = IMAP4rev1 SASL-IR LOGIN-REFERRALS ID ENABLE IDLE UIDPLUS LIST-STATUS UNSELECT ESEARCH
passdb {
  driver = static
  args = password=%[2]s
}
userdb {
  driver = static
  args = uid=65534 gid=65534 home=%[1]s/mail/%%u
}
service imap-login {
  inet_listener imap {
    port = 0
  }
  inet_listener imaps {
    port = %[3]d
  }
}
namespace inbox {
  inbox = yes
%[4]s}
`, dir, appPass, imapPort, boxes.String())
	must(t, os.WriteFile(at("dovecot.conf"), []byte(conf), 0o644))
	must(t, exec.Command("dovecot", "-c", at("dovecot.conf")).Run())
	t.Cleanup(func() { exec.Command("doveadm", "-c", at("dovecot.conf"), "stop").Run() })
	cert, err := tls.LoadX509KeyPair(at("cert.pem"), at("key.pem"))
	must(t, err)
	return cert
}

func startSMTP(t *testing.T, cert tls.Certificate, sent chan<- sentMail) {
	l, err := tls.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", smtpPort), &tls.Config{Certificates: []tls.Certificate{cert}})
	must(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveSMTP(c, sent)
		}
	}()
}

func serveSMTP(c net.Conn, sent chan<- sentMail) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { io.WriteString(c, s+"\r\n") }
	say("220 test")
	var m sentMail
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		switch verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0]); {
		case verb == "EHLO":
			say("250-test\r\n250 AUTH PLAIN")
		case verb == "AUTH":
			if b, _ := base64.StdEncoding.DecodeString(line[strings.LastIndex(line, " ")+1:]); string(b) == "\x00"+me+"\x00"+appPass {
				say("235 ok")
			} else {
				say("535 no")
			}
		case strings.HasPrefix(line, "RCPT") && strings.Contains(line, "refused@"):
			say("550 no such user")
		case verb == "RCPT":
			m.rcpt = append(m.rcpt, line[strings.Index(line, "<")+1:strings.Index(line, ">")])
			say("250 ok")
		case verb == "DATA":
			say("354 go")
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
				m.raw += l
			}
			sent <- m
			m = sentMail{}
			say("250 ok")
		case verb == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func seedInbox(t *testing.T) {
	c, err := imapclient.DialTLS(fmt.Sprintf("127.0.0.1:%d", imapPort), &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	must(t, err)
	defer c.Close()
	must(t, c.Login(me, appPass).Wait())
	arabic := base64.StdEncoding.EncodeToString([]byte("<p>\xD3\xE1\xC7\xE3</p>"))
	must(t, appendTo(c, "INBOX", crlf("From: Ali <ali@example.com>", "To: "+me+", sara@example.org", "Subject: =?UTF-8?B?"+base64.StdEncoding.EncodeToString([]byte("مرحبا بك"))+"?=",
		"Message-ID: <a1@example.com>", "Date: Mon, 28 Dec 2026 10:00:00 +0000", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=B", "",
		"--B", "Content-Type: text/html; charset=windows-1256", "Content-Transfer-Encoding: base64", "", arabic,
		"--B", "Content-Type: text/plain; name=n.txt", "Content-Disposition: attachment; filename=n.txt", "", "hello file", "--B--", "")))
	for i := range 4 {
		must(t, appendTo(c, "INBOX", crlf(fmt.Sprintf("From: b%d@example.net", i), "To: "+me, fmt.Sprintf("Subject: note %d", i), fmt.Sprintf("Message-ID: <n%d@example.net>", i), "", fmt.Sprintf("body %d", i), "")))
	}
	must(t, c.Logout().Wait())
}

type harness struct {
	t      *testing.T
	http   *http.Client
	client string
	access string
}

func (h *harness) form(path string, kv ...string) *http.Response {
	h.t.Helper()
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	r, err := h.http.PostForm(base+path, v)
	must(h.t, err)
	return r
}

func (h *harness) register(uri string) (int, client) {
	r, err := h.http.Post(base+"/register", "application/json", strings.NewReader(`{"redirect_uris":["`+uri+`"],"client_name":"Claude","token_endpoint_auth_method":"none"}`))
	must(h.t, err)
	return r.StatusCode, decode[client](h.t, r)
}

func (h *harness) authorize(challenge string, kv ...string) *http.Response {
	v := url.Values{"client_id": {h.client}, "redirect_uri": {callback}, "response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {challenge}, "state": {"S"}, "resource": {base + "/mcp"}, "scope": {scope}}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	r, err := h.http.Get(base + "/authorize?" + v.Encode())
	must(h.t, err)
	return r
}

func bodyOf(t *testing.T, r *http.Response) string {
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	must(t, err)
	return string(b)
}

func decode[T any](t *testing.T, r *http.Response) (v T) {
	t.Helper()
	s := bodyOf(t, r)
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return
}

func (h *harness) rpc(method string, params any) map[string]any {
	h.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", base+"/mcp", bytes.NewReader(b))
	req.Host = "mail-mcp.example.com" // what a reverse proxy passes on
	req.Header.Set("Authorization", "Bearer "+h.access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	r, err := h.http.Do(req)
	must(h.t, err)
	res := decode[map[string]any](h.t, r)
	out, ok := res["result"].(map[string]any)
	if !ok {
		h.t.Fatalf("%s: %v", method, res)
	}
	return out
}

var fence = regexp.MustCompile(`(?s)<email-\w+>\n(.*)\n</email-`)

func (h *harness) call(name string, args map[string]any) (text string, failed bool) {
	h.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res := h.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	failed, _ = res["isError"].(bool)
	text = res["content"].([]any)[0].(map[string]any)["text"].(string)
	if m := fence.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	return
}

func ask[T any](h *harness, name string, args map[string]any) (v T) {
	h.t.Helper()
	s, failed := h.call(name, args)
	if failed {
		h.t.Fatalf("%s failed: %s", name, s)
	}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		h.t.Fatalf("%s: %v in %s", name, err, s)
	}
	return
}

type args = map[string]any

func TestEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("dovecot"); err != nil || os.Geteuid() != 0 {
		if os.Getenv("CI") != "" {
			t.Fatal("CI must run this as root with dovecot")
		}
		t.Skip("needs root and dovecot")
	}
	dir := t.TempDir()
	must(t, os.Chmod(filepath.Dir(dir), 0o755))
	at := func(f string) string { return filepath.Join(dir, f) }
	bin := at("icloud-mcp")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	cert := startDovecot(t, dir)
	sent := make(chan sentMail, 10)
	startSMTP(t, cert, sent)
	seedInbox(t)

	hash, err := hashPassword(linkPass)
	must(t, err)
	cfg := config{PublicURL: base, Port: 18791, Email: me, DisplayName: "Test", IMAPUser: me, SMTPUser: me, AppPassword: appPass, LoginHash: hash, AllowWrite: true,
		IMAP: endpoint{"127.0.0.1", imapPort, true, true}, SMTP: endpoint{"127.0.0.1", smtpPort, true, true}}
	b, _ := json.Marshal(cfg)
	must(t, os.WriteFile(at("config.json"), b, 0o600))
	must(t, os.Mkdir(at("state"), 0o700))
	logs := &syncBuffer{}
	srv := exec.Command(bin, "serve")
	srv.Env = append(os.Environ(), "ICLOUD_MCP_CONFIG="+at("config.json"), "STATE_DIRECTORY="+at("state"))
	srv.Stdout, srv.Stderr = logs, logs
	must(t, srv.Start())
	t.Cleanup(func() { srv.Process.Kill(); srv.Wait() })
	for range 50 {
		if strings.Contains(logs.String(), "listening") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	h := &harness{t: t, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	verifier := randomToken()
	var formID string
	step := func(name string, fn func(t *testing.T)) {
		if !t.Run(name, func(t *testing.T) { h.t = t; fn(t) }) {
			t.Fatalf("stopped at %q; log:\n%s", name, logs)
		}
	}

	step("discovery", func(t *testing.T) {
		r, err := h.http.Post(base+"/mcp", "", nil)
		must(t, err)
		equal(t, "status", r.StatusCode, 401)
		if !strings.Contains(r.Header.Get("WWW-Authenticate"), `resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`) {
			t.Error("no metadata pointer:", r.Header.Get("WWW-Authenticate"))
		}
		r, err = h.http.Get(base + "/.well-known/oauth-protected-resource/mcp")
		must(t, err)
		equal(t, "resource", decode[map[string]any](t, r)["resource"].(string), base+"/mcp")
	})

	step("only the Claude callback can register", func(t *testing.T) {
		for _, bad := range []string{"https://evil.example/cb", "http://localhost:3000/cb"} {
			status, _ := h.register(bad)
			equal(t, bad, status, 400)
		}
		status, c := h.register(callback)
		equal(t, "status", status, 201)
		h.client = c.ID
	})

	step("sign-in page", func(t *testing.T) {
		equal(t, "foreign redirect", h.authorize(sha(verifier), "redirect_uri", "https://evil.example").StatusCode, 400)
		for want, kv := range map[string][]string{"invalid_target": {"resource", "https://other.example/"}, "invalid_request": {"code_challenge_method", "plain"}} {
			if l := h.authorize(sha(verifier), kv...).Header.Get("Location"); !strings.HasPrefix(l, callback) || !strings.Contains(l, "error="+want) {
				t.Errorf("%s: %s", want, l)
			}
		}
		page := bodyOf(t, h.authorize(sha(verifier)))
		if !strings.Contains(page, "claude.ai") || !strings.Contains(page, `<label for="p">`) {
			t.Error(page)
		}
		formID = regexp.MustCompile(`name="id" value="([^"]+)`).FindStringSubmatch(page)[1]
	})

	step("password, PKCE, single-use codes and refresh", func(t *testing.T) {
		wrong := h.form("/login", "id", formID, "password", "nope")
		equal(t, "wrong password", wrong.StatusCode, 401)
		if !strings.Contains(bodyOf(t, wrong), `role="alert"`) {
			t.Error("the error is not announced")
		}
		back, err := url.Parse(h.form("/login", "id", formID, "password", linkPass).Header.Get("Location"))
		must(t, err)
		equal(t, "state", back.Query().Get("state"), "S")
		equal(t, "form reuse", h.form("/login", "id", formID, "password", linkPass).StatusCode, 400)
		token := func(kv ...string) *http.Response { return h.form("/token", append(kv, "client_id", h.client)...) }
		grant := []string{"grant_type", "authorization_code", "code", back.Query().Get("code"), "redirect_uri", callback}
		equal(t, "wrong verifier", token(append(grant, "code_verifier", strings.Repeat("x", 43))...).StatusCode, 400)
		good := append(grant, "code_verifier", verifier, "resource", base+"/mcp")
		first := decode[map[string]any](t, token(good...))
		equal(t, "code reuse", token(good...).StatusCode, 400)
		next := decode[map[string]any](t, token("grant_type", "refresh_token", "refresh_token", first["refresh_token"].(string)))
		equal(t, "bad refresh", decode[map[string]string](t, token("grant_type", "refresh_token", "refresh_token", "bad"))["error"], "invalid_grant")
		h.access = next["refresh_token"].(string)
		req, _ := http.NewRequest("POST", base+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+h.access)
		r, err := h.http.Do(req)
		must(t, err)
		equal(t, "refresh token used as access token", r.StatusCode, 401)
		h.access = next["access_token"].(string)
	})

	search := func(a args) searchResult { h.t.Helper(); return ask[searchResult](h, "search_emails", a) }

	step("reading", func(t *testing.T) {
		init := h.rpc("initialize", args{"protocolVersion": "2025-11-25", "capabilities": args{}, "clientInfo": args{"name": "t", "version": "1"}})
		equal(t, "name", init["serverInfo"].(map[string]any)["name"].(string), "icloud-mail")
		equal(t, "tools", len(h.rpc("tools/list", args{})["tools"].([]any)), 10)
		for _, f := range ask[[]folderInfo](h, "list_folders", nil) {
			if f.Folder == "INBOX" {
				equal(t, "inbox total", *f.Total, 5)
			}
		}
		page := search(args{"limit": 2})
		equal(t, "next", page.NextOffset, 2)
		equal(t, "newest first", page.Messages[0].Subject, "note 3")
		equal(t, "past the end", len(search(args{"offset": 99}).Messages), 0)
		equal(t, "no match", search(args{"from": "nobody"}).Total, 0)
		equal(t, "body search", search(args{"text": "body 2"}).Total, 1)
		equal(t, "date search", search(args{"since": "2020-01-01", "unread": true}).Total, 5)

		mail := search(args{"subject": "مرحبا"}).Messages[0]
		equal(t, "subject", mail.Subject, "مرحبا بك")
		equal(t, "has attachment", mail.Attachments, true)
		msg := ask[fullMessage](h, "read_email", args{"id": mail.ID})
		equal(t, "HTML-only windows-1256 body", msg.Body, "سلام")
		equal(t, "still unread", search(args{"subject": "مرحبا"}).Messages[0].Unread, true)
		if s, _ := h.call("get_attachment", args{"id": mail.ID, "index": 0}); s != "hello file" {
			t.Errorf("attachment: %q", s)
		}
		for _, a := range []args{{"id": "999-1"}, {"id": "x"}, {}} {
			if _, failed := h.call("read_email", a); !failed {
				t.Errorf("accepted %v", a)
			}
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { equal(t, "parallel", search(args{}).Total, 5) })
		}
		wg.Wait()
	})

	step("writing", func(t *testing.T) {
		mail := search(args{"subject": "مرحبا"}).Messages[0]
		reply := ask[sendResult](h, "reply_email", args{"id": mail.ID, "body": "وعليكم السلام", "reply_all": true})
		equal(t, "copy in Sent", *reply.CopyInSent, true)
		equal(t, "cc", strings.Join(reply.Cc, ","), "sara@example.org")
		if m := <-sent; !strings.Contains(m.raw, "In-Reply-To: <a1@example.com>") {
			t.Error(m.raw)
		}
		equal(t, "Sent folder", search(args{"folder": "Sent Messages"}).Total, 1)

		r := ask[sendResult](h, "send_email", args{"to": []string{"q@example.com", "refused@example.com"}, "bcc": []string{"h@example.com"}, "subject": "hi\r\nX-Evil: 1", "body": "x"})
		equal(t, "rejected", strings.Join(r.Rejected, ","), "refused@example.com")
		m := <-sent
		equal(t, "recipients", strings.Join(m.rcpt, ","), "q@example.com,h@example.com")
		if regexp.MustCompile(`(?im)^(bcc|x-evil):`).MatchString(m.raw) {
			t.Error("leaked or injected header:", m.raw)
		}
		if s, failed := h.call("send_email", args{"to": []string{"refused@example.com"}, "subject": "x", "body": "x"}); !failed || !strings.Contains(s, "not sent") {
			t.Error("refused mail reported as sent:", s)
		}

		equal(t, "draft", ask[sendResult](h, "create_draft", args{"to": []string{"q@example.com"}, "subject": "d", "body": "x"}).SavedIn, "Drafts")
		l := search(args{}).Messages
		n3, n2, n1 := l[0].ID, l[1].ID, l[2].ID
		ask[map[string]int](h, "mark_emails", args{"ids": []string{n3}, "read": true, "flagged": true})
		equal(t, "flagged", search(args{"flagged": true}).Messages[0].ID, n3)
		ask[map[string]any](h, "mark_emails", args{"ids": []string{n3}, "flagged": false})
		equal(t, "unflagged", search(args{"flagged": true}).Total, 0)

		// The dangerous case: when the copy fails, the original must survive.
		if _, failed := h.call("move_emails", args{"ids": []string{n1}, "destination": "Nope"}); !failed {
			t.Error("moved to a folder that does not exist")
		}
		equal(t, "nothing lost", search(args{}).Total, 5)
		ask[map[string]any](h, "move_emails", args{"ids": []string{n2}, "destination": "Archive"})
		equal(t, "archived", search(args{"folder": "Archive"}).Total, 1)
		equal(t, "trash", ask[map[string]any](h, "trash_emails", args{"ids": []string{n3}})["to"].(string), "Deleted Messages")
		equal(t, "in trash", search(args{"folder": "Deleted Messages"}).Total, 1)
		equal(t, "left in inbox", search(args{}).Total, 3)
	})

	step("secrets stay secret and guessing is limited", func(t *testing.T) {
		last := 0
		for range 9 {
			last = h.form("/login", "id", "x", "password", "x").StatusCode
		}
		equal(t, "limit", last, 429)
		info, err := os.Stat(at("state/oauth.json"))
		must(t, err)
		equal(t, "mode", info.Mode().Perm(), 0o600)
		state, _ := os.ReadFile(at("state/oauth.json"))
		if bytes.Contains(state, []byte(h.access)) {
			t.Error("raw token on disk")
		}
		for _, s := range []string{appPass, linkPass, "سلام", "note 3"} {
			if strings.Contains(logs.String(), s) {
				t.Errorf("log contains %q", s)
			}
		}
	})

	step("setup", func(t *testing.T) {
		must(t, os.WriteFile(at("setup.json"), []byte(fmt.Sprintf(`{"imap":{"host":"127.0.0.1","port":%d,"secure":true,"insecureTest":true},"smtp":{"host":"127.0.0.1","port":%d,"secure":true,"insecureTest":true}}`, imapPort, smtpPort)), 0o600))
		c := exec.Command(bin, "setup")
		c.Env = append(os.Environ(), "ICLOUD_MCP_TEST=1", "ICLOUD_MCP_CONFIG="+at("setup.json"))
		c.Stdin = strings.NewReader(strings.Join([]string{"http://x.com", "https://mail.example.com/", me, "Name", "wrong", me, "", appPass, "short", "long enough pass 1", "long enough pass 1", "n", ""}, "\n"))
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		got, err := loadConfig(at("setup.json"))
		must(t, err)
		equal(t, "url", got.PublicURL, "https://mail.example.com")
		equal(t, "name kept", got.DisplayName, "Name")
		equal(t, "read only", got.AllowWrite, false)
		equal(t, "password", verifyPassword("long enough pass 1", got.LoginHash), true)
		if bytes.Contains(out, []byte(appPass)) {
			t.Error("setup printed the password")
		}
	})
}
