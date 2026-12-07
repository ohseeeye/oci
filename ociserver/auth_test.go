package ociserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/require"
)

type redirectOnlyRegistry struct {
	oci.Registry
	url string
}

var _ ociserver.Redirecter = (*redirectOnlyRegistry)(nil)

func (r *redirectOnlyRegistry) Redirect(_ *http.Request, _ oci.Descriptor, _ string) (bool, string, error) {
	return true, r.url, nil
}

type fullCapabilityRegistry struct {
	*ocimem.Registry
	url string
}

var (
	_ oci.TagHistory       = (*fullCapabilityRegistry)(nil)
	_ ociserver.Redirecter = (*fullCapabilityRegistry)(nil)
)

func (r *fullCapabilityRegistry) Redirect(_ *http.Request, _ oci.Descriptor, _ string) (bool, string, error) {
	return true, r.url, nil
}

func TestWithAuthorizerPreservesCapabilities(t *testing.T) {
	noopAuth := ociserver.AuthorizerFunc(func(w http.ResponseWriter, r *http.Request, _, _ string, next http.Handler) {
		w.Header().Set("X-Authorized", "true")
		next.ServeHTTP(w, r)
	})

	require.Nil(t, ociserver.WithAuthorizer(nil, noopAuth))
	plain := &oci.Funcs{}
	require.Equal(t, plain, ociserver.WithAuthorizer(plain, nil))

	blobData := []byte("blob-data")
	blobDesc := oci.Descriptor{
		Digest:    ocidigest.FromBytes(blobData),
		Size:      int64(len(blobData)),
		MediaType: "application/octet-stream",
	}

	seedMem := func() *ocimem.Registry {
		m := ocimem.New()
		_, err := m.PushBlob(t.Context(), "team/app", blobDesc, bytes.NewReader(blobData))
		require.NoError(t, err)
		manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
		_, err = m.PushManifest(t.Context(), "team/app", manifest, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"v1"}})
		require.NoError(t, err)
		return m
	}

	t.Run("plain backend", func(t *testing.T) {
		wrapped := ociserver.WithAuthorizer(&oci.Funcs{}, noopAuth)
		_, hasAuth := wrapped.(ociserver.Authorizer)
		_, hasHistory := wrapped.(oci.TagHistory)
		_, hasRedirect := wrapped.(ociserver.Redirecter)
		require.True(t, hasAuth)
		require.False(t, hasHistory)
		require.False(t, hasRedirect)
	})

	t.Run("tag history backend", func(t *testing.T) {
		wrapped := ociserver.WithAuthorizer(seedMem(), noopAuth)
		_, hasAuth := wrapped.(ociserver.Authorizer)
		_, hasHistory := wrapped.(oci.TagHistory)
		_, hasRedirect := wrapped.(ociserver.Redirecter)
		require.True(t, hasAuth)
		require.True(t, hasHistory)
		require.False(t, hasRedirect)

		srv, err := ociserver.New(wrapped, nil)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/team/app/_oci/tag-history/v1", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "true", rec.Header().Get("X-Authorized"))
	})

	t.Run("redirecter only backend", func(t *testing.T) {
		// Wrap a backend that lacks TagHistory but implements Redirecter.
		base := &redirectOnlyRegistry{
			Registry: &oci.Funcs{
				ResolveBlob_: func(context.Context, string, oci.Digest) (oci.Descriptor, error) {
					return blobDesc, nil
				},
			},
			url: "https://cdn.example.test/blob",
		}
		wrapped := ociserver.WithAuthorizer(base, noopAuth)
		_, hasAuth := wrapped.(ociserver.Authorizer)
		_, hasHistory := wrapped.(oci.TagHistory)
		_, hasRedirect := wrapped.(ociserver.Redirecter)
		require.True(t, hasAuth)
		require.False(t, hasHistory)
		require.True(t, hasRedirect)

		srv, err := ociserver.New(wrapped, nil)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/team/app/blobs/"+blobDesc.Digest.String(), nil))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		require.Equal(t, "https://cdn.example.test/blob", rec.Header().Get("Location"))
		require.Equal(t, "true", rec.Header().Get("X-Authorized"))
	})

	t.Run("tag history and redirecter backend", func(t *testing.T) {
		base := &fullCapabilityRegistry{
			Registry: seedMem(),
			url:      "https://cdn.example.test/full-blob",
		}
		wrapped := ociserver.WithAuthorizer(base, noopAuth)
		_, hasAuth := wrapped.(ociserver.Authorizer)
		_, hasHistory := wrapped.(oci.TagHistory)
		_, hasRedirect := wrapped.(ociserver.Redirecter)
		require.True(t, hasAuth)
		require.True(t, hasHistory)
		require.True(t, hasRedirect)

		srv, err := ociserver.New(wrapped, nil)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/team/app/_oci/tag-history/v1", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "true", rec.Header().Get("X-Authorized"))

		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/team/app/blobs/"+blobDesc.Digest.String(), nil))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		require.Equal(t, "https://cdn.example.test/full-blob", rec.Header().Get("Location"))
		require.Equal(t, "true", rec.Header().Get("X-Authorized"))
	})
}

func TestAuthErrorHelpersAndWriteError(t *testing.T) {
	t.Run("UnauthorizedError with challenge", func(t *testing.T) {
		const challenge = `Basic realm="registry"`
		err := ociserver.UnauthorizedError(challenge)
		require.ErrorIs(t, err, oci.ErrUnauthorized)
		var ociErr *ociserver.OCIError
		require.ErrorAs(t, err, &ociErr)
		require.Equal(t, "UNAUTHORIZED", ociErr.Code)

		rec := httptest.NewRecorder()
		err.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/", nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, challenge, rec.Header().Get("WWW-Authenticate"))
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var body struct {
			Errors []ociserver.OCIError `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Len(t, body.Errors, 1)
		require.Equal(t, "UNAUTHORIZED", body.Errors[0].Code)
	})

	t.Run("UnauthorizedError without challenge", func(t *testing.T) {
		err := ociserver.UnauthorizedError("")
		rec := httptest.NewRecorder()
		err.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/", nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Empty(t, rec.Header().Get("WWW-Authenticate"))
	})

	t.Run("DeniedError with detail", func(t *testing.T) {
		err := ociserver.DeniedError("repository is private")
		require.ErrorIs(t, err, oci.ErrDenied)
		var ociErr *ociserver.OCIError
		require.ErrorAs(t, err, &ociErr)
		require.Equal(t, "DENIED", ociErr.Code)
		require.Equal(t, "repository is private", ociErr.Detail)

		rec := httptest.NewRecorder()
		err.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/", nil))
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var body struct {
			Errors []ociserver.OCIError `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Len(t, body.Errors, 1)
		require.Equal(t, "DENIED", body.Errors[0].Code)
		require.Equal(t, "repository is private", body.Errors[0].Detail)
	})

	t.Run("WriteError handles nil and range errors", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ociserver.WriteError(rec, nil)
		require.Equal(t, http.StatusInternalServerError, rec.Code)

		rec = httptest.NewRecorder()
		ociserver.WriteError(rec, ociserver.ErrRangeNotSatisfiable("bad range"))
		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, rec.Code)
		require.Equal(t, "bytes */*", rec.Header().Get("Content-Range"))
	})
}

func TestAuthorizerWithAccessCheckerContextEndToEnd(t *testing.T) {
	type userKey struct{}
	const challenge = `Basic realm="test"`

	mem := ocimem.New()
	blobData := []byte("layer-content")
	blobDesc := oci.Descriptor{
		Digest:    ocidigest.FromBytes(blobData),
		Size:      int64(len(blobData)),
		MediaType: "application/octet-stream",
	}
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	for _, repo := range []string{"team/app", "secret/app"} {
		_, err := mem.PushBlob(t.Context(), repo, blobDesc, bytes.NewReader(blobData))
		require.NoError(t, err)
		_, err = mem.PushManifest(t.Context(), repo, manifest, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"v1"}})
		require.NoError(t, err)
	}

	checked := ocimiddleware.AccessCheckerContext(mem, func(ctx context.Context, repo string, access ocimiddleware.AccessKind) error {
		user, _ := ctx.Value(userKey{}).(string)
		switch user {
		case "reader":
			if access == ocimiddleware.AccessList && repo == "*" {
				return nil
			}
			if (access == ocimiddleware.AccessRead || access == ocimiddleware.AccessList) && strings.HasPrefix(repo, "team/") {
				return nil
			}
			return ociserver.DeniedError("reader may only read team/*")
		case "writer":
			if access == ocimiddleware.AccessList && repo == "*" {
				return nil
			}
			if access != ocimiddleware.AccessDelete && strings.HasPrefix(repo, "team/") {
				return nil
			}
			return ociserver.DeniedError("writer may only read/write team/*")
		default:
			return ociserver.UnauthorizedError(challenge)
		}
	})

	backend := ociserver.WithAuthorizer(checked, ociserver.AuthorizerFunc(func(w http.ResponseWriter, r *http.Request, _, _ string, next http.Handler) {
		user := r.Header.Get("X-User")
		if user == "" {
			ociserver.UnauthorizedError(challenge).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, user)))
	}))

	srv, err := ociserver.New(backend, nil)
	require.NoError(t, err)

	do := func(user, method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if user != "" {
			req.Header.Set("X-User", user)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated request gets 401 challenge.
	rec := do("", http.MethodGet, "/v2/")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, challenge, rec.Header().Get("WWW-Authenticate"))

	// Reader gets filtered /v2/_catalog containing only team/app.
	rec = do("reader", http.MethodGet, "/v2/_catalog")
	require.Equal(t, http.StatusOK, rec.Code)
	var catalog struct {
		Repositories []string `json:"repositories"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &catalog))
	require.Equal(t, []string{"team/app"}, catalog.Repositories)

	// Reader can read team/app manifest and tag history, but is denied secret/app and blob delete.
	require.Equal(t, http.StatusOK, do("reader", http.MethodGet, "/v2/team/app/manifests/v1").Code)
	require.Equal(t, http.StatusOK, do("reader", http.MethodGet, "/v2/team/app/_oci/tag-history/v1").Code)
	require.Equal(t, http.StatusForbidden, do("reader", http.MethodGet, "/v2/secret/app/manifests/v1").Code)
	require.Equal(t, http.StatusForbidden, do("reader", http.MethodDelete, "/v2/team/app/blobs/"+blobDesc.Digest.String()).Code)

	// Writer can cross-repo mount within team/, but cannot mount from secret/app.
	require.Equal(t, http.StatusCreated, do("writer", http.MethodPost, "/v2/team/copy/blobs/uploads/?mount="+blobDesc.Digest.String()+"&from=team/app").Code)
	require.Equal(t, http.StatusForbidden, do("writer", http.MethodPost, "/v2/team/copy/blobs/uploads/?mount="+blobDesc.Digest.String()+"&from=secret/app").Code)

	// Direct Go call still observes wrapped sentinel error.
	_, err = checked.ResolveTag(t.Context(), "team/app", "v1")
	require.True(t, errors.Is(err, oci.ErrUnauthorized))
}
