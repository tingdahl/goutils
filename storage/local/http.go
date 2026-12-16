//go:build !exclude_local

package local

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/storage"
)

const DefaultRoutePrefix = "/_storage"

var (
	routeMu            sync.RWMutex
	registeredPrefix   string
)

func setRegisteredRoutePrefix(prefix string) {
	routeMu.Lock()
	defer routeMu.Unlock()
	registeredPrefix = prefix
}

func getRegisteredRoutePrefix() string {
	routeMu.RLock()
	defer routeMu.RUnlock()
	return registeredPrefix
}

func normalizeRoutePrefix(prefix string) string {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return DefaultRoutePrefix
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

func fileURLForPath(absPath string) string {
	slashed := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return (&url.URL{
		Scheme: "file",
		Path:   slashed,
	}).String()
}

func routeURLForObject(prefix, object string) string {
	parts := strings.Split(object, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return prefix + "/" + strings.Join(parts, "/")
}

// GetObjectLink returns a file:// URL pointing directly to the object on disk,
// or the registered HTTP route path if RegisterRoutes was called.
func (c *LocalStorageClient) GetObjectLink(ctx context.Context, object string, duration int, IPAddress string) (string, error) {
	objPath, _, err := c.resolveObjectPath(object)
	if err != nil {
		return "", err
	}
	if prefix := getRegisteredRoutePrefix(); prefix != "" {
		return routeURLForObject(prefix, object), nil
	}
	return fileURLForPath(objPath), nil
}

// GetUploadLink returns a file:// URL pointing to the target object path on disk,
// or the registered HTTP route path if RegisterRoutes was called.
func (c *LocalStorageClient) GetUploadLink(ctx context.Context, object string, duration int, contentType string) (string, error) {
	objPath, _, err := c.resolveObjectPath(object)
	if err != nil {
		return "", err
	}
	if prefix := getRegisteredRoutePrefix(); prefix != "" {
		return routeURLForObject(prefix, object), nil
	}
	return fileURLForPath(objPath), nil
}

// Handler returns an http.Handler serving GET and PUT operations for objects stored in client,
// stripping routePrefix (default "/_storage") from incoming request paths.
func Handler(client *LocalStorageClient, routePrefix ...string) http.Handler {
	prefix := DefaultRoutePrefix
	if len(routePrefix) > 0 {
		prefix = normalizeRoutePrefix(routePrefix[0])
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client == nil {
			http.Error(w, "Local storage client unavailable", http.StatusInternalServerError)
			return
		}

		rawPath := r.URL.Path
		if !strings.HasPrefix(rawPath, prefix+"/") {
			http.NotFound(w, r)
			return
		}
		objectKey := strings.TrimPrefix(rawPath, prefix+"/")

		switch r.Method {
		case http.MethodGet:
			isZstd := storage.IsZstdKey(objectKey)
			supportsZstd := isZstd && strings.Contains(r.Header.Get("Accept-Encoding"), "zstd")

			var (
				data []byte
				err  error
			)
			if isZstd && !supportsZstd {
				data, _, err = client.ReadObject(r.Context(), objectKey)
			} else {
				data, _, err = client.ReadRawObject(r.Context(), objectKey)
			}
			if err != nil {
				if errors.Is(err, ErrInvalidObjectKey) {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if errors.Is(err, os.ErrNotExist) {
					http.NotFound(w, r)
					return
				}
				http.Error(w, "Failed to read object", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", storage.ContentTypeFromKey(objectKey))
			if isZstd {
				w.Header().Set("Vary", "Accept-Encoding")
				if supportsZstd {
					w.Header().Set("Content-Encoding", "zstd")
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)

		case http.MethodPut:
			limited := http.MaxBytesReader(w, r.Body, client.maxRead)
			data, err := io.ReadAll(limited)
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					http.Error(w, "Payload too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "Failed to read request body", http.StatusBadRequest)
				return
			}
			if _, err := client.WriteRawObject(r.Context(), objectKey, data); err != nil {
				if errors.Is(err, ErrInvalidObjectKey) {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				http.Error(w, "Failed to write object", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// RegisterRoutes mounts the local storage HTTP handler on router and configures
// GetObjectLink / GetUploadLink to emit matching relative HTTP paths.
func RegisterRoutes(router *mux.Router, client *LocalStorageClient, routePrefix ...string) error {
	if router == nil {
		return errors.New("local: router cannot be nil")
	}
	if client == nil {
		return errors.New("local: storage client cannot be nil")
	}
	prefix := DefaultRoutePrefix
	if len(routePrefix) > 0 {
		prefix = normalizeRoutePrefix(routePrefix[0])
	}
	setRegisteredRoutePrefix(prefix)
	router.PathPrefix(prefix + "/").Handler(Handler(client, prefix)).Methods(http.MethodGet, http.MethodPut)
	return nil
}
