package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	htmlcharset "golang.org/x/net/html/charset"
)

var wordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

type attachment struct {
	name, mediaType string
	inline          bool
	data            []byte
}

type parsedMail struct {
	header      mail.Header
	body        string
	attachments []attachment
}

const maxDepth = 30

// parseMail is lenient on purpose: a strange message should still be readable.
func parseMail(raw []byte) (*parsedMail, error) {
	e, err := message.Read(bytes.NewReader(raw))
	if e == nil {
		// Usually one malformed header line. Drop such lines and try again.
		if e, err = message.Read(bytes.NewReader(repairHeader(raw))); e == nil {
			return nil, fmt.Errorf("unreadable message: %w", err)
		}
	}
	m := &parsedMail{header: mail.Header{Header: e.Header}}
	m.body = strings.TrimSpace(m.walk(e, 0))
	return m, nil
}

func repairHeader(raw []byte) []byte {
	var out bytes.Buffer
	keep := false
	for len(raw) > 0 {
		line, rest, _ := bytes.Cut(raw, []byte("\n"))
		if len(bytes.TrimSpace(line)) == 0 {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			name, _, ok := bytes.Cut(line, []byte(":"))
			keep = ok && len(name) > 0 && !bytes.ContainsAny(name, " \t")
		}
		if keep {
			out.Write(line)
			out.WriteByte('\n')
		}
		raw = rest
	}
	out.Write([]byte("\r\n"))
	_, body, ok := bytes.Cut(raw, []byte("\n"))
	if ok {
		out.Write(body)
	}
	return out.Bytes()
}

// walk returns the readable text of a part and collects attachments in order.
func (m *parsedMail) walk(e *message.Entity, depth int) string {
	mediaType, params, err := e.Header.ContentType()
	if err != nil || mediaType == "" {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(e.Header.Get("Content-Type"), ";")[0]))
		if !strings.Contains(mediaType, "/") {
			mediaType = "text/plain"
		}
	}
	if mr := e.MultipartReader(); mr != nil && depth < maxDepth {
		var texts []string
		for {
			p, err := mr.NextPart()
			if p == nil || (err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err)) {
				break
			}
			before := len(m.attachments)
			t := m.walk(p, depth+1)
			if mediaType == "multipart/alternative" {
				// The first readable version wins: plain text comes before HTML.
				if len(texts) > 0 && len(m.attachments) == before {
					continue
				}
			}
			if strings.TrimSpace(t) != "" && !(mediaType == "multipart/alternative" && len(texts) > 0) {
				texts = append(texts, strings.TrimSpace(t))
			}
		}
		return strings.Join(texts, "\n\n")
	}

	disposition, _, _ := e.Header.ContentDisposition()
	name, _ := (&mail.AttachmentHeader{Header: e.Header}).Filename()
	if name == "" {
		name = params["name"]
	}
	if decoded, err := wordDecoder.DecodeHeader(name); err == nil {
		name = decoded
	}
	data, _ := io.ReadAll(e.Body) // a truncated part still shows what arrived
	// A bounce explains itself in message/delivery-status, so show it as text.
	isText := mediaType == "text/plain" || mediaType == "text/html" || mediaType == "message/delivery-status"
	if mediaType == "application/octet-stream" {
		if t, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))); t != "" {
			mediaType = t
		}
	}
	if !isText || disposition == "attachment" || (name != "" && disposition != "inline") {
		m.attachments = append(m.attachments, attachment{name, mediaType, disposition == "inline" || e.Header.Get("Content-Id") != "" && disposition != "attachment", data})
		return ""
	}
	if !utf8.Valid(data) {
		// Undeclared or unknown charset: guess, as a mail app would.
		enc, _, _ := htmlcharset.DetermineEncoding(data, "")
		if d, err := enc.NewDecoder().Bytes(data); err == nil {
			data = d
		}
	}
	if mediaType == "text/html" {
		return htmlToText(string(data))
	}
	return stripPadding(strings.ReplaceAll(string(data), "\r\n", "\n"))
}

func (m *parsedMail) subject() string {
	s, err := m.header.Subject()
	if err != nil && s == "" {
		s = m.header.Get("Subject")
	}
	return s
}

func (m *parsedMail) addresses(key string) []*mail.Address {
	l, _ := m.header.AddressList(key)
	return l
}

func (m *parsedMail) date() string {
	d, err := m.header.Date()
	if err != nil {
		return ""
	}
	return isoTime(d)
}

func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

type outgoing struct {
	To, Cc, Bcc []string
	Subject     string
	Body        string
	InReplyTo   string
	References  []string
	messageID   string
	date        time.Time
}

func parseAddresses(in []string) ([]*mail.Address, error) {
	var out []*mail.Address
	for _, s := range in {
		a, err := mail.ParseAddress(s)
		if err != nil || a.Name != "" || !strings.Contains(a.Address, "@") || strings.ContainsAny(a.Address, "\r\n") {
			return nil, userError(fmt.Sprintf("%q is not a plain email address.", s))
		}
		out = append(out, a)
	}
	return out, nil
}

// oneLine keeps user text from ever becoming extra headers.
func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s))
}

// build renders the message. Bcc is written only for the user's own copies.
func (o *outgoing) build(from mail.Address, withBcc bool) ([]byte, error) {
	var h mail.Header
	from.Name = oneLine(from.Name)
	h.SetAddressList("From", []*mail.Address{&from})
	lists := []struct {
		key  string
		list []string
	}{{"To", o.To}, {"Cc", o.Cc}}
	if withBcc {
		lists = append(lists, struct {
			key  string
			list []string
		}{"Bcc", o.Bcc})
	}
	for _, l := range lists {
		addrs, err := parseAddresses(l.list)
		if err != nil {
			return nil, err
		}
		if len(addrs) > 0 {
			h.SetAddressList(l.key, addrs)
		}
	}
	h.SetSubject(oneLine(o.Subject))
	h.SetDate(o.date)
	h.SetMessageID(o.messageID)
	if o.InReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", []string{o.InReplyTo})
		h.SetMsgIDList("References", o.References)
	}
	h.Set("MIME-Version", "1.0")
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	var buf bytes.Buffer
	w, err := mail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	_, err = io.WriteString(w, strings.ReplaceAll(o.Body, "\r\n", "\n"))
	if err = errors.Join(err, w.Close()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
