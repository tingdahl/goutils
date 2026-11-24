//go:build exclude_local

package local

import (
	"errors"
	"testing"
)

func TestLocalExcluded(t *testing.T) {
	if err := Init(); !errors.Is(err, errExcluded) {
		t.Errorf("Init() = %v, want %v", err, errExcluded)
	}
	if _, err := NewLocalStorageClient(nil); !errors.Is(err, errExcluded) {
		t.Errorf("NewLocalStorageClient() = %v, want %v", err, errExcluded)
	}
}
