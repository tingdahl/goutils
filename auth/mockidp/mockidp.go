// Package mockidp provides a configurable in-process OIDC Identity Provider for E2E and integration tests.
// Callers should only import and mount it from build-tagged test code (e.g. //go:build testendpoints).
package mockidp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/auth"
	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/httputil"
)

const (
	DefaultBasePath       = "/api/test/mock-idp"
	DefaultAuthPathPrefix = "/api/auth"
	ClaimsCookieName      = "mock_oidc_claims"
	mockKeyID             = "mock-key-1"
)

var (
	sharedKeyOnce sync.Once
	sharedRSAKey  *rsa.PrivateKey
	sharedJWKS    jose.JSONWebKeySet
)

func initSharedKeys() {
	sharedKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(fmt.Sprintf("mockidp: failed to generate RSA key: %v", err))
		}
		sharedRSAKey = key
		sharedJWKS = jose.JSONWebKeySet{
			Keys: []jose.JSONWebKey{
				{
					Key:       &key.PublicKey,
					KeyID:     mockKeyID,
					Algorithm: string(jose.RS256),
					Use:       "sig",
				},
			},
		}
	})
}

// Options configures an in-process mock OIDC identity provider server.
type Options struct {
	// BasePath is the URL path prefix where mock IdP endpoints are served (default "/api/test/mock-idp").
	BasePath string

	// AuthPathPrefix is the application auth route prefix used for login and OIDC callback URLs
	// (default "/api/auth", producing "<AuthPathPrefix>/<provider>/login" and "<AuthPathPrefix>/callback/<provider>").
	AuthPathPrefix string

	// PublicBaseURL overrides the browser-reachable origin for issuer, auth_url, and discovery responses.
	// Falls back to API_URL, APP_URL, or the incoming request Host.
	PublicBaseURL string

	// InternalBaseURL overrides the server-to-server origin for token_url and jwks_url in BuildOIDCConfig.
	// Falls back to PublicBaseURL.
	InternalBaseURL string

	// AppURL overrides the frontend origin used for return_to sanitization and redirect_uri host allowlisting.
	// Falls back to APP_URL config.
	AppURL string

	// DefaultReturnTo is the fallback destination after login when return_to is omitted (default "/").
	DefaultReturnTo string

	// DefaultEmail and DefaultName are used when query/cookie claims omit email or name.
	DefaultEmail string
	DefaultName  string

	// Providers restricts supported provider IDs (default ["google", "microsoft"]).
	Providers []string

	// ExtraStartClaimParams lists additional query parameters that /start copies into signed claims
	// so tests can simulate app-specific behavior (e.g. "allow_public_signup", "accept_tc").
	ExtraStartClaimParams []string

	// ExtraIDTokenClaims optionally copies or transforms raw claims before signing the mock ID token.
	ExtraIDTokenClaims func(claims map[string]any, idTokenClaims map[string]any)

	// TestSecret returns the shared secret gating /start and /authorize.
	// Defaults to TEST_AUTH_SECRET, falling back to CRON_SECRET via goutils/config.
	TestSecret func() string

	// CodeSecret returns the HMAC secret for stateless multi-instance authorization codes.
	// Falls back to TestSecret when nil or empty.
	CodeSecret func() string

	// SanitizeReturnTo customizes return_to validation on /start.
	// Defaults to auth.SanitizeReturnTo(returnTo, appURL, DefaultReturnTo).
	SanitizeReturnTo func(returnTo, appURL string) string
}

// Server implements a mock OIDC Identity Provider compatible with goutils/auth.OIDCRegistry.
type Server struct {
	opts           Options
	basePath       string
	authPathPrefix string
	providers      map[string]bool
	extraParams    map[string]bool
	router         *mux.Router
	authCodes      sync.Map
	usedAuthCodes  sync.Map
}

type statelessMockCode struct {
	Provider  string         `json:"p"`
	ClientID  string         `json:"c"`
	Claims    map[string]any `json:"cl"`
	ExpiresAt int64          `json:"exp"`
	Nonce     string         `json:"n"`
}

type mockCodeInfo struct {
	provider string
	clientID string
	claims   map[string]any
	created  time.Time
}

// New creates a configured mock OIDC Server ready to serve discovery, JWKS, authorize, token, and start endpoints.
func New(opts Options) *Server {
	initSharedKeys()

	basePath := "/" + strings.Trim(strings.TrimSpace(opts.BasePath), "/")
	if basePath == "/" {
		basePath = DefaultBasePath
	}
	authPrefix := "/" + strings.Trim(strings.TrimSpace(opts.AuthPathPrefix), "/")
	if authPrefix == "/" {
		authPrefix = DefaultAuthPathPrefix
	}
	if strings.TrimSpace(opts.DefaultReturnTo) == "" {
		opts.DefaultReturnTo = "/"
	}
	if strings.TrimSpace(opts.DefaultEmail) == "" {
		opts.DefaultEmail = "test@example.com"
	}
	if strings.TrimSpace(opts.DefaultName) == "" {
		opts.DefaultName = "Test User"
	}

	providers := make(map[string]bool)
	if len(opts.Providers) == 0 {
		providers["google"] = true
		providers["microsoft"] = true
	} else {
		for _, p := range opts.Providers {
			if trimmed := strings.TrimSpace(strings.ToLower(p)); trimmed != "" {
				providers[trimmed] = true
			}
		}
	}

	extraParams := make(map[string]bool, len(opts.ExtraStartClaimParams))
	for _, k := range opts.ExtraStartClaimParams {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			extraParams[trimmed] = true
		}
	}

	s := &Server{
		opts:           opts,
		basePath:       basePath,
		authPathPrefix: authPrefix,
		providers:      providers,
		extraParams:    extraParams,
	}

	r := mux.NewRouter()
	r.HandleFunc(basePath+"/{provider}/.well-known/openid-configuration", s.handleDiscovery).Methods(http.MethodGet)
	r.HandleFunc(basePath+"/{provider}/jwks", s.handleJWKS).Methods(http.MethodGet)
	r.HandleFunc(basePath+"/{provider}/authorize", s.handleAuthorize).Methods(http.MethodGet)
	r.HandleFunc(basePath+"/{provider}/token", s.handleToken).Methods(http.MethodPost)
	r.HandleFunc(basePath+"/{provider}/start", s.handleStart).Methods(http.MethodGet)
	s.router = r

	return s
}

// BasePath returns the normalized URL path prefix served by this mock IdP.
func (s *Server) BasePath() string {
	return s.basePath
}

// Handler returns the http.Handler serving all mock OIDC routes under BasePath.
func (s *Server) Handler() http.Handler {
	return s.router
}

// RegisterRoutes mounts mock OIDC routes onto an http.ServeMux under BasePath.
func (s *Server) RegisterRoutes(httpMux *http.ServeMux) {
	httpMux.Handle(s.basePath+"/", s.router)
}

// RegisterGorillaRoutes mounts mock OIDC routes onto a gorilla/mux router.
// When mountPrefix is omitted, BasePath is used (suitable for a root router); pass a stripped
// relative prefix (e.g. "/test/mock-idp") when mounting onto a PathPrefix subrouter.
func (s *Server) RegisterGorillaRoutes(router *mux.Router, mountPrefix ...string) {
	prefix := s.basePath
	if len(mountPrefix) > 0 && strings.TrimSpace(mountPrefix[0]) != "" {
		prefix = "/" + strings.Trim(strings.TrimSpace(mountPrefix[0]), "/")
	}
	router.PathPrefix(prefix + "/").Handler(s.router)
}

// ShouldUseMockRegistry reports whether the current OIDCRegistry is empty or points to production Google OIDC.
func (s *Server) ShouldUseMockRegistry(current *auth.OIDCRegistry) bool {
	if current == nil {
		return true
	}
	if g := current.GetProviderByID("google"); g != nil && g.Config.Issuer == auth.GoogleIssuer {
		return true
	}
	return false
}

// BuildOIDCConfig generates the auth_providers JSON payload pointing at this mock IdP's endpoints.
func (s *Server) BuildOIDCConfig() string {
	publicBase := strings.TrimRight(strings.TrimSpace(s.opts.PublicBaseURL), "/")
	if publicBase == "" {
		publicBase = strings.TrimRight(config.Config().GetConfigString("API_URL"), "/")
	}
	if publicBase == "" {
		publicBase = strings.TrimRight(config.Config().GetConfigString("APP_URL"), "/")
	}
	if publicBase == "" {
		port := strings.TrimSpace(config.Config().GetConfigString("PORT"))
		if port == "" {
			port = "8080"
		}
		publicBase = "http://127.0.0.1:" + port
	}

	internalBase := strings.TrimRight(strings.TrimSpace(s.opts.InternalBaseURL), "/")
	if internalBase == "" {
		internalBase = publicBase
	}

	var entries []auth.AuthProviderConfig
	addProvider := func(id, name, clientID, clientSecret string) {
		entries = append(entries, auth.AuthProviderConfig{
			ID:           id,
			Name:         name,
			Icon:         id,
			Issuer:       publicBase + s.basePath + "/" + id,
			AuthURL:      publicBase + s.basePath + "/" + id + "/authorize",
			TokenURL:     internalBase + s.basePath + "/" + id + "/token",
			JWKSURL:      internalBase + s.basePath + "/" + id + "/jwks",
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectPath: s.authPathPrefix + "/callback/" + id,
			Scopes:       []string{"openid", "email", "profile"},
		})
	}

	if s.providers["google"] {
		addProvider("google", "Google", "mock-google-client-id", "mock-google-client-secret")
	}
	if s.providers["microsoft"] {
		addProvider("microsoft", "Microsoft", "mock-ms-client-id", "mock-ms-client-secret")
	}

	raw, _ := json.MarshalIndent(auth.OIDCConfigPayload{AuthProviders: entries}, "", "  ")
	return string(raw)
}

// InitOIDCRegistry initializes an auth.OIDCRegistry configured for this mock IdP.
func (s *Server) InitOIDCRegistry(ctx context.Context, stateSecret string) (*auth.OIDCRegistry, error) {
	reg, err := auth.InitOIDCRegistry(ctx, s.BuildOIDCConfig())
	if err != nil {
		return nil, err
	}
	if reg.StateSecret == "" && strings.TrimSpace(stateSecret) != "" {
		reg.StateSecret = stateSecret
	}
	return reg, nil
}

func (s *Server) expectedTestSecret() string {
	if s.opts.TestSecret != nil {
		return strings.TrimSpace(s.opts.TestSecret())
	}
	if secret := strings.TrimSpace(config.Config().GetConfigString("TEST_AUTH_SECRET")); secret != "" {
		return secret
	}
	return strings.TrimSpace(config.Config().GetConfigString("CRON_SECRET"))
}

func (s *Server) mockCodeSecret() string {
	if s.opts.CodeSecret != nil {
		if sec := strings.TrimSpace(s.opts.CodeSecret()); sec != "" {
			return sec
		}
	}
	return s.expectedTestSecret()
}

// ValidateTestSecret validates ?secret=, X-Test-Secret, or Authorization: Bearer <secret> against the configured secret.
// Fails closed if no test secret is configured.
func (s *Server) ValidateTestSecret(r *http.Request) bool {
	expected := s.expectedTestSecret()
	if expected == "" {
		return false
	}
	check := func(val string) bool {
		return subtle.ConstantTimeCompare([]byte(val), []byte(expected)) == 1
	}

	if sVal := r.URL.Query().Get("secret"); sVal != "" && check(sVal) {
		return true
	}
	if hVal := r.Header.Get("X-Test-Secret"); hVal != "" && check(hVal) {
		return true
	}
	authHdr := r.Header.Get("Authorization")
	if strings.HasPrefix(authHdr, "Bearer ") && check(strings.TrimPrefix(authHdr, "Bearer ")) {
		return true
	}
	return false
}

func (s *Server) resolveAppURL() string {
	if appURL := strings.TrimRight(strings.TrimSpace(s.opts.AppURL), "/"); appURL != "" {
		return appURL
	}
	return strings.TrimRight(strings.TrimSpace(config.Config().GetConfigString("APP_URL")), "/")
}

func (s *Server) sanitizeReturnTo(returnTo, appURL string) string {
	if s.opts.SanitizeReturnTo != nil {
		return s.opts.SanitizeReturnTo(returnTo, appURL)
	}
	return auth.SanitizeReturnTo(returnTo, appURL, s.opts.DefaultReturnTo)
}

func (s *Server) getIssuer(r *http.Request, provider string) string {
	baseURL := strings.TrimRight(strings.TrimSpace(s.opts.PublicBaseURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(config.Config().GetConfigString("API_URL"), "/")
	}
	if baseURL == "" {
		baseURL = strings.TrimRight(config.Config().GetConfigString("APP_URL"), "/")
	}
	if baseURL != "" {
		return fmt.Sprintf("%s%s/%s", baseURL, s.basePath, provider)
	}

	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	return fmt.Sprintf("%s://%s%s/%s", scheme, host, s.basePath, provider)
}

func signClaimsCookie(claimsBytes []byte, secret string) string {
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(claimsBytes)
	sig := hex.EncodeToString(mac.Sum(nil))
	return hex.EncodeToString(claimsBytes) + "." + sig
}

func verifyClaimsCookie(cookieVal string, secret string) ([]byte, bool) {
	if secret == "" || cookieVal == "" {
		return nil, false
	}
	parts := strings.SplitN(cookieVal, ".", 2)
	if len(parts) != 2 {
		return nil, false
	}
	claimsBytes, err := hex.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(claimsBytes)
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[1]), []byte(expectedSig)) {
		return nil, false
	}
	return claimsBytes, true
}

func encodeMockAuthCode(info statelessMockCode, secret string) (string, error) {
	payloadBytes, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payloadBytes)
	sig := hex.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func decodeMockAuthCode(code, secret string) (*statelessMockCode, bool) {
	if secret == "" || code == "" {
		return nil, false
	}
	parts := strings.SplitN(code, ".", 2)
	if len(parts) != 2 {
		return nil, false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payloadBytes)
	expectedSig := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) != 1 {
		return nil, false
	}
	var info statelessMockCode
	if err := json.Unmarshal(payloadBytes, &info); err != nil {
		return nil, false
	}
	return &info, true
}

func (s *Server) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	provider := mux.Vars(r)["provider"]
	if !s.providers[provider] {
		httputil.WriteJSONError(w, "invalid or unsupported auth provider", http.StatusBadRequest)
		return
	}
	issuer := s.getIssuer(r, provider)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/authorize",
		"token_endpoint":                        issuer + "/token",
		"jwks_uri":                              issuer + "/jwks",
		"response_types_supported":              []string{"code", "id_token"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (s *Server) handleJWKS(w http.ResponseWriter, r *http.Request) {
	provider := mux.Vars(r)["provider"]
	if !s.providers[provider] {
		httputil.WriteJSONError(w, "invalid or unsupported auth provider", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sharedJWKS)
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if !s.ValidateTestSecret(r) {
		httputil.WriteJSONError(w, "forbidden: valid test secret required to initiate mock login", http.StatusForbidden)
		return
	}

	provider := mux.Vars(r)["provider"]
	if !s.providers[provider] {
		httputil.WriteJSONError(w, "invalid or unsupported auth provider", http.StatusBadRequest)
		return
	}

	query := r.URL.Query()
	claims := make(map[string]any)
	if email := strings.TrimSpace(strings.ToLower(query.Get("email"))); email != "" {
		claims["email"] = email
	}
	if name := strings.TrimSpace(query.Get("name")); name != "" {
		claims["name"] = name
	}
	if query.Has("email_verified") {
		claims["email_verified"] = query.Get("email_verified") == "true"
	} else {
		claims["email_verified"] = true
	}
	for _, stdKey := range []string{"sub", "xms_edov", "tid", "oid", "upn"} {
		if query.Has(stdKey) {
			claims[stdKey] = query.Get(stdKey)
		}
	}
	for paramKey := range s.extraParams {
		if query.Has(paramKey) {
			claims[paramKey] = query.Get(paramKey)
		}
	}

	claimsBytes, _ := json.Marshal(claims)
	signedVal := signClaimsCookie(claimsBytes, s.expectedTestSecret())
	isSecure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     ClaimsCookieName,
		Value:    signedVal,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   300,
	})

	returnTo := s.sanitizeReturnTo(query.Get("return_to"), s.resolveAppURL())
	loginURL := fmt.Sprintf("%s/%s/login?return_to=%s", s.authPathPrefix, provider, url.QueryEscape(returnTo))
	http.Redirect(w, r, loginURL, http.StatusFound)
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	provider := mux.Vars(r)["provider"]
	if !s.providers[provider] {
		httputil.WriteJSONError(w, "invalid or unsupported auth provider", http.StatusBadRequest)
		return
	}

	redirectURI := r.URL.Query().Get("redirect_uri")
	state := r.URL.Query().Get("state")
	if redirectURI == "" {
		httputil.WriteJSONError(w, "missing redirect_uri", http.StatusBadRequest)
		return
	}

	parsedRedirect, err := url.Parse(redirectURI)
	if err != nil {
		httputil.WriteJSONError(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	expectedCallbackPath := s.authPathPrefix + "/callback/" + provider
	if parsedRedirect.Path != expectedCallbackPath {
		httputil.WriteJSONError(w, "invalid redirect_uri path", http.StatusBadRequest)
		return
	}
	if parsedRedirect.IsAbs() {
		allowedHosts := map[string]bool{
			r.Host: true,
		}
		for _, candidate := range []string{
			s.resolveAppURL(),
			strings.TrimSpace(s.opts.PublicBaseURL),
			strings.TrimSpace(config.Config().GetConfigString("API_URL")),
		} {
			if candidate != "" {
				if u, err := url.Parse(candidate); err == nil && u.Host != "" {
					allowedHosts[u.Host] = true
				}
			}
		}
		if !allowedHosts[parsedRedirect.Host] {
			httputil.WriteJSONError(w, "forbidden: redirect_uri host not allowed", http.StatusForbidden)
			return
		}
	}

	claims := make(map[string]any)
	hasValidSecret := false

	if c, err := r.Cookie(ClaimsCookieName); err == nil && c.Value != "" {
		if rawClaims, ok := verifyClaimsCookie(c.Value, s.expectedTestSecret()); ok {
			_ = json.Unmarshal(rawClaims, &claims)
			hasValidSecret = true
		}
	}
	if !hasValidSecret && s.ValidateTestSecret(r) {
		hasValidSecret = true
	}
	if !hasValidSecret {
		httputil.WriteJSONError(w, "forbidden: mock authentication unauthorized without valid test secret", http.StatusForbidden)
		return
	}

	// Clear one-shot claims cookie
	isSecure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     ClaimsCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	// Explicit query params override cookie claims
	for k, v := range r.URL.Query() {
		if len(v) > 0 && k != "redirect_uri" && k != "state" && k != "client_id" && k != "response_type" && k != "scope" && k != "secret" {
			claims[k] = v[0]
		}
	}

	now := time.Now()
	nowUnix := now.Unix()
	s.authCodes.Range(func(key, value any) bool {
		if info, ok := value.(*mockCodeInfo); ok && now.Sub(info.created) > 5*time.Minute {
			s.authCodes.Delete(key)
		}
		return true
	})
	s.usedAuthCodes.Range(func(key, value any) bool {
		if exp, ok := value.(int64); ok && nowUnix > exp {
			s.usedAuthCodes.Delete(key)
		}
		return true
	})

	b := make([]byte, 16)
	_, _ = rand.Read(b)
	nonce := hex.EncodeToString(b)
	clientID := r.URL.Query().Get("client_id")
	code := nonce
	if codeSecret := s.mockCodeSecret(); codeSecret != "" {
		if signedCode, err := encodeMockAuthCode(statelessMockCode{
			Provider:  provider,
			ClientID:  clientID,
			Claims:    claims,
			ExpiresAt: now.Add(5 * time.Minute).Unix(),
			Nonce:     nonce,
		}, codeSecret); err == nil {
			code = signedCode
		}
	}
	if code == nonce {
		s.authCodes.Store(code, &mockCodeInfo{
			provider: provider,
			clientID: clientID,
			claims:   claims,
			created:  now,
		})
	}

	targetURL := redirectURI
	sep := "?"
	if strings.Contains(targetURL, "?") {
		sep = "&"
	}
	targetURL += fmt.Sprintf("%scode=%s&state=%s", sep, url.QueryEscape(code), url.QueryEscape(state))
	http.Redirect(w, r, targetURL, http.StatusFound)
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	provider := mux.Vars(r)["provider"]
	if !s.providers[provider] {
		httputil.WriteJSONError(w, "invalid or unsupported auth provider", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	code := r.FormValue("code")

	var codeClaims map[string]any
	var codeClientID string

	if codeInfo, ok := decodeMockAuthCode(code, s.mockCodeSecret()); ok {
		if time.Now().Unix() > codeInfo.ExpiresAt {
			httputil.WriteJSONError(w, "authorization code has expired", http.StatusBadRequest)
			return
		}
		if codeInfo.Provider != provider {
			httputil.WriteJSONError(w, "invalid authorization code provider", http.StatusBadRequest)
			return
		}
		if _, alreadyUsed := s.usedAuthCodes.LoadOrStore(code, codeInfo.ExpiresAt); alreadyUsed {
			httputil.WriteJSONError(w, "authorization code already used", http.StatusBadRequest)
			return
		}
		codeClaims = codeInfo.Claims
		codeClientID = codeInfo.ClientID
	} else {
		val, ok := s.authCodes.LoadAndDelete(code)
		if !ok {
			httputil.WriteJSONError(w, "invalid or expired authorization code", http.StatusBadRequest)
			return
		}
		info := val.(*mockCodeInfo)
		if time.Since(info.created) > 5*time.Minute {
			httputil.WriteJSONError(w, "authorization code has expired", http.StatusBadRequest)
			return
		}
		codeClaims = info.claims
		codeClientID = info.clientID
	}

	issuer := s.getIssuer(r, provider)
	claims := codeClaims

	email, _ := claims["email"].(string)
	if email == "" {
		email = s.opts.DefaultEmail
	}
	name, _ := claims["name"].(string)
	if name == "" {
		name = s.opts.DefaultName
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		sub = "mock-" + email
	}

	clientID := r.FormValue("client_id")
	if clientID == "" {
		if u, _, ok := r.BasicAuth(); ok && u != "" {
			clientID = u
		}
	}
	if clientID == "" {
		clientID = codeClientID
	}
	if clientID == "" {
		if provider == "microsoft" {
			clientID = "mock-ms-client-id"
		} else {
			clientID = "mock-google-client-id"
		}
	}

	now := time.Now()
	idTokenClaims := map[string]any{
		"iss":           issuer,
		"sub":           sub,
		"aud":           clientID,
		"exp":           now.Add(1 * time.Hour).Unix(),
		"iat":           now.Unix(),
		auth.ClaimEmail: email,
		auth.ClaimName:  name,
	}

	if ev, exists := claims["email_verified"]; exists {
		idTokenClaims[auth.ClaimEmailVerified] = ev
	} else {
		idTokenClaims[auth.ClaimEmailVerified] = true
	}

	if provider == "microsoft" {
		if tid, exists := claims["tid"]; exists {
			idTokenClaims[auth.ClaimTenantID] = tid
		} else {
			idTokenClaims[auth.ClaimTenantID] = "mock-ms-tenant-id"
		}
		if oid, exists := claims["oid"]; exists {
			idTokenClaims[auth.ClaimObjectID] = oid
		} else {
			idTokenClaims[auth.ClaimObjectID] = "mock-ms-oid"
		}
		if xms, exists := claims["xms_edov"]; exists {
			idTokenClaims[auth.ClaimEmailDomainOwnerVerified] = xms
		} else {
			idTokenClaims[auth.ClaimEmailDomainOwnerVerified] = "1"
		}
		if upn, exists := claims["upn"]; exists {
			idTokenClaims[auth.ClaimUPN] = upn
		}
	}

	if s.opts.ExtraIDTokenClaims != nil {
		s.opts.ExtraIDTokenClaims(claims, idTokenClaims)
	}

	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: sharedRSAKey},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", mockKeyID),
	)
	if err != nil {
		slog.ErrorContext(r.Context(), "mockidp: failed to create signer for mock ID token", "error", err)
		httputil.WriteJSONError(w, "failed to sign ID token", http.StatusInternalServerError)
		return
	}

	rawJWT, err := jwt.Signed(sig).Claims(idTokenClaims).Serialize()
	if err != nil {
		slog.ErrorContext(r.Context(), "mockidp: failed to serialize mock ID token", "error", err)
		httputil.WriteJSONError(w, "failed to serialize ID token", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "mock-access-token",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     rawJWT,
	})
}
