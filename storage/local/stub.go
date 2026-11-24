//go:build exclude_local

package local

import (
	"errors"

	"github.com/tingdahl/goutils/storage"
)

var errExcluded = errors.New("local storage provider is excluded at compile time via exclude_local build tag")

// Init returns an error because local storage support was excluded at build time.
func Init() error {
	return errExcluded
}

// NewLocalStorageClient returns an error because local storage support was excluded at build time.
func NewLocalStorageClient(opts map[string]string) (storage.StorageClient, error) {
	return nil, errExcluded
}
