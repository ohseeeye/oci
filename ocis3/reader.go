package ocis3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ociref"
	pail "github.com/ohseeeye/pail-go"
)

// ResolveBlob describes content available through the named repository.
func (r *Registry) ResolveBlob(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	if err := r.checkRepo(ctx, repo); err != nil {
		return oci.Descriptor{}, err
	}
	membership, err := r.membershipKey(repo, digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if _, err := r.head(ctx, membership); err != nil {
		if missing(err) {
			return oci.Descriptor{}, oci.ErrBlobUnknown
		}
		return oci.Descriptor{}, err
	}
	key, err := r.blobKey(digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	info, err := r.head(ctx, key)
	if err != nil {
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{Digest: digest, Size: info.Size, MediaType: "application/octet-stream"}, nil
}

// ResolveManifest describes a repository's immutable manifest object.
func (r *Registry) ResolveManifest(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	if err := r.checkRepo(ctx, repo); err != nil {
		return oci.Descriptor{}, err
	}
	return r.resolveManifest(ctx, repo, digest)
}

func (r *Registry) resolveManifest(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	key, err := r.manifestKey(repo, digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	info, err := r.head(ctx, key)
	if err != nil {
		if missing(err) {
			return oci.Descriptor{}, oci.ErrManifestUnknown
		}
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{Digest: digest, Size: info.Size, MediaType: info.ContentType}, nil
}

// ResolveTag resolves the current event pointer. Deleted pointers retain history.
func (r *Registry) ResolveTag(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
	if !ociref.IsValidTag(tag) {
		return oci.Descriptor{}, oci.ErrNameInvalid
	}
	if err := r.checkRepo(ctx, repo); err != nil {
		return oci.Descriptor{}, err
	}
	return r.resolveTag(ctx, repo, tag)
}

func (r *Registry) resolveTag(ctx context.Context, repo, tag string) (oci.Descriptor, error) {
	pointer, _, err := r.tagPointer(ctx, repo, tag)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if pointer.Event.Event != oci.TagHistoryEventCreated {
		return oci.Descriptor{}, oci.ErrManifestUnknown
	}
	// Reject dangling pointers left by a concurrent manifest deletion.
	return r.resolveManifest(ctx, repo, pointer.Event.Descriptor.Digest)
}

// GetBlob opens a repository blob.
func (r *Registry) GetBlob(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	return r.GetBlobRange(ctx, repo, digest, 0, -1)
}

// GetBlobRange opens a half-open byte range; a negative end selects the remainder.
func (r *Registry) GetBlobRange(ctx context.Context, repo string, digest oci.Digest, start, end int64) (oci.BlobReader, error) {
	desc, err := r.ResolveBlob(ctx, repo, digest)
	if err != nil {
		return nil, err
	}
	if end < 0 || end > desc.Size {
		end = desc.Size
	}
	if start < 0 || start > end {
		return nil, oci.ErrRangeInvalid
	}
	if start == end {
		return &blobReader{ReadCloser: io.NopCloser(bytes.NewReader(nil)), desc: desc}, nil
	}
	key, err := r.blobKey(digest)
	if err != nil {
		return nil, err
	}
	var reader pail.ObjectReader
	if start == 0 && end == desc.Size {
		reader, err = r.bucket.Get(ctx, key, nil)
	} else {
		reader, err = r.bucket.GetRange(ctx, key, start, end, nil)
	}
	if err != nil {
		return nil, err
	}
	return &blobReader{ReadCloser: &contextReadCloser{ReadCloser: reader, ctx: ctx}, desc: desc}, nil
}

// GetManifest opens immutable manifest bytes.
func (r *Registry) GetManifest(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	if err := r.checkRepo(ctx, repo); err != nil {
		return nil, err
	}
	return r.getManifest(ctx, repo, digest)
}

func (r *Registry) getManifest(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	key, err := r.manifestKey(repo, digest)
	if err != nil {
		return nil, err
	}
	reader, err := r.bucket.Get(ctx, key, nil)
	if err != nil {
		if missing(err) {
			return nil, oci.ErrManifestUnknown
		}
		return nil, err
	}
	info := reader.Info()
	desc := oci.Descriptor{Digest: digest, Size: info.Size, MediaType: info.ContentType}
	return &blobReader{ReadCloser: &contextReadCloser{ReadCloser: reader, ctx: ctx}, desc: desc}, nil
}

type contextReadCloser struct {
	io.ReadCloser
	ctx context.Context
}

func (r *contextReadCloser) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

// GetTag opens the manifest selected by the tag pointer.
func (r *Registry) GetTag(ctx context.Context, repo, tag string) (oci.BlobReader, error) {
	if !ociref.IsValidTag(tag) {
		return nil, oci.ErrNameInvalid
	}
	if err := r.checkRepo(ctx, repo); err != nil {
		return nil, err
	}
	pointer, _, err := r.tagPointer(ctx, repo, tag)
	if err != nil {
		return nil, err
	}
	if pointer.Event.Event != oci.TagHistoryEventCreated {
		return nil, oci.ErrManifestUnknown
	}
	return r.getManifest(ctx, repo, pointer.Event.Descriptor.Digest)
}

// Redirect generates a presigned S3 GET URL for a blob download when
// Options.RedirectTTL is positive. It satisfies ociserver.Redirecter.
//
// Callers must authorize the request and verify repository blob membership
// (for example via ResolveBlob, as ociserver does) before calling Redirect.
// When RedirectTTL is zero or the configured pail authorizer does not support
// presigning, Redirect returns false so the caller streams the blob instead.
func (r *Registry) Redirect(req *http.Request, desc oci.Descriptor, _ string) (bool, string, error) {
	if r.redirectTTL <= 0 {
		return false, "", nil
	}
	key, err := r.blobKey(desc.Digest)
	if err != nil {
		return false, "", err
	}
	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	url, err := r.bucket.PresignGet(ctx, key, r.redirectTTL, nil)
	if errors.Is(err, pail.ErrUnsupported) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, url, nil
}
