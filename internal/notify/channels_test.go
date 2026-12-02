package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

const testToken = "123456789:AAEhBP0av18fakefakefakefakefakefake"

func secretFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte(content+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTelegram(t *testing.T) {
	type call struct {
		path string
		body map[string]any
	}
	var (
		mu    sync.Mutex
		calls []call
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		calls = append(calls, call{r.URL.Path, b})
		mu.Unlock()
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if b["chat_id"].(float64) == 13 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"ok":false,"description":"Forbidden: bot was blocked by the user"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer srv.Close()

	cfg := config.Notify{Telegram: &config.TelegramConfig{TokenFile: secretFile(t, testToken), ChatIDs: []int64{-1001, 13}}}
	n, err := New(cfg, Options{Store: openStore(t), Logger: quiet, TelegramBaseURL: srv.URL + "/", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	out, err := n.Notify(context.Background(), Event{Kind: MirrorStale, Subject: "debian", Name: "Debian"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Delivered["telegram:-1001"] != "ok" {
		t.Errorf("delivered = %v", out.Delivered)
	}
	if e := out.Delivered["telegram:13"]; !strings.Contains(e, "403") || !strings.Contains(e, "blocked") {
		t.Errorf("delivered = %v", out.Delivered)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0].path != "/bot"+testToken+"/sendMessage" {
		t.Fatalf("calls = %+v", calls)
	}
	if txt, _ := calls[0].body["text"].(string); !strings.Contains(txt, "«Debian»") {
		t.Errorf("text = %q", txt)
	}
}

func TestTelegramErrorsHideToken(t *testing.T) {
	ch := &telegram{client: &http.Client{Timeout: time.Second}, base: "http://127.0.0.1:1", token: testToken, chat: 1}
	err := ch.Send(context.Background(), Message{Body: "x"})
	if err == nil || strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "<token>") {
		t.Errorf("err = %v", err)
	}
}

// ---- fake SMTP server ----

type mailLog struct {
	mu       sync.Mutex
	tls      bool
	auth     string
	from     string
	rcpt     []string
	data     string
	commands []string
}

func testCert(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// fakeSMTP serves one session per connection. offerTLS=false simulates a
// server without STARTTLS.
func fakeSMTP(t *testing.T, cert tls.Certificate, offerTLS bool) (net.Listener, *mailLog) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	log := &mailLog{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSMTP(c, cert, offerTLS, log)
		}
	}()
	return ln, log
}

func serveSMTP(c net.Conn, cert tls.Certificate, offerTLS bool, log *mailLog) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	tp := textproto.NewConn(c)
	secure := false
	_ = tp.PrintfLine("220 mail.test ESMTP fake")
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		log.mu.Lock()
		log.commands = append(log.commands, line)
		log.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO", "HELO":
			lines := []string{"mail.test"}
			if offerTLS && !secure {
				lines = append(lines, "STARTTLS")
			}
			lines = append(lines, "AUTH PLAIN")
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				_ = tp.PrintfLine("250%s%s", sep, l)
			}
		case "STARTTLS":
			_ = tp.PrintfLine("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
			if err := tc.Handshake(); err != nil {
				return
			}
			c, secure = tc, true
			tp = textproto.NewConn(tc)
			log.mu.Lock()
			log.tls = true
			log.mu.Unlock()
		case "AUTH":
			parts := strings.Fields(line)
			if len(parts) == 3 {
				dec, _ := base64.StdEncoding.DecodeString(parts[2])
				log.mu.Lock()
				log.auth = string(dec)
				log.mu.Unlock()
			}
			_ = tp.PrintfLine("235 ok")
		case "MAIL":
			log.mu.Lock()
			log.from = line
			log.mu.Unlock()
			_ = tp.PrintfLine("250 ok")
		case "RCPT":
			log.mu.Lock()
			log.rcpt = append(log.rcpt, line)
			log.mu.Unlock()
			_ = tp.PrintfLine("250 ok")
		case "DATA":
			_ = tp.PrintfLine("354 go")
			b, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			log.mu.Lock()
			log.data = string(b)
			log.mu.Unlock()
			_ = tp.PrintfLine("250 queued")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("502 unknown")
		}
	}
}

func smtpNotifier(t *testing.T, ln net.Listener, pool *x509.CertPool) *Notifier {
	t.Helper()
	cfg := config.Notify{SMTP: &config.SMTPConfig{
		Host: "mail.test", Port: 587, Username: "mirrord", PasswordFile: secretFile(t, "pa55"),
		From: "mirrord@example.com", To: []string{"ops@example.com", "noc@example.com"},
	}}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "mail.test:587" {
			return nil, fmt.Errorf("unexpected addr %s", addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}
	n, err := New(cfg, Options{Store: openStore(t), Logger: quiet, SMTPDial: dial, SMTPTLS: &tls.Config{RootCAs: pool}})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSMTPStartTLS(t *testing.T) {
	cert, pool := testCert(t, "mail.test")
	ln, log := fakeSMTP(t, cert, true)
	n := smtpNotifier(t, ln, pool)
	out, err := n.Notify(context.Background(), Event{Kind: VolumeLow, Subject: "mnt2", Severity: Crit, Detail: "93% used"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Delivered["smtp"] != "ok" {
		t.Fatalf("delivered = %v", out.Delivered)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.tls || log.auth != "\x00mirrord\x00pa55" {
		t.Errorf("tls = %t auth = %q", log.tls, log.auth)
	}
	// Nothing but EHLO and STARTTLS before the upgrade.
	if len(log.commands) < 2 || !strings.HasPrefix(log.commands[0], "EHLO") || log.commands[1] != "STARTTLS" {
		t.Errorf("commands = %q", log.commands)
	}
	if log.from != "MAIL FROM:<mirrord@example.com>" || len(log.rcpt) != 2 {
		t.Errorf("from = %q rcpt = %q", log.from, log.rcpt)
	}
	msg, err := textproto.NewReader(bufio.NewReader(strings.NewReader(log.data))).ReadMIMEHeader()
	if err != nil {
		t.Fatal(err)
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(msg.Get("Subject"))
	if err != nil || !strings.Contains(subj, "mnt2") || !strings.HasPrefix(subj, "[mirrord]") {
		t.Errorf("subject = %q (%v)", subj, err)
	}
	_, rawBody, _ := strings.Cut(strings.ReplaceAll(log.data, "\r\n", "\n"), "\n\n") // ReadDotBytes normalises CRLF
	body, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(rawBody, "\n", ""))
	if err != nil || !strings.Contains(string(body), "93% used") || !strings.Contains(string(body), "«mnt2»") {
		t.Errorf("body = %q (%v)", body, err)
	}
}

func TestSMTPRefusesWithoutStartTLS(t *testing.T) {
	cert, pool := testCert(t, "mail.test")
	ln, log := fakeSMTP(t, cert, false)
	n := smtpNotifier(t, ln, pool)
	out, err := n.Notify(context.Background(), Event{Kind: RunFailed, Subject: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if e := out.Delivered["smtp"]; !strings.Contains(e, "STARTTLS") {
		t.Errorf("delivered = %v", out.Delivered)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.auth != "" || log.from != "" || log.data != "" {
		t.Errorf("data sent in clear: %+v", log)
	}
}

func TestSMTPBadCertificate(t *testing.T) {
	cert, _ := testCert(t, "mail.test")
	_, otherPool := testCert(t, "mail.test")
	ln, log := fakeSMTP(t, cert, true)
	n := smtpNotifier(t, ln, otherPool)
	out, err := n.Notify(context.Background(), Event{Kind: RunFailed, Subject: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if e := out.Delivered["smtp"]; !strings.Contains(e, "starttls") {
		t.Errorf("delivered = %v", out.Delivered)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.auth != "" {
		t.Error("credentials sent despite a bad certificate")
	}
}
