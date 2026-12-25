//go:build !exclude_noop

package noop

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/email"
)

func TestInitAndDefaultSender_Noop(t *testing.T) {
	if _, ok := email.GetDriver(ProviderName); !ok {
		t.Fatalf("expected driver %q to be registered", ProviderName)
	}

	email.SetDefaultSender(nil)
	t.Cleanup(func() { email.SetDefaultSender(nil) })

	t.Setenv(config.EnvEmailProvider, ProviderName)

	s, err := email.DefaultSender()
	if err != nil {
		t.Fatalf("DefaultSender() failed: %v", err)
	}
	if _, ok := s.(*Sender); !ok {
		t.Fatalf("expected *noop.Sender, got %T", s)
	}
}

func TestNoopSender_Send(t *testing.T) {
	sender, err := NewSender()
	if err != nil {
		t.Fatalf("NewSender() failed: %v", err)
	}

	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(origLogger)

	// Nil message returns ErrNilMessage without logging.
	if err := sender.Send(context.Background(), nil); !errors.Is(err, email.ErrNilMessage) {
		t.Errorf("expected ErrNilMessage, got %v", err)
	}
	// Invalid message returns validation error without logging.
	if err := sender.Send(context.Background(), &email.Message{}); !errors.Is(err, email.ErrMissingFrom) {
		t.Errorf("expected ErrMissingFrom, got %v", err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("expected no log output on invalid messages, got %q", logBuf.String())
	}

	msg := &email.Message{
		From:    email.NewAddress("sender@example.com", "Sender"),
		To:      []email.Address{email.NewAddress("alice@example.com", "Alice")},
		CC:      []email.Address{email.NewAddress("bob@example.com", "Bob")},
		BCC:     []email.Address{email.NewAddress("carol@example.com", "Carol")},
		Subject: "Welcome aboard",
		Text:    "Hello!",
	}
	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send() failed: %v", err)
	}

	logOutput := logBuf.String()
	wantMsg := "Omitting sending email with subject Welcome aboard to alice@example.com, bob@example.com, carol@example.com"
	if !strings.Contains(logOutput, "level=INFO") {
		t.Errorf("expected INFO log line, got %q", logOutput)
	}
	if !strings.Contains(logOutput, wantMsg) {
		t.Errorf("expected log to contain %q, got %q", wantMsg, logOutput)
	}
}
