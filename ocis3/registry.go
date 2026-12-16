// Package ocis3 implements an OCI registry using only S3 objects. Content,
// repository membership, tags, referrers, upload sessions, and tag history are
// stored under versioned keys, without a database or aggregate index file.
package ocis3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ociref"
	pail "github.com/ohseeeye/pail-go"
)

// Options configures the registry's object namespace and multipart transfers.
type Options struct {
	// Prefix is a bucket-relative namespace; the registry adds v1/ beneath it.
	Prefix string
	// PartSize defaults to 8 MiB and must be between 5 MiB and 64 MiB.
	PartSize int
	// Concurrency controls parallel multipart part uploads for direct pushes
	// and upload assembly. Zero or 1 uploads parts sequentially.
	Concurrency int
	// AllowSparseManifests permits pushing manifests before their referenced
	// child blobs or manifests exist and permits deleting referenced content
	// independently. Manifest structure, descriptors, and digests are still
	// validated.
	AllowSparseManifests bool
	// RedirectTTL enables presigned S3 GET URL redirects in [Registry.Redirect]
	// (satisfying ociserver.Redirecter) when positive. Zero disables redirects
	// so blob downloads stream through the registry server.
	RedirectTTL time.Duration
}

// Registry implements [oci.Registry] and the experimental [oci.TagHistory].
// The caller owns the pail bucket handle, which must refer to an existing bucket.
type Registry struct {
	*oci.Funcs
	bucket               objectClient
	prefix               string
	partSize             int
	concurrency          int
	allowSparseManifests bool
	redirectTTL          time.Duration
}

var _ oci.OhSeeEye = (*Registry)(nil)

// New constructs a registry backed by a pail bucket. The bucket's client
// configures credentials, endpoint, addressing style, and retries. The object
// store must support conditional PUTs, conditional multipart completion,
// conditional/range GETs, and consistent listing.
func New(bucket *pail.Bucket, opts *Options) (*Registry, error) {
	if bucket == nil {
		return nil, fmt.Errorf("bucket must not be nil")
	}
	if bucket.Name() == "" {
		return nil, fmt.Errorf("bucket name must not be empty")
	}
	var o Options
	if opts != nil {
		o = *opts
	}
	o.Prefix = strings.Trim(o.Prefix, "/")
	if strings.ContainsAny(o.Prefix, "\\\x00") {
		return nil, fmt.Errorf("invalid object prefix")
	}
	for _, component := range strings.Split(o.Prefix, "/") {
		if component == "." || component == ".." {
			return nil, fmt.Errorf("invalid object prefix")
		}
	}
	if o.PartSize == 0 {
		o.PartSize = pail.DefaultPartSize
	}
	if o.PartSize < pail.MinPartSize || o.PartSize > 64*1024*1024 {
		return nil, fmt.Errorf("part size must be between 5 MiB and 64 MiB")
	}
	if o.Concurrency < 0 {
		return nil, fmt.Errorf("concurrency must not be negative")
	}
	if o.RedirectTTL < 0 {
		return nil, fmt.Errorf("redirect TTL must not be negative")
	}
	prefix := "v1/"
	if o.Prefix != "" {
		prefix = o.Prefix + "/" + prefix
	}
	return &Registry{
		bucket:               bucket,
		prefix:               prefix,
		partSize:             o.PartSize,
		concurrency:          o.Concurrency,
		allowSparseManifests: o.AllowSparseManifests,
		redirectTTL:          o.RedirectTTL,
	}, nil
}

func validateRepo(repo string) error {
	if !ociref.IsValidRepository(repo) || len(repo) > 255 {
		return oci.ErrNameInvalid
	}
	return nil
}

func digestKey(digest oci.Digest) (string, error) {
	if err := digest.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", oci.ErrDigestInvalid, err)
	}
	return digest.Algorithm().String() + "/" + digest.Encoded(), nil
}

func (r *Registry) repoKey(repo, suffix string) string {
	return r.prefix + "repositories/" + repo + "/" + suffix
}
func (r *Registry) blobKey(digest oci.Digest) (string, error) {
	key, err := digestKey(digest)
	return r.prefix + "blobs/" + key, err
}
func (r *Registry) manifestKey(repo string, digest oci.Digest) (string, error) {
	key, err := digestKey(digest)
	return r.repoKey(repo, "_manifests/"+key), err
}
func (r *Registry) membershipKey(repo string, digest oci.Digest) (string, error) {
	key, err := digestKey(digest)
	return r.repoKey(repo, "_blobs/"+key), err
}

func missing(err error) bool {
	return errors.Is(err, pail.ErrNotFound)
}
func conflict(err error) bool {
	return errors.Is(err, pail.ErrPreconditionFailed)
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func validID(id string) bool {
	b, err := hex.DecodeString(id)
	return err == nil && len(b) == 16 && hex.EncodeToString(b) == id
}

func (r *Registry) ensureRepo(ctx context.Context, repo string) error {
	if err := validateRepo(repo); err != nil {
		return err
	}
	_, err := r.put(ctx, r.prefix+"catalog/"+repo, nil, "application/octet-stream", "", true)
	if conflict(err) {
		return nil
	}
	return err
}
func (r *Registry) checkRepo(ctx context.Context, repo string) error {
	if err := validateRepo(repo); err != nil {
		return err
	}
	_, err := r.head(ctx, r.prefix+"catalog/"+repo)
	if missing(err) {
		return oci.ErrNameUnknown
	}
	return err
}
