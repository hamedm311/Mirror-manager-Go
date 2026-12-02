package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// mailer sends one e-mail to all recipients over SMTP with STARTTLS.
type mailer struct {
	host     string
	port     int
	user     string
	password string
	from     string
	to       []string
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	tls      *tls.Config
	now      func() time.Time
}

func newSMTP(c config.SMTPConfig, o Options) (Channel, error) {
	m := &mailer{host: c.Host, port: c.Port, user: c.Username, from: c.From, to: c.To, dial: o.SMTPDial, tls: o.SMTPTLS, now: o.Now}
	if m.port == 0 {
		m.port = config.DefaultSMTPPort
	}
	for _, a := range append([]string{c.From}, c.To...) {
		if strings.ContainsAny(a, "\r\n<>,") || !strings.Contains(a, "@") {
			return nil, fmt.Errorf("bad address %q", a)
		}
	}
	if len(c.To) == 0 {
		return nil, errors.New("no recipients")
	}
	if c.PasswordFile != "" {
		pw, err := ReadSecret(c.PasswordFile)
		if err != nil {
			return nil, err
		}
		m.password = pw
	}
	if m.user != "" && m.password == "" {
		return nil, errors.New("username set without password_file")
	}
	if m.dial == nil {
		var d net.Dialer
		m.dial = d.DialContext
	}
	if m.now == nil {
		m.now = time.Now
	}
	return m, nil
}

func (m *mailer) Name() string { return "smtp" }

// Send delivers the message. The connection is upgraded with STARTTLS
// before anything else is sent; a server that does not offer it is refused.
func (m *mailer) Send(ctx context.Context, msg Message) error {
	addr := net.JoinHostPort(m.host, strconv.Itoa(m.port))
	conn, err := m.dial(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp: dial %s: %w", addr, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	c, err := smtp.NewClient(conn, m.host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp: %w", err)
	}
	defer c.Close()
	if err := c.Hello("localhost"); err != nil {
		return fmt.Errorf("smtp: hello: %w", err)
	}
	if ok, _ := c.Extension("STARTTLS"); !ok {
		return errors.New("smtp: server does not offer STARTTLS; refusing to send in clear text")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if m.tls != nil {
		tc = m.tls.Clone()
	}
	tc.ServerName = m.host
	if err := c.StartTLS(tc); err != nil {
		return fmt.Errorf("smtp: starttls: %w", err)
	}
	if m.user != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("smtp: server does not offer AUTH")
		}
		if err := c.Auth(smtp.PlainAuth("", m.user, m.password, m.host)); err != nil {
			return fmt.Errorf("smtp: auth: %w", err)
		}
	}
	if err := c.Mail(m.from); err != nil {
		return fmt.Errorf("smtp: MAIL FROM: %w", err)
	}
	for _, to := range m.to {
		if err := c.Rcpt(to); err != nil {
			return fmt.Errorf("smtp: RCPT TO %s: %w", to, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp: DATA: %w", err)
	}
	if _, err := w.Write(m.compose(msg)); err != nil {
		return fmt.Errorf("smtp: write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp: end of data: %w", err)
	}
	return c.Quit()
}

// compose builds an RFC 5322 message: UTF-8 subject (RFC 2047) and a
// base64 text/plain body, so Persian text and long lines are safe.
func (m *mailer) compose(msg Message) []byte {
	var b bytes.Buffer
	var id [12]byte
	_, _ = rand.Read(id[:])
	domain := m.from[strings.LastIndexByte(m.from, '@')+1:]
	hdr := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	hdr("From", m.from)
	hdr("To", strings.Join(m.to, ", "))
	hdr("Subject", mime.BEncoding.Encode("utf-8", oneLine(msg.Title)))
	hdr("Date", m.now().Format(time.RFC1123Z))
	hdr("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+domain+">")
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=utf-8")
	hdr("Content-Transfer-Encoding", "base64")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(msg.Body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.Bytes()
}
