package ociui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "ociui_session"
	defaultSessionTTL = 24 * time.Hour
)

type usernameContextKey struct{}

// UsernameFromContext returns the authenticated UI username attached to ctx
// when Options.Authenticate is enabled.
func UsernameFromContext(ctx context.Context) (string, bool) {
	u, ok := ctx.Value(usernameContextKey{}).(string)
	return u, ok && u != ""
}

// SessionStore persists or verifies authenticated UI sessions.
// Implementations must be safe for concurrent use.
//
// Create produces the opaque token stored in the ociui_session cookie, so the
// same interface supports both stateful backends (in-memory, Redis, SQL) and
// stateless signed tokens (such as NewHMACSessionStore).
type SessionStore interface {
	// Create issues a session token for username valid for ttl.
	Create(ctx context.Context, username string, ttl time.Duration) (token string, err error)

	// Lookup resolves token to a username.
	// Returning ("", false, nil) indicates the token is missing, invalid, or
	// expired. A non-nil error indicates a backend failure.
	Lookup(ctx context.Context, token string) (username string, ok bool, err error)

	// Delete invalidates token on logout. Stateless implementations may no-op.
	Delete(ctx context.Context, token string) error
}

type uiSession struct {
	username  string
	expiresAt time.Time
}

type memorySessionStore struct {
	now func() time.Time

	mu       sync.Mutex
	sessions map[string]uiSession
}

func newMemorySessionStore() *memorySessionStore {
	return &memorySessionStore{
		now:      time.Now,
		sessions: make(map[string]uiSession),
	}
}

func (s *memorySessionStore) Create(_ context.Context, username string, ttl time.Duration) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	for k, sess := range s.sessions {
		if !now.Before(sess.expiresAt) {
			delete(s.sessions, k)
		}
	}
	s.sessions[token] = uiSession{
		username:  username,
		expiresAt: now.Add(ttl),
	}
	return token, nil
}

func (s *memorySessionStore) Lookup(_ context.Context, token string) (string, bool, error) {
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[token]
	if !ok {
		return "", false, nil
	}
	if !now.Before(sess.expiresAt) {
		delete(s.sessions, token)
		return "", false, nil
	}
	return sess.username, true, nil
}

func (s *memorySessionStore) Delete(_ context.Context, token string) error {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
	return nil
}

const hmacTokenVersion byte = 1

type hmacSessionStore struct {
	keys [][]byte
	now  func() time.Time
}

// NewHMACSessionStore returns a stateless SessionStore that signs session
// tokens with HMAC-SHA256 using secret. Additional verification-only secrets
// may be supplied to support zero-downtime key rotation.
//
// Tokens issued by one instance are accepted by any other instance configured
// with the same secret, making this store suitable for clustered deployments
// without shared storage. Because it is stateless, Delete is a no-op: logout
// clears the browser cookie, but a previously copied token remains valid until
// its TTL expires.
//
// NewHMACSessionStore panics if secret is empty.
func NewHMACSessionStore(secret []byte, additionalSecrets ...[]byte) SessionStore {
	if len(secret) == 0 {
		panic("ociui: HMAC session secret is required")
	}
	keys := make([][]byte, 0, 1+len(additionalSecrets))
	keys = append(keys, append([]byte(nil), secret...))
	for _, extra := range additionalSecrets {
		if len(extra) > 0 {
			keys = append(keys, append([]byte(nil), extra...))
		}
	}
	return &hmacSessionStore{
		keys: keys,
		now:  time.Now,
	}
}

func (s *hmacSessionStore) Create(_ context.Context, username string, ttl time.Duration) (string, error) {
	if username == "" {
		return "", fmt.Errorf("session username is required")
	}
	exp := s.now().Add(ttl).UnixNano()
	payload := make([]byte, 1+8+len(username))
	payload[0] = hmacTokenVersion
	binary.BigEndian.PutUint64(payload[1:9], uint64(exp))
	copy(payload[9:], username)

	sig := computeHMAC(s.keys[0], payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (s *hmacSessionStore) Lookup(_ context.Context, token string) (string, bool, error) {
	username, ok := s.parseAndVerify(token)
	return username, ok, nil
}

func (s *hmacSessionStore) parseAndVerify(token string) (string, bool) {
	payloadEnc, sigEnc, ok := strings.Cut(token, ".")
	if !ok || payloadEnc == "" || sigEnc == "" {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadEnc)
	if err != nil || len(payload) < 1+8+1 || payload[0] != hmacTokenVersion {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigEnc)
	if err != nil || len(sig) != sha256.Size {
		return "", false
	}

	verified := false
	for _, key := range s.keys {
		if hmac.Equal(sig, computeHMAC(key, payload)) {
			verified = true
			break
		}
	}
	if !verified {
		return "", false
	}

	exp := time.Unix(0, int64(binary.BigEndian.Uint64(payload[1:9])))
	if !s.now().Before(exp) {
		return "", false
	}
	return string(payload[9:]), true
}

func (s *hmacSessionStore) Delete(_ context.Context, _ string) error {
	return nil
}

func computeHMAC(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return mac.Sum(nil)
}

type uiAuth struct {
	authenticate    func(ctx context.Context, username, password string) error
	contextWithUser func(ctx context.Context, username string) context.Context
	ttl             time.Duration
	store           SessionStore
}

func newUIAuth(opts *Options) *uiAuth {
	if opts == nil || opts.Authenticate == nil {
		return nil
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	store := opts.SessionStore
	if store == nil {
		store = newMemorySessionStore()
	}
	return &uiAuth{
		authenticate:    opts.Authenticate,
		contextWithUser: opts.ContextWithUser,
		ttl:             ttl,
		store:           store,
	}
}

func (a *uiAuth) createSession(ctx context.Context, username string) (string, error) {
	return a.store.Create(ctx, username, a.ttl)
}

func sessionCookieValue(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

func (a *uiAuth) lookupSession(r *http.Request) (string, bool, error) {
	token, ok := sessionCookieValue(r)
	if !ok {
		return "", false, nil
	}
	return a.store.Lookup(r.Context(), token)
}

func (a *uiAuth) deleteSession(r *http.Request) error {
	token, ok := sessionCookieValue(r)
	if !ok {
		return nil
	}
	return a.store.Delete(r.Context(), token)
}

func (a *uiAuth) withUserContext(ctx context.Context, username string) context.Context {
	ctx = context.WithValue(ctx, usernameContextKey{}, username)
	if a.contextWithUser != nil {
		if custom := a.contextWithUser(ctx, username); custom != nil {
			return custom
		}
	}
	return ctx
}

func isSecureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *uiAuth) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
		MaxAge:   int(a.ttl.Seconds()),
	})
}

func (a *uiAuth) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
		MaxAge:   -1,
	})
}

func renderAuthBar(w io.Writer, r *http.Request) {
	user, ok := UsernameFromContext(r.Context())
	if !ok {
		return
	}
	fmt.Fprintf(w, `<div style="margin:0.5em 0;">Signed in as <strong>%s</strong> `+
		`<form action="/_logout" method="POST" style="display:inline;margin-left:0.5em;">`+
		`<input type="submit" value="Sign out"/></form></div>`+"\n", html.EscapeString(user))
}

func (h *handler) handleLoginPage(w http.ResponseWriter, r *http.Request) error {
	next := safeReturnPath(r.URL.Query().Get("next"), "/")
	_, ok, err := h.auth.lookupSession(r)
	if err != nil {
		log.Printf("session lookup: %v", err)
		http.Error(w, "session store error", http.StatusInternalServerError)
		return nil
	}
	if ok {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return nil
	}
	return h.renderLoginPage(w, next, "")
}

func (h *handler) renderLoginPage(w http.ResponseWriter, next, errMsg string) error {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := headerTmpl.Execute(w, TitleData{"Sign in"}); err != nil {
		return err
	}
	if err := bodyTmpl.Execute(w, HeaderData{Reference: "Sign in"}); err != nil {
		return err
	}
	if errMsg != "" {
		fmt.Fprintf(w, `<p style="border:1px solid #999;padding:6px 10px;border-radius:4px;">%s</p>`+"\n", html.EscapeString(errMsg))
	}
	fmt.Fprintf(w, `<form action="/_login" method="POST" autocomplete="on" style="margin:1em 0;">`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="next" value="%s"/>`+"\n", html.EscapeString(safeReturnPath(next, "/")))
	fmt.Fprintf(w, `<p><label>Username <input type="text" name="username" autocomplete="username" required autofocus/></label></p>`+"\n")
	fmt.Fprintf(w, `<p><label>Password <input type="password" name="password" autocomplete="current-password" required/></label></p>`+"\n")
	fmt.Fprintf(w, `<p><input type="submit" value="Sign in"/></p>`+"\n")
	fmt.Fprintf(w, `</form>`+"\n")
	fmt.Fprint(w, footer)
	return nil
}

func (h *handler) handleLoginSubmit(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		return writeBadRequest(w, "invalid form data")
	}
	username := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")
	next := safeReturnPath(r.PostForm.Get("next"), "/")

	if username == "" || password == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return h.renderLoginPage(w, next, "Username and password are required.")
	}
	if err := h.auth.authenticate(r.Context(), username, password); err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return h.renderLoginPage(w, next, "Invalid username or password.")
	}
	token, err := h.auth.createSession(r.Context(), username)
	if err != nil {
		log.Printf("session create: %v", err)
		http.Error(w, "session store error", http.StatusInternalServerError)
		return nil
	}
	h.auth.setSessionCookie(w, r, token)
	http.Redirect(w, r, next, http.StatusSeeOther)
	return nil
}

func (h *handler) handleLogout(w http.ResponseWriter, r *http.Request) error {
	if err := h.auth.deleteSession(r); err != nil {
		log.Printf("session delete: %v", err)
	}
	h.auth.clearSessionCookie(w, r)
	http.Redirect(w, r, "/_login", http.StatusSeeOther)
	return nil
}

func redirectToLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	q := url.Values{}
	if target := safeReturnPath(r.URL.RequestURI(), "/"); target != "/" {
		q.Set("next", target)
	}
	loginURL := "/_login"
	if encoded := q.Encode(); encoded != "" {
		loginURL += "?" + encoded
	}
	http.Redirect(w, r, loginURL, http.StatusSeeOther)
}
