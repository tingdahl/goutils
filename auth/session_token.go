package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tingdahl/goutils/httputil"
	"github.com/tingdahl/goutils/jwt"
)

const (
	// TokenTypUserSession is the typ claim for user application session tokens.
	TokenTypUserSession = "user_session"

	// DefaultUserSessionDuration is the standard validity for an active user session token (12 hours).
	DefaultUserSessionDuration = 12 * time.Hour

	// DefaultUserRenewalThreshold is the remaining TTL window during which active requests trigger rolling renewal (4 hours).
	DefaultUserRenewalThreshold = 4 * time.Hour

	// DefaultMaxSessionLifetime caps total rolling session lifetime from initial authentication (14 days).
	DefaultMaxSessionLifetime = 14 * 24 * time.Hour

	// HeaderRenewedToken is the HTTP response header delivering rolling renewal tokens.
	HeaderRenewedToken = "X-Renewed-Token"
)

// UserSessionClaims defines claims embedded in an application session bearer token.
// The user ID (sub) is the sole identity key; user profile data (email, name, roles) is
// authoritatively retrieved from the database/storage by the user resolver on each request.
type UserSessionClaims struct {
	Typ      string `json:"typ"`                 // "user_session"
	Sub      string `json:"sub"`                 // User ID / UUID
	Provider string `json:"provider,omitempty"`  // e.g. "google", "microsoft"
	Iat      int64  `json:"iat"`
	Exp      int64  `json:"exp"`
	AuthTime int64  `json:"auth_time,omitempty"` // Original login unix timestamp; preserved across rolling renewals
}

// SessionTokenManager manages generation and verification of user session tokens.
type SessionTokenManager struct {
	Secret             string
	SecondarySecret    string
	SessionDuration    time.Duration
	RenewalThreshold   time.Duration
	MaxSessionLifetime time.Duration
}

// NewSessionTokenManager initializes a SessionTokenManager with default durations.
func NewSessionTokenManager(secret string) *SessionTokenManager {
	return &SessionTokenManager{
		Secret:             secret,
		SessionDuration:    DefaultUserSessionDuration,
		RenewalThreshold:   DefaultUserRenewalThreshold,
		MaxSessionLifetime: DefaultMaxSessionLifetime,
	}
}

func (tm *SessionTokenManager) secrets() []string {
	if tm.SecondarySecret != "" {
		return []string{tm.Secret, tm.SecondarySecret}
	}
	return []string{tm.Secret}
}

func (tm *SessionTokenManager) maxLifetime() time.Duration {
	if tm.MaxSessionLifetime > 0 {
		return tm.MaxSessionLifetime
	}
	return DefaultMaxSessionLifetime
}

// MintUserSessionToken creates a signed user application session JWT valid for SessionDuration.
func (tm *SessionTokenManager) MintUserSessionToken(userID, provider string) (string, error) {
	return tm.MintUserSessionTokenWithTTL(userID, provider, tm.SessionDuration)
}

// MintUserSessionTokenWithTTL creates a signed user session JWT valid for the specified TTL.
func (tm *SessionTokenManager) MintUserSessionTokenWithTTL(userID, provider string, ttl time.Duration) (string, error) {
	return tm.mintSessionToken(userID, provider, time.Now().Unix(), ttl)
}

// MintRenewedUserSessionToken creates a renewed user session JWT preserving the original AuthTime.
func (tm *SessionTokenManager) MintRenewedUserSessionToken(userID, provider string, authTime int64, ttl time.Duration) (string, error) {
	if authTime <= 0 {
		authTime = time.Now().Unix()
	}
	return tm.mintSessionToken(userID, provider, authTime, ttl)
}

func (tm *SessionTokenManager) mintSessionToken(userID, provider string, authTime int64, ttl time.Duration) (string, error) {
	if tm.Secret == "" {
		return "", jwt.ErrMissingSecret
	}
	now := time.Now()
	claims := UserSessionClaims{
		Typ:      TokenTypUserSession,
		Sub:      strings.TrimSpace(userID),
		Provider: strings.TrimSpace(provider),
		Iat:      now.Unix(),
		Exp:      now.Add(ttl).Unix(),
		AuthTime: authTime,
	}
	return jwt.Sign(claims, tm.Secret)
}

// VerifyUserSessionToken validates a session JWT, checks signature, expiration, and max lifetime, and extracts claims.
func (tm *SessionTokenManager) VerifyUserSessionToken(tokenStr string) (*UserSessionClaims, error) {
	if tm.Secret == "" {
		return nil, jwt.ErrMissingSecret
	}
	var claims UserSessionClaims
	if err := jwt.VerifyWithSecretsRequireExp(tokenStr, tm.secrets(), &claims); err != nil {
		return nil, err
	}
	if claims.Typ != TokenTypUserSession {
		return nil, fmt.Errorf("%w: unexpected token type %q", jwt.ErrInvalidToken, claims.Typ)
	}
	authTime := claims.AuthTime
	if authTime == 0 {
		authTime = claims.Iat
	}
	if authTime <= 0 || time.Since(time.Unix(authTime, 0)) > tm.maxLifetime() {
		return nil, jwt.ErrTokenExpired
	}
	return &claims, nil
}

// BuildSessionRedirect constructs a redirect URL with the session token in the URL fragment (#token=...).
// Delivering tokens in the hash fragment ensures tokens are never logged in server access logs or leaked via Referer headers.
func BuildSessionRedirect(targetURL, sessionToken string) string {
	return fmt.Sprintf("%s#token=%s", targetURL, sessionToken)
}

// BuildAuthErrorRedirect constructs a redirect URL conveying error details strictly in the URL fragment.
// Conveying error details in the fragment prevents sensitive parameters (such as email, provider)
// from ever appearing in server access logs, CDN logs, or leaking through Referer headers.
func BuildAuthErrorRedirect(targetURL, errorCode, provider, email string) string {
	fragParams := url.Values{}
	fragParams.Set("error", errorCode)
	if provider != "" {
		fragParams.Set("error_provider", provider)
	}
	if email != "" {
		fragParams.Set("error_email", email)
	}
	return fmt.Sprintf("%s#%s", targetURL, fragParams.Encode())
}

// SessionUserResolver resolves application-specific user data from UserSessionClaims.
type SessionUserResolver interface {
	ResolveSessionUser(ctx context.Context, claims *UserSessionClaims) (context.Context, error)
}

// SessionAuthMiddleware creates HTTP middleware requiring a valid application session token.
// Supports active rolling renewal via X-Renewed-Token header when the token enters the renewal threshold.
func SessionAuthMiddleware(tm *SessionTokenManager, resolver SessionUserResolver, logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if resolver == nil {
		panic("auth: resolver cannot be nil in SessionAuthMiddleware")
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get(AuthorizationHeader)
			if authHeader == "" || !strings.HasPrefix(authHeader, BearerPrefix) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}

			tokenStr := strings.TrimPrefix(authHeader, BearerPrefix)
			claims, err := tm.VerifyUserSessionToken(tokenStr)
			if err != nil {
				if errors.Is(err, jwt.ErrTokenExpired) {
					logger.WarnContext(r.Context(), "User session token has expired", "error", err)
					http.Error(w, "Unauthorized: Session expired", http.StatusUnauthorized)
					return
				}
				logger.WarnContext(r.Context(), "Invalid session token", "error", err)
				http.Error(w, "Unauthorized: Invalid Token", http.StatusUnauthorized)
				return
			}

			// Active rolling renewal: if token is nearing expiration, issue an updated token
			// capped by the maximum absolute session lifetime.
			remaining := time.Until(time.Unix(claims.Exp, 0))
			if remaining > 0 && remaining <= tm.RenewalThreshold {
				authTime := claims.AuthTime
				if authTime == 0 {
					authTime = claims.Iat
				}
				renewalTTL := tm.SessionDuration
				if maxRemaining := time.Until(time.Unix(authTime, 0).Add(tm.maxLifetime())); maxRemaining < renewalTTL {
					renewalTTL = maxRemaining
				}
				if renewalTTL > 0 {
					renewedToken, err := tm.MintRenewedUserSessionToken(claims.Sub, claims.Provider, authTime, renewalTTL)
					if err == nil {
						w.Header().Set(HeaderRenewedToken, renewedToken)
						httputil.AppendHeaderToken(w.Header(), "Access-Control-Expose-Headers", HeaderRenewedToken)
						w.Header().Set("Cache-Control", "private, no-store")
						w.Header().Set("Pragma", "no-cache")
						httputil.AppendHeaderToken(w.Header(), "Vary", "Authorization")
						w = &noStoreResponseWriter{ResponseWriter: w}
					}
				}
			}

			ctx := r.Context()
			ctx = WithSessionInfo(ctx, SessionInfo{
				Provider: claims.Provider,
			})

			enrichedCtx, err := resolver.ResolveSessionUser(ctx, claims)
			if err != nil {
				logger.WarnContext(ctx, "Session user resolution failed", "error", err, "user_id", claims.Sub)
				http.Error(w, "Forbidden: User resolution failed", http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r.WithContext(enrichedCtx))
		})
	}
}

type noStoreResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (nw *noStoreResponseWriter) enforceNoStore() {
	nw.Header().Set("Cache-Control", "private, no-store")
	nw.Header().Set("Pragma", "no-cache")
	httputil.AppendHeaderToken(nw.Header(), "Vary", "Authorization")
}

func (nw *noStoreResponseWriter) WriteHeader(status int) {
	if !nw.wroteHeader {
		nw.wroteHeader = true
		nw.enforceNoStore()
	}
	nw.ResponseWriter.WriteHeader(status)
}

func (nw *noStoreResponseWriter) Write(p []byte) (int, error) {
	if !nw.wroteHeader {
		nw.wroteHeader = true
		nw.enforceNoStore()
	}
	return nw.ResponseWriter.Write(p)
}

func (nw *noStoreResponseWriter) Unwrap() http.ResponseWriter {
	return nw.ResponseWriter
}
