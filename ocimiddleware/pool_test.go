package ocimiddleware_test

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ociclient"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/require"
)

type errPeer struct {
	*oci.Funcs
	err error
}

func newErrPeer(err error) *errPeer {
	return &errPeer{
		Funcs: &oci.Funcs{NewError: func(context.Context, string, string) error { return err }},
		err:   err,
	}
}

func (e *errPeer) TagHistory(context.Context, string, string, *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	return oci.ErrorSeq[oci.Descriptor](e.err)
}

func (e *errPeer) Redirect(*http.Request, oci.Descriptor, string) (bool, string, error) {
	return false, "", e.err
}

func staticPool(t *testing.T, opts *ocimiddleware.PoolOptions, peers ...oci.Registry) oci.Registry {
	t.Helper()
	p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) { return peers, nil }, opts)
	require.NoError(t, err)
	return p
}

func TestPoolConstructorAndEmptyPeers(t *testing.T) {
	_, err := ocimiddleware.Pool(nil, nil)
	require.Error(t, err)

	empty := staticPool(t, nil)
	_, err = empty.ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)
	_, err = oci.All(empty.Tags(t.Context(), "app", nil))
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)

	_, err = staticPool(t, nil, nil, nil).ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)

	providerErr := errors.New("discovery unavailable")
	broken, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) { return nil, providerErr }, nil)
	require.NoError(t, err)
	_, err = broken.ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, providerErr)
}

func TestPoolRoundRobinAndDynamicUpdates(t *testing.T) {
	p1, p2 := &counted{Registry: ocimem.New()}, &counted{Registry: ocimem.New()}
	d1, _ := pushIndex(t, p1, "latest", "same")
	pushIndex(t, p2, "latest", "same")

	var mu sync.Mutex
	peers := []oci.Registry{p1, nil, p2}
	pool, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
		mu.Lock()
		defer mu.Unlock()
		return peers, nil
	}, nil)
	require.NoError(t, err)

	for range 4 {
		got, resolveErr := pool.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, resolveErr)
		require.Equal(t, d1.Digest, got.Digest)
	}
	require.Equal(t, int64(2), p1.tags.Load())
	require.Equal(t, int64(2), p2.tags.Load())

	mu.Lock()
	peers = []oci.Registry{p2}
	mu.Unlock()
	for range 3 {
		got, resolveErr := pool.ResolveTag(t.Context(), "app", "latest")
		require.NoError(t, resolveErr)
		require.Equal(t, d1.Digest, got.Digest)
	}
	require.Equal(t, int64(2), p1.tags.Load())
	require.Equal(t, int64(5), p2.tags.Load())
}

func TestPoolFailoverReadsAndLists(t *testing.T) {
	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	healthy := ocimem.New()
	blob := pushBlob(t, healthy, "hello world")
	manifestDesc, manifestData := pushIndex(t, healthy, "v1", "ok")

	t.Run("all read and list operations fail over on network error", func(t *testing.T) {
		dead := newErrPeer(netErr)
		var failovers atomic.Int64
		opts := &ocimiddleware.PoolOptions{OnFailover: func(err error) {
			if errors.Is(err, netErr) {
				failovers.Add(1)
			}
		}}
		next := func() oci.Registry { return staticPool(t, opts, dead, healthy) }

		gotDesc, err := next().ResolveTag(t.Context(), "app", "v1")
		require.NoError(t, err)
		require.Equal(t, manifestDesc.Digest, gotDesc.Digest)

		r, err := next().GetTag(t.Context(), "app", "v1")
		require.Equal(t, manifestData, content(t, r, err))

		gotDesc, err = next().ResolveManifest(t.Context(), "app", manifestDesc.Digest)
		require.NoError(t, err)
		require.Equal(t, manifestDesc.Digest, gotDesc.Digest)

		r, err = next().GetManifest(t.Context(), "app", manifestDesc.Digest)
		require.Equal(t, manifestData, content(t, r, err))

		gotDesc, err = next().ResolveBlob(t.Context(), "app", blob.Digest)
		require.NoError(t, err)
		require.Equal(t, blob.Digest, gotDesc.Digest)

		r, err = next().GetBlob(t.Context(), "app", blob.Digest)
		require.Equal(t, []byte("hello world"), content(t, r, err))

		r, err = next().GetBlobRange(t.Context(), "app", blob.Digest, 0, 5)
		require.Equal(t, []byte("hello"), content(t, r, err))

		repos, err := oci.All(next().Repositories(t.Context(), ""))
		require.NoError(t, err)
		require.Equal(t, []string{"app"}, repos)

		tags, err := oci.All(next().Tags(t.Context(), "app", nil))
		require.NoError(t, err)
		require.Equal(t, []string{"v1"}, tags)

		refs, err := oci.All(next().Referrers(t.Context(), "app", manifestDesc.Digest, nil))
		require.NoError(t, err)
		require.Empty(t, refs)

		history, err := oci.All(next().(oci.TagHistory).TagHistory(t.Context(), "app", "v1", nil))
		require.NoError(t, err)
		require.Len(t, history, 1)
		require.Equal(t, int64(11), failovers.Load())
	})

	t.Run("redirect fails over on network error", func(t *testing.T) {
		var failovers atomic.Int64
		okBackend := &redirectBackend{
			Registry: healthy,
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				return true, "https://cdn.example.test/blob", nil
			},
		}
		p := staticPool(t, &ocimiddleware.PoolOptions{OnFailover: func(error) { failovers.Add(1) }}, newErrPeer(netErr), okBackend)
		req := httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil)
		ok, target, err := requireRedirecter(t, p).Redirect(req, blob, "app")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "https://cdn.example.test/blob", target)
		require.Equal(t, int64(1), failovers.Load())
	})

	t.Run("iterator does not retry after yielding an item", func(t *testing.T) {
		partial := &oci.Funcs{Tags_: func(context.Context, string, *oci.TagsParameters) iter.Seq2[string, error] {
			return func(yield func(string, error) bool) {
				if yield("v1", nil) {
					yield("", netErr)
				}
			}
		}}
		var failovers atomic.Int64
		p := staticPool(t, &ocimiddleware.PoolOptions{OnFailover: func(error) { failovers.Add(1) }}, partial, healthy)

		var got []string
		var gotErr error
		for tag, iterErr := range p.Tags(t.Context(), "app", nil) {
			if iterErr != nil {
				gotErr = iterErr
				break
			}
			got = append(got, tag)
		}
		require.Equal(t, []string{"v1"}, got)
		require.ErrorIs(t, gotErr, netErr)
		require.Equal(t, int64(0), failovers.Load())
	})

	t.Run("all peers failing returns last network error", func(t *testing.T) {
		var failovers []error
		p := staticPool(t, &ocimiddleware.PoolOptions{OnFailover: func(err error) { failovers = append(failovers, err) }}, newErrPeer(netErr), newErrPeer(io.ErrUnexpectedEOF))
		_, err := p.ResolveTag(t.Context(), "app", "v1")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Len(t, failovers, 1)
		require.ErrorIs(t, failovers[0], netErr)
	})
}

func TestPoolDoesNotFailoverOnAuthoritativeOrCanceledErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"manifest unknown", oci.ErrManifestUnknown},
		{"blob unknown", oci.ErrBlobUnknown},
		{"name unknown", oci.ErrNameUnknown},
		{"http 401", oci.NewHTTPError(oci.ErrUnauthorized, http.StatusUnauthorized, nil, nil)},
		{"http 503", oci.NewHTTPError(nil, http.StatusServiceUnavailable, nil, nil)},
		{"tls cert error", &url.Error{Op: "Get", URL: "https://peer.test", Err: x509.UnknownAuthorityError{}}},
		{"generic error", errors.New("unexpected")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := &counted{Registry: ocimem.New()}
			pushIndex(t, second, "latest", "ok")
			var failovers atomic.Int64
			p := staticPool(t, &ocimiddleware.PoolOptions{OnFailover: func(error) { failovers.Add(1) }}, newErrPeer(tc.err), second)
			_, err := p.ResolveTag(t.Context(), "app", "latest")
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, int64(0), second.tags.Load())
			require.Equal(t, int64(0), failovers.Load())
		})
	}

	t.Run("caller cancellation stops failover", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		first := &tagResolver{resolve: func(context.Context, string, string) (oci.Descriptor, error) {
			cancel()
			return oci.Descriptor{}, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}}
		second := &counted{Registry: ocimem.New()}
		_, err := staticPool(t, nil, first, second).ResolveTag(ctx, "app", "latest")
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, int64(0), second.tags.Load())
	})
}

func TestPoolWritesAndDeletesDoNotAutoRetry(t *testing.T) {
	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	dead, healthy := newErrPeer(netErr), ocimem.New()
	blobDesc := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("abc")), Size: 3, MediaType: "application/octet-stream"}
	next := func() oci.Registry { return staticPool(t, nil, dead, healthy) }

	_, err := next().PushBlob(t.Context(), "app", blobDesc, strings.NewReader("abc"))
	require.ErrorIs(t, err, netErr)
	_, err = next().PushBlobChunked(t.Context(), "app", 0)
	require.ErrorIs(t, err, netErr)
	_, err = next().PushBlobChunkedResume(t.Context(), "app", "sess", 0, 0)
	require.ErrorIs(t, err, netErr)
	_, err = next().MountBlob(t.Context(), "src", "app", blobDesc.Digest)
	require.ErrorIs(t, err, netErr)
	_, err = next().PushManifest(t.Context(), "app", []byte(`{}`), oci.MediaTypeImageIndex, nil)
	require.ErrorIs(t, err, netErr)
	require.ErrorIs(t, next().DeleteBlob(t.Context(), "app", blobDesc.Digest), netErr)
	require.ErrorIs(t, next().DeleteManifest(t.Context(), "app", blobDesc.Digest), netErr)
	require.ErrorIs(t, next().DeleteTag(t.Context(), "app", "v1"), netErr)
}

func TestCacheWithPoolOverHTTPFailoverAndFallback(t *testing.T) {
	primaryStore := ocimem.New()
	blob := pushBlob(t, primaryStore, "shared layer payload")
	v1, _ := pushIndex(t, primaryStore, "latest", "v1")

	startPrimary := func() (*httptest.Server, oci.Registry) {
		h, err := ociserver.New(primaryStore, nil)
		require.NoError(t, err)
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		client, err := ociclient.New(strings.TrimPrefix(srv.URL, "http://"), &ociclient.Options{Insecure: true})
		require.NoError(t, err)
		return srv, client
	}
	srv1, c1 := startPrimary()
	srv2, c2 := startPrimary()

	var mu sync.Mutex
	peers := []oci.Registry{c1, c2}
	pool, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
		mu.Lock()
		defer mu.Unlock()
		return peers, nil
	}, nil)
	require.NoError(t, err)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	edge := wrap(t, pool, sparse(), &ocimiddleware.CacheOptions{
		TagTTL:              30 * time.Second,
		FallbackTagsOnError: true,
		Now:                 func() time.Time { return now },
	})

	got, err := edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v1.Digest, got.Digest)
	require.Equal(t, []byte("shared layer payload"), getBlob(t, edge, blob.Digest))

	// Primary 1 goes down; after TTL expiry edge fails over to Primary 2.
	srv1.Close()
	v2, _ := pushIndex(t, primaryStore, "latest", "v2")
	now = now.Add(30 * time.Second)
	got, err = edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v2.Digest, got.Digest)

	// All primaries disappear (ErrNoPeers); after TTL expiry edge falls back to v2.
	srv2.Close()
	mu.Lock()
	peers = nil
	mu.Unlock()
	now = now.Add(30 * time.Second)
	got, err = edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v2.Digest, got.Digest)
}
