//go:build exclude_scaleway

package scaleway

import (
	"context"
	"errors"

	"github.com/tingdahl/goutils/email"
)

var errExcluded = errors.New("scaleway email provider is excluded at compile time via exclude_scaleway build tag")

// ScalewayOption is a placeholder option type when scaleway is excluded at build time.
type ScalewayOption func(*ScalewaySender)

// ScalewaySender is a placeholder type when scaleway is excluded at build time.
type ScalewaySender struct{}

// Send returns an error because Scaleway email support was excluded at build time.
func (s *ScalewaySender) Send(ctx context.Context, msg *email.Message) error {
	return errExcluded
}

// Init returns an error because Scaleway email support was excluded at build time.
func Init() error {
	return errExcluded
}

// NewScalewaySender returns an error because Scaleway email support was excluded at build time.
func NewScalewaySender(opts ...ScalewayOption) (*ScalewaySender, error) {
	return nil, errExcluded
}
