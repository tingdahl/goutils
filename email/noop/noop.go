//go:build !exclude_noop

package noop

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/tingdahl/goutils/email"
)

// ProviderName is the registered driver name for the noop email provider.
const ProviderName = "noop"

func init() {
	email.RegisterDriver(ProviderName, Init)
}

// Init creates a noop Sender and sets it as the default email.Sender.
func Init() error {
	sender, err := NewSender()
	if err != nil {
		return err
	}
	email.SetDefaultSender(sender)
	return nil
}

// Sender implements email.Sender by validating messages, omitting delivery,
// and logging a single INFO line.
type Sender struct{}

// NewSender creates a new noop email Sender.
func NewSender() (*Sender, error) {
	return &Sender{}, nil
}

func collectRecipientEmails(msg *email.Message) string {
	emails := make([]string, 0, len(msg.To)+len(msg.CC)+len(msg.BCC))
	for _, a := range msg.To {
		emails = append(emails, a.Email)
	}
	for _, a := range msg.CC {
		emails = append(emails, a.Email)
	}
	for _, a := range msg.BCC {
		emails = append(emails, a.Email)
	}
	return strings.Join(emails, ", ")
}

// Send validates msg, logs that sending was omitted at INFO level, and returns nil.
func (s *Sender) Send(ctx context.Context, msg *email.Message) error {
	if msg == nil {
		return email.ErrNilMessage
	}
	if err := msg.Validate(); err != nil {
		return err
	}
	recipients := collectRecipientEmails(msg)
	slog.InfoContext(ctx, fmt.Sprintf("Omitting sending email with subject %s to %s", msg.Subject, recipients),
		"subject", msg.Subject,
		"to", recipients,
	)
	return nil
}
