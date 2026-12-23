package ocimiddleware_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ociclient"
	"github.com/ohseeeye/oci/ocilayout"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/require"
)

type counted struct {
	oci.Registry
	blobs, manifests, tags, ranges atomic.Int64
}

func (r *counted) GetBlob(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	r.blobs.Add(1)
	return r.Registry.GetBlob(ctx, repo, digest)
}
func (r *counted) GetManifest(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	r.manifests.Add(1)
	return r.Registry.GetManifest(ctx, repo, digest)
}
func (r *counted) ResolveTag(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
	r.tags.Add(1)
	return r.Registry.ResolveTag(ctx, repo, tag)
}
func (r *counted) GetBlobRange(ctx context.Context, repo string, digest oci.Digest, start, end int64) (oci.BlobReader, error) {
	r.ranges.Add(1)
	return r.Registry.GetBlobRange(ctx, repo, digest, start, end)
}

func sparse() *ocimem.Registry {
	return ocimem.NewWithConfig(&ocimem.Config{AllowSparseManifests: true})
}
func wrap(t *testing.T, upstream, cache oci.Registry, opts *ocimiddleware.CacheOptions) oci.Registry {
	t.Helper()
	r, err := ocimiddleware.Cache(upstream, cache, opts)
	require.NoError(t, err)
	return r
}
func content(t *testing.T, reader oci.BlobReader, err error) []byte {
	t.Helper()
	require.NoError(t, err)
	defer reader.Close()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	return data
}
func getBlob(t *testing.T, r oci.Registry, digest oci.Digest) []byte {
	t.Helper()
	reader, err := r.GetBlob(t.Context(), "app", digest)
	return content(t, reader, err)
}
func getManifest(t *testing.T, r oci.Registry, digest oci.Digest) []byte {
	t.Helper()
	reader, err := r.GetManifest(t.Context(), "app", digest)
	return content(t, reader, err)
}
func pushBlob(t *testing.T, r oci.Registry, data string) oci.Descriptor {
	t.Helper()
	desc := oci.Descriptor{Digest: ocidigest.FromBytes([]byte(data)), Size: int64(len(data)), MediaType: "application/octet-stream"}
	got, err := r.PushBlob(t.Context(), "app", desc, strings.NewReader(data))
	require.NoError(t, err)
	return got
}
func pushIndex(t *testing.T, r oci.Registry, tag, marker string, children ...oci.Descriptor) (oci.Descriptor, []byte) {
	t.Helper()
	data, err := json.Marshal(oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Manifests: children, Annotations: map[string]string{"marker": marker}})
	require.NoError(t, err)
	params := &oci.PushManifestParameters{}
	if tag != "" {
		params.Tags = []string{tag}
	}
	desc, err := r.PushManifest(t.Context(), "app", data, oci.MediaTypeImageIndex, params)
	require.NoError(t, err)
	return desc.Descriptor, data
}

func TestReadThrough(t *testing.T) {
	for _, backend := range []string{"memory", "layout", "per repository"} {
		t.Run(backend, func(t *testing.T) {
			var cache oci.Registry = sparse()
			var err error
			switch backend {
			case "layout":
				cache, err = ocilayout.New(t.TempDir(), &ocilayout.Options{AllowSparseManifests: true})
			case "per repository":
				cache, err = ocilayout.NewPerRepository(t.TempDir(), &ocilayout.PerRepoOptions{AllowSparseManifests: true})
			}
			require.NoError(t, err)
			upstream := &counted{Registry: ocimem.New()}
			blob := pushBlob(t, upstream, "configuration")
			data, err := json.Marshal(oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: &blob, Layers: []oci.Descriptor{}})
			require.NoError(t, err)
			child, err := upstream.PushManifest(t.Context(), "app", data, oci.MediaTypeImageManifest, nil)
			require.NoError(t, err)
			parent, index := pushIndex(t, upstream, "latest", "parent", child.Descriptor)
			r := wrap(t, upstream, cache, nil)
			require.Equal(t, index, getManifest(t, r, parent.Digest))
			_, err = cache.ResolveManifest(t.Context(), "app", child.Digest)
			require.ErrorIs(t, err, oci.ErrManifestUnknown)
			require.Equal(t, data, getManifest(t, r, child.Digest))
			_, err = cache.ResolveBlob(t.Context(), "app", blob.Digest)
			require.ErrorIs(t, err, oci.ErrBlobUnknown)
			require.Equal(t, []byte("configuration"), getBlob(t, r, blob.Digest))
			require.Equal(t, index, getManifest(t, r, parent.Digest))
			require.Equal(t, data, getManifest(t, r, child.Digest))
			require.Equal(t, []byte("configuration"), getBlob(t, r, blob.Digest))
			require.EqualValues(t, 2, upstream.manifests.Load())
			require.EqualValues(t, 1, upstream.blobs.Load())
			got, err := r.ResolveManifest(t.Context(), "app", parent.Digest)
			require.NoError(t, err)
			require.Equal(t, parent.Digest, got.Digest)
			_, err = r.GetManifest(t.Context(), "other", parent.Digest)
			require.Error(t, err, "manifests do not cross repositories")
		})
	}
}

func TestTagPolicy(t *testing.T) {
	for _, cacheTags := range []bool{false, true} {
		t.Run(strconv.FormatBool(cacheTags), func(t *testing.T) {
			upstream := &counted{Registry: ocimem.New()}
			cache := sparse()
			first, _ := pushIndex(t, upstream, "latest", "first")
			r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{CacheTags: cacheTags})
			got, err := r.ResolveTag(t.Context(), "app", "latest")
			require.NoError(t, err)
			require.Equal(t, first.Digest, got.Digest)
			second, secondData := pushIndex(t, upstream, "latest", "second")
			got, err = r.ResolveTag(t.Context(), "app", "latest")
			require.NoError(t, err)
			if cacheTags {
				require.Equal(t, first.Digest, got.Digest)
				require.EqualValues(t, 1, upstream.tags.Load())
				// A TTL backend expires this assignment; simulate that here.
				require.NoError(t, cache.DeleteTag(t.Context(), "app", "latest"))
			} else {
				require.Equal(t, second.Digest, got.Digest)
				require.EqualValues(t, 2, upstream.tags.Load())
				_, err = cache.ResolveTag(t.Context(), "app", "latest")
				require.Error(t, err, "default must not populate tags")
			}
			reader, err := r.GetTag(t.Context(), "app", "latest")
			require.Equal(t, secondData, content(t, reader, err))
			// An incomplete cache must never determine listings or referrers.
			pushIndex(t, upstream, "uncached", "third")
			tags, err := oci.All(r.Tags(t.Context(), "app", nil))
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"latest", "uncached"}, tags)
			_, err = upstream.PushManifest(t.Context(), "other", secondData, oci.MediaTypeImageIndex, nil)
			require.NoError(t, err)
			repos, err := oci.All(r.Repositories(t.Context(), ""))
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"app", "other"}, repos)
			refData, err := json.Marshal(oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Subject: &second, Manifests: []oci.Descriptor{}})
			require.NoError(t, err)
			ref, err := upstream.PushManifest(t.Context(), "app", refData, oci.MediaTypeImageIndex, nil)
			require.NoError(t, err)
			refs, err := oci.All(r.Referrers(t.Context(), "app", second.Digest, nil))
			require.NoError(t, err)
			require.Len(t, refs, 1)
			require.Equal(t, ref.Digest, refs[0].Digest)
			// counted deliberately exposes only Registry, not optional TagHistory.
			_, err = oci.All(r.(oci.TagHistory).TagHistory(t.Context(), "app", "latest", nil))
			require.ErrorIs(t, err, oci.ErrUnsupported)
		})
	}
}

func TestTagNetworkFallback(t *testing.T) {
	for _, backend := range []string{"memory", "layout"} {
		t.Run(backend, func(t *testing.T) {
			var cache oci.Registry = sparse()
			if backend == "layout" {
				var err error
				cache, err = ocilayout.New(t.TempDir(), &ocilayout.Options{AllowSparseManifests: true})
				require.NoError(t, err)
			}
			upstream := ocimem.New()
			first, _ := pushIndex(t, upstream, "latest", "first")
			handler, err := ociserver.New(upstream, nil)
			require.NoError(t, err)
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			client, err := ociclient.New(strings.TrimPrefix(server.URL, "http://"), &ociclient.Options{Insecure: true})
			require.NoError(t, err)
			var reports []error
			opts := &ocimiddleware.CacheOptions{FallbackTagsOnError: true, OnError: func(err error) { reports = append(reports, err) }}
			r := wrap(t, client, cache, opts)
			got, err := r.ResolveTag(t.Context(), "app", "latest")
			require.NoError(t, err)
			require.Equal(t, first.Digest, got.Digest)
			second, data := pushIndex(t, upstream, "latest", "second")
			got, err = r.ResolveTag(t.Context(), "app", "latest")
			require.NoError(t, err)
			require.Equal(t, second.Digest, got.Digest, "healthy lookups must still see upstream changes")
			require.Empty(t, reports)
			server.Close()
			// A new wrapper must recover the saved assignment from the backend.
			r = wrap(t, client, cache, opts)
			got, err = r.ResolveTag(t.Context(), "app", "latest")
			require.NoError(t, err)
			require.Equal(t, second.Digest, got.Digest)
			reader, err := r.GetTag(t.Context(), "app", "latest")
			require.Equal(t, data, content(t, reader, err))
			require.Len(t, reports, 2)
			_, err = r.ResolveTag(t.Context(), "app", "uncached")
			require.Error(t, err, "an outage cannot supply an uncached tag")
			_, err = wrap(t, client, cache, nil).ResolveTag(t.Context(), "app", "latest")
			require.Error(t, err, "fallback is opt-in")
		})
	}
}

func TestTagFallbackErrors(t *testing.T) {
	connectionErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	for _, test := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"connection refused", connectionErr, true},
		{"wrapped connection", &url.Error{Op: "Head", URL: "https://registry.test", Err: connectionErr}, true},
		{"dns", &net.DNSError{Err: "unavailable", Name: "registry.test"}, true},
		{"transport timeout", context.DeadlineExceeded, true},
		{"eof", io.EOF, true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"no peers", ocimiddleware.ErrNoPeers, true},
		{"not found", oci.ErrManifestUnknown, false},
		{"repository missing", oci.ErrNameUnknown, false},
		{"unauthorized", oci.ErrUnauthorized, false},
		{"denied", oci.ErrDenied, false},
		{"http unauthorized", oci.NewHTTPError(oci.ErrUnauthorized, http.StatusUnauthorized, nil, nil), false},
		{"http unavailable", oci.NewHTTPError(nil, http.StatusServiceUnavailable, nil, nil), false},
		{"canceled", context.Canceled, false},
		{"certificate", &url.Error{Op: "Head", URL: "https://registry.test", Err: x509.UnknownAuthorityError{}}, false},
		{"other", errors.New("backend failure"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := sparse()
			desc, _ := pushIndex(t, cache, "latest", "cached")
			upstream := &tagResolver{Registry: ocimem.New(), resolve: func(context.Context, string, string) (oci.Descriptor, error) {
				return oci.Descriptor{}, test.err
			}}
			r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{FallbackTagsOnError: true})
			got, err := r.ResolveTag(t.Context(), "app", "latest")
			if test.fallback {
				require.NoError(t, err)
				require.Equal(t, desc.Digest, got.Digest)
			} else {
				require.ErrorIs(t, err, test.err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err = r.ResolveTag(ctx, "app", "latest")
			require.ErrorIs(t, err, context.Canceled)
			ctx, cancel = context.WithDeadline(t.Context(), time.Time{})
			defer cancel()
			_, err = r.ResolveTag(ctx, "app", "latest")
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

func TestTagFallbackInvalidation(t *testing.T) {
	for _, action := range []string{"upstream deletion", "push", "delete tag", "delete manifest"} {
		t.Run(action, func(t *testing.T) {
			upstream := ocimem.New()
			cache := &failing{Registry: sparse(), deleteErr: errors.New("cache delete failed")}
			first, data := pushIndex(t, upstream, "latest", "first")
			_, err := cache.PushManifest(t.Context(), "app", data, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}})
			require.NoError(t, err)
			var upstreamErr error
			proxy := &tagResolver{Registry: upstream, resolve: func(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
				if upstreamErr != nil {
					return oci.Descriptor{}, upstreamErr
				}
				return upstream.ResolveTag(ctx, repo, tag)
			}}
			// Override only tag resolution; all mutations still reach upstream.
			r := wrap(t, proxy, cache, &ocimiddleware.CacheOptions{FallbackTagsOnError: true})
			switch action {
			case "upstream deletion":
				require.NoError(t, upstream.DeleteTag(t.Context(), "app", "latest"))
				_, err = r.ResolveTag(t.Context(), "app", "latest")
				require.ErrorIs(t, err, oci.ErrManifestUnknown)
			case "push":
				pushIndex(t, r, "latest", "second")
			case "delete tag":
				require.NoError(t, r.DeleteTag(t.Context(), "app", "latest"))
			case "delete manifest":
				require.NoError(t, r.DeleteManifest(t.Context(), "app", first.Digest))
			}
			upstreamErr = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
			_, err = r.ResolveTag(t.Context(), "app", "latest")
			require.ErrorIs(t, err, upstreamErr, "invalidated values must not return during an outage, even if cache deletion failed")
		})
	}
}

func TestTagFallbackUnavailable(t *testing.T) {
	connectionErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	for _, action := range []string{"missing", "cache error", "canceled during lookup"} {
		t.Run(action, func(t *testing.T) {
			cache := sparse()
			pushIndex(t, cache, "latest", "cached")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			upstream := &tagResolver{resolve: func(context.Context, string, string) (oci.Descriptor, error) {
				if action == "canceled during lookup" {
					cancel()
				}
				return oci.Descriptor{}, connectionErr
			}}
			var cacheRegistry oci.Registry = cache
			var reports []error
			cacheErr := errors.New("cache unavailable")
			switch action {
			case "missing":
				require.NoError(t, cache.DeleteTag(t.Context(), "app", "latest"))
			case "cache error":
				cacheRegistry = &tagResolver{Registry: cache, resolve: func(context.Context, string, string) (oci.Descriptor, error) {
					return oci.Descriptor{}, cacheErr
				}}
			}
			r := wrap(t, upstream, cacheRegistry, &ocimiddleware.CacheOptions{FallbackTagsOnError: true, OnError: func(err error) { reports = append(reports, err) }})
			_, err := r.ResolveTag(ctx, "app", "latest")
			if action == "canceled during lookup" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, connectionErr, "failed fallback must preserve the upstream error")
			}
			if action == "cache error" {
				require.Len(t, reports, 1)
				require.ErrorIs(t, reports[0], cacheErr)
			} else {
				require.Empty(t, reports)
			}
		})
	}
}

type tagResolver struct {
	oci.Registry
	resolve func(context.Context, string, string) (oci.Descriptor, error)
}

func (r *tagResolver) ResolveTag(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
	return r.resolve(ctx, repo, tag)
}

func TestBlobRangesAndInterruptedReads(t *testing.T) {
	upstream := &counted{Registry: ocimem.New()}
	cache := sparse()
	desc := pushBlob(t, upstream, "0123456789")
	dir := t.TempDir()
	r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{TempDir: dir})
	reader, err := r.GetBlobRange(t.Context(), "app", desc.Digest, 2, 5)
	require.Equal(t, []byte("234"), content(t, reader, err))
	_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err)
	reader, err = r.GetBlob(t.Context(), "app", desc.Digest)
	require.NoError(t, err)
	_, err = reader.Read(make([]byte, 3))
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err, "incomplete downloads must not populate")
	ctx, cancel := context.WithCancel(t.Context())
	reader, err = r.GetBlob(ctx, "app", desc.Digest)
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(reader)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, reader.Close())
	_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err, "canceled downloads must not populate")
	require.Equal(t, []byte("0123456789"), getBlob(t, r, desc.Digest))
	reader, err = r.GetBlobRange(t.Context(), "app", desc.Digest, 2, 5)
	require.Equal(t, []byte("234"), content(t, reader, err))
	require.EqualValues(t, 1, upstream.ranges.Load())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "temporary downloads must be removed")
}

func TestConcurrentMisses(t *testing.T) {
	upstream := &counted{Registry: ocimem.New()}
	cache := sparse()
	desc := pushBlob(t, upstream, "shared download")
	r := wrap(t, upstream, cache, nil)
	owner, err := r.GetBlob(t.Context(), "app", desc.Digest)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.GetBlob(ctx, "app", desc.Digest)
	require.ErrorIs(t, err, context.Canceled)
	const clients = 20
	var wg sync.WaitGroup
	results := make(chan error, clients)
	for range clients {
		wg.Go(func() {
			reader, err := r.GetBlob(t.Context(), "app", desc.Digest)
			if err == nil {
				var data []byte
				data, err = io.ReadAll(reader)
				_ = reader.Close()
				if err == nil && string(data) != "shared download" {
					err = errors.New("incorrect shared content")
				}
			}
			results <- err
		})
	}
	require.Equal(t, []byte("shared download"), content(t, owner, nil))
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, upstream.blobs.Load(), "concurrent misses share one download")
}

type badReader struct {
	io.ReadCloser
	desc oci.Descriptor
}

func (r *badReader) Descriptor() oci.Descriptor { return r.desc }

func TestUnverifiedContent(t *testing.T) {
	for _, test := range []struct {
		name, body string
		size       int64
		want       error
	}{
		{"digest", "wrong", 5, oci.ErrDigestInvalid},
		{"short", "ok", 5, oci.ErrSizeInvalid},
		{"long", "too long", 5, oci.ErrSizeInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			desc := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("right")), Size: test.size, MediaType: "application/octet-stream"}
			upstream := &oci.Funcs{GetBlob_: func(context.Context, string, oci.Digest) (oci.BlobReader, error) {
				return &badReader{ReadCloser: io.NopCloser(strings.NewReader(test.body)), desc: desc}, nil
			}}
			cache := sparse()
			r := wrap(t, upstream, cache, nil)
			reader, err := r.GetBlob(t.Context(), "app", desc.Digest)
			require.NoError(t, err)
			_, err = io.ReadAll(reader)
			require.ErrorIs(t, err, test.want)
			require.NoError(t, reader.Close())
			_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
			require.Error(t, err)
		})
	}
}

type failing struct {
	oci.Registry
	readErr, pushErr, deleteErr error
}

func (r *failing) GetBlob(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	if r.readErr != nil {
		return nil, r.readErr
	}
	return r.Registry.GetBlob(ctx, repo, digest)
}
func (r *failing) PushBlob(ctx context.Context, repo string, desc oci.Descriptor, reader io.Reader) (oci.Descriptor, error) {
	if r.pushErr != nil {
		return oci.Descriptor{}, r.pushErr
	}
	return r.Registry.PushBlob(ctx, repo, desc, reader)
}
func (r *failing) DeleteTag(ctx context.Context, repo, tag string) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	return r.Registry.DeleteTag(ctx, repo, tag)
}

func TestCacheFailures(t *testing.T) {
	upstream := &counted{Registry: ocimem.New()}
	desc := pushBlob(t, upstream, "content")
	cache := &failing{Registry: sparse(), readErr: oci.ErrDenied}
	var reported []error
	r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{OnError: func(err error) { reported = append(reported, err) }})
	_, err := r.GetBlob(t.Context(), "app", desc.Digest)
	require.ErrorIs(t, err, oci.ErrDenied)
	require.Zero(t, upstream.blobs.Load(), "access errors must not cause fallback")
	cache.readErr = nil
	cache.pushErr = errors.New("cache full")
	require.Equal(t, []byte("content"), getBlob(t, r, desc.Digest))
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], cache.pushErr)
	_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err)
	r = wrap(t, upstream, cache, &ocimiddleware.CacheOptions{TempDir: filepath.Join(t.TempDir(), "missing"), OnError: func(err error) { reported = append(reported, err) }})
	require.Equal(t, []byte("content"), getBlob(t, r, desc.Digest))
	require.Len(t, reported, 2, "temporary-file failures still serve upstream bytes")
}

func TestWritesAndInvalidation(t *testing.T) {
	upstream := ocimem.New()
	cache := &failing{Registry: sparse()}
	first, _ := pushIndex(t, upstream, "latest", "first")
	r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{CacheTags: true})
	_, err := r.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	_, second := pushIndex(t, upstream, "", "second")
	params := &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(ocidigest.FromBytes([]byte("wrong")).String())}
	_, err = r.PushManifest(t.Context(), "app", second, oci.MediaTypeImageIndex, params)
	require.ErrorIs(t, err, oci.ErrManifestInvalid)
	got, err := r.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, first.Digest, got.Digest)
	params.IfMatch = strconv.Quote(first.Digest.String())
	cache.deleteErr = errors.New("cannot delete cached tag")
	next, err := r.PushManifest(t.Context(), "app", second, oci.MediaTypeImageIndex, params)
	require.NoError(t, err)
	got, err = r.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, next.Digest, got.Digest, "failed invalidation must bypass stale cache")
	require.NoError(t, r.DeleteManifest(t.Context(), "app", next.Digest))
	_, err = r.ResolveTag(t.Context(), "app", "latest")
	require.Error(t, err, "deleted manifest cannot survive through cached aliases")
}

func TestDeleteDuringDownload(t *testing.T) {
	upstream := ocimem.New()
	cache := sparse()
	desc := pushBlob(t, upstream, "deleted while downloading")
	r := wrap(t, upstream, cache, nil)
	reader, err := r.GetBlob(t.Context(), "app", desc.Digest)
	require.NoError(t, err)
	require.NoError(t, r.DeleteBlob(t.Context(), "app", desc.Digest))
	require.Equal(t, []byte("deleted while downloading"), content(t, reader, nil))
	_, err = cache.ResolveBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err, "older fill cannot resurrect content after deletion")
	_, err = r.GetBlob(t.Context(), "app", desc.Digest)
	require.Error(t, err)
}

func TestConditionalPushDiscoversAuthoritativeETag(t *testing.T) {
	upstream := ocimem.New()
	cache := sparse()
	first, firstData := pushIndex(t, upstream, "latest", "first")
	_, err := cache.PushManifest(t.Context(), "app", firstData, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}})
	require.NoError(t, err)
	second, secondData := pushIndex(t, upstream, "latest", "second")
	handler, err := ociserver.New(upstream, nil)
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ociclient.New(strings.TrimPrefix(server.URL, "http://"), &ociclient.Options{Insecure: true})
	require.NoError(t, err)
	r := wrap(t, client, cache, &ocimiddleware.CacheOptions{CacheTags: true})
	got, err := r.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, first.Digest, got.Digest)
	require.False(t, client.SupportsIfMatch())
	_, err = r.PushManifest(t.Context(), "app", firstData, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(first.Digest.String())})
	require.ErrorIs(t, err, oci.ErrManifestInvalid)
	require.True(t, client.SupportsIfMatch())
	got, err = upstream.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, second.Digest, got.Digest)
	require.Equal(t, secondData, getManifest(t, r, second.Digest))
}

func TestConstructorAndTagHistory(t *testing.T) {
	_, err := ocimiddleware.Cache(nil, sparse(), nil)
	require.Error(t, err)
	_, err = ocimiddleware.Cache(sparse(), nil, nil)
	require.Error(t, err)
	_, err = ocimiddleware.Cache(sparse(), sparse(), &ocimiddleware.CacheOptions{TagTTL: -time.Second})
	require.Error(t, err)
	upstream := ocimem.New()
	pushIndex(t, upstream, "latest", "first")
	r := wrap(t, upstream, sparse(), nil)
	history, err := oci.All(r.(oci.TagHistory).TagHistory(t.Context(), "app", "latest", nil))
	require.NoError(t, err)
	require.Len(t, history, 1)
}

func TestTagTTL(t *testing.T) {
	t.Run("caches until expiry then revalidates", func(t *testing.T) {
		for _, cacheTags := range []bool{false, true} {
			name := "TagTTL only"
			if cacheTags {
				name = "TagTTL with CacheTags"
			}
			t.Run(name, func(t *testing.T) {
				upstream := &counted{Registry: ocimem.New()}
				first, _ := pushIndex(t, upstream, "latest", "v1")
				now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				r := wrap(t, upstream, sparse(), &ocimiddleware.CacheOptions{
					CacheTags: cacheTags,
					TagTTL:    30 * time.Second,
					Now:       func() time.Time { return now },
				})

				got, err := r.ResolveTag(t.Context(), "app", "latest")
				require.NoError(t, err)
				require.Equal(t, first.Digest, got.Digest)
				require.Equal(t, int64(1), upstream.tags.Load())

				// Mutate upstream directly while TTL is still valid.
				second, secondData := pushIndex(t, upstream, "latest", "v2")
				now = now.Add(29 * time.Second)
				got, err = r.ResolveTag(t.Context(), "app", "latest")
				require.NoError(t, err)
				require.Equal(t, first.Digest, got.Digest)
				require.Equal(t, int64(1), upstream.tags.Load())

				// At exact expiry (!now.Before(exp)), revalidate upstream.
				now = now.Add(time.Second)
				got, err = r.ResolveTag(t.Context(), "app", "latest")
				require.NoError(t, err)
				require.Equal(t, second.Digest, got.Digest)
				require.Equal(t, int64(2), upstream.tags.Load())

				// GetTag within refreshed TTL serves from cache without another upstream hit.
				now = now.Add(10 * time.Second)
				reader, err := r.GetTag(t.Context(), "app", "latest")
				require.Equal(t, secondData, content(t, reader, err))
				require.Equal(t, int64(2), upstream.tags.Load())
			})
		}
	})

	t.Run("cold start revalidates pre-populated cache backend", func(t *testing.T) {
		upstream := &counted{Registry: ocimem.New()}
		cache := sparse()
		_, _ = pushIndex(t, cache, "latest", "stale-in-shared-bucket")
		fresh, _ := pushIndex(t, upstream, "latest", "fresh-upstream")
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

		r := wrap(t, upstream, cache, &ocimiddleware.CacheOptions{
			TagTTL: 30 * time.Second,
			Now:    func() time.Time { return now },
		})
		got, err := r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, fresh.Digest, got.Digest)
		require.Equal(t, int64(1), upstream.tags.Load())

		// Subsequent call within TTL uses cache.
		got, err = r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, fresh.Digest, got.Digest)
		require.Equal(t, int64(1), upstream.tags.Load())
	})

	t.Run("expired tag falls back on network error without refreshing TTL", func(t *testing.T) {
		upstream := ocimem.New()
		first, _ := pushIndex(t, upstream, "latest", "v1")
		var upstreamErr error
		proxy := &tagResolver{Registry: upstream, resolve: func(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
			if upstreamErr != nil {
				return oci.Descriptor{}, upstreamErr
			}
			return upstream.ResolveTag(ctx, repo, tag)
		}}
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var reports []error
		r := wrap(t, proxy, sparse(), &ocimiddleware.CacheOptions{
			TagTTL:              30 * time.Second,
			FallbackTagsOnError: true,
			Now:                 func() time.Time { return now },
			OnError:             func(err error) { reports = append(reports, err) },
		})

		got, err := r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, first.Digest, got.Digest)

		// Expire TTL and simulate upstream outage.
		now = now.Add(30 * time.Second)
		upstreamErr = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		got, err = r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, first.Digest, got.Digest)
		require.Len(t, reports, 1)

		// Upstream recovers with a new digest; next call immediately revalidates (no TTL refresh on fallback).
		second, _ := pushIndex(t, upstream, "latest", "v2")
		upstreamErr = nil
		got, err = r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, second.Digest, got.Digest)
	})

	t.Run("upstream deletion after expiry invalidates cache", func(t *testing.T) {
		upstream := ocimem.New()
		_, _ = pushIndex(t, upstream, "latest", "v1")
		var upstreamErr error
		proxy := &tagResolver{Registry: upstream, resolve: func(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
			if upstreamErr != nil {
				return oci.Descriptor{}, upstreamErr
			}
			return upstream.ResolveTag(ctx, repo, tag)
		}}
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		r := wrap(t, proxy, sparse(), &ocimiddleware.CacheOptions{
			TagTTL:              30 * time.Second,
			FallbackTagsOnError: true,
			Now:                 func() time.Time { return now },
		})

		_, err := r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)

		require.NoError(t, upstream.DeleteTag(t.Context(), "app", "latest"))
		now = now.Add(30 * time.Second)
		_, err = r.ResolveTag(t.Context(), "app", "latest")
		require.ErrorIs(t, err, oci.ErrManifestUnknown)

		// A subsequent outage must not resurrect the deleted tag.
		upstreamErr = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		_, err = r.ResolveTag(t.Context(), "app", "latest")
		require.ErrorIs(t, err, upstreamErr)
	})

	t.Run("push and delete through wrapper invalidate TTL immediately", func(t *testing.T) {
		upstream := &counted{Registry: ocimem.New()}
		first, _ := pushIndex(t, upstream, "latest", "v1")
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		r := wrap(t, upstream, sparse(), &ocimiddleware.CacheOptions{
			TagTTL: time.Hour,
			Now:    func() time.Time { return now },
		})

		got, err := r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, first.Digest, got.Digest)

		second, _ := pushIndex(t, r, "latest", "v2")
		got, err = r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, second.Digest, got.Digest)

		require.NoError(t, r.DeleteTag(t.Context(), "app", "latest"))
		_, err = r.ResolveTag(t.Context(), "app", "latest")
		require.ErrorIs(t, err, oci.ErrManifestUnknown)
	})

	t.Run("concurrent expiry shares one upstream revalidation", func(t *testing.T) {
		upstream := ocimem.New()
		first, _ := pushIndex(t, upstream, "latest", "v1")
		second, _ := pushIndex(t, upstream, "latest", "v2")
		_ = first

		var calls atomic.Int64
		entered := make(chan struct{})
		release := make(chan struct{})
		var gate atomic.Bool
		proxy := &tagResolver{Registry: upstream, resolve: func(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
			calls.Add(1)
			if gate.Load() {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			return upstream.ResolveTag(ctx, repo, tag)
		}}
		var nowMu sync.Mutex
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		r := wrap(t, proxy, sparse(), &ocimiddleware.CacheOptions{
			TagTTL: 30 * time.Second,
			Now: func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			},
		})

		_, err := r.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, err)
		require.Equal(t, int64(1), calls.Load())

		nowMu.Lock()
		now = now.Add(30 * time.Second)
		nowMu.Unlock()
		gate.Store(true)

		var wg sync.WaitGroup
		results := make([]oci.Digest, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d, resolveErr := r.ResolveTag(t.Context(), "app", "latest")
				results[i], errs[i] = d.Digest, resolveErr
			}()
		}
		<-entered
		// Give the second goroutine a brief moment to queue on the flight.
		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()

		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.Equal(t, second.Digest, results[0])
		require.Equal(t, second.Digest, results[1])
		require.Equal(t, int64(2), calls.Load(), "concurrent expired waiters should share one upstream revalidation")
	})
}
