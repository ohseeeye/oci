package ocis3

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/internal/ocitest"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	pail "github.com/ohseeeye/pail-go"
	"github.com/stretchr/testify/require"
)

var _ ociserver.Redirecter = (*Registry)(nil)

func pushBlob(t *testing.T, r oci.Registry, repo, data string) oci.Descriptor {
	t.Helper()
	desc := oci.Descriptor{Digest: ocidigest.FromBytes([]byte(data)), Size: int64(len(data)), MediaType: "application/octet-stream"}
	got, err := r.PushBlob(t.Context(), repo, desc, strings.NewReader(data))
	require.NoError(t, err)
	return got
}

func manifestBytes(t *testing.T, m oci.IndexOrManifest) []byte {
	t.Helper()
	data, err := json.Marshal(m)
	require.NoError(t, err)
	return data
}

func readContent(t *testing.T, reader oci.BlobReader, err error) []byte {
	t.Helper()
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return data
}

func TestSharedContentAndPersistence(t *testing.T) {
	r := newRegistry(t)
	var err error
	config := pushBlob(t, r, "example/app", "{}")
	layer := pushBlob(t, r, "example/app", "layer")
	pushBlob(t, r, "other/app", "other")
	_, err = r.ResolveBlob(t.Context(), "other/app", layer.Digest)
	require.ErrorIs(t, err, oci.ErrBlobUnknown)
	config.MediaType = oci.MediaTypeImageConfig
	data := manifestBytes(t, oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: &config, Layers: []oci.Descriptor{layer}})
	desc, err := r.PushManifest(t.Context(), "example/app", data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{Tags: []string{"v1", "latest"}})
	require.NoError(t, err)
	// Deleting one membership leaves mounted content available elsewhere.
	mounted, err := r.MountBlob(t.Context(), "example/app", "other/app", layer.Digest)
	require.NoError(t, err)
	require.Equal(t, layer, mounted)
	require.ErrorIs(t, r.DeleteBlob(t.Context(), "example/app", layer.Digest), oci.ErrDenied)
	require.NoError(t, r.DeleteBlob(t.Context(), "other/app", layer.Digest))
	r = &Registry{bucket: r.bucket, prefix: r.prefix, partSize: r.partSize}
	got, err := r.ResolveTag(t.Context(), "example/app", "latest")
	require.NoError(t, err)
	require.Equal(t, desc.Descriptor, got)
	require.Equal(t, []string{"latest", "v1"}, desc.Tags)
	br, err := r.GetTag(t.Context(), "example/app", "latest")
	require.Equal(t, data, readContent(t, br, err))
	br, err = r.GetManifest(t.Context(), "example/app", desc.Digest)
	require.Equal(t, data, readContent(t, br, err))
	br, err = r.GetBlobRange(t.Context(), "example/app", layer.Digest, 1, 4)
	require.Equal(t, []byte("aye"), readContent(t, br, err))
	br, err = r.GetBlobRange(t.Context(), "example/app", layer.Digest, 3, 100)
	require.Equal(t, []byte("er"), readContent(t, br, err))
	_, err = r.GetBlobRange(t.Context(), "example/app", layer.Digest, -1, 2)
	require.ErrorIs(t, err, oci.ErrRangeInvalid)
	_, err = r.GetBlobRange(t.Context(), "example/app", layer.Digest, 6, -1)
	require.ErrorIs(t, err, oci.ErrRangeInvalid)
	tags, err := oci.All(r.Tags(t.Context(), "example/app", &oci.TagsParameters{StartAfter: "latest", Limit: 1}))
	require.NoError(t, err)
	require.Equal(t, []string{"v1"}, tags)
	repos, err := oci.All(r.Repositories(t.Context(), "example/app"))
	require.NoError(t, err)
	require.Equal(t, []string{"other/app"}, repos)
}

func TestBlobValidationAndCancellation(t *testing.T) {
	r := newRegistry(t)
	good := pushBlob(t, r, "example", "good")
	_, err := r.PushBlob(t.Context(), "example", good, strings.NewReader("evil"))
	require.ErrorIs(t, err, oci.ErrDigestInvalid, "duplicate content must still be verified")
	bad := good
	bad.Size++
	_, err = r.PushBlob(t.Context(), "example", bad, strings.NewReader("good"))
	require.ErrorIs(t, err, oci.ErrSizeInvalid)
	bad.Size = -1
	_, err = r.PushBlob(t.Context(), "example", bad, strings.NewReader("good"))
	require.ErrorIs(t, err, oci.ErrSizeInvalid)
	bad.Digest = "sha256:../../escape"
	bad.Size = 4
	_, err = r.PushBlob(t.Context(), "example", bad, strings.NewReader("good"))
	require.ErrorIs(t, err, oci.ErrDigestInvalid)
	_, err = r.PushBlob(t.Context(), "../bad", good, strings.NewReader("good"))
	require.ErrorIs(t, err, oci.ErrNameInvalid)
	empty := pushBlob(t, r, "example", "")
	br, err := r.GetBlob(t.Context(), "example", empty.Digest)
	require.Empty(t, readContent(t, br, err))
	dw, err := ocidigest.NewWriter(nil, ocidigest.SHA512)
	require.NoError(t, err)
	_, err = dw.Write([]byte("sha512"))
	require.NoError(t, err)
	digest, err := dw.Digest()
	require.NoError(t, err)
	_, err = r.PushBlob(t.Context(), "example", oci.Descriptor{Digest: digest, Size: 6}, strings.NewReader("sha512"))
	require.NoError(t, err)
	br, err = r.GetBlob(t.Context(), "example", digest)
	require.Equal(t, []byte("sha512"), readContent(t, br, err))
	ctx, cancel := context.WithCancel(t.Context())
	br, err = r.GetBlob(ctx, "example", good.Digest)
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(br)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, br.Close())
	_, err = r.PushBlob(ctx, "example", good, strings.NewReader("good"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = oci.All(r.Tags(ctx, "example", nil))
	require.ErrorIs(t, err, context.Canceled)
}

func TestManifestReferencesAndReferrers(t *testing.T) {
	r := newRegistry(t)
	config := pushBlob(t, r, "source", "{}")
	config.MediaType = oci.MediaTypeImageConfig
	m := oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: &config}
	data := manifestBytes(t, m)
	_, err := r.PushManifest(t.Context(), "target", data, m.MediaType, &oci.PushManifestParameters{Tags: []string{"latest"}})
	require.ErrorIs(t, err, oci.ErrManifestInvalid)
	_, err = r.ResolveTag(t.Context(), "target", "latest")
	require.ErrorIs(t, err, oci.ErrNameUnknown, "failed writes must roll back repository creation")
	child, err := r.PushManifest(t.Context(), "source", data, m.MediaType, nil)
	require.NoError(t, err)
	index := oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Manifests: []oci.Descriptor{child.Descriptor}}
	idx, err := r.PushManifest(t.Context(), "source", manifestBytes(t, index), index.MediaType, nil)
	require.NoError(t, err)
	require.ErrorIs(t, r.DeleteManifest(t.Context(), "source", child.Digest), oci.ErrDenied)
	require.NoError(t, r.DeleteManifest(t.Context(), "source", idx.Digest))
	// A subject is allowed to be absent; annotations are repository scoped.
	subject := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("absent")), Size: 6, MediaType: oci.MediaTypeImageManifest}
	m.Subject = &subject
	m.Annotations = map[string]string{"note": "test"}
	m.ArtifactType = "application/example"
	foreign := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("foreign")), Size: 7, MediaType: "application/foreign", URLs: []string{"https://example.com/layer"}}
	m.Layers = []oci.Descriptor{foreign}
	ref, err := r.PushManifest(t.Context(), "source", manifestBytes(t, m), m.MediaType, nil)
	require.NoError(t, err)
	refs, err := oci.All(r.Referrers(t.Context(), "source", subject.Digest, nil))
	require.NoError(t, err)
	require.Len(t, refs, 1)
	require.Equal(t, ref.Digest, refs[0].Digest)
	require.Equal(t, m.Annotations, refs[0].Annotations)
	require.Equal(t, m.ArtifactType, refs[0].ArtifactType)
	refs, err = oci.All(r.Referrers(t.Context(), "source", subject.Digest, &oci.ReferrersParameters{ArtifactType: "application/other"}))
	require.NoError(t, err)
	require.Empty(t, refs)
	_, err = r.MountBlob(t.Context(), "source", "target", config.Digest)
	require.NoError(t, err)
	_, err = r.PushManifest(t.Context(), "target", manifestBytes(t, m), m.MediaType, nil)
	require.NoError(t, err, "same manifest annotations must work in multiple repositories")
	require.NoError(t, r.DeleteManifest(t.Context(), "source", ref.Digest))
	refs, err = oci.All(r.Referrers(t.Context(), "target", subject.Digest, nil))
	require.NoError(t, err)
	require.Len(t, refs, 1)
	require.NoError(t, r.DeleteManifest(t.Context(), "source", child.Digest))
	require.NoError(t, r.DeleteBlob(t.Context(), "source", config.Digest))
	br, err := r.GetBlob(t.Context(), "target", config.Digest)
	require.Equal(t, []byte("{}"), readContent(t, br, err))
}

func TestNewOptionsValidation(t *testing.T) {
	client, err := pail.New(&pail.Options{Endpoint: "http://127.0.0.1:9000", PathStyle: true})
	require.NoError(t, err)

	_, err = New(nil, nil)
	require.Error(t, err)

	_, err = New(client.Bucket(""), nil)
	require.Error(t, err)

	bucket := client.Bucket("registry")
	_, err = New(bucket, &Options{Prefix: "../bad"})
	require.Error(t, err)
	_, err = New(bucket, &Options{PartSize: 1024})
	require.Error(t, err)
	_, err = New(bucket, &Options{Concurrency: -1})
	require.Error(t, err)
	_, err = New(bucket, &Options{RedirectTTL: -time.Second})
	require.Error(t, err)

	r, err := New(bucket, &Options{Prefix: "/oci/", PartSize: 6 * 1024 * 1024, Concurrency: 4, AllowSparseManifests: true, RedirectTTL: 10 * time.Minute})
	require.NoError(t, err)
	require.Equal(t, "oci/v1/", r.prefix)
	require.Equal(t, 6*1024*1024, r.partSize)
	require.Equal(t, 4, r.concurrency)
	require.True(t, r.allowSparseManifests)
	require.Equal(t, 10*time.Minute, r.redirectTTL)
}

func TestBlobRedirect(t *testing.T) {
	r := newRegistry(t)
	blob := pushBlob(t, r, "app", "hello redirect")
	handler, err := ociserver.New(r, nil)
	require.NoError(t, err)

	// Disabled by default: streams blob directly.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "hello redirect", rec.Body.String())

	// Enabled via RedirectTTL: GET returns 307 to presigned URL, HEAD stays 200.
	r.redirectTTL = 5 * time.Minute
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil))
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	wantKey, err := r.blobKey(blob.Digest)
	require.NoError(t, err)
	require.Equal(t, "https://storage.example.test/test/"+wantKey+"?expires=300", rec.Header().Get("Location"))

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/v2/app/blobs/"+blob.Digest.String(), nil))
	require.Equal(t, http.StatusOK, rec.Code)

	// Unsupported presigner falls back to streaming.
	m := r.bucket.(*memoryObjects)
	m.presignErr = pail.ErrUnsupported
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "hello redirect", rec.Body.String())

	// Unexpected signing error is surfaced.
	m.presignErr = errors.New("signer failure")
	_, _, err = r.Redirect(httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil), blob, "app")
	require.ErrorContains(t, err, "signer failure")
}

func TestBlobRedirectThroughMiddleware(t *testing.T) {
	local := newRegistry(t)
	local.redirectTTL = 5 * time.Minute
	localBlob := pushBlob(t, local, "team/app", "local-s3-blob")

	upstream := ocimem.New()
	upstreamBlob := pushBlob(t, upstream, "mirror/app", "cached-s3-blob")
	cacheReg := newRegistry(t)
	cacheReg.allowSparseManifests = true
	cacheReg.redirectTTL = 5 * time.Minute

	cached, err := ocimiddleware.Cache(upstream, cacheReg, nil)
	require.NoError(t, err)
	routed := ocimiddleware.Selector(func(repo string) oci.Registry {
		if strings.HasPrefix(repo, "mirror/") {
			return ocimiddleware.ReadOnly(cached)
		}
		return local
	})
	wrapped := ociserver.WithAuthorizer(
		ocimiddleware.AccessCheckerContext(routed, func(_ context.Context, repo string, access ocimiddleware.AccessKind) error {
			if access == ocimiddleware.AccessRead && (repo == "team/app" || repo == "mirror/app") {
				return nil
			}
			return ociserver.DeniedError("denied")
		}),
		ociserver.AuthorizerFunc(func(w http.ResponseWriter, r *http.Request, _, _ string, next http.Handler) {
			next.ServeHTTP(w, r)
		}),
	)

	handler, err := ociserver.New(wrapped, nil)
	require.NoError(t, err)

	// Local ocis3 blob redirects to presigned URL.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/team/app/blobs/"+localBlob.Digest.String(), nil))
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	wantLocalKey, err := local.blobKey(localBlob.Digest)
	require.NoError(t, err)
	require.Equal(t, "https://storage.example.test/test/"+wantLocalKey+"?expires=300", rec.Header().Get("Location"))

	// Mirror cache miss streams from upstream and populates ocis3 cache.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/mirror/app/blobs/"+upstreamBlob.Digest.String(), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "cached-s3-blob", rec.Body.String())

	// Subsequent mirror pull hits ocis3 cache and redirects to presigned URL.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/mirror/app/blobs/"+upstreamBlob.Digest.String(), nil))
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	wantCacheKey, err := cacheReg.blobKey(upstreamBlob.Digest)
	require.NoError(t, err)
	require.Equal(t, "https://storage.example.test/test/"+wantCacheKey+"?expires=300", rec.Header().Get("Location"))
}

func TestConditionalManifestPush(t *testing.T) {
	ocitest.CheckConditionalManifestPush(t, newRegistry(t))
}

func TestConditionalManifestPushMissingRepository(t *testing.T) {
	r := newRegistry(t)
	data := manifestBytes(t, oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex})
	digest := ocidigest.FromBytes(data)
	for _, tc := range []struct {
		tags []string
		want error
	}{
		{[]string{"latest"}, oci.ErrPreconditionFailed},
		{[]string{"latest", "latest"}, oci.ErrManifestInvalid},
	} {
		_, err := r.PushManifest(t.Context(), "missing", data, oci.MediaTypeImageIndex,
			&oci.PushManifestParameters{Tags: tc.tags, IfMatch: strconv.Quote(digest.String())})
		require.ErrorIs(t, err, tc.want)
	}
	repos, err := oci.All(r.Repositories(t.Context(), ""))
	require.NoError(t, err)
	require.Empty(t, repos, "failed conditions must not create repositories")
	require.Empty(t, r.bucket.(*memoryObjects).objects, "failed conditions must not write objects")
}

func TestSparseManifests(t *testing.T) {
	r := newRegistry(t)
	r.allowSparseManifests = true
	ocitest.CheckSparseManifests(t, r)
}

func TestReferrersArtifactTypePrefixAndSingleRepoCheck(t *testing.T) {
	r := newRegistry(t)
	m := r.bucket.(*memoryObjects)

	config := pushBlob(t, r, "app", "{}")
	config.MediaType = oci.MediaTypeImageConfig
	subject := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("subject")), Size: 7, MediaType: oci.MediaTypeImageManifest}

	sbom := oci.IndexOrManifest{
		SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest,
		Config: &config, Subject: &subject, ArtifactType: "application/spdx+json",
	}
	sig := oci.IndexOrManifest{
		SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest,
		Config: &config, Subject: &subject, ArtifactType: "application/vnd.example.sig",
	}
	untypedIndex := oci.IndexOrManifest{
		SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex,
		Subject: &subject, Manifests: []oci.Descriptor{},
	}

	sbomDesc, err := r.PushManifest(t.Context(), "app", manifestBytes(t, sbom), sbom.MediaType, &oci.PushManifestParameters{Tags: []string{"t1", "t2", "t3"}})
	require.NoError(t, err)
	sigDesc, err := r.PushManifest(t.Context(), "app", manifestBytes(t, sig), sig.MediaType, nil)
	require.NoError(t, err)
	untypedDesc, err := r.PushManifest(t.Context(), "app", manifestBytes(t, untypedIndex), untypedIndex.MediaType, nil)
	require.NoError(t, err)

	// Unfiltered query lists all 3 referrers (including empty artifactType) with 1 repo check.
	m.referrerGETs, m.catalogStats = 0, 0
	all, err := oci.All(r.Referrers(t.Context(), "app", subject.Digest, nil))
	require.NoError(t, err)
	require.Len(t, all, 3)
	require.Equal(t, 3, m.referrerGETs)
	require.Equal(t, 1, m.catalogStats)

	// Filtered query only reads the matching artifactType prefix.
	m.referrerGETs, m.catalogStats = 0, 0
	onlySBOM, err := oci.All(r.Referrers(t.Context(), "app", subject.Digest, &oci.ReferrersParameters{ArtifactType: "application/spdx+json"}))
	require.NoError(t, err)
	require.Len(t, onlySBOM, 1)
	require.Equal(t, sbomDesc.Digest, onlySBOM[0].Digest)
	require.Equal(t, 1, m.referrerGETs)
	require.Equal(t, 1, m.catalogStats)

	// Non-matching artifactType performs zero referrer GETs.
	m.referrerGETs, m.catalogStats = 0, 0
	none, err := oci.All(r.Referrers(t.Context(), "app", subject.Digest, &oci.ReferrersParameters{ArtifactType: "application/nonexistent"}))
	require.NoError(t, err)
	require.Empty(t, none)
	require.Zero(t, m.referrerGETs)
	require.Equal(t, 1, m.catalogStats)

	// Tags() also performs only a single repo check regardless of tag count.
	m.catalogStats = 0
	tags, err := oci.All(r.Tags(t.Context(), "app", nil))
	require.NoError(t, err)
	require.Equal(t, []string{"t1", "t2", "t3"}, tags)
	require.Equal(t, 1, m.catalogStats)

	// Deleting an untyped index removes its referrer entry cleanly.
	require.NoError(t, r.DeleteManifest(t.Context(), "app", untypedDesc.Digest))
	require.NoError(t, r.DeleteManifest(t.Context(), "app", sigDesc.Digest))
	remaining, err := oci.All(r.Referrers(t.Context(), "app", subject.Digest, nil))
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, sbomDesc.Digest, remaining[0].Digest)
}
