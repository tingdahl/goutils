//go:build exclude_smtp

package smtp

import (
	"errors"
	"testing"
)

func TestSMTPExcluded(t *testing.T) {
	if err := Init(); !errors.Is(err, errExcluded) {
		t.Errorf("Init() = %v, want %v", err, errExcluded)
	}
	if _, err := NewSender(); !errors.Is(err, errExcluded) {
		t.Errorf("NewSender() = %v, want %v", err, errExcluded)
	}
}
