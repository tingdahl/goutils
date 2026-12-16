//go:build !exclude_sqlite

package sqlite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/storage"
)

const DefaultRoutePrefix = "/_storage"

var (
	routeMu          sync.RWMutex
	registeredPrefix string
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

func routeURLForObject(prefix, object string) string {
	parts := strings.Split(object, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return prefix + "/" + strings.Join(parts, "/")
}

// GetObjectLink returns the registered HTTP route path for reading an object.
func (c *SQLiteStorageClient) GetObjectLink(ctx context.Context, object string, duration int, IPAddress string) (string, error) {
	if err := validateObjectKey(object); err != nil {
		return "", err
	}
	prefix := getRegisteredRoutePrefix()
	if prefix == "" {
		prefix = DefaultRoutePrefix
	}
	return routeURLForObject(prefix, object), nil
}

// GetUploadLink returns the registered HTTP route path for uploading an object.
func (c *SQLiteStorageClient) GetUploadLink(ctx context.Context, object string, duration int, contentType string) (string, error) {
	if err := validateObjectKey(object); err != nil {
		return "", err
	}
	prefix := getRegisteredRoutePrefix()
	if prefix == "" {
		prefix = DefaultRoutePrefix
	}
	return routeURLForObject(prefix, object), nil
}

// Handler returns an http.Handler serving GET and PUT operations for objects stored in client,
// stripping routePrefix (default "/_storage") from incoming request paths.
func Handler(client *SQLiteStorageClient, routePrefix ...string) http.Handler {
	return HandlerFunc(func() *SQLiteStorageClient {
		return client
	}, routePrefix...)
}

// HandlerFunc returns an http.Handler that dynamically resolves the active SQLiteStorageClient
// on each request, supporting live database switching without remounting HTTP routes.
func HandlerFunc(resolveClient func() *SQLiteStorageClient, routePrefix ...string) http.Handler {
	prefix := DefaultRoutePrefix
	if len(routePrefix) > 0 {
		prefix = normalizeRoutePrefix(routePrefix[0])
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var client *SQLiteStorageClient
		if resolveClient != nil {
			client = resolveClient()
		}
		if client == nil {
			http.Error(w, "SQLite storage client unavailable", http.StatusInternalServerError)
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

			data, _, storedContentType, err := client.readRawObjectWithContentType(r.Context(), objectKey)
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
			if isZstd && !supportsZstd {
				decompressed, decErr := storage.DecompressZstd(data)
				if decErr != nil {
					http.Error(w, "Failed to read object", http.StatusInternalServerError)
					return
				}
				if decompressed == nil {
					decompressed = []byte{}
				}
				data = decompressed
			}
			respContentType := strings.TrimSpace(storedContentType)
			if respContentType == "" {
				respContentType = storage.ContentTypeFromKey(objectKey)
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", respContentType)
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
			contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
			if _, err := client.writeRawObjectWithContentType(r.Context(), objectKey, data, contentType); err != nil {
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

// RegisterRoutes mounts the SQLite storage HTTP handler on router and configures
// GetObjectLink / GetUploadLink to emit matching relative HTTP paths.
func RegisterRoutes(router *mux.Router, client *SQLiteStorageClient, routePrefix ...string) error {
	if client == nil {
		return errors.New("sqlite: storage client cannot be nil")
	}
	return RegisterDynamicRoutes(router, func() *SQLiteStorageClient {
		return client
	}, routePrefix...)
}

// RegisterDynamicRoutes mounts a dynamically resolved SQLite storage HTTP handler on router
// and configures GetObjectLink / GetUploadLink to emit matching relative HTTP paths.
func RegisterDynamicRoutes(router *mux.Router, resolveClient func() *SQLiteStorageClient, routePrefix ...string) error {
	if router == nil {
		return errors.New("sqlite: router cannot be nil")
	}
	if resolveClient == nil {
		return errors.New("sqlite: client resolver cannot be nil")
	}
	prefix := DefaultRoutePrefix
	if len(routePrefix) > 0 {
		prefix = normalizeRoutePrefix(routePrefix[0])
	}
	setRegisteredRoutePrefix(prefix)
	router.PathPrefix(prefix + "/").Handler(HandlerFunc(resolveClient, prefix)).Methods(http.MethodGet, http.MethodPut)
	return nil
}
