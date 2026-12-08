package ociui

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ohseeeye/oci"
)

type ctxCapturingRegistry struct {
	oci.Registry
	lastUser   string
	lastCustom string
}

type customUserKey struct{}

func (r *ctxCapturingRegistry) Repositories(ctx context.Context, startAfter string) iter.Seq2[string, error] {
	r.lastUser, _ = UsernameFromContext(ctx)
	r.lastCustom, _ = ctx.Value(customUserKey{}).(string)
	return r.Registry.Repositories(ctx, startAfter)
}

func testAuthenticator(_ context.Context, username, password string) error {
	if username == "alice" && password == "secret" {
		return nil
	}
	return errors.New("invalid credentials")
}

func TestAuthDisabledByDefault(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	h := New(reg)

	resp := getPage(h, "/")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.Code)
	}
	if strings.Contains(resp.Body.String(), "/_logout") {
		t.Fatalf("read-only unauthenticated UI rendered logout button")
	}
}

func TestAuthRedirectsAndProtectsRoutes(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{
		AllowManage:  true,
		Authenticate: testAuthenticator,
	})

	// Unauthenticated GET / redirects to /_login.
	rootResp := getPage(h, "/")
	if rootResp.Code != http.StatusSeeOther {
		t.Fatalf("GET / status = %d, want 303", rootResp.Code)
	}
	if got := rootResp.Header().Get("Location"); got != "/_login" {
		t.Fatalf("GET / Location = %q, want /_login", got)
	}

	// Unauthenticated GET /team/widget:v1 preserves next query param.
	tagResp := getPage(h, "/team/widget:v1")
	if tagResp.Code != http.StatusSeeOther {
		t.Fatalf("GET tag status = %d, want 303", tagResp.Code)
	}
	if got := tagResp.Header().Get("Location"); got != "/_login?next=%2Fteam%2Fwidget%3Av1" {
		t.Fatalf("GET tag Location = %q", got)
	}

	// Unauthenticated POST to manage endpoint returns 401.
	postResp := postForm(h, "/_manage/delete-tag", url.Values{
		"repo": {"team/widget"},
		"tag":  {"v1"},
	})
	if postResp.Code != http.StatusUnauthorized {
		t.Fatalf("POST /_manage/delete-tag status = %d, want 401", postResp.Code)
	}

	// /favicon.svg remains accessible for the login page.
	favResp := getPage(h, "/favicon.svg")
	if favResp.Code != http.StatusOK {
		t.Fatalf("GET /favicon.svg status = %d, want 200", favResp.Code)
	}
}

func TestAuthLoginBrowseContextAndLogout(t *testing.T) {
	baseReg, _ := seedManageRegistry(t)
	reg := &ctxCapturingRegistry{Registry: baseReg}
	h := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		ContextWithUser: func(ctx context.Context, username string) context.Context {
			return context.WithValue(ctx, customUserKey{}, "custom:"+username)
		},
	})

	// GET /_login renders login form.
	loginPage := getPage(h, "/_login?next=/team/widget:v1")
	if loginPage.Code != http.StatusOK {
		t.Fatalf("GET /_login status = %d", loginPage.Code)
	}
	if !strings.Contains(loginPage.Body.String(), `action="/_login"`) {
		t.Fatalf("login page missing form action")
	}

	// Invalid credentials return 401 and no session cookie.
	badResp := postForm(h, "/_login", url.Values{
		"username": {"alice"},
		"password": {"wrong"},
		"next":     {"/team/widget:v1"},
	})
	if badResp.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d, want 401", badResp.Code)
	}
	if len(badResp.Result().Cookies()) != 0 {
		t.Fatalf("bad login unexpectedly set cookies")
	}

	// Valid credentials set HttpOnly cookie and sanitize external next URL.
	okResp := postForm(h, "/_login", url.Values{
		"username": {"alice"},
		"password": {"secret"},
		"next":     {"https://evil.example/steal"},
	})
	if okResp.Code != http.StatusSeeOther {
		t.Fatalf("valid login status = %d, want 303", okResp.Code)
	}
	if got := okResp.Header().Get("Location"); got != "/" {
		t.Fatalf("valid login Location = %q, want / (open redirect blocked)", got)
	}
	cookies := okResp.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookies: %+v", cookies)
	}
	sessionCookie := cookies[0]

	// Authenticated GET / succeeds, renders auth bar, and propagates user context.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("User-Agent", "ociui-auth-test")
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET / status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Signed in as <strong>alice</strong>") {
		t.Errorf("authenticated page missing auth bar")
	}
	if reg.lastUser != "alice" || reg.lastCustom != "custom:alice" {
		t.Errorf("registry context user = (%q, %q), want (alice, custom:alice)", reg.lastUser, reg.lastCustom)
	}

	// POST /_logout clears session.
	logoutReq := httptest.NewRequest(http.MethodPost, "/_logout", nil)
	logoutReq.Header.Set("User-Agent", "ociui-auth-test")
	logoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
	logoutReq.AddCookie(sessionCookie)
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/_login" {
		t.Fatalf("logout response = (%d, %q), want (303, /_login)", logoutRec.Code, logoutRec.Header().Get("Location"))
	}

	// Reusing old session cookie after logout redirects to /_login.
	afterReq := httptest.NewRequest(http.MethodGet, "/", nil)
	afterReq.Header.Set("User-Agent", "ociui-auth-test")
	afterReq.AddCookie(sessionCookie)
	afterRec := httptest.NewRecorder()
	h.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusSeeOther {
		t.Fatalf("GET / after logout status = %d, want 303", afterRec.Code)
	}
}

func TestAuthSessionExpiryAndCSRF(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	h := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   time.Hour,
	}).(*handler)
	h.auth.now = func() time.Time { return now }

	// Cross-site POST to /_login is blocked by CSRF protection.
	csrfReq := httptest.NewRequest(http.MethodPost, "/_login", strings.NewReader("username=alice&password=secret"))
	csrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfReq.Header.Set("User-Agent", "ociui-auth-test")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST /_login status = %d, want 403", csrfRec.Code)
	}

	// Log in, then advance clock past TTL.
	loginResp := postForm(h, "/_login", url.Values{
		"username": {"alice"},
		"password": {"secret"},
	})
	cookie := loginResp.Result().Cookies()[0]

	now = now.Add(2 * time.Hour)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("User-Agent", "ociui-auth-test")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expired session GET / status = %d, want 303", rec.Code)
	}
}
