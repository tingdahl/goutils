package users

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tingdahl/goutils/auth"
	"github.com/tingdahl/goutils/config"
	"github.com/tingdahl/goutils/telemetry"
)

type userContextKey struct{}

// WithUser adds the authenticated User to the context.
func WithUser(ctx context.Context, u *UserProtoRow) context.Context {
	return context.WithValue(ctx, userContextKey{}, u)
}

// GetUser extracts the authenticated User from the context if present.
func GetUser(ctx context.Context) (*UserProtoRow, bool) {
	u, ok := ctx.Value(userContextKey{}).(*UserProtoRow)
	if ok && u != nil {
		return u, true
	}
	return nil, false
}

// Environment variable keys for site administration and signup policy.
const (
	EnvSiteAdmins        = "SITE_ADMINS"
	EnvAllowPublicSignup = "ALLOW_PUBLIC_SIGNUP"
)

// ParseSiteAdminEntry parses either "<email>/<provider>:<sub>" or bare "<email>".
func ParseSiteAdminEntry(entry string) (emailLabel, provider, sub string, hasSub bool) {
	slashIdx := strings.IndexByte(entry, '/')
	if slashIdx < 0 {
		return entry, "", "", false
	}
	emailLabel = strings.TrimSpace(entry[:slashIdx])
	rest := strings.TrimSpace(entry[slashIdx+1:])
	colonIdx := strings.IndexByte(rest, ':')
	if colonIdx <= 0 || colonIdx+1 >= len(rest) {
		return entry, "", "", false
	}
	provider = strings.ToLower(strings.TrimSpace(rest[:colonIdx]))
	sub = strings.TrimSpace(rest[colonIdx+1:])
	return emailLabel, provider, sub, true
}

// WarnUnpinnedSiteAdmins logs a warning for every SITE_ADMINS entry that is not pinned to an OIDC subject.
func WarnUnpinnedSiteAdmins(ctx context.Context) {
	adminsRaw := config.Config().GetConfigString(EnvSiteAdmins)
	if adminsRaw == "" {
		return
	}
	for _, rawEntry := range strings.Split(adminsRaw, ",") {
		entry := strings.Trim(strings.TrimSpace(rawEntry), "\"'`")
		if entry == "" {
			continue
		}
		if _, _, _, hasSub := ParseSiteAdminEntry(entry); !hasSub {
			slog.WarnContext(ctx, "SITE_ADMINS contains unpinned entry; upgrade to <email>/<provider>:<sub> once the user has logged in",
				"entry", entry,
			)
		}
	}
}

// IsSiteAdminMatch checks if a user (with linked OIDC identities) matches SITE_ADMINS.
// Entries support two formats:
//   - "user@example.com/<provider>:<sub>": matches authoritatively by linked OIDC provider & subject
//     (the email prefix serves as a human-readable operator label).
//   - "user@example.com": matches authoritatively by email (or user ID) and logs a warning with a
//     recommended "<email>/<provider>:<sub>" entry.
//
// The user must have at least one non-empty linked OIDC identity.
func IsSiteAdminMatch(userID, email string, identities map[string]string) bool {
	hasLinked := false
	for _, sub := range identities {
		if sub != "" {
			hasLinked = true
			break
		}
	}
	if !hasLinked {
		return false
	}
	adminsRaw := config.Config().GetConfigString(EnvSiteAdmins)
	if adminsRaw == "" {
		return false
	}
	for _, rawEntry := range strings.Split(adminsRaw, ",") {
		entry := strings.Trim(strings.TrimSpace(rawEntry), "\"'`")
		if entry == "" {
			continue
		}
		if _, provider, sub, hasSub := ParseSiteAdminEntry(entry); hasSub {
			if existingSub, ok := identities[provider]; ok && existingSub == sub && sub != "" {
				return true
			}
			continue
		}
		if (email != "" && strings.EqualFold(email, entry)) || (userID != "" && strings.EqualFold(userID, entry)) {
			providers := make([]string, 0, len(identities))
			for prov, sub := range identities {
				if sub != "" {
					providers = append(providers, prov)
				}
			}
			sort.Strings(providers)
			if len(providers) > 0 {
				prov := providers[0]
				sub := identities[prov]
				slog.Warn("SITE_ADMINS matched by email only; upgrade entry to pin immutable OIDC subject",
					"email", email,
					"recommended_entry", fmt.Sprintf("%s/%s:%s", email, prov, sub),
				)
			}
			return true
		}
	}
	return false
}

// IsSiteAdmin checks if the user's identity, email, or ID is configured as a site administrator in SITE_ADMINS.
// The user must also have at least one linked OIDC identity.
func IsSiteAdmin(u *UserProtoRow) bool {
	if u == nil || !u.HasLinkedIdentity() {
		return false
	}
	return IsSiteAdminMatch(u.Id, u.Email, u.Identities)
}

// IsIdentitySiteAdmin checks whether an incoming OIDC login identity is listed in SITE_ADMINS.
func IsIdentitySiteAdmin(providerID, subject, email string) bool {
	adminsRaw := config.Config().GetConfigString(EnvSiteAdmins)
	if adminsRaw == "" {
		return false
	}
	providerNorm := strings.ToLower(strings.TrimSpace(providerID))
	for _, rawEntry := range strings.Split(adminsRaw, ",") {
		entry := strings.Trim(strings.TrimSpace(rawEntry), "\"'`")
		if entry == "" {
			continue
		}
		if _, entryProv, entrySub, hasSub := ParseSiteAdminEntry(entry); hasSub {
			if providerNorm != "" && providerNorm == entryProv && subject != "" && subject == entrySub {
				return true
			}
			continue
		}
		if email != "" && strings.EqualFold(email, entry) {
			return true
		}
	}
	return false
}

// IsEmailSiteAdmin checks if the given email or identifier is configured as a bare SITE_ADMINS entry.
func IsEmailSiteAdmin(emailOrID string) bool {
	return IsIdentitySiteAdmin("", "", strings.Trim(strings.TrimSpace(emailOrID), "\"'`"))
}

// IsPublicSignupAllowed checks if public signup is permitted via ALLOW_PUBLIC_SIGNUP (defaults to false).
func IsPublicSignupAllowed() bool {
	val := config.Config().GetConfigString(EnvAllowPublicSignup)
	val = strings.Trim(strings.TrimSpace(strings.ToLower(val)), "\"'`")
	return val == "true" || val == "1" || val == "yes"
}

var (
	ErrPublicSignupDisabled = errors.New("auth: public registration is disabled; invited users only")
	ErrIdentityConflict     = errors.New("auth: account already linked to a different identity for this provider")
	ErrEmailNotVerified     = errors.New("auth: email is not verified by the identity provider")
)

func hashSubject12(sub string) string {
	h := sha256.Sum256([]byte(sub))
	return hex.EncodeToString(h[:6])
}

func emailDomain(email string) string {
	if idx := strings.LastIndex(email, "@"); idx != -1 {
		return strings.ToLower(email[idx+1:])
	}
	return ""
}

// IdentityResolver resolves OIDC tokens and user sessions against UsersClient.
type IdentityResolver struct {
	UsersClient       *UsersClient
	AllowPublicSignup *bool
	IsSiteAdminFn     func(emailOrID string) bool
}

// NewIdentityResolver creates an IdentityResolver instance for a UsersClient.
func NewIdentityResolver(uc *UsersClient) *IdentityResolver {
	return &IdentityResolver{
		UsersClient: uc,
	}
}

// ResolveSessionUser implements auth.SessionUserResolver for application session tokens.
func (r *IdentityResolver) ResolveSessionUser(ctx context.Context, claims *auth.UserSessionClaims) (context.Context, error) {
	if claims == nil || claims.Sub == "" {
		return nil, errors.New("auth: session claims missing sub")
	}

	user := r.UsersClient.GetUserByID(claims.Sub)
	if user == nil {
		return nil, fmt.Errorf("auth: user not found for session sub: %s", claims.Sub)
	}

	ctx = WithUser(ctx, user)
	ctx = telemetry.WithUserMetadata(ctx, user.Id, user.Email, user.Name, claims.Provider, user.Id)
	return ctx, nil
}

// ResolveIdentity maps verified OIDC identity claims into application User models.
func (r *IdentityResolver) ResolveIdentity(ctx context.Context, identity auth.UserIdentity) (context.Context, error) {
	return r.ResolveIdentityAllowingSignup(ctx, identity, false)
}

// ResolveIdentityAllowingSignup resolves the user exactly like ResolveIdentity.
func (r *IdentityResolver) ResolveIdentityAllowingSignup(ctx context.Context, identity auth.UserIdentity, allowSignup bool) (context.Context, error) {
	email := strings.TrimSpace(strings.ToLower(identity.Email))
	if email == "" {
		return nil, errors.New("auth: ID token missing required email claim")
	}

	domain := emailDomain(email)

	if !identity.EmailVerified {
		whichRule := "missing xms_edov and not consumer tenant"
		if identity.ProviderID != auth.ProviderMicrosoft {
			whichRule = "email_verified claim false or missing"
		}
		slog.WarnContext(ctx, "ResolveIdentity: email is not verified by provider",
			"provider", identity.ProviderID,
			"subject", identity.Subject,
			"email_domain", domain,
			"rule_failed", whichRule,
		)
		return nil, fmt.Errorf("%w: provider %q", ErrEmailNotVerified, identity.ProviderID)
	}

	subject, err := identity.StableSubject()
	if err != nil {
		return nil, fmt.Errorf("auth: invalid identity subject: %w", err)
	}
	providerID := identity.ProviderID

	// 1. Try finding existing user by linked OIDC identity
	user := r.UsersClient.GetUserByIdentity(providerID, subject)
	if user != nil {
		if identity.Name != "" && user.Name != identity.Name {
			_ = r.UsersClient.UpdateUserName(ctx, user.Id, identity.Name)
			user.Name = identity.Name
		}
		return WithUser(ctx, user), nil
	}

	// 2. Try finding existing user by verified email
	user = r.UsersClient.GetUserByEmail(email)
	if user != nil {
		if existing := user.Identities[providerID]; existing != "" && existing != subject {
			var linkedProviders []string
			for p := range user.Identities {
				linkedProviders = append(linkedProviders, p)
			}
			sort.Strings(linkedProviders)

			slog.WarnContext(ctx, "ResolveIdentity: refusing to link identity; account already linked to another subject for this provider",
				"user_id", user.Id,
				"provider", providerID,
				"subject", subject,
				"email_domain", domain,
				"presented_subject_hash", hashSubject12(subject),
				"linked_subject_hash", hashSubject12(existing),
				"linked_providers", linkedProviders,
				"created_at", time.UnixMilli(user.CreatedAtUnixMs).UTC().Format(time.RFC3339),
				"updated_at", time.UnixMilli(user.UpdatedAtUnixMs).UTC().Format(time.RFC3339),
			)
			return nil, ErrIdentityConflict
		}
		if err := r.UsersClient.LinkUserIdentity(ctx, user.Id, providerID, subject); err != nil {
			if errors.Is(err, ErrIdentityAlreadyLinked) {
				return nil, ErrIdentityConflict
			}
			return nil, fmt.Errorf("auth: failed to link identity: %w", err)
		}
		slog.InfoContext(ctx, "ResolveIdentity: linked identity to existing account by verified email",
			"user_id", user.Id,
			"provider", providerID,
			"issuer", identity.Issuer,
		)
		if identity.Name != "" && user.Name != identity.Name {
			_ = r.UsersClient.UpdateUserName(ctx, user.Id, identity.Name)
		}
		refreshed := r.UsersClient.GetUserByID(user.Id)
		if refreshed != nil {
			user = refreshed
		}
		return WithUser(ctx, user), nil
	}

	// 3. New user registration check
	isSiteAdmin := false
	if r.IsSiteAdminFn != nil {
		isSiteAdmin = r.IsSiteAdminFn(email)
	} else {
		isSiteAdmin = IsIdentitySiteAdmin(providerID, subject, email)
	}

	publicSignup := false
	if r.AllowPublicSignup != nil {
		publicSignup = *r.AllowPublicSignup
	} else {
		publicSignup = IsPublicSignupAllowed()
	}

	if !publicSignup && !isSiteAdmin && !allowSignup {
		slog.WarnContext(ctx, "ResolveIdentity: public registration disabled and user is not a site admin",
			"email_domain", domain,
			"is_site_admin", isSiteAdmin,
			"allow_public_signup", publicSignup,
		)
		return nil, ErrPublicSignupDisabled
	}
	if isSiteAdmin {
		slog.InfoContext(ctx, "ResolveIdentity: permitting new registration for site admin",
			"allow_public_signup", publicSignup,
		)
	}

	// 4. Create new user
	userID := uuid.NewString()
	name := identity.Name
	if name == "" {
		name = strings.Split(email, "@")[0]
	}

	createdUser, err := r.UsersClient.AddUserWithIdentity(ctx, email, userID, name, providerID, subject)
	if err != nil {
		return nil, fmt.Errorf("auth: failed to create new user: %w", err)
	}

	return WithUser(ctx, createdUser), nil
}
