package mockidp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/auth"
)

func TestMockIDP_EndToEndWithOIDCRegistry(t *testing.T) {
	secret := "e2e-test-secret"
	ts := httptest.NewServer(http.NotFoundHandler())
	defer ts.Close()

	idp := New(Options{
		AuthPathPrefix:        "/api/v1/auth",
		PublicBaseURL:         ts.URL,
		InternalBaseURL:       ts.URL,
		AppURL:                ts.URL,
		ExtraStartClaimParams: []string{"accept_tc"},
		ExtraIDTokenClaims: func(claims, idTokenClaims map[string]any) {
			if v, ok := claims["accept_tc"]; ok {
				idTokenClaims["mock_accept_tc"] = v
			}
		},
		TestSecret: func() string { return secret },
	})
	reg, err := idp.InitOIDCRegistry(context.Background(), "state-signing-secret")
	if err != nil {
		t.Fatalf("InitOIDCRegistry failed: %v", err)
	}

	var (
		gotProvider string
		gotEmail    string
		gotName     string
		gotAcceptTC any
		gotReturnTo string
	)

	mux := http.NewServeMux()
	idp.RegisterRoutes(mux)
	mux.Handle("/api/v1/auth/", muxRouterForRegistry(reg, "/api/v1/auth", ts.URL, func(w http.ResponseWriter, r *http.Request, p *auth.RegisteredProvider, rawIDToken, returnTo string) {
		tok, verErr := p.Verifier.Verify(r.Context(), rawIDToken)
		if verErr != nil {
			t.Fatalf("Verify failed: %v", verErr)
		}
		var raw map[string]any
		if err := tok.Claims(&raw); err != nil {
			t.Fatalf("Claims failed: %v", err)
		}
		gotProvider = p.Config.ID
		gotEmail, _ = raw["email"].(string)
		gotName, _ = raw["name"].(string)
		gotAcceptTC = raw["mock_accept_tc"]
		gotReturnTo = returnTo
		w.WriteHeader(http.StatusOK)
	}))
	ts.Config.Handler = mux

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	startURL := ts.URL + DefaultBasePath + "/google/start?email=alice@example.com&name=Alice&accept_tc=false&secret=" + url.QueryEscape(secret) + "&return_to=" + url.QueryEscape("/app?foo=bar")
	resp, err := client.Get(startURL)
	if err != nil {
		t.Fatalf("GET /start failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after OIDC flow, got %d", resp.StatusCode)
	}
	if gotProvider != "google" || gotEmail != "alice@example.com" || gotName != "Alice" || gotAcceptTC != "false" {
		t.Fatalf("unexpected OIDC claims: provider=%q email=%q name=%q accept_tc=%v", gotProvider, gotEmail, gotName, gotAcceptTC)
	}
	if gotReturnTo != ts.URL+"/app?foo=bar" {
		t.Fatalf("unexpected returnTo: %q", gotReturnTo)
	}

	// Verify discovery endpoint also serves valid JSON
	discResp, err := client.Get(ts.URL + DefaultBasePath + "/microsoft/.well-known/openid-configuration")
	if err != nil {
		t.Fatalf("GET discovery failed: %v", err)
	}
	defer discResp.Body.Close()
	var disc map[string]any
	if err := json.NewDecoder(discResp.Body).Decode(&disc); err != nil {
		t.Fatalf("decode discovery failed: %v", err)
	}
	if disc["issuer"] != ts.URL+DefaultBasePath+"/microsoft" {
		t.Fatalf("unexpected discovery issuer: %v", disc["issuer"])
	}
}

func muxRouterForRegistry(reg *auth.OIDCRegistry, prefix, appURL string, onSuccess func(http.ResponseWriter, *http.Request, *auth.RegisteredProvider, string, string)) *mux.Router {
	r := mux.NewRouter()
	reg.RegisterRoutes(r, &auth.AuthRoutesOptions{
		PathPrefix: prefix,
		AppURL:     appURL,
		OnSuccess:  onSuccess,
	})
	return r
}

func TestMockIDP_SecurityAndReplay(t *testing.T) {
	// 1. Fail closed when secret is empty, even with a forged cookie signed with ""
	noSecretIDP := New(Options{TestSecret: func() string { return "" }})
	forgedCookie := signClaimsCookie([]byte(`{"email":"hacker@example.com"}`), "")
	req := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/google/authorize?redirect_uri=http://127.0.0.1/api/auth/callback/google&state=s1", nil)
	req.Host = "127.0.0.1"
	req.AddCookie(&http.Cookie{Name: ClaimsCookieName, Value: forgedCookie})
	rec := httptest.NewRecorder()
	noSecretIDP.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when secret is empty, got %d", rec.Code)
	}

	// 2. Wrong secret on /start returns 403
	secret := "super-secret"
	idp := New(Options{
		AppURL:     "http://app.local",
		TestSecret: func() string { return secret },
	})
	badStart := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/google/start?email=a@b.com&secret=wrong", nil)
	badStartRec := httptest.NewRecorder()
	idp.Handler().ServeHTTP(badStartRec, badStart)
	if badStartRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on wrong secret, got %d", badStartRec.Code)
	}

	// 3. Disallowed redirect_uri host returns 403
	evilAuth := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/google/authorize?redirect_uri=https://evil.example/api/auth/callback/google&state=s1&secret="+secret, nil)
	evilAuth.Host = "127.0.0.1"
	evilRec := httptest.NewRecorder()
	idp.Handler().ServeHTTP(evilRec, evilAuth)
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign redirect_uri host, got %d", evilRec.Code)
	}

	// 4. Mismatched callback path returns 400
	badPathAuth := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/google/authorize?redirect_uri=http://app.local/wrong&state=s1&secret="+secret, nil)
	badPathAuth.Host = "127.0.0.1"
	badPathRec := httptest.NewRecorder()
	idp.Handler().ServeHTTP(badPathRec, badPathAuth)
	if badPathRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched callback path, got %d", badPathRec.Code)
	}

	// 5. Authorize -> Token works once and rejects replay
	goodAuth := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/microsoft/authorize?redirect_uri=http://app.local/api/auth/callback/microsoft&state=s1&client_id=c1&email=ms@contoso.com&secret="+secret, nil)
	goodAuth.Host = "127.0.0.1"
	goodRec := httptest.NewRecorder()
	idp.Handler().ServeHTTP(goodRec, goodAuth)
	if goodRec.Code != http.StatusFound {
		t.Fatalf("expected 302 on valid authorize, got %d: %s", goodRec.Code, goodRec.Body.String())
	}
	loc, err := url.Parse(goodRec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatal("missing authorization code in redirect")
	}

	tokenReq1 := httptest.NewRequest(http.MethodPost, DefaultBasePath+"/microsoft/token", strings.NewReader("code="+url.QueryEscape(code)))
	tokenReq1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenRec1 := httptest.NewRecorder()
	idp.Handler().ServeHTTP(tokenRec1, tokenReq1)
	if tokenRec1.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on first token exchange, got %d: %s", tokenRec1.Code, tokenRec1.Body.String())
	}

	tokenReq2 := httptest.NewRequest(http.MethodPost, DefaultBasePath+"/microsoft/token", strings.NewReader("code="+url.QueryEscape(code)))
	tokenReq2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenRec2 := httptest.NewRecorder()
	idp.Handler().ServeHTTP(tokenRec2, tokenReq2)
	if tokenRec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request on replayed code, got %d", tokenRec2.Code)
	}
}

func TestMockIDP_MultiPodStatelessCode(t *testing.T) {
	secret := "shared-cluster-secret"
	podA := New(Options{TestSecret: func() string { return secret }})
	podB := New(Options{TestSecret: func() string { return secret }})

	// Authorize on Pod A
	authReq := httptest.NewRequest(http.MethodGet, DefaultBasePath+"/google/authorize?redirect_uri=http://127.0.0.1/api/auth/callback/google&state=st&email=split@example.com&secret="+secret, nil)
	authReq.Host = "127.0.0.1"
	authRec := httptest.NewRecorder()
	podA.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("pod A authorize status=%d", authRec.Code)
	}
	loc, _ := url.Parse(authRec.Header().Get("Location"))
	code := loc.Query().Get("code")

	// Exchange code on Pod B
	tokReq := httptest.NewRequest(http.MethodPost, DefaultBasePath+"/google/token", strings.NewReader("code="+url.QueryEscape(code)))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	podB.Handler().ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("pod B token exchange failed: status=%d body=%s", tokRec.Code, tokRec.Body.String())
	}
}
