package main

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/mail"
)

func crlf(lines ...string) []byte { return []byte(strings.Join(lines, "\r\n")) }

func mustParse(t *testing.T, raw []byte) *parsedMail {
	t.Helper()
	m, err := parseMail(raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestHTMLToText(t *testing.T) {
	equal(t, "text", htmlToText(`<head><style>x{}</style></head><h1>عنوان</h1><p>A &amp; B <a href="https://example.com/a">open</a></p><ul><li>one<li>two</ul>`),
		"عنوان\n\nA & B open (https://example.com/a)\n\n- one\n- two")
	equal(t, "unclosed head", htmlToText(`<head><title>x</title><body>hello`), "hello")
}

func TestStripPadding(t *testing.T) {
	equal(t, "padding", strings.Join(strings.Fields(stripPadding("a"+strings.Repeat("\u034f\u200c ", 50)+"b")), " "), "a b")
	equal(t, "Persian", stripPadding("می\u200cخواهم"), "می\u200cخواهم")
}

func TestHostileHTMLIsFast(t *testing.T) {
	start := time.Now()
	for _, s := range []string{strings.Repeat("<div>", 200_000), strings.Repeat("<", 300_000), strings.Repeat(`<a href="https://x">`, 100_000) + strings.Repeat("</a>", 100_000)} {
		if !strings.HasSuffix(htmlToText(s+"<p>end"), "end") {
			t.Error("lost the text")
		}
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestParseAlternativeInsideMixed(t *testing.T) {
	m := mustParse(t, crlf("Subject: =?windows-1256?B?48fk5e0=?=", "Content-Type: multipart/mixed; boundary=A", "",
		"--A", "Content-Type: multipart/alternative; boundary=B", "",
		"--B", "Content-Type: text/plain", "", "plain", "--B", "Content-Type: text/html", "", "<p>rich</p>", "--B--",
		"--A", "Content-Type: text/plain", "", "list footer",
		"--A", "Content-Type: application/pdf; name=\"=?UTF-8?B?2YXZhNmBLnBkZg==?=\"", "Content-Disposition: attachment", "Content-Transfer-Encoding: base64", "", "AAEC", "--A--", ""))
	equal(t, "body", m.body, "plain\n\nlist footer")
	equal(t, "attachments", len(m.attachments), 1)
	equal(t, "name", m.attachments[0].name, "ملف.pdf")
	equal(t, "size", len(m.attachments[0].data), 3)
}

func TestEmptyPlainFallsBackToHTML(t *testing.T) {
	m := mustParse(t, crlf("Content-Type: multipart/alternative; boundary=B", "", "--B", "Content-Type: text/plain", "", " ", "--B", "Content-Type: text/html", "", "<p>rich</p>", "--B--", ""))
	equal(t, "body", m.body, "rich")
}

func TestBounceAndGenericAttachmentType(t *testing.T) {
	m := mustParse(t, crlf("Content-Type: multipart/report; boundary=A", "", "--A", "Content-Type: text/plain", "", "It bounced", "--A", "Content-Type: message/delivery-status", "", "Status: 5.1.1",
		"--A", "Content-Type: application/octet-stream; name=Invoice.PDF", "Content-Disposition: attachment", "", "x", "--A--", ""))
	equal(t, "body", m.body, "It bounced\n\nStatus: 5.1.1")
	equal(t, "type", m.attachments[0].mediaType, "application/pdf")
	equal(t, "repeated name", showAddr("A@example.com", "a@example.com"), "a@example.com")
}

func TestBrokenMailStillReads(t *testing.T) {
	m := mustParse(t, crlf("Subject: ok", "this line is not a header", "From: a@example.com", "", "still here"))
	equal(t, "subject", m.subject(), "ok")
	equal(t, "body", m.body, "still here")
	m = mustParse(t, append(crlf("Content-Type: text/plain", "", ""), 0xD3, 0xE1, 0xC7, 0xE3))
	if m.body == "" {
		t.Error("undeclared charset lost the body")
	}
}

func TestBuildCannotInjectHeaders(t *testing.T) {
	o := outgoing{To: []string{"q@example.com"}, Bcc: []string{"h@example.com"}, Subject: "hi\r\nX-Evil: 1", Body: "سلام\nx", messageID: "1@example.com", date: time.Now()}
	raw, err := o.build(mail.Address{Name: "Me\r\nX-Evil: 2", Address: "me@example.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(strings.ToLower(string(raw)), "\r\n\r\n")
	if strings.Contains(head, "\r\nx-evil") || strings.Contains(head, "\r\nbcc") {
		t.Errorf("unexpected header:\n%s", head)
	}
	equal(t, "round trip", mustParse(t, raw).body, "سلام\nx")
	for _, bad := range []string{"a@example.com\r\nBcc: x@example.com", "a", "Name <a@example.com>", "a@example.com, b@example.com"} {
		if _, err := parseAddresses([]string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPasswordHash(t *testing.T) {
	// Made by the earlier Node.js version, so existing installs keep working.
	const old = "igkn90zWdGy-IrCB8Djf7Q.wnNEXpXB3PFBnaCNm8Gs0XqmYqcbce1tC9hycekklm4"
	equal(t, "old hash", verifyPassword("correct horse battery", old), true)
	equal(t, "wrong password", verifyPassword("nope", old), false)
	equal(t, "damaged hash", verifyPassword("", "."), false)
	h, err := hashPassword("سلام عليكم")
	if err != nil || !verifyPassword("سلام عليكم", h) {
		t.Error("round trip failed")
	}
}

func TestServerURL(t *testing.T) {
	for in, want := range map[string]string{"https://Mail.example.com/": "https://mail.example.com", "http://x.com": "", "https://x.com/mcp": "", "x.com": "", "https://x.com?a": ""} {
		got, _ := serverURL(in)
		equal(t, in, got, want)
	}
}
