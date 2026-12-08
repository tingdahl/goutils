package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/httputil"
	"golang.org/x/oauth2"
)

// PublicProviderInfo exposes safe metadata for OIDC login buttons without sensitive secrets.
type PublicProviderInfo struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Icon         string `json:"icon,omitempty"`
	RedirectPath string `json:"redirect_path,omitempty"`
}

// PublicProviders extracts safe public metadata from an OIDC registry.
func (r *OIDCRegistry) PublicProviders() []PublicProviderInfo {
	if r == nil || len(r.Providers) == 0 {
		return []PublicProviderInfo{}
	}

	result := make([]PublicProviderInfo, 0, len(r.Providers))
	for _, p := range r.Providers {
		result = append(result, PublicProviderInfo{
			ID:           p.Config.ID,
			Name:         p.Config.Name,
			Icon:         p.Config.Icon,
			RedirectPath: p.Config.RedirectPath,
		})
	}
	return result
}

// AuthRoutesOptions configures the standard OIDC routes mounted by OIDCRegistry.
type AuthRoutesOptions struct {
	// PathPrefix is the required URL prefix for authentication routes (e.g. "/api/auth").
	// Caller must provide this prefix; there are no defaults.
	PathPrefix string

	// DefaultReturnTo is where to redirect after successful callback if no return_to parameter is given.
	// Defaults to "/".
	DefaultReturnTo string

	// AppURL is the authoritative frontend application origin used to validate return_to targets
	// (e.g. "https://app.example.com"). When empty, LoginHandler preserves relative or caller-handled
	// return_to values so OnSuccess can validate them.
	AppURL string

	// APIBaseURL overrides the external origin used when building the OIDC redirect_uri
	// (for example, "https://api.example.com"). When empty, r.Host is used (never X-Forwarded-Host).
	APIBaseURL string

	// EnablePKCETokenProxy enables the unauthenticated POST <PathPrefix>/token PKCE proxy endpoint.
	// Disabled by default (returns 404).
	EnablePKCETokenProxy bool

	// OnSuccess is an optional hook called on successful authentication callback.
	// If nil, the handler redirects to returnTo with "#token=<rawIDToken>".
	OnSuccess func(w http.ResponseWriter, r *http.Request, provider *RegisteredProvider, rawIDToken string, returnTo string)
}

func (r *OIDCRegistry) getProvider(req *http.Request) *RegisteredProvider {
	if r == nil {
		return nil
	}

	id := httputil.GetRouteParam(req, "id")
	if id == "" {
		return nil
	}

	return r.GetProviderByID(id)
}

func (r *OIDCRegistry) getRedirectURI(req *http.Request, p *RegisteredProvider, opts *AuthRoutesOptions) string {
	redirectPath := p.Config.RedirectPath
	if redirectPath == "" {
		panic(fmt.Sprintf("auth: provider %q has no RedirectPath configured", p.Config.ID))
	}

	if opts != nil && strings.TrimSpace(opts.APIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/") + redirectPath
	}

	scheme := "http"
	if req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}

	return fmt.Sprintf("%s://%s%s", scheme, req.Host, redirectPath)
}

func (r *OIDCRegistry) signStatePayload(payload string) string {
	mac := hmac.New(sha256.New, r.getStateKey())
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (r *OIDCRegistry) verifyStateSignature(state string) (string, bool) {
	idx := strings.LastIndex(state, ":")
	if idx <= 0 || idx+1 >= len(state) {
		return "", false
	}
	payload := state[:idx]
	sig := state[idx+1:]
	expected := r.signStatePayload(payload)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return "", false
	}
	return payload, true
}

func (r *OIDCRegistry) getClientSecret(p *RegisteredProvider) string {
	secret := p.ClientSecret
	if secret == "" && p.Config.SecretName != "" {
		secret = config.Config().GetConfigString(p.Config.SecretName)
	}
	if secret == "" && p.Config.ClientSecret != "" {
		secret = p.Config.ClientSecret
	}
	return secret
}

// LoginHandler returns an HTTP handler that initiates OIDC login by redirecting to the provider.
func (r *OIDCRegistry) LoginHandler(opts *AuthRoutesOptions) http.HandlerFunc {
	defaultReturnTo := "/"
	if opts != nil && opts.DefaultReturnTo != "" {
		defaultReturnTo = opts.DefaultReturnTo
	}

	return func(w http.ResponseWriter, req *http.Request) {
		if r == nil || len(r.Providers) == 0 {
			http.Error(w, "OIDC authentication is not configured on this server", http.StatusServiceUnavailable)
			return
		}

		p := r.getProvider(req)
		if p == nil {
			http.Error(w, "Authentication provider not found", http.StatusNotFound)
			return
		}

		if err := p.EnsureInitialized(req.Context()); err != nil || p.Provider == nil {
			http.Error(w, "Provider endpoint not initialized", http.StatusInternalServerError)
			return
		}

		isSecure := req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https"

		returnTo := strings.TrimSpace(req.URL.Query().Get("return_to"))
		if returnTo == "" || strings.ContainsAny(returnTo, "\r\n\t\\") {
			returnTo = defaultReturnTo
		}
		if opts != nil && strings.TrimSpace(opts.AppURL) != "" {
			returnTo = sanitizeWithOpts(returnTo, defaultReturnTo, opts)
		}

		// Generate random state token with encoded returnTo payload and HMAC signature
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		randomHex := hex.EncodeToString(b)
		exp := time.Now().Add(15 * time.Minute).Unix()
		returnToB64 := base64.RawURLEncoding.EncodeToString([]byte(returnTo))
		payload := fmt.Sprintf("%s:%d:%s:%s", p.Config.ID, exp, randomHex, returnToB64)
		state := payload + ":" + r.signStatePayload(payload)

		cookieName := "oidc_state_" + p.Config.ID
		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    state,
			Path:     "/",
			HttpOnly: true,
			Secure:   isSecure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   900,
		})

		http.SetCookie(w, &http.Cookie{
			Name:     "oidc_return_to",
			Value:    returnTo,
			Path:     "/",
			HttpOnly: true,
			Secure:   isSecure,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   900,
		})

		redirectURI := r.getRedirectURI(req, p, opts)
		clientSecret := r.getClientSecret(p)

		scopes := p.Config.Scopes
		if len(scopes) == 0 {
			scopes = []string{"openid", "email", "profile"}
		}
		hasOpenID := false
		for _, sc := range scopes {
			if sc == "openid" {
				hasOpenID = true
				break
			}
		}
		if !hasOpenID {
			scopes = append([]string{"openid"}, scopes...)
		}

		oauth2Config := &oauth2.Config{
			ClientID:     p.Config.ClientID,
			ClientSecret: clientSecret,
			Endpoint:     p.Provider.Endpoint(),
			RedirectURL:  redirectURI,
			Scopes:       scopes,
		}

		authURL := oauth2Config.AuthCodeURL(state)
		http.Redirect(w, req, authURL, http.StatusFound)
	}
}

// CallbackHandler returns an HTTP handler that processes OIDC callbacks and verifies the ID token.
func (r *OIDCRegistry) CallbackHandler(opts *AuthRoutesOptions) http.HandlerFunc {
	defaultReturnTo := "/"
	if opts != nil && opts.DefaultReturnTo != "" {
		defaultReturnTo = opts.DefaultReturnTo
	}

	return func(w http.ResponseWriter, req *http.Request) {
		if r == nil || len(r.Providers) == 0 {
			http.Error(w, "OIDC authentication is not configured on this server", http.StatusServiceUnavailable)
			return
		}

		p := r.getProvider(req)
		if p == nil {
			http.Error(w, "Authentication provider not found for callback", http.StatusNotFound)
			return
		}

		if errParam := req.URL.Query().Get("error"); errParam != "" {
			errDesc := req.URL.Query().Get("error_description")
			slog.Warn("Identity provider returned error", "provider", p.Config.ID, "error", errParam, "desc", errDesc)
			http.Error(w, "Authentication failed", http.StatusBadRequest)
			return
		}

		state := req.URL.Query().Get("state")
		if state == "" {
			http.Error(w, "Missing state parameter", http.StatusBadRequest)
			return
		}

		isSecure := req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https"
		cookieName := "oidc_state_" + p.Config.ID
		stateCookie, cookieErr := req.Cookie(cookieName)
		if cookieErr != nil || stateCookie == nil || stateCookie.Value == "" {
			http.Error(w, "Missing or invalid state cookie", http.StatusBadRequest)
			return
		}
		if subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(state)) != 1 {
			http.Error(w, "State mismatch error", http.StatusBadRequest)
			return
		}

		payload, ok := r.verifyStateSignature(state)
		if !ok {
			http.Error(w, "Invalid state signature", http.StatusBadRequest)
			return
		}
		parts := strings.Split(payload, ":")
		if len(parts) < 2 || parts[0] != p.Config.ID {
			http.Error(w, "Invalid state payload", http.StatusBadRequest)
			return
		}
		exp, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || time.Now().Unix() > exp {
			http.Error(w, "State has expired", http.StatusBadRequest)
			return
		}

		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   isSecure,
			SameSite: http.SameSiteLaxMode,
		})

		code := req.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code in callback", http.StatusBadRequest)
			return
		}

		if err := p.EnsureInitialized(req.Context()); err != nil || p.Provider == nil {
			http.Error(w, "Provider endpoint not initialized", http.StatusInternalServerError)
			return
		}

		redirectURI := r.getRedirectURI(req, p, opts)
		clientSecret := r.getClientSecret(p)

		oauth2Config := &oauth2.Config{
			ClientID:     p.Config.ClientID,
			ClientSecret: clientSecret,
			Endpoint:     p.Provider.Endpoint(),
			RedirectURL:  redirectURI,
			Scopes:       p.Config.Scopes,
		}

		oauth2Token, err := oauth2Config.Exchange(req.Context(), code)
		if err != nil {
			slog.Error("Failed to exchange authorization code for token", "provider", p.Config.ID, "error", err)
			http.Error(w, "Failed to exchange authorization code with identity provider", http.StatusBadGateway)
			return
		}

		rawIDToken, ok := oauth2Token.Extra("id_token").(string)
		if !ok || rawIDToken == "" {
			slog.Error("Identity provider response missing id_token", "provider", p.Config.ID)
			http.Error(w, "Identity provider did not return an id_token", http.StatusBadGateway)
			return
		}

		if p.Verifier != nil {
			if _, err := p.Verifier.Verify(req.Context(), rawIDToken); err != nil {
				slog.Error("Failed to verify ID token", "provider", p.Config.ID, "error", err)
				http.Error(w, "Failed to verify ID token", http.StatusUnauthorized)
				return
			}
		}

		returnTo := defaultReturnTo
		if retCookie, err := req.Cookie("oidc_return_to"); err == nil && retCookie.Value != "" {
			returnTo = retCookie.Value
			http.SetCookie(w, &http.Cookie{
				Name:     "oidc_return_to",
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: true,
				Secure:   isSecure,
				SameSite: http.SameSiteLaxMode,
			})
		} else {
			// Fallback: extract return_to from verified state payload
			if len(parts) >= 4 {
				if decoded, err := base64.RawURLEncoding.DecodeString(parts[3]); err == nil && len(decoded) > 0 {
					returnTo = string(decoded)
				}
			}
		}

		if opts != nil && opts.OnSuccess != nil {
			opts.OnSuccess(w, req, p, rawIDToken, returnTo)
			return
		}

		safeReturn := sanitizeWithOpts(returnTo, defaultReturnTo, opts)
		targetURL := fmt.Sprintf("%s#token=%s", safeReturn, url.QueryEscape(rawIDToken))
		http.Redirect(w, req, targetURL, http.StatusFound)
	}
}

func sanitizeWithOpts(returnTo, defaultReturnTo string, opts *AuthRoutesOptions) string {
	appURL := ""
	if opts != nil {
		appURL = strings.TrimSpace(opts.AppURL)
	}
	fallbackPath := "/"
	if strings.TrimSpace(defaultReturnTo) != "" {
		if u, err := url.Parse(strings.TrimSpace(defaultReturnTo)); err == nil && u.Scheme != "" && u.Host != "" {
			if appURL == "" {
				appURL = fmt.Sprintf("%s://%s", u.Scheme, u.Host)
			}
			if u.Path != "" {
				fallbackPath = u.Path
			}
		} else {
			fallbackPath = defaultReturnTo
		}
	}
	return SanitizeReturnTo(returnTo, appURL, fallbackPath)
}

// TokenHandler handles POST token exchange proxy requests (for client-side PKCE flows).
func (r *OIDCRegistry) TokenHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		req.Body = http.MaxBytesReader(w, req.Body, 64<<10)
		if err := req.ParseForm(); err != nil {
			http.Error(w, "Failed to parse form", http.StatusBadRequest)
			return
		}

		code := req.FormValue("code")
		codeVerifier := req.FormValue("code_verifier")
		redirectURI := req.FormValue("redirect_uri")
		grantType := req.FormValue("grant_type")
		clientID := req.FormValue("client_id")
		providerID := req.FormValue("provider_id")

		if code == "" {
			http.Error(w, "Missing code", http.StatusBadRequest)
			return
		}
		if grantType == "" {
			grantType = "authorization_code"
		}

		p := r.getProvider(req)
		if p == nil && providerID != "" && r != nil {
			p = r.GetProviderByID(providerID)
		}
		if p == nil && clientID != "" && r != nil {
			p = r.GetProviderByClientID(clientID)
		}
		if p == nil && r != nil && len(r.Providers) == 1 {
			p = &r.Providers[0]
		}

		if p != nil {
			_ = p.EnsureInitialized(req.Context())
		}
		if p == nil || p.Provider == nil {
			http.Error(w, "Unable to resolve identity provider", http.StatusBadRequest)
			return
		}

		tokenURL := p.Provider.Endpoint().TokenURL
		clientSecret := r.getClientSecret(p)
		if clientID == "" {
			clientID = p.Config.ClientID
		}

		form := url.Values{}
		form.Set("grant_type", grantType)
		form.Set("code", code)
		form.Set("client_id", clientID)
		if clientSecret != "" {
			form.Set("client_secret", clientSecret)
		}
		if codeVerifier != "" {
			form.Set("code_verifier", codeVerifier)
		}
		if redirectURI != "" {
			form.Set("redirect_uri", redirectURI)
		}

		upstreamReq, err := http.NewRequestWithContext(req.Context(), http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			http.Error(w, "Failed to create upstream token request", http.StatusInternalServerError)
			return
		}
		upstreamReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		upstreamReq.Header.Set("Accept", "application/json")

		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(upstreamReq)
		if err != nil {
			slog.Error("Failed to proxy token request to identity provider", "error", err)
			http.Error(w, "Failed to connect to identity provider", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			http.Error(w, "Failed to read response from identity provider", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
	}
}

// RegisterRoutes registers standard OIDC authentication endpoints onto a gorilla/mux router.
// PathPrefix is required in opts (e.g. "/api/auth"). There are no defaults.
func (r *OIDCRegistry) RegisterRoutes(router *mux.Router, opts *AuthRoutesOptions) {
	if opts == nil || strings.TrimSpace(opts.PathPrefix) == "" {
		panic("auth: AuthRoutesOptions.PathPrefix is required")
	}
	prefix := strings.TrimRight(strings.TrimSpace(opts.PathPrefix), "/")
	if prefix == "" || !strings.HasPrefix(prefix, "/") {
		panic(`auth: AuthRoutesOptions.PathPrefix must start with /`)
	}

	// Set RedirectPath on any provider that has not configured a custom one.
	for i := range r.Providers {
		if r.Providers[i].Config.RedirectPath == "" {
			r.Providers[i].Config.RedirectPath = prefix + "/callback/" + r.Providers[i].Config.ID
		}
	}

	loginHandler := r.LoginHandler(opts)
	callbackHandler := r.CallbackHandler(opts)

	// Login routes
	router.HandleFunc(prefix+"/{id}/login", loginHandler).Methods(http.MethodGet)

	// Callback routes
	router.HandleFunc(prefix+"/callback/{id}", callbackHandler).Methods(http.MethodGet)

	// Also register explicit custom RedirectPath for any provider if configured differently
	for i := range r.Providers {
		p := &r.Providers[i]
		expectedCallback := prefix + "/callback/" + p.Config.ID
		if p.Config.RedirectPath != "" && p.Config.RedirectPath != expectedCallback {
			router.HandleFunc(p.Config.RedirectPath, callbackHandler).Methods(http.MethodGet)
		}
	}

	// Token proxy route (disabled by default; opt-in for browser PKCE flows)
	if opts.EnablePKCETokenProxy {
		tokenHandler := r.TokenHandler()
		router.HandleFunc(prefix+"/token", tokenHandler).Methods(http.MethodPost)
	}
}
