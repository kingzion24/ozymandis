package notify

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// relay listens on this machine and hands each connection to serve.
func relay(t *testing.T, serve func(net.Conn)) Mailer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() }) //nolint:errcheck
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	m, err := NewSMTP(SMTPConfig{Addr: l.Addr().String(), From: "ozymandis@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

var testMessage = Message{To: "a@example.test", Subject: "hello", TextBody: "line one\nline two"}

func TestSMTPDelivers(t *testing.T) {
	got := make(chan string, 1)
	m := relay(t, func(c net.Conn) {
		defer c.Close() //nolint:errcheck
		r := bufio.NewReader(c)
		say := func(s string) { c.Write([]byte(s + "\r\n")) } //nolint:errcheck
		say("220 relay")
		var all strings.Builder
		data := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			all.WriteString(line)
			switch {
			case data && line == ".\r\n":
				data = false
				say("250 taken")
			case data:
			case strings.HasPrefix(line, "DATA"):
				data = true
				say("354 go on")
			case strings.HasPrefix(line, "QUIT"):
				say("221 bye")
				got <- all.String()
				return
			default:
				say("250 ok")
			}
		}
	})
	if err := m.Send(context.Background(), testMessage); err != nil {
		t.Fatal(err)
	}
	wire := <-got
	for _, want := range []string{
		"MAIL FROM:<ozymandis@example.test>", "RCPT TO:<a@example.test>",
		"Subject: hello\r\n", "Date: ", "line one\r\nline two",
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("the relay was not sent %q:\n%s", want, wire)
		}
	}
}

// A relay that accepts the connection and never speaks.
func TestSMTPGivesUpOnASilentRelay(t *testing.T) {
	m := relay(t, func(net.Conn) {})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Send(ctx, testMessage) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a message nobody took was reported as sent")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a relay that does not answer")
	}
}

func TestNewSMTPRejectsIncompleteConfig(t *testing.T) {
	cases := map[string]SMTPConfig{
		"no address": {From: "ozymandis@example.test"},
		"no from":    {Addr: "smtp.example.test:587"},
		"host only":  {Addr: "smtp.example.test", From: "ozymandis@example.test"},
		"password only": {
			Addr: "smtp.example.test:587", From: "ozymandis@example.test",
			Password: "secret",
		},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSMTP(cfg); err == nil {
				t.Fatalf("NewSMTP accepted %+v", cfg)
			}
		})
	}
}

func TestNewSMTPAcceptsCompleteConfig(t *testing.T) {
	for name, cfg := range map[string]SMTPConfig{
		"anonymous": {Addr: "smtp.example.test:587", From: "ozymandis@example.test"},
		"authenticated": {
			Addr: "smtp.example.test:587", From: "ozymandis@example.test",
			Username: "user", Password: "secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSMTP(cfg); err != nil {
				t.Fatalf("NewSMTP: %v", err)
			}
		})
	}
}
