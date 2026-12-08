package ociui

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"html"
	"io"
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

type uiSession struct {
	username  string
	expiresAt time.Time
}

type uiAuth struct {
	authenticate    func(ctx context.Context, username, password string) error
	contextWithUser func(ctx context.Context, username string) context.Context
	ttl             time.Duration
	now             func() time.Time

	mu       sync.Mutex
	sessions map[string]uiSession
}

func newUIAuth(opts *Options) *uiAuth {
	if opts == nil || opts.Authenticate == nil {
		return nil
	}
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	return &uiAuth{
		authenticate:    opts.Authenticate,
		contextWithUser: opts.ContextWithUser,
		ttl:             ttl,
		now:             time.Now,
		sessions:        make(map[string]uiSession),
	}
}

func (a *uiAuth) createSession(username string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()
	for k, s := range a.sessions {
		if !now.Before(s.expiresAt) {
			delete(a.sessions, k)
		}
	}
	a.sessions[token] = uiSession{
		username:  username,
		expiresAt: now.Add(a.ttl),
	}
	return token, nil
}

func (a *uiAuth) lookupSession(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[c.Value]
	if !ok {
		return "", false
	}
	if !now.Before(s.expiresAt) {
		delete(a.sessions, c.Value)
		return "", false
	}
	return s.username, true
}

func (a *uiAuth) deleteSession(r *http.Request) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return
	}
	a.mu.Lock()
	delete(a.sessions, c.Value)
	a.mu.Unlock()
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
	if _, ok := h.auth.lookupSession(r); ok {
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
	token, err := h.auth.createSession(username)
	if err != nil {
		return err
	}
	h.auth.setSessionCookie(w, r, token)
	http.Redirect(w, r, next, http.StatusSeeOther)
	return nil
}

func (h *handler) handleLogout(w http.ResponseWriter, r *http.Request) error {
	h.auth.deleteSession(r)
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
