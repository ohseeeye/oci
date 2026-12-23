package ocimiddleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"sync/atomic"

	"github.com/ohseeeye/oci"
)

// ErrNoPeers is returned by [Pool] when its [PeerProvider] returns no usable
// upstream registries.
var ErrNoPeers = errors.New("no upstream peers available")

// PeerProvider returns the current set of candidate upstream registries for
// [Pool]. Callers may return a dynamically updated slice, for example from
// service discovery. The returned slice is not modified by [Pool].
type PeerProvider func(ctx context.Context) ([]oci.Registry, error)

// PoolOptions configures [Pool].
type PoolOptions struct {
	// OnFailover is called when an operation fails on a peer with a retryable
	// transport or network error and is retried against another peer. It may
	// be called concurrently.
	OnFailover func(error)
}

type poolRegistry struct {
	*oci.Funcs
	peers PeerProvider
	opts  PoolOptions
	next  atomic.Uint64
}

var (
	_ oci.OhSeeEye = (*poolRegistry)(nil)
	_ redirecter   = (*poolRegistry)(nil)
)

// Pool distributes operations across peers returned by peers using round-robin
// selection. Read, resolve, list, tag-history, and redirect operations fail
// over across remaining peers on transport or network errors; authoritative
// upstream responses and caller cancellation return immediately. Write and
// delete operations are routed to a single selected peer without automatic
// retry. Pool preserves [oci.TagHistory] and [ociserver.Redirecter].
func Pool(peers PeerProvider, opts *PoolOptions) (oci.Registry, error) {
	if peers == nil {
		return nil, fmt.Errorf("peers provider must not be nil")
	}
	p := &poolRegistry{peers: peers}
	if opts != nil {
		p.opts = *opts
	}
	return p, nil
}

func (p *poolRegistry) reportFailover(err error) {
	if err != nil && p.opts.OnFailover != nil {
		p.opts.OnFailover(err)
	}
}

func (p *poolRegistry) candidates(ctx context.Context) ([]oci.Registry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := p.peers(ctx)
	if err != nil {
		return nil, err
	}
	var cands []oci.Registry
	for i, r := range raw {
		if r == nil {
			if cands == nil {
				cands = append(make([]oci.Registry, 0, len(raw)-1), raw[:i]...)
			}
			continue
		}
		if cands != nil {
			cands = append(cands, r)
		}
	}
	if cands == nil {
		cands = raw
	}
	if len(cands) == 0 {
		return nil, ErrNoPeers
	}
	return cands, nil
}

func poolOne[T any](ctx context.Context, p *poolRegistry, fn func(oci.Registry) (T, error)) (T, error) {
	var zero T
	cands, err := p.candidates(ctx)
	if err != nil {
		return zero, err
	}
	return fn(cands[(p.next.Add(1)-1)%uint64(len(cands))])
}

func poolOneErr(ctx context.Context, p *poolRegistry, fn func(oci.Registry) error) error {
	_, err := poolOne(ctx, p, func(r oci.Registry) (struct{}, error) { return struct{}{}, fn(r) })
	return err
}

func poolCall[T any](ctx context.Context, p *poolRegistry, fn func(oci.Registry) (T, error)) (T, error) {
	var zero T
	cands, err := p.candidates(ctx)
	if err != nil {
		return zero, err
	}
	start := int((p.next.Add(1) - 1) % uint64(len(cands)))
	var lastErr error
	for i := range cands {
		res, err := fn(cands[(start+i)%len(cands)])
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if !cacheNetworkError(err) {
			return zero, err
		}
		lastErr = err
		if i+1 < len(cands) {
			p.reportFailover(err)
		}
	}
	return zero, lastErr
}

func poolIter[T any](ctx context.Context, p *poolRegistry, fn func(oci.Registry) iter.Seq2[T, error]) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		cands, err := p.candidates(ctx)
		if err != nil {
			yield(zero, err)
			return
		}
		start := int((p.next.Add(1) - 1) % uint64(len(cands)))
		var lastErr error
		for i := range cands {
			yielded := false
			var retryErr error
			for v, err := range fn(cands[(start+i)%len(cands)]) {
				if err != nil {
					if !yielded && ctx.Err() == nil && cacheNetworkError(err) {
						retryErr = err
						break
					}
					yield(zero, err)
					return
				}
				yielded = true
				if !yield(v, nil) {
					return
				}
			}
			if retryErr == nil {
				return
			}
			lastErr = retryErr
			if i+1 < len(cands) {
				p.reportFailover(retryErr)
			}
		}
		yield(zero, lastErr)
	}
}

func (p *poolRegistry) GetBlob(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.BlobReader, error) { return r.GetBlob(ctx, repo, digest) })
}

func (p *poolRegistry) GetBlobRange(ctx context.Context, repo string, digest oci.Digest, offset0, offset1 int64) (oci.BlobReader, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.BlobReader, error) {
		return r.GetBlobRange(ctx, repo, digest, offset0, offset1)
	})
}

func (p *poolRegistry) GetManifest(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.BlobReader, error) { return r.GetManifest(ctx, repo, digest) })
}

func (p *poolRegistry) GetTag(ctx context.Context, repo, tagName string) (oci.BlobReader, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.BlobReader, error) { return r.GetTag(ctx, repo, tagName) })
}

func (p *poolRegistry) ResolveBlob(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.Descriptor, error) { return r.ResolveBlob(ctx, repo, digest) })
}

func (p *poolRegistry) ResolveManifest(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.Descriptor, error) { return r.ResolveManifest(ctx, repo, digest) })
}

func (p *poolRegistry) ResolveTag(ctx context.Context, repo, tagName string) (oci.Descriptor, error) {
	return poolCall(ctx, p, func(r oci.Registry) (oci.Descriptor, error) { return r.ResolveTag(ctx, repo, tagName) })
}

func (p *poolRegistry) PushBlob(ctx context.Context, repo string, desc oci.Descriptor, rd io.Reader) (oci.Descriptor, error) {
	return poolOne(ctx, p, func(r oci.Registry) (oci.Descriptor, error) { return r.PushBlob(ctx, repo, desc, rd) })
}

func (p *poolRegistry) PushBlobChunked(ctx context.Context, repo string, chunkSize int) (oci.BlobWriter, error) {
	return poolOne(ctx, p, func(r oci.Registry) (oci.BlobWriter, error) { return r.PushBlobChunked(ctx, repo, chunkSize) })
}

func (p *poolRegistry) PushBlobChunkedResume(ctx context.Context, repo, id string, offset int64, chunkSize int) (oci.BlobWriter, error) {
	return poolOne(ctx, p, func(r oci.Registry) (oci.BlobWriter, error) {
		return r.PushBlobChunkedResume(ctx, repo, id, offset, chunkSize)
	})
}

func (p *poolRegistry) MountBlob(ctx context.Context, fromRepo, toRepo string, digest oci.Digest) (oci.Descriptor, error) {
	return poolOne(ctx, p, func(r oci.Registry) (oci.Descriptor, error) { return r.MountBlob(ctx, fromRepo, toRepo, digest) })
}

func (p *poolRegistry) PushManifest(ctx context.Context, repo string, contents []byte, mediaType string, params *oci.PushManifestParameters) (oci.TaggedDescriptor, error) {
	return poolOne(ctx, p, func(r oci.Registry) (oci.TaggedDescriptor, error) {
		return r.PushManifest(ctx, repo, contents, mediaType, params)
	})
}

func (p *poolRegistry) DeleteBlob(ctx context.Context, repo string, digest oci.Digest) error {
	return poolOneErr(ctx, p, func(r oci.Registry) error { return r.DeleteBlob(ctx, repo, digest) })
}

func (p *poolRegistry) DeleteManifest(ctx context.Context, repo string, digest oci.Digest) error {
	return poolOneErr(ctx, p, func(r oci.Registry) error { return r.DeleteManifest(ctx, repo, digest) })
}

func (p *poolRegistry) DeleteTag(ctx context.Context, repo, name string) error {
	return poolOneErr(ctx, p, func(r oci.Registry) error { return r.DeleteTag(ctx, repo, name) })
}

func (p *poolRegistry) Repositories(ctx context.Context, startAfter string) iter.Seq2[string, error] {
	return poolIter(ctx, p, func(r oci.Registry) iter.Seq2[string, error] { return r.Repositories(ctx, startAfter) })
}

func (p *poolRegistry) Tags(ctx context.Context, repo string, params *oci.TagsParameters) iter.Seq2[string, error] {
	return poolIter(ctx, p, func(r oci.Registry) iter.Seq2[string, error] { return r.Tags(ctx, repo, params) })
}

func (p *poolRegistry) Referrers(ctx context.Context, repo string, digest oci.Digest, params *oci.ReferrersParameters) iter.Seq2[oci.Descriptor, error] {
	return poolIter(ctx, p, func(r oci.Registry) iter.Seq2[oci.Descriptor, error] { return r.Referrers(ctx, repo, digest, params) })
}

func (p *poolRegistry) TagHistory(ctx context.Context, repo, tag string, params *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	return poolIter(ctx, p, func(r oci.Registry) iter.Seq2[oci.Descriptor, error] {
		return forwardTagHistory(ctx, r, repo, tag, params)
	})
}

func (p *poolRegistry) Redirect(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error) {
	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	type result struct {
		ok     bool
		target string
	}
	res, err := poolCall(ctx, p, func(r oci.Registry) (result, error) {
		ok, target, err := forwardRedirect(req, r, desc, repo)
		return result{ok: ok, target: target}, err
	})
	return res.ok, res.target, err
}
