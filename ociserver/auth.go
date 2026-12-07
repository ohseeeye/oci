package ociserver

import (
	"context"
	"iter"
	"net/http"

	"github.com/ohseeeye/oci"
)

// AuthorizerFunc adapts a function to implement [Authorizer].
type AuthorizerFunc func(w http.ResponseWriter, r *http.Request, repo, reference string, next http.Handler)

// Authorize calls f(w, r, repo, reference, next).
func (f AuthorizerFunc) Authorize(w http.ResponseWriter, r *http.Request, repo, reference string, next http.Handler) {
	f(w, r, repo, reference, next)
}

type authorizedRegistry struct {
	oci.Registry
	Authorizer
}

type authorizedHistoryRegistry struct {
	authorizedRegistry
	history oci.TagHistory
}

func (r authorizedHistoryRegistry) TagHistory(ctx context.Context, repo, tag string, params *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	return r.history.TagHistory(ctx, repo, tag, params)
}

type authorizedRedirectRegistry struct {
	authorizedRegistry
	redirecter Redirecter
}

func (r authorizedRedirectRegistry) Redirect(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error) {
	return r.redirecter.Redirect(req, desc, repo)
}

type authorizedFullRegistry struct {
	authorizedRegistry
	history    oci.TagHistory
	redirecter Redirecter
}

func (r authorizedFullRegistry) TagHistory(ctx context.Context, repo, tag string, params *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	return r.history.TagHistory(ctx, repo, tag, params)
}

func (r authorizedFullRegistry) Redirect(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error) {
	return r.redirecter.Redirect(req, desc, repo)
}

var (
	_ Authorizer     = AuthorizerFunc(nil)
	_ Authorizer     = authorizedRegistry{}
	_ oci.TagHistory = authorizedHistoryRegistry{}
	_ Redirecter     = authorizedRedirectRegistry{}
	_ oci.TagHistory = authorizedFullRegistry{}
	_ Redirecter     = authorizedFullRegistry{}
)

// WithAuthorizer returns a registry wrapper that supplies auth as the backend's
// [Authorizer] while preserving optional server-detected capabilities such as
// [oci.TagHistory] and [Redirecter]. If r or auth is nil, r is returned unchanged.
func WithAuthorizer(r oci.Registry, auth Authorizer) oci.Registry {
	if r == nil || auth == nil {
		return r
	}
	base := authorizedRegistry{Registry: r, Authorizer: auth}
	history, hasHistory := r.(oci.TagHistory)
	redirecter, hasRedirecter := r.(Redirecter)
	switch {
	case hasHistory && hasRedirecter:
		return authorizedFullRegistry{authorizedRegistry: base, history: history, redirecter: redirecter}
	case hasHistory:
		return authorizedHistoryRegistry{authorizedRegistry: base, history: history}
	case hasRedirecter:
		return authorizedRedirectRegistry{authorizedRegistry: base, redirecter: redirecter}
	default:
		return base
	}
}

type authResponseError struct {
	cause     error
	ociErr    *OCIError
	challenge string
}

var _ AuthError = (*authResponseError)(nil)

func (e *authResponseError) Error() string {
	return e.ociErr.Error()
}

func (e *authResponseError) Unwrap() []error {
	return []error{e.cause, e.ociErr}
}

func (e *authResponseError) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if e.challenge != "" {
		w.Header().Set("WWW-Authenticate", e.challenge)
	}
	WriteError(w, e.ociErr)
}

// UnauthorizedError returns an [AuthError] that writes an HTTP 401 UNAUTHORIZED
// OCI error response, setting WWW-Authenticate when challenge is non-empty.
// The returned error unwraps to [oci.ErrUnauthorized], so direct Go callers can
// match it with [errors.Is].
func UnauthorizedError(challenge string) AuthError {
	return &authResponseError{
		cause:     oci.ErrUnauthorized,
		ociErr:    ErrUnauthorized(),
		challenge: challenge,
	}
}

// DeniedError returns an [AuthError] that writes an HTTP 403 DENIED OCI error
// response with an optional detail message. The returned error unwraps to
// [oci.ErrDenied], so direct Go callers can match it with [errors.Is].
func DeniedError(detail string) AuthError {
	return &authResponseError{
		cause:  oci.ErrDenied,
		ociErr: ErrDenied(detail),
	}
}
