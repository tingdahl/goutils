package legal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tingdahl/goutils/httputil"
	"github.com/tingdahl/goutils/telemetry"
	"google.golang.org/protobuf/proto"
)

type mockStore struct {
	acceptedUserID  string
	acceptedVersion string
	err             error
}

func (m *mockStore) SetTCAccepted(ctx context.Context, userID, version string) error {
	if m.err != nil {
		return m.err
	}
	m.acceptedUserID = userID
	m.acceptedVersion = version
	return nil
}

func assertJSONError(t *testing.T, w *httptest.ResponseRecorder, wantCode int) map[string]string {
	t.Helper()
	if w.Code != wantCode {
		t.Fatalf("expected status %d, got %d: %s", wantCode, w.Code, w.Body.String())
	}
	if ct := w.Header().Get(httputil.HeaderContentType); !strings.HasPrefix(ct, httputil.ContentTypeJSON) {
		t.Errorf("expected JSON Content-Type, got %q", ct)
	}
	var payload map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("expected valid JSON error body, got %q: %v", w.Body.String(), err)
	}
	return payload
}

func TestHasAcceptedTerms(t *testing.T) {
	if !HasAcceptedTerms("2026-09-21", "2026-09-21") {
		t.Error("expected matching versions to be accepted")
	}
	if !HasAcceptedTerms("2026-09-21 ", " 2026-09-21") {
		t.Error("expected whitespace-trimmed versions to match")
	}
	if HasAcceptedTerms("2026-01-01", "2026-09-21") {
		t.Error("expected outdated version to not be accepted")
	}
	if HasAcceptedTerms("", "2026-09-21") {
		t.Error("expected empty user version to not be accepted")
	}
	if !HasAcceptedTerms("anything", "") {
		t.Error("expected empty required version to always be accepted")
	}
}

func TestTermsHandler(t *testing.T) {
	handler := TermsHandler(func() *TermsInfoProto {
		return &TermsInfoProto{
			Type:    "broadcaster",
			Version: "2026-09-21",
			Content: "Terms content",
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/api/legal/terms", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if w.Header().Get(httputil.HeaderContentType) != httputil.ContentTypeProtobuf {
		t.Errorf("expected %s, got %s", httputil.ContentTypeProtobuf, w.Header().Get(httputil.HeaderContentType))
	}
	if w.Header().Get(httputil.HeaderCacheControl) != DefaultTermsCacheControl {
		t.Errorf("expected %s, got %s", DefaultTermsCacheControl, w.Header().Get(httputil.HeaderCacheControl))
	}
	vary := strings.Join(w.Header().Values(httputil.HeaderVary), ", ")
	if !strings.Contains(vary, "Origin") || !strings.Contains(vary, httputil.HeaderAuthorization) {
		t.Errorf("expected Vary to contain Origin and Authorization, got %q", vary)
	}
	if w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
		t.Errorf("expected Content-Length %d, got %q", w.Body.Len(), w.Header().Get("Content-Length"))
	}

	var info TermsInfoProto
	if err := proto.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("failed to decode Protobuf: %v", err)
	}
	if info.Type != "broadcaster" || info.Version != "2026-09-21" || info.Content != "Terms content" {
		t.Errorf("unexpected TermsInfoProto: %+v", &info)
	}
}

func TestAcceptTermsHandler(t *testing.T) {
	store := &mockStore{}
	getUserID := func(r *http.Request) (string, bool) {
		token := r.Header.Get("X-User-ID")
		if token != "" {
			return token, true
		}
		return "", false
	}

	handler := AcceptTermsHandler(AcceptTermsOptions{
		Store:     store,
		GetUserID: getUserID,
	})

	marshalReq := func(version string) []byte {
		b, _ := proto.Marshal(&AcceptTermsRequestProto{Version: version})
		return b
	}

	// 1. Unauthorized
	req := httptest.NewRequest(http.MethodPut, "/api/me/terms", bytes.NewReader(marshalReq("2026-09-21")))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assertJSONError(t, w, http.StatusUnauthorized)

	// 2. Invalid Protobuf
	req = httptest.NewRequest(http.MethodPut, "/api/me/terms", bytes.NewReader([]byte{0xff, 0xff, 0xff}))
	req.Header.Set("X-User-ID", "user-1")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assertJSONError(t, w, http.StatusBadRequest)

	// 3. Empty version
	req = httptest.NewRequest(http.MethodPut, "/api/me/terms", bytes.NewReader(marshalReq("  ")))
	req.Header.Set("X-User-ID", "user-1")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assertJSONError(t, w, http.StatusBadRequest)

	// 4. Successful acceptance
	req = httptest.NewRequest(http.MethodPut, "/api/me/terms", bytes.NewReader(marshalReq("2026-09-21")))
	req.Header.Set("X-User-ID", "user-1")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	if w.Header().Get(httputil.HeaderContentType) != httputil.ContentTypeProtobuf {
		t.Errorf("expected %s, got %s", httputil.ContentTypeProtobuf, w.Header().Get(httputil.HeaderContentType))
	}
	if w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
		t.Errorf("expected Content-Length %d, got %q", w.Body.Len(), w.Header().Get("Content-Length"))
	}
	if store.acceptedUserID != "user-1" || store.acceptedVersion != "2026-09-21" {
		t.Errorf("store mismatch: user=%q, version=%q", store.acceptedUserID, store.acceptedVersion)
	}

	var resp AcceptTermsResponseProto
	if err := proto.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if !resp.Success || resp.Version != "2026-09-21" || resp.AcceptedAtUnixMs == 0 {
		t.Errorf("unexpected response: %+v", &resp)
	}

	// 5. Store error is sanitized and includes trace_id
	store.err = errors.New("db error: sensitive internal path")
	req = httptest.NewRequest(http.MethodPut, "/api/me/terms", bytes.NewReader(marshalReq("2026-09-21")))
	req = req.WithContext(telemetry.WithTraceID(req.Context(), "trace-legal-1"))
	req.Header.Set("X-User-ID", "user-1")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	payload := assertJSONError(t, w, http.StatusInternalServerError)
	if payload["error"] != "failed to record terms acceptance" {
		t.Errorf("unexpected error message: %q", payload["error"])
	}
	if payload["trace_id"] != "trace-legal-1" {
		t.Errorf("expected trace_id trace-legal-1, got %q", payload["trace_id"])
	}
	bodyStr := w.Body.String()
	if strings.Contains(bodyStr, "sensitive internal path") || strings.Contains(bodyStr, "db error") {
		t.Errorf("internal error leaked in response body: %q", bodyStr)
	}
}

func TestTermsHandler_NilSafety(t *testing.T) {
	nilGetter := TermsHandler(nil)
	req := httptest.NewRequest(http.MethodGet, "/api/legal/terms", nil)
	w := httptest.NewRecorder()
	nilGetter.ServeHTTP(w, req)
	payload := assertJSONError(t, w, http.StatusInternalServerError)
	if _, ok := payload["trace_id"]; !ok {
		t.Errorf("expected trace_id key in error response, got %v", payload)
	}

	nilValue := TermsHandler(func() *TermsInfoProto { return nil })
	w = httptest.NewRecorder()
	nilValue.ServeHTTP(w, req)
	payload = assertJSONError(t, w, http.StatusInternalServerError)
	if _, ok := payload["trace_id"]; !ok {
		t.Errorf("expected trace_id key in error response, got %v", payload)
	}
}

func TestAcceptTermsHandler_RequiredVersionMaxBodyAndHook(t *testing.T) {
	store := &mockStore{}
	hookCalled := false
	hookUser := ""
	hookVersion := ""

	handler := AcceptTermsHandler(AcceptTermsOptions{
		Store: store,
		GetUserID: func(r *http.Request) (string, bool) {
			return "user-42", true
		},
		RequiredVersion: "2026-12-27",
		MaxBodyBytes:    64,
		OnAccepted: func(ctx context.Context, userID, version string, w http.ResponseWriter, r *http.Request) {
			hookCalled = true
			hookUser = userID
			hookVersion = version
			w.WriteHeader(http.StatusNoContent)
		},
	})

	marshalReq := func(version string) []byte {
		b, _ := proto.Marshal(&AcceptTermsRequestProto{Version: version})
		return b
	}

	// 1. Mismatched version -> 400
	req := httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(marshalReq("2026-01-01")))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assertJSONError(t, w, http.StatusBadRequest)
	if hookCalled {
		t.Errorf("expected OnAccepted not to be called on version mismatch")
	}

	// 2. Oversized body -> 413
	huge := bytes.Repeat([]byte("a"), 128)
	req = httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(huge))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assertJSONError(t, w, http.StatusRequestEntityTooLarge)

	// 3. Matching version -> 204 via OnAccepted hook
	req = httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(marshalReq("2026-12-27")))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 from OnAccepted hook, got %d", w.Code)
	}
	if !hookCalled || hookUser != "user-42" || hookVersion != "2026-12-27" {
		t.Errorf("unexpected OnAccepted hook state: called=%v user=%q version=%q", hookCalled, hookUser, hookVersion)
	}
}

func TestAcceptTermsHandler_AcceptCallback(t *testing.T) {
	marshalReq := func(version string) []byte {
		b, _ := proto.Marshal(&AcceptTermsRequestProto{Version: version})
		return b
	}

	// 1. Custom proto.Message returned by Accept
	customHandler := AcceptTermsHandler(AcceptTermsOptions{
		GetUserID: func(r *http.Request) (string, bool) { return "user-99", true },
		Accept: func(ctx context.Context, userID, version string) (proto.Message, error) {
			return &TermsInfoProto{Type: "custom", Version: version, Content: "ok"}, nil
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(marshalReq("2026-12-29")))
	w := httptest.NewRecorder()
	customHandler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
		t.Errorf("expected Content-Length %d, got %q", w.Body.Len(), w.Header().Get("Content-Length"))
	}
	var got TermsInfoProto
	if err := proto.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to decode custom proto response: %v", err)
	}
	if got.Type != "custom" || got.Version != "2026-12-29" || got.Content != "ok" {
		t.Errorf("unexpected custom response: %+v", &got)
	}

	// 2. Typed-nil proto.Message falls back to default AcceptTermsResponseProto
	typedNilHandler := AcceptTermsHandler(AcceptTermsOptions{
		GetUserID: func(r *http.Request) (string, bool) { return "user-99", true },
		Accept: func(ctx context.Context, userID, version string) (proto.Message, error) {
			var nilMsg *TermsInfoProto
			return nilMsg, nil
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(marshalReq("2026-12-29")))
	w = httptest.NewRecorder()
	typedNilHandler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for typed-nil fallback, got %d: %s", w.Code, w.Body.String())
	}
	var fallbackResp AcceptTermsResponseProto
	if err := proto.Unmarshal(w.Body.Bytes(), &fallbackResp); err != nil {
		t.Fatalf("failed to decode fallback response: %v", err)
	}
	if !fallbackResp.Success || fallbackResp.Version != "2026-12-29" || fallbackResp.AcceptedAtUnixMs == 0 {
		t.Errorf("unexpected fallback response: %+v", &fallbackResp)
	}

	// 3. Error from Accept produces sanitized 500 JSON response
	errHandler := AcceptTermsHandler(AcceptTermsOptions{
		GetUserID: func(r *http.Request) (string, bool) { return "user-99", true },
		Accept: func(ctx context.Context, userID, version string) (proto.Message, error) {
			return nil, errors.New("secret storage failure")
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/api/me/terms", bytes.NewReader(marshalReq("2026-12-29")))
	req = req.WithContext(telemetry.WithTraceID(req.Context(), "trace-cb-1"))
	w = httptest.NewRecorder()
	errHandler.ServeHTTP(w, req)
	payload := assertJSONError(t, w, http.StatusInternalServerError)
	if payload["error"] != "failed to record terms acceptance" {
		t.Errorf("unexpected error message: %q", payload["error"])
	}
	if payload["trace_id"] != "trace-cb-1" {
		t.Errorf("expected trace_id trace-cb-1, got %q", payload["trace_id"])
	}
	if strings.Contains(w.Body.String(), "secret storage failure") {
		t.Errorf("internal error leaked in response body: %q", w.Body.String())
	}
}
