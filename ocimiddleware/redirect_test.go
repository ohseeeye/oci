package ocimiddleware_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ociauth"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type redirectBackend struct {
	oci.Registry
	redirect func(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error)
}

var _ ociserver.Redirecter = (*redirectBackend)(nil)

func (r *redirectBackend) Redirect(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error) {
	return r.redirect(req, desc, repo)
}

func requireRedirecter(t *testing.T, r oci.Registry) ociserver.Redirecter {
	t.Helper()
	rd, ok := r.(ociserver.Redirecter)
	require.True(t, ok, "registry wrapper must expose ociserver.Redirecter")
	return rd
}

func pushRedirectBlob(t *testing.T, r oci.Registry, repo, content string) oci.Descriptor {
	t.Helper()
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte(content)),
		Size:      int64(len(content)),
		MediaType: "application/octet-stream",
	}
	got, err := r.PushBlob(t.Context(), repo, desc, strings.NewReader(content))
	require.NoError(t, err)
	return got
}

var directRedirectWrappers = []struct {
	name string
	repo string
	wrap func(oci.Registry) oci.Registry
}{
	{"AccessChecker", "tenant/app", func(r oci.Registry) oci.Registry {
		return ocimiddleware.AccessChecker(r, func(string, ocimiddleware.AccessKind) error { return nil })
	}},
	{"AccessCheckerContext", "tenant/app", func(r oci.Registry) oci.Registry {
		return ocimiddleware.AccessCheckerContext(r, func(context.Context, string, ocimiddleware.AccessKind) error { return nil })
	}},
	{"Select", "tenant/app", func(r oci.Registry) oci.Registry {
		return ocimiddleware.Select(r, func(repo string) bool { return repo == "tenant/app" })
	}},
	{"Sub", "app", func(r oci.Registry) oci.Registry { return ocimiddleware.Sub(r, "tenant") }},
	{"Debug", "tenant/app", func(r oci.Registry) oci.Registry {
		return ocimiddleware.Debug(r, func(string, ...any) {})
	}},
	{"ReadOnly", "tenant/app", ocimiddleware.ReadOnly},
	{"Immutable", "tenant/app", ocimiddleware.Immutable},
	{"Selector", "tenant/app", func(r oci.Registry) oci.Registry {
		return ocimiddleware.Selector(func(string) oci.Registry { return r })
	}},
	{"Pool", "tenant/app", func(r oci.Registry) oci.Registry {
		wrapped, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{r}, nil
		}, nil)
		if err != nil {
			panic(err)
		}
		return wrapped
	}},
}

func TestRedirectWrappersForwardResultsAndErrors(t *testing.T) {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("payload")),
		Size:      7,
		MediaType: "application/octet-stream",
	}
	boom := errors.New("sign failed")

	for _, wrapper := range directRedirectWrappers {
		t.Run(wrapper.name, func(t *testing.T) {
			t.Run("redirect true", func(t *testing.T) {
				var gotRepo string
				var gotDesc oci.Descriptor
				backend := &redirectBackend{
					Registry: ocimem.New(),
					redirect: func(_ *http.Request, d oci.Descriptor, repo string) (bool, string, error) {
						gotRepo, gotDesc = repo, d
						return true, "https://storage.example.test/blob", nil
					},
				}
				rd := requireRedirecter(t, wrapper.wrap(backend))
				req := httptest.NewRequest(http.MethodGet, "/v2/"+wrapper.repo+"/blobs/"+desc.Digest.String(), nil)
				ok, target, err := rd.Redirect(req, desc, wrapper.repo)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, "https://storage.example.test/blob", target)
				require.Equal(t, "tenant/app", gotRepo)
				require.Equal(t, desc, gotDesc)
			})

			t.Run("redirect false", func(t *testing.T) {
				backend := &redirectBackend{
					Registry: ocimem.New(),
					redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
						return false, "", nil
					},
				}
				rd := requireRedirecter(t, wrapper.wrap(backend))
				ok, target, err := rd.Redirect(nil, desc, wrapper.repo)
				require.NoError(t, err)
				require.False(t, ok)
				require.Empty(t, target)
			})

			t.Run("redirect error", func(t *testing.T) {
				backend := &redirectBackend{
					Registry: ocimem.New(),
					redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
						return false, "", boom
					},
				}
				rd := requireRedirecter(t, wrapper.wrap(backend))
				req := httptest.NewRequest(http.MethodGet, "/v2/"+wrapper.repo+"/blobs/"+desc.Digest.String(), nil)
				ok, target, err := rd.Redirect(req, desc, wrapper.repo)
				require.ErrorIs(t, err, boom)
				require.False(t, ok)
				require.Empty(t, target)
			})
		})
	}
}

func TestRedirectWrappersWithoutCapability(t *testing.T) {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("payload")),
		Size:      7,
		MediaType: "application/octet-stream",
	}
	for _, wrapper := range historyWrappers {
		t.Run(wrapper.name, func(t *testing.T) {
			rd := requireRedirecter(t, wrapper.wrap(&oci.Funcs{}))
			req := httptest.NewRequest(http.MethodGet, "/v2/"+wrapper.repo+"/blobs/"+desc.Digest.String(), nil)
			ok, target, err := rd.Redirect(req, desc, wrapper.repo)
			require.NoError(t, err)
			require.False(t, ok)
			require.Empty(t, target)
		})
	}
}

func TestAccessCheckerRedirectAuthorization(t *testing.T) {
	type userKey struct{}
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("secret")),
		Size:      6,
		MediaType: "application/octet-stream",
	}
	denied := errors.New("redirect denied")

	t.Run("AccessChecker denies before backend", func(t *testing.T) {
		var reached bool
		backend := &redirectBackend{
			Registry: ocimem.New(),
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				reached = true
				return true, "https://storage.example.test/secret", nil
			},
		}
		wrapped := ocimiddleware.AccessChecker(backend, func(repo string, access ocimiddleware.AccessKind) error {
			if repo == "private/app" && access == ocimiddleware.AccessRead {
				return denied
			}
			return nil
		})
		ok, target, err := requireRedirecter(t, wrapped).Redirect(nil, desc, "private/app")
		require.ErrorIs(t, err, denied)
		require.False(t, ok)
		require.Empty(t, target)
		require.False(t, reached, "denied redirect must not reach backend")
	})

	t.Run("AccessCheckerContext passes request context", func(t *testing.T) {
		backend := &redirectBackend{
			Registry: ocimem.New(),
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				return true, "https://storage.example.test/allowed", nil
			},
		}
		wrapped := ocimiddleware.AccessCheckerContext(backend, func(ctx context.Context, repo string, access ocimiddleware.AccessKind) error {
			if access != ocimiddleware.AccessRead {
				return oci.ErrDenied
			}
			if ctx.Value(userKey{}) == "alice" && repo == "team/app" {
				return nil
			}
			return ociserver.DeniedError("forbidden")
		})
		rd := requireRedirecter(t, wrapped)

		allowedReq := httptest.NewRequest(http.MethodGet, "/v2/team/app/blobs/"+desc.Digest.String(), nil)
		allowedReq = allowedReq.WithContext(context.WithValue(allowedReq.Context(), userKey{}, "alice"))
		ok, target, err := rd.Redirect(allowedReq, desc, "team/app")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "https://storage.example.test/allowed", target)

		deniedReq := httptest.NewRequest(http.MethodGet, "/v2/team/app/blobs/"+desc.Digest.String(), nil)
		ok, target, err = rd.Redirect(deniedReq, desc, "team/app")
		require.ErrorIs(t, err, oci.ErrDenied)
		require.False(t, ok)
		require.Empty(t, target)
	})

	t.Run("Select blocks disallowed repo", func(t *testing.T) {
		var reached bool
		backend := &redirectBackend{
			Registry: ocimem.New(),
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				reached = true
				return true, "https://storage.example.test/secret", nil
			},
		}
		wrapped := ocimiddleware.Select(backend, func(repo string) bool { return repo == "public/app" })
		ok, target, err := requireRedirecter(t, wrapped).Redirect(nil, desc, "private/app")
		require.ErrorIs(t, err, oci.ErrNameUnknown)
		require.False(t, ok)
		require.Empty(t, target)
		require.False(t, reached)
	})

	t.Run("denial precedes capability check", func(t *testing.T) {
		wrapped := ocimiddleware.AccessChecker(&oci.Funcs{}, func(string, ocimiddleware.AccessKind) error {
			return oci.ErrDenied
		})
		ok, target, err := requireRedirecter(t, wrapped).Redirect(nil, desc, "private/app")
		require.ErrorIs(t, err, oci.ErrDenied)
		require.False(t, ok)
		require.Empty(t, target)
	})
}

func TestSubRedirectMapsRepositoryAndScopes(t *testing.T) {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("sub-payload")),
		Size:      11,
		MediaType: "application/octet-stream",
	}
	var gotRepo string
	var gotScope ociauth.Scope
	backend := &redirectBackend{
		Registry: ocimem.New(),
		redirect: func(req *http.Request, _ oci.Descriptor, repo string) (bool, string, error) {
			gotRepo = repo
			if req != nil {
				gotScope = ociauth.ScopeFromContext(req.Context())
			}
			return true, "https://storage.example.test/" + repo, nil
		},
	}
	wrapped := ocimiddleware.Sub(backend, "tenant/project")
	rd := requireRedirecter(t, wrapped)

	const scope = "other registry:catalog:* repository:app:pull"
	req := httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+desc.Digest.String(), nil)
	req = req.WithContext(ociauth.ContextWithScope(req.Context(), ociauth.ParseScope(scope)))

	ok, target, err := rd.Redirect(req, desc, "app")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "https://storage.example.test/tenant/project/app", target)
	require.Equal(t, "tenant/project/app", gotRepo)
	wantScope := ociauth.ParseScope("other registry:catalog:* repository:tenant/project/app:pull")
	require.True(t, wantScope.Equal(gotScope), "got scope %v, want %v", gotScope, wantScope)
	require.True(t, ociauth.ParseScope(scope).Equal(ociauth.ScopeFromContext(req.Context())), "caller request scope must remain unchanged")

	// Empty repository stays empty.
	ok, target, err = rd.Redirect(nil, desc, "")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "https://storage.example.test/", target)
	require.Empty(t, gotRepo)
}

func TestSelectorRedirectRoutesByRepository(t *testing.T) {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("routed")),
		Size:      6,
		MediaType: "application/octet-stream",
	}
	s3Local := &redirectBackend{
		Registry: ocimem.New(),
		redirect: func(_ *http.Request, _ oci.Descriptor, repo string) (bool, string, error) {
			return true, "https://s3.example.test/" + repo, nil
		},
	}
	memFallback := ocimem.New()
	r := ocimiddleware.Selector(func(repo string) oci.Registry {
		if strings.HasPrefix(repo, "local/") {
			return s3Local
		}
		return memFallback
	})
	rd := requireRedirecter(t, r)

	ok, target, err := rd.Redirect(nil, desc, "local/app")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "https://s3.example.test/local/app", target)

	ok, target, err = rd.Redirect(nil, desc, "other/app")
	require.NoError(t, err)
	require.False(t, ok)
	require.Empty(t, target)
}

func TestDebugRedirectLogsCallsAndErrors(t *testing.T) {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes([]byte("debug-blob")),
		Size:      10,
		MediaType: "application/octet-stream",
	}
	var logs strings.Builder
	var redirectErr error
	backend := &redirectBackend{
		Registry: ocimem.New(),
		redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
			if redirectErr != nil {
				return false, "", redirectErr
			}
			return true, "https://storage.example.test/debug", nil
		},
	}
	r := ocimiddleware.Debug(backend, func(format string, args ...any) {
		fmt.Fprintf(&logs, format+"\n", args...)
	})
	rd := requireRedirecter(t, r)

	ok, target, err := rd.Redirect(nil, desc, "team/app")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "https://storage.example.test/debug", target)
	for _, want := range []string{"Redirect", "team/app", desc.Digest.String(), "https://storage.example.test/debug"} {
		assert.Contains(t, logs.String(), want)
	}

	logs.Reset()
	redirectErr = errors.New("presign error")
	ok, _, err = rd.Redirect(nil, desc, "team/app")
	require.ErrorIs(t, err, redirectErr)
	require.False(t, ok)
	assert.Contains(t, logs.String(), "Redirect")
	assert.Contains(t, logs.String(), "presign error")
}

func TestCacheRedirect(t *testing.T) {
	t.Run("redirects on cache hit and streams on cache miss to populate", func(t *testing.T) {
		upstreamMem := ocimem.New()
		blob := pushRedirectBlob(t, upstreamMem, "upstream/app", "cached-blob-body")

		var upstreamRedirectCalled bool
		upstream := &redirectBackend{
			Registry: upstreamMem,
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				upstreamRedirectCalled = true
				return true, "https://upstream.example.test/should-not-use", nil
			},
		}

		cacheMem := sparse()
		var cacheRedirectCalls int
		cache := &redirectBackend{
			Registry: cacheMem,
			redirect: func(_ *http.Request, d oci.Descriptor, repo string) (bool, string, error) {
				cacheRedirectCalls++
				return true, "https://cache.example.test/" + repo + "/" + d.Digest.String(), nil
			},
		}

		wrapped, err := ocimiddleware.Cache(upstream, cache, nil)
		require.NoError(t, err)
		srv, err := ociserver.New(wrapped, nil)
		require.NoError(t, err)

		// First GET is a cache miss: must stream 200 from upstream and populate cache.
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/upstream/app/blobs/"+blob.Digest.String(), nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "cached-blob-body", rec.Body.String())
		require.False(t, upstreamRedirectCalled, "cache miss must not redirect to upstream")
		require.Zero(t, cacheRedirectCalls, "cache miss must not call cache.Redirect")

		// Second GET is a cache hit: redirects to cache's presigned URL.
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/upstream/app/blobs/"+blob.Digest.String(), nil))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		require.Equal(t, "https://cache.example.test/upstream/app/"+blob.Digest.String(), rec.Header().Get("Location"))
		require.False(t, upstreamRedirectCalled)
		require.Equal(t, 1, cacheRedirectCalls)
	})

	t.Run("does not bypass non-redirecting cache to redirecting upstream", func(t *testing.T) {
		upstreamMem := ocimem.New()
		blob := pushRedirectBlob(t, upstreamMem, "upstream/app", "stream-through-cache")

		var upstreamRedirectCalled bool
		upstream := &redirectBackend{
			Registry: upstreamMem,
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				upstreamRedirectCalled = true
				return true, "https://upstream.example.test/bypass", nil
			},
		}
		wrapped, err := ocimiddleware.Cache(upstream, sparse(), nil)
		require.NoError(t, err)
		ok, target, err := requireRedirecter(t, wrapped).Redirect(nil, blob, "upstream/app")
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, target)
		require.False(t, upstreamRedirectCalled)
	})

	t.Run("does not redirect invalidated cached blob", func(t *testing.T) {
		upstreamMem := ocimem.New()
		blob := pushRedirectBlob(t, upstreamMem, "upstream/app", "to-be-deleted")

		cacheMem := sparse()
		pushRedirectBlob(t, cacheMem, "upstream/app", "to-be-deleted")

		var cacheRedirectCalled bool
		cache := &redirectBackend{
			Registry: &oci.Funcs{
				ResolveBlob_: cacheMem.ResolveBlob,
				GetBlob_:     cacheMem.GetBlob,
				DeleteBlob_: func(context.Context, string, oci.Digest) error {
					return errors.New("cache delete failed")
				},
			},
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				cacheRedirectCalled = true
				return true, "https://cache.example.test/stale", nil
			},
		}

		wrapped, err := ocimiddleware.Cache(upstreamMem, cache, nil)
		require.NoError(t, err)
		require.NoError(t, wrapped.DeleteBlob(t.Context(), "upstream/app", blob.Digest))

		ok, target, err := requireRedirecter(t, wrapped).Redirect(nil, blob, "upstream/app")
		require.NoError(t, err)
		require.False(t, ok)
		require.Empty(t, target)
		require.False(t, cacheRedirectCalled)
	})

	t.Run("propagates cache resolve errors and cancellation", func(t *testing.T) {
		blob := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("x")), Size: 1, MediaType: "application/octet-stream"}
		resolveErr := errors.New("cache backend unreachable")
		cache := &redirectBackend{
			Registry: &oci.Funcs{
				ResolveBlob_: func(context.Context, string, oci.Digest) (oci.Descriptor, error) {
					return oci.Descriptor{}, resolveErr
				},
			},
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				return true, "https://cache.example.test/unreachable", nil
			},
		}
		wrapped, err := ocimiddleware.Cache(ocimem.New(), cache, nil)
		require.NoError(t, err)
		rd := requireRedirecter(t, wrapped)

		ok, _, err := rd.Redirect(nil, blob, "upstream/app")
		require.ErrorIs(t, err, resolveErr)
		require.False(t, ok)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/v2/upstream/app/blobs/"+blob.Digest.String(), nil).WithContext(ctx)
		ok, _, err = rd.Redirect(req, blob, "upstream/app")
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, ok)
	})
}

func TestRedirectThroughComposedCairnStack(t *testing.T) {
	type userKey struct{}

	// Local S3-like registry with redirect support.
	localMem := ocimem.New()
	localBlob := pushRedirectBlob(t, localMem, "team/local", "local-blob")
	local := &redirectBackend{
		Registry: localMem,
		redirect: func(_ *http.Request, d oci.Descriptor, repo string) (bool, string, error) {
			return true, "https://s3.example.test/local/" + repo + "/" + d.Digest.String(), nil
		},
	}

	// Upstream registry (does not redirect) backed by a redirecting cache (e.g. ocis3).
	upstreamMem := ocimem.New()
	upstreamBlob := pushRedirectBlob(t, upstreamMem, "mirror/alpine", "upstream-blob")
	cacheMem := sparse()
	cacheBackend := &redirectBackend{
		Registry: cacheMem,
		redirect: func(_ *http.Request, d oci.Descriptor, repo string) (bool, string, error) {
			return true, "https://s3.example.test/cache/" + repo + "/" + d.Digest.String(), nil
		},
	}
	cached, err := ocimiddleware.Cache(upstreamMem, cacheBackend, nil)
	require.NoError(t, err)
	mirrorRoute := ocimiddleware.ReadOnly(cached)

	// Compose Selector -> AccessCheckerContext -> WithAuthorizer -> ociserver.New.
	routed := ocimiddleware.Selector(func(repo string) oci.Registry {
		if strings.HasPrefix(repo, "mirror/") {
			return mirrorRoute
		}
		return local
	})
	checked := ocimiddleware.AccessCheckerContext(routed, func(ctx context.Context, repo string, access ocimiddleware.AccessKind) error {
		user, _ := ctx.Value(userKey{}).(string)
		if user == "reader" && access == ocimiddleware.AccessRead && (repo == "team/local" || repo == "mirror/alpine") {
			return nil
		}
		return ociserver.DeniedError("access denied")
	})
	authed := ociserver.WithAuthorizer(checked, ociserver.AuthorizerFunc(func(w http.ResponseWriter, r *http.Request, _, _ string, next http.Handler) {
		user := r.Header.Get("X-User")
		if user == "" {
			ociserver.UnauthorizedError(`Basic realm="cairn"`).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, user)))
	}))

	srv, err := ociserver.New(authed, nil)
	require.NoError(t, err)

	do := func(user, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if user != "" {
			req.Header.Set("X-User", user)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Local repo redirects when authorized, denies when unauthorized/forbidden.
	rec := do("reader", "/v2/team/local/blobs/"+localBlob.Digest.String())
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	require.Equal(t, "https://s3.example.test/local/team/local/"+localBlob.Digest.String(), rec.Header().Get("Location"))

	rec = do("other", "/v2/team/local/blobs/"+localBlob.Digest.String())
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec = do("", "/v2/team/local/blobs/"+localBlob.Digest.String())
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	// Upstream cached repo streams on first pull (populating cache), then redirects on hit.
	rec = do("reader", "/v2/mirror/alpine/blobs/"+upstreamBlob.Digest.String())
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, bytes.Equal([]byte("upstream-blob"), rec.Body.Bytes()))

	rec = do("reader", "/v2/mirror/alpine/blobs/"+upstreamBlob.Digest.String())
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	require.Equal(t, "https://s3.example.test/cache/mirror/alpine/"+upstreamBlob.Digest.String(), rec.Header().Get("Location"))
}
