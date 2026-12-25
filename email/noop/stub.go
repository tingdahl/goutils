//go:build exclude_noop

package noop

import (
	"context"
	"errors"

	"github.com/tingdahl/goutils/email"
)

var errExcluded = errors.New("noop email provider is excluded at compile time via exclude_noop build tag")

// Sender is a placeholder type when noop is excluded at build time.
type Sender struct{}

// Send returns an error because noop email support was excluded at build time.
func (s *Sender) Send(ctx context.Context, msg *email.Message) error {
	return errExcluded
}

// Init returns an error because noop email support was excluded at build time.
func Init() error {
	return errExcluded
}

// NewSender returns an error because noop email support was excluded at build time.
func NewSender() (*Sender, error) {
	return nil, errExcluded
}
