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
	oci.Registry
	err   error
	calls atomic.Int64
}

func (e *errPeer) GetBlob(context.Context, string, oci.Digest) (oci.BlobReader, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) GetBlobRange(context.Context, string, oci.Digest, int64, int64) (oci.BlobReader, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) GetManifest(context.Context, string, oci.Digest) (oci.BlobReader, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) GetTag(context.Context, string, string) (oci.BlobReader, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) ResolveBlob(context.Context, string, oci.Digest) (oci.Descriptor, error) {
	e.calls.Add(1)
	return oci.Descriptor{}, e.err
}
func (e *errPeer) ResolveManifest(context.Context, string, oci.Digest) (oci.Descriptor, error) {
	e.calls.Add(1)
	return oci.Descriptor{}, e.err
}
func (e *errPeer) ResolveTag(context.Context, string, string) (oci.Descriptor, error) {
	e.calls.Add(1)
	return oci.Descriptor{}, e.err
}
func (e *errPeer) PushBlob(context.Context, string, oci.Descriptor, io.Reader) (oci.Descriptor, error) {
	e.calls.Add(1)
	return oci.Descriptor{}, e.err
}
func (e *errPeer) PushBlobChunked(context.Context, string, int) (oci.BlobWriter, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) PushBlobChunkedResume(context.Context, string, string, int64, int) (oci.BlobWriter, error) {
	e.calls.Add(1)
	return nil, e.err
}
func (e *errPeer) MountBlob(context.Context, string, string, oci.Digest) (oci.Descriptor, error) {
	e.calls.Add(1)
	return oci.Descriptor{}, e.err
}
func (e *errPeer) PushManifest(context.Context, string, []byte, string, *oci.PushManifestParameters) (oci.TaggedDescriptor, error) {
	e.calls.Add(1)
	return oci.TaggedDescriptor{}, e.err
}
func (e *errPeer) DeleteBlob(context.Context, string, oci.Digest) error {
	e.calls.Add(1)
	return e.err
}
func (e *errPeer) DeleteManifest(context.Context, string, oci.Digest) error {
	e.calls.Add(1)
	return e.err
}
func (e *errPeer) DeleteTag(context.Context, string, string) error {
	e.calls.Add(1)
	return e.err
}
func (e *errPeer) Repositories(context.Context, string) iter.Seq2[string, error] {
	e.calls.Add(1)
	return oci.ErrorSeq[string](e.err)
}
func (e *errPeer) Tags(context.Context, string, *oci.TagsParameters) iter.Seq2[string, error] {
	e.calls.Add(1)
	return oci.ErrorSeq[string](e.err)
}
func (e *errPeer) Referrers(context.Context, string, oci.Digest, *oci.ReferrersParameters) iter.Seq2[oci.Descriptor, error] {
	e.calls.Add(1)
	return oci.ErrorSeq[oci.Descriptor](e.err)
}
func (e *errPeer) TagHistory(context.Context, string, string, *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	e.calls.Add(1)
	return oci.ErrorSeq[oci.Descriptor](e.err)
}
func (e *errPeer) Redirect(*http.Request, oci.Descriptor, string) (bool, string, error) {
	e.calls.Add(1)
	return false, "", e.err
}

type partialIterPeer struct {
	oci.Registry
	item string
	err  error
}

func (p *partialIterPeer) Tags(context.Context, string, *oci.TagsParameters) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if !yield(p.item, nil) {
			return
		}
		yield("", p.err)
	}
}

func TestPoolConstructorAndEmptyPeers(t *testing.T) {
	_, err := ocimiddleware.Pool(nil, nil)
	require.Error(t, err)

	emptyPool, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
		return nil, nil
	}, nil)
	require.NoError(t, err)

	_, err = emptyPool.ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)

	_, err = oci.All(emptyPool.Tags(t.Context(), "app", nil))
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)

	nilOnlyPool, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
		return []oci.Registry{nil, nil}, nil
	}, nil)
	require.NoError(t, err)
	_, err = nilOnlyPool.ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, ocimiddleware.ErrNoPeers)

	providerErr := errors.New("discovery unavailable")
	brokenPool, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
		return nil, providerErr
	}, nil)
	require.NoError(t, err)
	_, err = brokenPool.ResolveTag(t.Context(), "app", "latest")
	require.ErrorIs(t, err, providerErr)
}

func TestPoolRoundRobinAndDynamicUpdates(t *testing.T) {
	p1 := &counted{Registry: ocimem.New()}
	p2 := &counted{Registry: ocimem.New()}
	d1, _ := pushIndex(t, p1, "latest", "same")
	d2, _ := pushIndex(t, p2, "latest", "same")
	require.Equal(t, d1.Digest, d2.Digest)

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

	// Dynamically remove p1; subsequent requests only hit p2.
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
		dead := &errPeer{err: netErr}
		var failovers atomic.Int64
		// Always return dead first in a single-try order by keeping pool fresh per call,
		// or simply verify every operation succeeds despite dead being in the pool.
		newPool := func() oci.Registry {
			p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
				return []oci.Registry{dead, healthy}, nil
			}, &ocimiddleware.PoolOptions{
				OnFailover: func(err error) {
					if errors.Is(err, netErr) {
						failovers.Add(1)
					}
				},
			})
			require.NoError(t, err)
			return p
		}

		// ResolveTag / GetTag
		gotDesc, err := newPool().ResolveTag(t.Context(), "app", "v1")
		require.NoError(t, err)
		require.Equal(t, manifestDesc.Digest, gotDesc.Digest)

		reader, err := newPool().GetTag(t.Context(), "app", "v1")
		require.Equal(t, manifestData, content(t, reader, err))

		// ResolveManifest / GetManifest
		gotDesc, err = newPool().ResolveManifest(t.Context(), "app", manifestDesc.Digest)
		require.NoError(t, err)
		require.Equal(t, manifestDesc.Digest, gotDesc.Digest)

		reader, err = newPool().GetManifest(t.Context(), "app", manifestDesc.Digest)
		require.Equal(t, manifestData, content(t, reader, err))

		// ResolveBlob / GetBlob / GetBlobRange
		gotDesc, err = newPool().ResolveBlob(t.Context(), "app", blob.Digest)
		require.NoError(t, err)
		require.Equal(t, blob.Digest, gotDesc.Digest)

		reader, err = newPool().GetBlob(t.Context(), "app", blob.Digest)
		require.Equal(t, []byte("hello world"), content(t, reader, err))

		reader, err = newPool().GetBlobRange(t.Context(), "app", blob.Digest, 0, 5)
		require.Equal(t, []byte("hello"), content(t, reader, err))

		// Repositories / Tags / Referrers / TagHistory
		repos, err := oci.All(newPool().Repositories(t.Context(), ""))
		require.NoError(t, err)
		require.Equal(t, []string{"app"}, repos)

		tags, err := oci.All(newPool().Tags(t.Context(), "app", nil))
		require.NoError(t, err)
		require.Equal(t, []string{"v1"}, tags)

		refs, err := oci.All(newPool().Referrers(t.Context(), "app", manifestDesc.Digest, nil))
		require.NoError(t, err)
		require.Empty(t, refs)

		history, err := oci.All(newPool().(oci.TagHistory).TagHistory(t.Context(), "app", "v1", nil))
		require.NoError(t, err)
		require.Len(t, history, 1)

		require.Equal(t, int64(11), failovers.Load())
	})

	t.Run("redirect fails over on network error", func(t *testing.T) {
		dead := &errPeer{err: netErr}
		okBackend := &redirectBackend{
			Registry: healthy,
			redirect: func(*http.Request, oci.Descriptor, string) (bool, string, error) {
				return true, "https://cdn.example.test/blob", nil
			},
		}
		var failovers atomic.Int64
		p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{dead, okBackend}, nil
		}, &ocimiddleware.PoolOptions{
			OnFailover: func(error) { failovers.Add(1) },
		})
		require.NoError(t, err)

		rd := requireRedirecter(t, p)
		req := httptest.NewRequest(http.MethodGet, "/v2/app/blobs/"+blob.Digest.String(), nil)
		ok, target, err := rd.Redirect(req, blob, "app")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "https://cdn.example.test/blob", target)
		require.Equal(t, int64(1), failovers.Load())
	})

	t.Run("iterator does not retry after yielding an item", func(t *testing.T) {
		partial := &partialIterPeer{Registry: ocimem.New(), item: "v1", err: netErr}
		backup := &counted{Registry: healthy}
		var failovers atomic.Int64
		p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{partial, backup}, nil
		}, &ocimiddleware.PoolOptions{
			OnFailover: func(error) { failovers.Add(1) },
		})
		require.NoError(t, err)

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
		err1 := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		err2 := io.ErrUnexpectedEOF
		var failovers []error
		p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{&errPeer{err: err1}, &errPeer{err: err2}}, nil
		}, &ocimiddleware.PoolOptions{
			OnFailover: func(err error) { failovers = append(failovers, err) },
		})
		require.NoError(t, err)

		_, err = p.ResolveTag(t.Context(), "app", "v1")
		require.ErrorIs(t, err, err2)
		require.Len(t, failovers, 1)
		require.ErrorIs(t, failovers[0], err1)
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
			first := &errPeer{err: tc.err}
			second := &counted{Registry: ocimem.New()}
			pushIndex(t, second, "latest", "ok")
			var failovers atomic.Int64
			p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
				return []oci.Registry{first, second}, nil
			}, &ocimiddleware.PoolOptions{
				OnFailover: func(error) { failovers.Add(1) },
			})
			require.NoError(t, err)

			_, err = p.ResolveTag(t.Context(), "app", "latest")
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
		p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{first, second}, nil
		}, nil)
		require.NoError(t, err)

		_, err = p.ResolveTag(ctx, "app", "latest")
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, int64(0), second.tags.Load())
	})
}

func TestPoolWritesAndDeletesDoNotAutoRetry(t *testing.T) {
	netErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	dead := &errPeer{err: netErr}
	healthy := ocimem.New()
	blobDesc := oci.Descriptor{Digest: ocidigest.FromBytes([]byte("abc")), Size: 3, MediaType: "application/octet-stream"}

	newPool := func() oci.Registry {
		p, err := ocimiddleware.Pool(func(context.Context) ([]oci.Registry, error) {
			return []oci.Registry{dead, healthy}, nil
		}, nil)
		require.NoError(t, err)
		return p
	}

	_, err := newPool().PushBlob(t.Context(), "app", blobDesc, strings.NewReader("abc"))
	require.ErrorIs(t, err, netErr)
	_, err = newPool().PushBlobChunked(t.Context(), "app", 0)
	require.ErrorIs(t, err, netErr)
	_, err = newPool().PushBlobChunkedResume(t.Context(), "app", "sess", 0, 0)
	require.ErrorIs(t, err, netErr)
	_, err = newPool().MountBlob(t.Context(), "src", "app", blobDesc.Digest)
	require.ErrorIs(t, err, netErr)
	_, err = newPool().PushManifest(t.Context(), "app", []byte(`{}`), oci.MediaTypeImageIndex, nil)
	require.ErrorIs(t, err, netErr)
	require.ErrorIs(t, newPool().DeleteBlob(t.Context(), "app", blobDesc.Digest), netErr)
	require.ErrorIs(t, newPool().DeleteManifest(t.Context(), "app", blobDesc.Digest), netErr)
	require.ErrorIs(t, newPool().DeleteTag(t.Context(), "app", "v1"), netErr)
}

func TestCacheWithPoolOverHTTPFailoverAndFallback(t *testing.T) {
	sharedPrimaryStore := ocimem.New()
	blob := pushBlob(t, sharedPrimaryStore, "shared layer payload")
	v1, _ := pushIndex(t, sharedPrimaryStore, "latest", "v1")

	startPrimary := func() (*httptest.Server, oci.Registry) {
		h, err := ociserver.New(sharedPrimaryStore, nil)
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
	edgeCache := sparse()
	edge, err := ocimiddleware.Cache(pool, edgeCache, &ocimiddleware.CacheOptions{
		TagTTL:              30 * time.Second,
		FallbackTagsOnError: true,
		Now:                 func() time.Time { return now },
	})
	require.NoError(t, err)

	// Initial pull populates regional cache.
	got, err := edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v1.Digest, got.Digest)
	require.Equal(t, []byte("shared layer payload"), getBlob(t, edge, blob.Digest))

	// Primary 1 goes down; tag mutates on shared store; after TTL expiry edge fails over to Primary 2.
	srv1.Close()
	v2, _ := pushIndex(t, sharedPrimaryStore, "latest", "v2")
	now = now.Add(30 * time.Second)

	got, err = edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v2.Digest, got.Digest)

	// All primaries disappear from discovery (ErrNoPeers); after TTL expiry edge falls back to v2.
	srv2.Close()
	mu.Lock()
	peers = nil
	mu.Unlock()
	now = now.Add(30 * time.Second)

	got, err = edge.ResolveTag(t.Context(), "app", "latest")
	require.NoError(t, err)
	require.Equal(t, v2.Digest, got.Digest)
}
