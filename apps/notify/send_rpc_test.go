// Copyright © 2026 Hanzo AI. MIT License.

package notify

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/once"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

// fakeSMTP is an in-process localhost TCP SMTP server for zero-real-mail tests.
type fakeSMTP struct {
	ln       net.Listener
	host     string
	port     string
	mu       sync.Mutex
	accepted []string
	onData   func(n int, conn net.Conn) bool // return true if handled custom response
	wg       sync.WaitGroup
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake smtp: %v", err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	f := &fakeSMTP{ln: ln, host: host, port: port}
	f.wg.Add(1)
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeSMTP) serve() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go f.handle(conn)
	}
}

func (f *fakeSMTP) handle(conn net.Conn) {
	defer f.wg.Done()
	defer conn.Close()

	r := bufio.NewReader(conn)
	_, _ = conn.Write([]byte("220 127.0.0.1 ESMTP\r\n"))
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			_, _ = conn.Write([]byte("250-127.0.0.1\r\n250 AUTH PLAIN\r\n"))
		case strings.HasPrefix(cmd, "AUTH"):
			_, _ = conn.Write([]byte("235 OK\r\n"))
		case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
			_, _ = conn.Write([]byte("250 OK\r\n"))
		case cmd == "DATA":
			_, _ = conn.Write([]byte("354 Go ahead\r\n"))
			var body strings.Builder
			for {
				dl, derr := r.ReadString('\n')
				if derr != nil {
					return
				}
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
				body.WriteString(dl)
			}
			f.mu.Lock()
			f.accepted = append(f.accepted, body.String())
			n := len(f.accepted)
			hook := f.onData
			f.mu.Unlock()
			if hook != nil && hook(n, conn) {
				return
			}
			_, _ = conn.Write([]byte("250 OK\r\n"))
		case cmd == "QUIT":
			_, _ = conn.Write([]byte("221 Bye\r\n"))
			return
		default:
			_, _ = conn.Write([]byte("250 OK\r\n"))
		}
	}
}

func (f *fakeSMTP) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.accepted)
}

func TestPeerNotifySend_IdempotencyKeyEnforcedAtMostOnce(t *testing.T) {
	t.Setenv(locus.Env, "")
	smtp := startFakeSMTP(t)
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	kms := fakeKMS{m: map[string]string{
		"orgs/hanzo/notify/mail/smtp-host":    smtp.host,
		"orgs/hanzo/notify/mail/smtp-port":    smtp.port,
		"orgs/hanzo/notify/mail/sender-email": "orders@hanzo.test",
	}}
	s := &service{log: luxlog.New("test"), kms: kms, keys: st.keys}

	req := &client.Send{
		Org:            "hanzo",
		Channel:        "email",
		To:             "buyer@example.ie",
		Subject:        "Your order",
		Body:           "Order ord_1 confirmed",
		IdempotencyKey: "cmsg_test_happy_1",
	}

	// First keyed send hits fake SMTP once and returns provider + message_id.
	out1, err := send(context.Background(), s, req)
	if err != nil {
		t.Fatalf("first send: %v", err)
	}
	if out1.Provider != "mail" || out1.MessageID == "" {
		t.Fatalf("unexpected Sent: %+v", out1)
	}
	if smtp.count() != 1 {
		t.Fatalf("smtp accepted = %d, want 1", smtp.count())
	}

	// Same key + same payload replays cached receipt with ZERO second SMTP delivery.
	out2, err := send(context.Background(), s, req)
	if err != nil {
		t.Fatalf("repeat send: %v", err)
	}
	if out2.Provider != out1.Provider || out2.MessageID != out1.MessageID {
		t.Fatalf("repeat receipt = %+v, want %+v", out2, out1)
	}
	if smtp.count() != 1 {
		t.Fatalf("repeat triggered duplicate SMTP send! accepted = %d", smtp.count())
	}

	// Same key + changed payload -> 409 Conflict, zero send.
	tampered := *req
	tampered.Body = "TAMPERED BODY"
	_, err = send(context.Background(), s, &tampered)
	var he *zip.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusConflict {
		t.Fatalf("changed payload err = %v, want 409 Conflict", err)
	}
	if smtp.count() != 1 {
		t.Fatalf("tampered payload triggered SMTP send! accepted = %d", smtp.count())
	}
}

func TestPeerNotifySend_AmbiguousDropAfterAcceptReturnsStuckNeverResends(t *testing.T) {
	t.Setenv(locus.Env, "")
	smtp := startFakeSMTP(t)
	var dropped atomic.Bool
	smtp.onData = func(n int, conn net.Conn) bool {
		// Accept message on server side, then drop TCP socket before sending "250 OK"
		// (classic ambiguous post-accept network failure).
		dropped.Store(true)
		_ = conn.Close()
		return true
	}

	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	kms := fakeKMS{m: map[string]string{
		"orgs/hanzo/notify/mail/smtp-host":    smtp.host,
		"orgs/hanzo/notify/mail/smtp-port":    smtp.port,
		"orgs/hanzo/notify/mail/sender-email": "orders@hanzo.test",
	}}
	s := &service{log: luxlog.New("test"), kms: kms, keys: st.keys}

	req := &client.Send{
		Org:            "hanzo",
		Channel:        "email",
		To:             "buyer@example.ie",
		Subject:        "Your order",
		Body:           "Order ord_ambig confirmed",
		IdempotencyKey: "cmsg_test_ambig_1",
	}

	if _, err := send(context.Background(), s, req); err == nil {
		t.Fatal("expected transport error on dropped SMTP socket")
	}
	if !dropped.Load() || smtp.count() != 1 {
		t.Fatalf("dropped=%v accepted=%d, want true and 1", dropped.Load(), smtp.count())
	}

	// Even if SMTP recovers now, retrying the SAME IdempotencyKey must return
	// 409 idempotency_key_stuck and NEVER deliver a second message!
	smtp.mu.Lock()
	smtp.onData = nil
	smtp.mu.Unlock()

	_, err = send(context.Background(), s, req)
	var he *zip.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusConflict || he.Code != once.Stuck {
		t.Fatalf("retry after ambiguous drop = %v, want 409 %s", err, once.Stuck)
	}
	if smtp.count() != 1 {
		t.Fatalf("retry caused duplicate SMTP delivery! accepted = %d", smtp.count())
	}
}

func TestPeerNotifySend_ConcurrentSameKeySendsOnce(t *testing.T) {
	t.Setenv(locus.Env, "")
	smtp := startFakeSMTP(t)
	st, err := openStore(t.TempDir(), testMaster, nil)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	kms := fakeKMS{m: map[string]string{
		"orgs/hanzo/notify/mail/smtp-host":    smtp.host,
		"orgs/hanzo/notify/mail/smtp-port":    smtp.port,
		"orgs/hanzo/notify/mail/sender-email": "orders@hanzo.test",
	}}
	s := &service{log: luxlog.New("test"), kms: kms, keys: st.keys}
	req := &client.Send{
		Org:            "hanzo",
		Channel:        "email",
		To:             "buyer@example.ie",
		Subject:        "Race test",
		Body:           "Order ord_race confirmed",
		IdempotencyKey: "cmsg_test_race_1",
	}

	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := send(context.Background(), s, req); err == nil && out.Provider == "mail" {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if smtp.count() != 1 {
		t.Fatalf("concurrent same-key sends delivered %d emails, want 1", smtp.count())
	}
	if okCount.Load() < 1 {
		t.Fatalf("expected at least 1 success, got %d", okCount.Load())
	}
	// Ensure cloud package import stays used (sanity check on plane mount).
	_ = cloud.Deps{}
}
