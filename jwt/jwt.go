package jwt

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrInvalidToken indicates the token structure or signature is invalid.
	ErrInvalidToken = errors.New("invalid token")
	// ErrTokenExpired indicates the token has expired past its exp claim.
	ErrTokenExpired = errors.New("token expired")
	// ErrMissingSecret indicates the secret used for signing or verification is empty.
	ErrMissingSecret = errors.New("JWT secret is not configured")
)

const standardHeader = `{"alg":"HS256","typ":"JWT"}`

// Sign creates an HMAC-SHA256 signed JWT for the provided claims.
func Sign(claims any, secret string) (string, error) {
	if secret == "" {
		return "", ErrMissingSecret
	}

	headerB64 := base64.RawURLEncoding.EncodeToString([]byte(standardHeader))

	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("failed to marshal token claims: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)

	signingInput := headerB64 + "." + payloadB64
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signingInput))
	signatureB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return signingInput + "." + signatureB64, nil
}

// Verify validates an HMAC-SHA256 JWT against the provided secret, checks expiration,
// and unmarshals the payload into claimsDst.
func Verify(tokenStr string, secret string, claimsDst any) error {
	return verify(tokenStr, []string{secret}, claimsDst, false)
}

// VerifyRequireExp validates an HMAC-SHA256 JWT against the provided secret,
// requires a positive expiration claim, checks expiration, and unmarshals the payload into claimsDst.
func VerifyRequireExp(tokenStr string, secret string, claimsDst any) error {
	return verify(tokenStr, []string{secret}, claimsDst, true)
}

// VerifyWithSecrets validates an HMAC-SHA256 JWT against one or more secrets (primary first,
// followed by optional secondary verification secrets), checks expiration, and unmarshals into claimsDst.
func VerifyWithSecrets(tokenStr string, secrets []string, claimsDst any) error {
	return verify(tokenStr, secrets, claimsDst, false)
}

// VerifyWithSecretsRequireExp validates an HMAC-SHA256 JWT against one or more secrets,
// requires a positive expiration claim, checks expiration, and unmarshals into claimsDst.
func VerifyWithSecretsRequireExp(tokenStr string, secrets []string, claimsDst any) error {
	return verify(tokenStr, secrets, claimsDst, true)
}

func verify(tokenStr string, secrets []string, claimsDst any, requireExp bool) error {
	var activeSecrets []string
	for i, s := range secrets {
		if s == "" {
			if i == 0 {
				return ErrMissingSecret
			}
			continue
		}
		activeSecrets = append(activeSecrets, s)
	}
	if len(activeSecrets) == 0 {
		return ErrMissingSecret
	}

	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return ErrInvalidToken
	}

	actualSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return ErrInvalidToken
	}

	signingInput := []byte(parts[0] + "." + parts[1])
	sigValid := false
	for _, secret := range activeSecrets {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(signingInput)
		if hmac.Equal(mac.Sum(nil), actualSig) {
			sigValid = true
			break
		}
	}
	if !sigValid {
		return ErrInvalidToken
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ErrInvalidToken
	}
	var hdr struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return ErrInvalidToken
	}
	if hdr.Alg != "HS256" || (hdr.Typ != "" && hdr.Typ != "JWT") {
		return ErrInvalidToken
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ErrInvalidToken
	}

	if claimsDst != nil {
		if err := json.Unmarshal(payloadBytes, claimsDst); err != nil {
			return ErrInvalidToken
		}
	}

	var expCheck struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &expCheck); err != nil {
		return ErrInvalidToken
	}
	if requireExp && expCheck.Exp <= 0 {
		return ErrInvalidToken
	}
	if expCheck.Exp > 0 && time.Now().Unix() > expCheck.Exp {
		return ErrTokenExpired
	}

	return nil
}

// ExtractClaimsUnverified unmarshals the token payload without signature verification.
// WARNING: This should only be used for debugging or non-security inspection.
func ExtractClaimsUnverified(tokenStr string, claimsDst any) error {
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return ErrInvalidToken
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ErrInvalidToken
	}

	return json.Unmarshal(payloadBytes, claimsDst)
}
