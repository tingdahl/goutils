//go:build exclude_sqlite

package sqlite

import (
	"errors"

	"github.com/tingdahl/goutils/storage"
)

var errExcluded = errors.New("sqlite storage provider is excluded at compile time via exclude_sqlite build tag")

// Init returns an error because sqlite storage support was excluded at build time.
func Init() error {
	return errExcluded
}

// NewSQLiteStorageClient returns an error because sqlite storage support was excluded at build time.
func NewSQLiteStorageClient(opts map[string]string) (storage.StorageClient, error) {
	return nil, errExcluded
}
