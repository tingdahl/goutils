package legal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tingdahl/goutils/httputil"
	"github.com/tingdahl/goutils/telemetry"
	"google.golang.org/protobuf/proto"
)

// DefaultMaxAcceptBodyBytes is the default maximum size for terms acceptance request bodies.
const DefaultMaxAcceptBodyBytes int64 = 4 << 10

// DefaultTermsCacheControl is the default Cache-Control header for authenticated terms responses.
const DefaultTermsCacheControl = "private, max-age=3600"

// TermsInfo is an alias for TermsInfoProto.
type TermsInfo = TermsInfoProto

// AcceptTermsRequest is an alias for AcceptTermsRequestProto.
type AcceptTermsRequest = AcceptTermsRequestProto

// AcceptTermsResponse is an alias for AcceptTermsResponseProto.
type AcceptTermsResponse = AcceptTermsResponseProto

// AcceptanceStore defines the storage interface for recording terms acceptance.
type AcceptanceStore interface {
	SetTCAccepted(ctx context.Context, userID, version string) error
}

// HasAcceptedTerms checks if the user's accepted version matches the required version.
func HasAcceptedTerms(userVersion, requiredVersion string) bool {
	req := strings.TrimSpace(requiredVersion)
	if req == "" {
		return true
	}
	return strings.TrimSpace(userVersion) == req
}

func writeInternalError(w http.ResponseWriter, r *http.Request, safeMsg string, err error) {
	ctx := r.Context()
	traceID := telemetry.GetTraceID(ctx)
	if err != nil {
		slog.ErrorContext(ctx, safeMsg, "error", err, "trace_id", traceID)
	} else {
		slog.ErrorContext(ctx, safeMsg, "trace_id", traceID)
	}
	w.Header().Set(httputil.HeaderContentType, httputil.ContentTypeJSONUTF8)
	w.WriteHeader(http.StatusInternalServerError)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":    safeMsg,
		"trace_id": traceID,
	})
}

// TermsHandler returns an HTTP handler that serves TermsInfoProto with protobuf Content-Type
// and private caching headers suitable for authenticated routes.
func TermsHandler(getTerms func() *TermsInfoProto) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if getTerms == nil {
			writeInternalError(w, r, "terms not configured", nil)
			return
		}
		terms := getTerms()
		if terms == nil {
			writeInternalError(w, r, "terms not available", nil)
			return
		}
		data, err := proto.Marshal(terms)
		if err != nil {
			writeInternalError(w, r, "failed to marshal terms", err)
			return
		}

		w.Header().Set(httputil.HeaderCacheControl, DefaultTermsCacheControl)
		httputil.AppendHeaderToken(w.Header(), httputil.HeaderVary, "Origin")
		httputil.AppendHeaderToken(w.Header(), httputil.HeaderVary, httputil.HeaderAuthorization)
		httputil.SetProtobufHeader(w)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

// AcceptTermsOptions configures the terms acceptance handler.
type AcceptTermsOptions struct {
	Store           AcceptanceStore
	GetUserID       func(r *http.Request) (string, bool)
	RequiredVersion string
	MaxBodyBytes    int64
	OnAccepted      func(ctx context.Context, userID, version string, w http.ResponseWriter, r *http.Request)
	// Accept persists the user's terms acceptance and optionally returns a custom
	// Protobuf response message (e.g., an updated UserProtoRow). When nil is
	// returned alongside a nil error, AcceptTermsResponseProto is written by default.
	// Takes precedence over Store when both are set.
	Accept func(ctx context.Context, userID, version string) (proto.Message, error)
}

// AcceptTermsHandler handles terms acceptance endpoints using Protobuf.
func AcceptTermsHandler(opts AcceptTermsOptions) http.HandlerFunc {
	maxBytes := opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxAcceptBodyBytes
	}
	requiredVersion := strings.TrimSpace(opts.RequiredVersion)

	return func(w http.ResponseWriter, r *http.Request) {
		if (opts.Accept == nil && opts.Store == nil) || opts.GetUserID == nil {
			writeInternalError(w, r, "terms acceptance not configured", nil)
			return
		}

		userID, ok := opts.GetUserID(r)
		if !ok || userID == "" {
			httputil.WriteJSONError(w, httputil.MsgUnauthorized, http.StatusUnauthorized)
			return
		}

		if r.Body == nil {
			httputil.WriteJSONError(w, "invalid request body", http.StatusBadRequest)
			return
		}

		limitedBody := http.MaxBytesReader(w, r.Body, maxBytes)
		body, err := io.ReadAll(limitedBody)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				httputil.WriteJSONError(w, httputil.MsgPayloadTooLarge, http.StatusRequestEntityTooLarge)
				return
			}
			httputil.WriteJSONError(w, "failed to read request body", http.StatusBadRequest)
			return
		}

		var req AcceptTermsRequestProto
		if err := proto.Unmarshal(body, &req); err != nil {
			httputil.WriteJSONError(w, "invalid protobuf request body", http.StatusBadRequest)
			return
		}

		version := strings.TrimSpace(req.Version)
		if version == "" {
			httputil.WriteJSONError(w, "version is required", http.StatusBadRequest)
			return
		}
		if requiredVersion != "" && version != requiredVersion {
			httputil.WriteJSONError(w, "version mismatch", http.StatusBadRequest)
			return
		}

		var respMsg proto.Message
		if opts.Accept != nil {
			respMsg, err = opts.Accept(r.Context(), userID, version)
		} else {
			err = opts.Store.SetTCAccepted(r.Context(), userID, version)
		}
		if err != nil {
			writeInternalError(w, r, "failed to record terms acceptance", err)
			return
		}

		if opts.OnAccepted != nil {
			opts.OnAccepted(r.Context(), userID, version, w, r)
			return
		}

		if respMsg == nil || !respMsg.ProtoReflect().IsValid() {
			respMsg = &AcceptTermsResponseProto{
				Success:          true,
				Version:          version,
				AcceptedAtUnixMs: time.Now().UnixMilli(),
			}
		}

		data, err := proto.Marshal(respMsg)
		if err != nil {
			writeInternalError(w, r, "failed to marshal response", err)
			return
		}

		httputil.SetProtobufHeader(w)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}
