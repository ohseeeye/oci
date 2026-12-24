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
	h.auth.store.(*memorySessionStore).now = func() time.Time { return now }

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

func TestHMACSessionStoreCrossInstance(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	secret1 := []byte("cluster-shared-secret-v1")
	secret2 := []byte("cluster-shared-secret-v2")

	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	storeA := NewHMACSessionStore(secret1).(*hmacSessionStore)
	storeA.now = func() time.Time { return now }
	storeB := NewHMACSessionStore(secret1).(*hmacSessionStore)
	storeB.now = func() time.Time { return now }
	storeRotated := NewHMACSessionStore(secret2, secret1).(*hmacSessionStore)
	storeRotated.now = func() time.Time { return now }
	storeWrong := NewHMACSessionStore([]byte("different-secret")).(*hmacSessionStore)
	storeWrong.now = func() time.Time { return now }

	handlerA := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   time.Hour,
		SessionStore: storeA,
	})
	handlerB := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   time.Hour,
		SessionStore: storeB,
	})
	handlerRotated := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   time.Hour,
		SessionStore: storeRotated,
	})
	handlerWrong := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   time.Hour,
		SessionStore: storeWrong,
	})

	// Log in on node A.
	loginResp := postForm(handlerA, "/_login", url.Values{
		"username": {"alice"},
		"password": {"secret"},
	})
	if loginResp.Code != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", loginResp.Code)
	}
	cookie := loginResp.Result().Cookies()[0]

	// Browse on node B with the cookie issued by node A.
	getWithCookie := func(h http.Handler, c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("User-Agent", "ociui-auth-test")
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := getWithCookie(handlerB, cookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed in as <strong>alice</strong>") {
		t.Fatalf("node B GET / = (%d), want 200 for alice", rec.Code)
	}

	// Node with rotated primary key + old verification key still accepts token.
	if rec := getWithCookie(handlerRotated, cookie); rec.Code != http.StatusOK {
		t.Fatalf("rotated node GET / = %d, want 200", rec.Code)
	}

	// Node with unrelated secret rejects token.
	if rec := getWithCookie(handlerWrong, cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("wrong-secret node GET / = %d, want 303", rec.Code)
	}

	// Tampered cookie is rejected.
	tampered := *cookie
	tampered.Value += "x"
	if rec := getWithCookie(handlerB, &tampered); rec.Code != http.StatusSeeOther {
		t.Fatalf("tampered cookie GET / = %d, want 303", rec.Code)
	}

	// Expired token is rejected across nodes.
	now = now.Add(2 * time.Hour)
	if rec := getWithCookie(handlerB, cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("expired HMAC cookie GET / = %d, want 303", rec.Code)
	}
}

func TestHMACSessionStoreEmptySecretPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("expected panic on empty secret")
		}
	}()
	NewHMACSessionStore(nil)
}

type stubSessionStore struct {
	createFn func(ctx context.Context, username string, ttl time.Duration) (string, error)
	lookupFn func(ctx context.Context, token string) (string, bool, error)
	deleteFn func(ctx context.Context, token string) error
}

func (s *stubSessionStore) Create(ctx context.Context, username string, ttl time.Duration) (string, error) {
	return s.createFn(ctx, username, ttl)
}

func (s *stubSessionStore) Lookup(ctx context.Context, token string) (string, bool, error) {
	return s.lookupFn(ctx, token)
}

func (s *stubSessionStore) Delete(ctx context.Context, token string) error {
	return s.deleteFn(ctx, token)
}

func TestCustomSessionStoreAndErrors(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	var createdUser string
	var createdTTL time.Duration
	var deletedToken string
	lookupErr := error(nil)
	createErr := error(nil)
	deleteErr := error(nil)

	store := &stubSessionStore{
		createFn: func(_ context.Context, username string, ttl time.Duration) (string, error) {
			createdUser = username
			createdTTL = ttl
			if createErr != nil {
				return "", createErr
			}
			return "custom-tok-123", nil
		},
		lookupFn: func(_ context.Context, token string) (string, bool, error) {
			if lookupErr != nil {
				return "", false, lookupErr
			}
			if token == "custom-tok-123" {
				return "alice", true, nil
			}
			return "", false, nil
		},
		deleteFn: func(_ context.Context, token string) error {
			deletedToken = token
			return deleteErr
		},
	}

	h := NewWithOptions(reg, &Options{
		Authenticate: testAuthenticator,
		SessionTTL:   30 * time.Minute,
		SessionStore: store,
	})

	// Create failure returns 500 and sets no cookie.
	createErr = errors.New("redis down")
	failLogin := postForm(h, "/_login", url.Values{"username": {"alice"}, "password": {"secret"}})
	if failLogin.Code != http.StatusInternalServerError {
		t.Fatalf("failed Create status = %d, want 500", failLogin.Code)
	}
	if len(failLogin.Result().Cookies()) != 0 {
		t.Fatalf("failed Create unexpectedly set cookie")
	}
	createErr = nil

	// Normal login calls custom Create with configured TTL.
	okLogin := postForm(h, "/_login", url.Values{"username": {"alice"}, "password": {"secret"}})
	if okLogin.Code != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", okLogin.Code)
	}
	if createdUser != "alice" || createdTTL != 30*time.Minute {
		t.Fatalf("Create args = (%q, %v), want (alice, 30m)", createdUser, createdTTL)
	}
	cookie := okLogin.Result().Cookies()[0]
	if cookie.Value != "custom-tok-123" {
		t.Fatalf("cookie value = %q, want custom-tok-123", cookie.Value)
	}

	// Lookup backend error returns 500 (not 303 redirect to /_login).
	lookupErr = errors.New("redis timeout")
	errReq := httptest.NewRequest(http.MethodGet, "/", nil)
	errReq.Header.Set("User-Agent", "ociui-auth-test")
	errReq.AddCookie(cookie)
	errRec := httptest.NewRecorder()
	h.ServeHTTP(errRec, errReq)
	if errRec.Code != http.StatusInternalServerError {
		t.Fatalf("Lookup error on GET / status = %d, want 500", errRec.Code)
	}

	errLoginReq := httptest.NewRequest(http.MethodGet, "/_login", nil)
	errLoginReq.Header.Set("User-Agent", "ociui-auth-test")
	errLoginReq.AddCookie(cookie)
	errLoginRec := httptest.NewRecorder()
	h.ServeHTTP(errLoginRec, errLoginReq)
	if errLoginRec.Code != http.StatusInternalServerError {
		t.Fatalf("Lookup error on GET /_login status = %d, want 500", errLoginRec.Code)
	}
	lookupErr = nil

	// Logout still clears browser cookie and redirects even if Delete errors.
	deleteErr = errors.New("redis write failed")
	logoutReq := httptest.NewRequest(http.MethodPost, "/_logout", nil)
	logoutReq.Header.Set("User-Agent", "ociui-auth-test")
	logoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
	logoutReq.AddCookie(cookie)
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/_login" {
		t.Fatalf("logout status/location = (%d, %q), want (303, /_login)", logoutRec.Code, logoutRec.Header().Get("Location"))
	}
	if deletedToken != "custom-tok-123" {
		t.Fatalf("Delete token = %q, want custom-tok-123", deletedToken)
	}
	cleared := logoutRec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].MaxAge != -1 {
		t.Fatalf("expected cleared cookie on logout, got %+v", cleared)
	}
}
