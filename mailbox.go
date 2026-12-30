package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/mail"
)

const (
	idleClose  = 2 * time.Minute
	opTimeout  = 60 * time.Second
	maxMessage = 40 << 20
)

// userError is safe to show to Claude; anything else is logged only.
type userError string

func (e userError) Error() string { return string(e) }

var errAuth = userError("iCloud rejected the sign-in. The app-specific password is wrong or revoked; run icloud-mcp setup on the server again.")

// mailbox serializes work over one IMAP connection, opened when needed and closed when idle.
type mailbox struct {
	cfg      config
	mu       sync.Mutex
	conn     *imapclient.Client
	lastUsed time.Time
	idle     *time.Timer
}

func newMailbox(cfg config) *mailbox { return &mailbox{cfg: cfg} }

func (e endpoint) addr() string { return net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) }

func (e endpoint) tls() *tls.Config {
	return &tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: e.InsecureTest}
}

func (m *mailbox) dial() (*imapclient.Client, error) {
	c, err := imapclient.DialTLS(m.cfg.IMAP.addr(), &imapclient.Options{
		TLSConfig: m.cfg.IMAP.tls(), WordDecoder: wordDecoder, Dialer: &net.Dialer{Timeout: 15 * time.Second},
	})
	if err != nil {
		return nil, userError("Could not connect to iCloud Mail: " + err.Error())
	}
	defer m.watch(c, 30*time.Second)()
	if err := c.Login(m.cfg.IMAPUser, m.cfg.AppPassword).Wait(); err != nil {
		c.Close()
		if ie := (*imap.Error)(nil); errors.As(err, &ie) && ie.Type == imap.StatusResponseTypeNo {
			return nil, errAuth
		}
		return nil, userError("Could not connect to iCloud Mail: " + err.Error())
	}
	return c, nil
}

// watch closes a connection that stops answering, which unblocks the caller.
func (m *mailbox) watch(c *imapclient.Client, d time.Duration) (stop func()) {
	t := time.AfterFunc(d, func() { c.Close() })
	return func() { t.Stop() }
}

func (m *mailbox) dropLocked() {
	if m.conn != nil {
		m.conn.Close()
		m.conn = nil
	}
}

func (m *mailbox) use(fn func(*imapclient.Client) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idle != nil {
		m.idle.Stop()
	}
	if m.conn != nil {
		alive := true
		select {
		case <-m.conn.Closed():
			alive = false
		default:
			if time.Since(m.lastUsed) > 20*time.Second {
				stop := m.watch(m.conn, 5*time.Second)
				alive = m.conn.Noop().Wait() == nil
				stop()
			}
		}
		if !alive {
			m.dropLocked()
		}
	}
	if m.conn == nil {
		c, err := m.dial()
		if err != nil {
			return err
		}
		m.conn = c
	}
	c := m.conn
	stop := m.watch(c, opTimeout)
	err := fn(c)
	stop()
	m.lastUsed = time.Now()
	select {
	case <-c.Closed():
		m.conn = nil
	default:
	}
	m.idle = time.AfterFunc(idleClose, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.conn != nil && time.Since(m.lastUsed) >= idleClose {
			stop := m.watch(m.conn, 5*time.Second)
			m.conn.Logout().Wait()
			stop()
			m.dropLocked()
		}
	})
	return err
}

func (m *mailbox) inFolder(folder string, readOnly bool, fn func(*imapclient.Client, uint32) error) error {
	return m.use(func(c *imapclient.Client) error {
		s, err := c.Select(folder, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
		if err != nil {
			return userError(fmt.Sprintf("Could not open folder %q: %v", folder, err))
		}
		return fn(c, s.UIDValidity)
	})
}

// parseIDs reads "validity-uid" ids, so a stale id can never hit a different message.
func parseIDs(ids []string, validity uint32) (imap.UIDSet, error) {
	var set imap.UIDSet
	for _, id := range ids {
		v, u, _ := strings.Cut(id, "-")
		uid, err := strconv.ParseUint(u, 10, 32)
		if err != nil || uid == 0 || v != strconv.FormatUint(uint64(validity), 10) {
			return nil, userError(fmt.Sprintf("Id %s is stale or belongs to another folder. Search again.", id))
		}
		set.AddNum(imap.UID(uid))
	}
	return set, nil
}

func listFolders(c *imapclient.Client) ([]*imap.ListData, error) {
	return c.List("", "*", nil).Collect()
}

var folderNames = map[imap.MailboxAttr][]string{
	imap.MailboxAttrDrafts: {"Drafts"}, imap.MailboxAttrSent: {"Sent Messages", "Sent"}, imap.MailboxAttrTrash: {"Deleted Messages", "Trash"},
	imap.MailboxAttrJunk: {"Junk"}, imap.MailboxAttrArchive: {"Archive"},
}

func role(l *imap.ListData) imap.MailboxAttr {
	if strings.EqualFold(l.Mailbox, "INBOX") {
		return `\Inbox`
	}
	for r := range folderNames {
		if slices.Contains(l.Attrs, r) {
			return r
		}
	}
	for r, names := range folderNames {
		if slices.Contains(names, l.Mailbox) {
			return r
		}
	}
	return ""
}

func special(c *imapclient.Client, want imap.MailboxAttr) (string, error) {
	list, err := listFolders(c)
	if err != nil {
		return "", err
	}
	fallback := ""
	for _, l := range list {
		if slices.Contains(l.Attrs, want) {
			return l.Mailbox, nil
		}
		if fallback == "" && role(l) == want {
			fallback = l.Mailbox
		}
	}
	if fallback == "" {
		return "", userError("Folder " + folderNames[want][0] + " was not found")
	}
	return fallback, nil
}

type folderInfo struct {
	Folder string           `json:"folder"`
	Role   imap.MailboxAttr `json:"role,omitempty"`
	Total  *uint32          `json:"total,omitempty"`
	Unread *uint32          `json:"unread,omitempty"`
}

func (m *mailbox) folders() (out []folderInfo, err error) {
	err = m.use(func(c *imapclient.Client) error {
		list, err := listFolders(c)
		if err != nil {
			return err
		}
		for _, l := range list {
			f := folderInfo{Folder: l.Mailbox, Role: role(l)}
			if !slices.Contains(l.Attrs, imap.MailboxAttrNoSelect) {
				if s, err := c.Status(l.Mailbox, &imap.StatusOptions{NumMessages: true, NumUnseen: true}).Wait(); err == nil {
					f.Total, f.Unread = s.NumMessages, s.NumUnseen
				}
			}
			out = append(out, f)
		}
		return nil
	})
	return
}

type searchQuery struct {
	Folder  string `json:"folder"`
	Text    string `json:"text"`
	From    string `json:"from"`
	To      string `json:"to"`
	Subject string `json:"subject"`
	Since   string `json:"since"`
	Before  string `json:"before"`
	Unread  *bool  `json:"unread"`
	Flagged *bool  `json:"flagged"`
	Limit   int    `json:"limit"`
	Offset  int    `json:"offset"`
}

type searchResult struct {
	Total      int       `json:"total"`
	NextOffset int       `json:"next_offset,omitempty"`
	Messages   []summary `json:"messages"`
}

type summary struct {
	ID          string   `json:"id"`
	Date        string   `json:"date,omitempty"`
	From        []string `json:"from,omitempty"`
	To          []string `json:"to,omitempty"`
	Subject     string   `json:"subject"`
	Unread      bool     `json:"unread"`
	Flagged     bool     `json:"flagged"`
	Attachments bool     `json:"attachments"`
}

func (q searchQuery) criteria() (*imap.SearchCriteria, error) {
	s := &imap.SearchCriteria{}
	if q.Text != "" {
		s.Text = []string{q.Text}
	}
	for _, h := range [][2]string{{"From", q.From}, {"To", q.To}, {"Subject", q.Subject}} {
		if h[1] != "" {
			s.Header = append(s.Header, imap.SearchCriteriaHeaderField{Key: h[0], Value: h[1]})
		}
	}
	for _, d := range []struct {
		in  string
		out *time.Time
	}{{q.Since, &s.Since}, {q.Before, &s.Before}} {
		if d.in == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", d.in)
		if err != nil {
			return nil, userError(d.in + " is not a valid date.")
		}
		*d.out = t
	}
	flag := func(on *bool, f imap.Flag) {
		if on == nil {
			return
		}
		if *on {
			s.Flag = append(s.Flag, f)
		} else {
			s.NotFlag = append(s.NotFlag, f)
		}
	}
	if q.Unread != nil {
		seen := !*q.Unread
		flag(&seen, imap.FlagSeen)
	}
	flag(q.Flagged, imap.FlagFlagged)
	return s, nil
}

func (m *mailbox) search(q searchQuery) (*searchResult, error) {
	criteria, err := q.criteria()
	if err != nil {
		return nil, err
	}
	res := &searchResult{Messages: []summary{}}
	err = m.inFolder(q.Folder, true, func(c *imapclient.Client, validity uint32) error {
		found, err := c.UIDSearch(criteria, nil).Wait()
		if ie := (*imap.Error)(nil); errors.As(err, &ie) {
			return userError("iCloud refused the search. Try simpler filters.")
		} else if err != nil {
			return err
		}
		uids := found.AllUIDs()
		slices.Sort(uids)
		slices.Reverse(uids)
		res.Total = len(uids)
		page := uids[min(q.Offset, len(uids)):min(q.Offset+q.Limit, len(uids))]
		if q.Offset+len(page) < len(uids) {
			res.NextOffset = q.Offset + len(page)
		}
		if len(page) == 0 {
			return nil
		}
		msgs, err := c.Fetch(imap.UIDSetNum(page...), &imap.FetchOptions{
			UID: true, Envelope: true, Flags: true, InternalDate: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		}).Collect()
		if err != nil {
			return err
		}
		slices.SortFunc(msgs, func(a, b *imapclient.FetchMessageBuffer) int { return int(b.UID) - int(a.UID) })
		for _, b := range msgs {
			s := summary{ID: fmt.Sprintf("%d-%d", validity, b.UID), Date: isoTime(b.InternalDate),
				Unread: !slices.Contains(b.Flags, imap.FlagSeen), Flagged: slices.Contains(b.Flags, imap.FlagFlagged), Attachments: hasAttachment(b.BodyStructure)}
			if e := b.Envelope; e != nil {
				s.Subject, s.From, s.To = e.Subject, envelopeAddrs(e.From), envelopeAddrs(e.To)
				if !e.Date.IsZero() {
					s.Date = isoTime(e.Date)
				}
			}
			res.Messages = append(res.Messages, s)
		}
		return nil
	})
	return res, err
}

func envelopeAddrs(l []imap.Address) (out []string) {
	for _, a := range l {
		if a.Mailbox != "" && a.Host != "" { // group markers have no host
			out = append(out, showAddr(a.Name, a.Addr()))
		}
	}
	return
}

func showAddr(name, addr string) string {
	if name == "" || strings.EqualFold(name, addr) {
		return addr
	}
	return name + " <" + addr + ">"
}

func hasAttachment(b imap.BodyStructure) (found bool) {
	if b == nil {
		return false
	}
	b.Walk(func(_ []int, part imap.BodyStructure) bool {
		d := part.Disposition()
		found = found || d != nil && strings.EqualFold(d.Value, "attachment")
		return !found
	})
	return
}

func (m *mailbox) fetch(folder, id string) (*parsedMail, error) {
	var raw []byte
	err := m.inFolder(folder, true, func(c *imapclient.Client, validity uint32) error {
		uid, err := parseIDs([]string{id}, validity)
		if err != nil {
			return err
		}
		info, err := c.Fetch(uid, &imap.FetchOptions{UID: true, RFC822Size: true}).Collect()
		if err != nil {
			return err
		}
		if len(info) == 0 {
			return userError("The message is no longer in this folder.")
		}
		if info[0].RFC822Size > maxMessage {
			return userError("The message is larger than the 40 MB limit.")
		}
		section := &imap.FetchItemBodySection{Peek: true}
		msgs, err := c.Fetch(uid, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		if err != nil {
			return err
		}
		if len(msgs) > 0 {
			raw = msgs[0].FindBodySection(section)
		}
		if raw == nil {
			return userError("The message could not be downloaded.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return parseMail(raw)
}

type attachmentInfo struct {
	Index  int    `json:"index"`
	Name   string `json:"name,omitempty"`
	Type   string `json:"type"`
	Bytes  int    `json:"bytes"`
	Inline bool   `json:"inline,omitempty"`
}

type fullMessage struct {
	ID          string           `json:"id"`
	Folder      string           `json:"folder"`
	Date        string           `json:"date,omitempty"`
	From        []string         `json:"from,omitempty"`
	ReplyTo     []string         `json:"reply_to,omitempty"`
	To          []string         `json:"to,omitempty"`
	Cc          []string         `json:"cc,omitempty"`
	Subject     string           `json:"subject"`
	Attachments []attachmentInfo `json:"attachments"`
	Body        string           `json:"body"`
	BodyLength  int              `json:"body_length"`
	NextStart   int              `json:"next_start,omitempty"`
}

func (m *mailbox) read(folder, id string, start, limit int) (*fullMessage, error) {
	p, err := m.fetch(folder, id)
	if err != nil {
		return nil, err
	}
	show := func(key string) (out []string) {
		for _, a := range p.addresses(key) {
			out = append(out, showAddr(a.Name, a.Address))
		}
		return
	}
	text := []rune(p.body)
	end := min(start+limit, len(text))
	msg := &fullMessage{ID: id, Folder: folder, Date: p.date(), From: show("From"), ReplyTo: show("Reply-To"), To: show("To"), Cc: show("Cc"),
		Subject: p.subject(), Attachments: []attachmentInfo{}, Body: string(text[min(start, len(text)):end]), BodyLength: len(text)}
	if end < len(text) {
		msg.NextStart = end
	}
	for i, a := range p.attachments {
		msg.Attachments = append(msg.Attachments, attachmentInfo{i, a.name, a.mediaType, len(a.data), a.inline})
	}
	return msg, nil
}

func (m *mailbox) attachment(folder, id string, index int) (*attachment, error) {
	p, err := m.fetch(folder, id)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(p.attachments) {
		return nil, userError("There is no attachment with that index.")
	}
	return &p.attachments[index], nil
}

func (m *mailbox) from() mail.Address {
	return mail.Address{Name: m.cfg.DisplayName, Address: m.cfg.Email}
}

func (m *mailbox) stamp(o *outgoing) {
	_, domain, _ := strings.Cut(m.cfg.Email, "@")
	o.messageID, o.date = strings.ToLower(randomToken()[:32])+"@"+domain, time.Now()
}

func appendTo(c *imapclient.Client, folder string, raw []byte, flags ...imap.Flag) error {
	a := c.Append(folder, int64(len(raw)), &imap.AppendOptions{Flags: flags})
	_, werr := a.Write(raw)
	cerr := a.Close()
	_, err := a.Wait()
	return errors.Join(err, werr, cerr)
}

func (m *mailbox) draft(o outgoing) (folder string, err error) {
	m.stamp(&o)
	raw, err := o.build(m.from(), true)
	if err != nil {
		return "", err
	}
	err = m.use(func(c *imapclient.Client) error {
		if folder, err = special(c, imap.MailboxAttrDrafts); err != nil {
			return err
		}
		if err := appendTo(c, folder, raw, imap.FlagDraft, imap.FlagSeen); err != nil {
			return userError("The draft could not be saved: " + err.Error())
		}
		return nil
	})
	return
}

type sendResult struct {
	To         []string `json:"to,omitempty"`
	Cc         []string `json:"cc,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Sent       bool     `json:"sent,omitempty"`
	SavedIn    string   `json:"saved_in,omitempty"`
	Accepted   []string `json:"accepted,omitempty"`
	Rejected   []string `json:"rejected,omitempty"`
	CopyInSent *bool    `json:"copy_in_sent,omitempty"`
}

func (m *mailbox) send(o outgoing) (*sendResult, error) {
	m.stamp(&o)
	raw, err := o.build(m.from(), false)
	if err != nil {
		return nil, err
	}
	own, err := o.build(m.from(), true)
	if err != nil {
		return nil, err
	}
	rcpt := slices.Concat(o.To, o.Cc, o.Bcc)
	if _, err := parseAddresses(rcpt); err != nil {
		return nil, err
	}
	res := &sendResult{}
	if res.Accepted, res.Rejected, err = m.smtpSend(rcpt, raw); err != nil {
		return nil, userError("The message was not sent: " + err.Error())
	}
	// The message is out: from here a failure must not look like a failed send.
	res.Sent = true
	saved := true
	err = m.use(func(c *imapclient.Client) error {
		folder, err := special(c, imap.MailboxAttrSent)
		if err != nil {
			return err
		}
		if _, err := c.Select(folder, nil).Wait(); err != nil {
			return err
		}
		dup, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: o.messageID}}}, nil).Wait()
		if err == nil && len(dup.AllUIDs()) > 0 {
			return nil
		}
		return appendTo(c, folder, own, imap.FlagSeen)
	})
	if err != nil {
		saved = false
		log.Printf("copy in Sent: %v", err)
	}
	res.CopyInSent = &saved
	return res, nil
}

func (m *mailbox) smtpDial() (*smtp.Client, error) {
	e := m.cfg.SMTP
	conn, err := net.DialTimeout("tcp", e.addr(), 15*time.Second)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(2 * time.Minute))
	if e.Secure {
		conn = tls.Client(conn, e.tls())
	}
	c, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if !e.Secure {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			c.Close()
			return nil, errors.New("the server does not offer STARTTLS")
		}
		if err := c.StartTLS(e.tls()); err != nil {
			c.Close()
			return nil, err
		}
	}
	if err := c.Auth(smtp.PlainAuth("", m.cfg.SMTPUser, m.cfg.AppPassword, e.Host)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (m *mailbox) smtpSend(rcpt []string, raw []byte) (accepted, rejected []string, err error) {
	c, err := m.smtpDial()
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	if err := c.Mail(m.cfg.Email); err != nil {
		return nil, nil, err
	}
	var refused error
	for _, r := range rcpt {
		if err := c.Rcpt(r); err != nil {
			rejected, refused = append(rejected, r), err
		} else {
			accepted = append(accepted, r)
		}
	}
	if len(accepted) == 0 {
		return nil, rejected, refused
	}
	w, err := c.Data()
	if err != nil {
		return nil, nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	c.Quit()
	return accepted, rejected, nil
}

func (m *mailbox) reply(folder, id string, all bool) (outgoing, error) {
	p, err := m.fetch(folder, id)
	if err != nil {
		return outgoing{}, err
	}
	me := set(strings.ToLower(m.cfg.Email), strings.ToLower(m.cfg.IMAPUser))
	pick := func(skip map[string]bool, lists ...[]*mail.Address) (out []string) {
		for _, a := range slices.Concat(lists...) {
			if s := strings.ToLower(a.Address); s != "" && !skip[s] && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return
	}
	back := p.addresses("Reply-To")
	if len(back) == 0 {
		back = p.addresses("From")
	}
	o := outgoing{To: pick(me, back)}
	if len(o.To) == 0 { // replying to one's own message
		o.To = pick(nil, back)
	}
	if len(o.To) == 0 {
		return o, userError("The message has no address to reply to.")
	}
	if all {
		skip := set(o.To...)
		for a := range me {
			skip[a] = true
		}
		o.Cc = pick(skip, p.addresses("To"), p.addresses("Cc"))
	}
	o.Subject = p.subject()
	if !strings.HasPrefix(strings.ToLower(o.Subject), "re:") {
		o.Subject = "Re: " + o.Subject
	}
	if o.InReplyTo, _ = p.header.MessageID(); o.InReplyTo != "" {
		refs, _ := p.header.MsgIDList("References")
		o.References = append(refs, o.InReplyTo)
	}
	return o, nil
}

func (m *mailbox) mark(folder string, ids []string, read, flagged *bool) error {
	return m.inFolder(folder, false, func(c *imapclient.Client, validity uint32) error {
		uids, err := parseIDs(ids, validity)
		if err != nil {
			return err
		}
		for _, f := range []struct {
			on   *bool
			flag imap.Flag
		}{{read, imap.FlagSeen}, {flagged, imap.FlagFlagged}} {
			if f.on == nil {
				continue
			}
			op := imap.StoreFlagsDel
			if *f.on {
				op = imap.StoreFlagsAdd
			}
			if err := c.Store(uids, &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{f.flag}}, nil).Close(); err != nil {
				return userError("The flag was not changed: " + err.Error())
			}
		}
		return nil
	})
}

func (m *mailbox) move(folder string, ids []string, dest string) error {
	return m.inFolder(folder, false, func(c *imapclient.Client, validity uint32) error {
		uids, err := parseIDs(ids, validity)
		if err != nil {
			return err
		}
		if err := safeMove(c, uids, dest); err != nil {
			return userError(fmt.Sprintf("Could not move to %q: %v", dest, err))
		}
		return nil
	})
}

// safeMove removes originals only after the copy is confirmed, and only these messages.
// The library's own fallback queues the delete without waiting for the copy, so it is used only when MOVE is native.
func safeMove(c *imapclient.Client, uids imap.UIDSet, dest string) error {
	if c.Caps().Has(imap.CapMove) {
		_, err := c.Move(uids, dest).Wait()
		return err
	}
	if !c.Caps().Has(imap.CapUIDPlus) {
		return errors.New("the server supports neither MOVE nor UIDPLUS")
	}
	if _, err := c.Copy(uids, dest).Wait(); err != nil {
		return err
	}
	if err := c.Store(uids, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		return err
	}
	return c.UIDExpunge(uids).Close()
}

func (m *mailbox) trash(folder string, ids []string) (dest string, err error) {
	err = m.use(func(c *imapclient.Client) error {
		dest, err = special(c, imap.MailboxAttrTrash)
		return err
	})
	if err != nil {
		return "", err
	}
	if dest == folder {
		return "", userError("These messages are already in the Trash.")
	}
	return dest, m.move(folder, ids, dest)
}

// check signs in to both servers once, for setup.
func (m *mailbox) check() error {
	c, err := m.dial()
	if err != nil {
		return err
	}
	c.Logout().Wait()
	c.Close()
	s, err := m.smtpDial()
	if err != nil {
		return userError("Mail can be read, but the outgoing server refused: " + err.Error())
	}
	return s.Quit()
}
