package ociauth

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

// Scheme identifies an HTTP Authorization scheme.
type Scheme string

const (
	// SchemeNone indicates that no Authorization header was provided.
	SchemeNone Scheme = ""
	// SchemeBasic indicates HTTP Basic authentication.
	SchemeBasic Scheme = "Basic"
	// SchemeBearer indicates HTTP Bearer token authentication.
	SchemeBearer Scheme = "Bearer"
)

// Credentials holds credentials parsed from an HTTP Authorization header.
type Credentials struct {
	// Scheme is SchemeNone, SchemeBasic, or SchemeBearer.
	Scheme Scheme
	// Username is populated when Scheme is SchemeBasic.
	Username string
	// Password is populated when Scheme is SchemeBasic.
	Password string
	// Token is populated when Scheme is SchemeBearer.
	Token string
}

// ParseRequestAuthorization extracts and parses the Authorization header from r.
// A nil request or missing Authorization header returns (Credentials{Scheme: SchemeNone}, nil).
// Multiple Authorization headers, malformed credentials, or unsupported schemes return an error.
func ParseRequestAuthorization(r *http.Request) (Credentials, error) {
	if r == nil {
		return Credentials{}, nil
	}
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		return Credentials{}, nil
	}
	if len(values) > 1 {
		return Credentials{}, errors.New("multiple Authorization headers are not supported")
	}
	return ParseAuthorization(values[0])
}

// ParseAuthorization parses an HTTP Authorization header value supporting the
// Basic and Bearer schemes (matched case-insensitively per RFC 7235).
// An empty or whitespace-only header returns (Credentials{Scheme: SchemeNone}, nil).
func ParseAuthorization(header string) (Credentials, error) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return Credentials{}, nil
	}
	scheme, param, ok := strings.Cut(trimmed, " ")
	if !ok {
		return Credentials{}, errors.New("malformed Authorization header: missing credentials")
	}
	param = strings.TrimSpace(param)
	if param == "" {
		return Credentials{}, errors.New("malformed Authorization header: empty credentials")
	}

	switch strings.ToLower(scheme) {
	case "basic":
		if strings.ContainsAny(param, " \t\r\n") {
			return Credentials{}, errors.New("malformed Basic credentials: unexpected whitespace")
		}
		decoded, err := base64.StdEncoding.DecodeString(param)
		if err != nil {
			return Credentials{}, fmt.Errorf("malformed Basic credentials: %w", err)
		}
		username, password, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return Credentials{}, errors.New("malformed Basic credentials: missing ':' separator")
		}
		return Credentials{
			Scheme:   SchemeBasic,
			Username: username,
			Password: password,
		}, nil

	case "bearer":
		for _, r := range param {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return Credentials{}, errors.New("malformed Bearer token: unexpected whitespace or control character")
			}
		}
		return Credentials{
			Scheme: SchemeBearer,
			Token:  param,
		}, nil

	default:
		return Credentials{}, fmt.Errorf("unsupported Authorization scheme %q", scheme)
	}
}

// BasicChallenge formats an HTTP Basic WWW-Authenticate challenge header value.
// realm must be non-empty and contain no quotes, backslashes, or control characters.
func BasicChallenge(realm string) (string, error) {
	if realm == "" {
		return "", errors.New("basic challenge realm must not be empty")
	}
	if err := validateChallengeParam("realm", realm); err != nil {
		return "", err
	}
	return fmt.Sprintf(`Basic realm="%s"`, realm), nil
}

// BearerChallengeParams configures an HTTP Bearer WWW-Authenticate challenge
// header value as used by OCI and Docker token authentication.
type BearerChallengeParams struct {
	// Realm is the token endpoint URL (required).
	Realm string
	// Service is the optional registry service identifier.
	Service string
	// Scope is the optional authorization scope requested for the operation.
	Scope Scope
	// Error is an optional RFC 6750 error code (for example, "invalid_token"
	// or "insufficient_scope").
	Error string
	// ErrorDescription is an optional human-readable error description.
	ErrorDescription string
}

// BearerChallenge formats an HTTP Bearer WWW-Authenticate challenge header value.
// Realm must be non-empty; all populated fields must be free of quotes,
// backslashes, and control characters.
func BearerChallenge(p BearerChallengeParams) (string, error) {
	if p.Realm == "" {
		return "", errors.New("bearer challenge realm must not be empty")
	}
	parts := make([]string, 0, 5)
	appendParam := func(key, value string) error {
		if value == "" {
			return nil
		}
		if err := validateChallengeParam(key, value); err != nil {
			return err
		}
		parts = append(parts, fmt.Sprintf(`%s="%s"`, key, value))
		return nil
	}
	if err := appendParam("realm", p.Realm); err != nil {
		return "", err
	}
	if err := appendParam("service", p.Service); err != nil {
		return "", err
	}
	if !p.Scope.IsEmpty() {
		if err := appendParam("scope", p.Scope.String()); err != nil {
			return "", err
		}
	}
	if err := appendParam("error", p.Error); err != nil {
		return "", err
	}
	if err := appendParam("error_description", p.ErrorDescription); err != nil {
		return "", err
	}
	return "Bearer " + strings.Join(parts, ","), nil
}

func validateChallengeParam(name, value string) error {
	if strings.ContainsAny(value, "\"\\\r\n") {
		return fmt.Errorf("invalid challenge %s: must not contain quotes, backslashes, or line breaks", name)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("invalid challenge %s: must not contain control characters", name)
		}
	}
	return nil
}
