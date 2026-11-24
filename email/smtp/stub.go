//go:build exclude_smtp

package smtp

import (
	"context"
	"errors"

	"github.com/tingdahl/goutils/email"
)

var errExcluded = errors.New("smtp email provider is excluded at compile time via exclude_smtp build tag")

// Option is a placeholder option type when smtp is excluded at build time.
type Option func(*Sender)

// Sender is a placeholder type when smtp is excluded at build time.
type Sender struct{}

// Send returns an error because SMTP email support was excluded at build time.
func (s *Sender) Send(ctx context.Context, msg *email.Message) error {
	return errExcluded
}

// Init returns an error because SMTP email support was excluded at build time.
func Init() error {
	return errExcluded
}

// NewSender returns an error because SMTP email support was excluded at build time.
func NewSender(opts ...Option) (*Sender, error) {
	return nil, errExcluded
}
