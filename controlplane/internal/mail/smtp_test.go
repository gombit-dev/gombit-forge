package mail

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gombit-dev/gombit/auth"
)

const (
	hangUp = "hang up" // close the connection
	silent = "silent"  // don't answer
)

// received is one transaction a fakeServer accepted.
type received struct {
	from, to string
	auth     string
	data     string
}

// fakeServer is a minimal SMTP server on loopback: enough of RFC 5321 for
// net/smtp (EHLO with AUTH, MAIL, RCPT, DATA, QUIT), recording what it got.
// replies replaces its answer to RCPT, to the message (DATA) or to QUIT; the last
// can also be hangUp or silent.
func fakeServer(t *testing.T, replies map[string]string) (addr string, got <-chan received) {
	t.Helper()
	reply := func(verb, usual string) string {
		if r, ok := replies[verb]; ok {
			return r
		}
		return usual
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	ch := make(chan received, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		tp := textproto.NewConn(conn)
		var r received
		_ = tp.PrintfLine("220 fake ESMTP")
		for {
			line, err := tp.ReadLine()
			if err != nil {
				return
			}
			verb := strings.ToUpper(strings.Fields(line + " x")[0])
			switch verb {
			case "EHLO", "HELO":
				_ = tp.PrintfLine("250-fake")
				_ = tp.PrintfLine("250 AUTH PLAIN")
			case "AUTH":
				r.auth = line
				_ = tp.PrintfLine("235 ok")
			case "MAIL":
				r.from = line
				_ = tp.PrintfLine("250 ok")
			case "RCPT":
				r.to = line
				_ = tp.PrintfLine("%s", reply("RCPT", "250 ok"))
			case "DATA":
				_ = tp.PrintfLine("354 go ahead")
				data, err := io.ReadAll(tp.DotReader())
				if err != nil {
					return
				}
				r.data = string(data)
				_ = tp.PrintfLine("%s", reply("DATA", "250 queued"))
			case "QUIT":
				ch <- r
				switch answer := reply("QUIT", "221 bye"); answer {
				case silent:
					_, _ = tp.ReadLine() // until the client gives up
				case hangUp:
				default:
					_ = tp.PrintfLine("%s", answer)
				}
				return
			default:
				_ = tp.PrintfLine("250 ok")
			}
		}
	}()
	return l.Addr().String(), ch
}

func resetMessage() auth.Message {
	return auth.Message{
		Kind:    auth.MessageResetPassword,
		To:      "ada@example.com",
		Subject: "Réinitialiser your password",
		Text:    "Open this link to reset your password:\nhttps://forge.example/reset?token=abc\n",
		Token:   "abc",
	}
}

func TestSMTPSendsTheMessage(t *testing.T) {
	addr, got := fakeServer(t, nil)
	m := &SMTP{Addr: addr, From: "Forge <no-reply@forge.example>", Username: "forge", Password: "s3cret"}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := m.Send(context.Background(), resetMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	r := <-got
	if r.from != "MAIL FROM:<no-reply@forge.example>" || !strings.HasPrefix(r.to, "RCPT TO:<ada@example.com>") {
		t.Errorf("envelope = %q / %q", r.from, r.to)
	}
	if !strings.HasPrefix(r.auth, "AUTH PLAIN ") {
		t.Errorf("auth = %q, want PLAIN", r.auth)
	}
	head, body, ok := strings.Cut(r.data, "\n\n")
	if !ok {
		t.Fatalf("no header/body split in %q", r.data)
	}
	for _, want := range []string{
		`From: "Forge" <no-reply@forge.example>`,
		"To: <ada@example.com>",
		"Subject: =?utf-8?q?R=C3=A9initialiser_your_password?=",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: quoted-printable",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("headers lack %q:\n%s", want, head)
		}
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(decoded), "https://forge.example/reset?token=abc") {
		t.Errorf("body = %q, want the reset link", decoded)
	}
}

func TestRenderAddsMessageID(t *testing.T) {
	from, err := mail.ParseAddress("Forge <no-reply@forge.example>")
	if err != nil {
		t.Fatal(err)
	}
	to, err := mail.ParseAddress("ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	idPattern := regexp.MustCompile(`^<[0-9a-f]{32}@forge\.example>$`)
	var ids []string
	for range 2 {
		raw, err := render(from, to, resetMessage(), time.Unix(0, 0).UTC())
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		msg, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		id := msg.Header.Get("Message-ID")
		if !idPattern.MatchString(id) {
			t.Errorf("Message-ID = %q, want a 128-bit hex id in the From domain", id)
		}
		ids = append(ids, id)
	}
	if ids[0] == ids[1] {
		t.Errorf("two messages got the same Message-ID %q", ids[0])
	}
}

// A refused recipient is the message not going out: Send reports it.
func TestSMTPReportsARefusal(t *testing.T) {
	addr, _ := fakeServer(t, map[string]string{"RCPT": "550 no such user"})
	err := (&SMTP{Addr: addr, From: "no-reply@forge.example"}).Send(context.Background(), resetMessage())
	if err == nil || !strings.Contains(err.Error(), "550") {
		t.Fatalf("Send = %v, want the server's 550", err)
	}
}

// TestSMTPAcceptedMessageIsSent: once the server accepted the message it is out,
// however the goodbye goes. An error would make Gombit delete the token the
// message carries, and a long wait would keep its link from working (#259).
func TestSMTPAcceptedMessageIsSent(t *testing.T) {
	for name, quit := range map[string]string{"refused": "421 closing", "connection dropped": hangUp, "never answered": silent} {
		t.Run(name, func(t *testing.T) {
			addr, got := fakeServer(t, map[string]string{"QUIT": quit})
			start := time.Now()
			if err := (&SMTP{Addr: addr, From: "no-reply@forge.example", Timeout: 8 * time.Second}).Send(context.Background(), resetMessage()); err != nil {
				t.Errorf("Send = %v, want nil", err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("Send took %s after the server accepted the message", took)
			}
			if r := <-got; r.data == "" {
				t.Error("the server got no message")
			}
		})
	}
}

// TestSMTPReportsARefusedMessage: a server that refuses the message itself, after
// reading it, is still a failure.
func TestSMTPReportsARefusedMessage(t *testing.T) {
	addr, _ := fakeServer(t, map[string]string{"DATA": "554 spam"})
	err := (&SMTP{Addr: addr, From: "no-reply@forge.example"}).Send(context.Background(), resetMessage())
	if err == nil || !strings.Contains(err.Error(), "spam") {
		t.Errorf("Send = %v, want the refusal", err)
	}
}

// Send returns when ctx ends, even against a server that never answers.
func TestSMTPHonorsContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		conn, err := l.Accept()
		if err == nil {
			_, _ = bufio.NewReader(conn).ReadString(0) // never greet
			_ = conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = (&SMTP{Addr: l.Addr().String(), From: "no-reply@forge.example"}).Send(ctx, resetMessage())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v, want the context's deadline", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Send took %s after its context ended", time.Since(start))
	}
}

func TestSMTPRejectsBadInput(t *testing.T) {
	m := &SMTP{Addr: "127.0.0.1:1", From: "no-reply@forge.example"}
	msg := resetMessage()
	msg.Subject = "hi\r\nBcc: everyone@example.com"
	if err := m.Send(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "line break") {
		t.Errorf("Send with a header-injecting subject = %v, want refused", err)
	}
	msg = resetMessage()
	msg.To = "not an address"
	if err := m.Send(context.Background(), msg); err == nil {
		t.Error("Send to an unparseable recipient succeeded")
	}
	for _, bad := range []*SMTP{{Addr: "no-port", From: "a@b.c"}, {Addr: "h:25", From: "nope"}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want an error", bad)
		}
	}
}
