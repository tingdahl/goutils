//go:build exclude_scaleway

package scaleway

import (
	"errors"
	"testing"
)

func TestScalewayExcluded(t *testing.T) {
	if err := Init(); !errors.Is(err, errExcluded) {
		t.Errorf("Init() = %v, want %v", err, errExcluded)
	}
	if _, err := NewScalewaySender(); !errors.Is(err, errExcluded) {
		t.Errorf("NewScalewaySender() = %v, want %v", err, errExcluded)
	}
}
