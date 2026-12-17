// Copyright 2023 CUE Labs AG
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ocimiddleware

import (
	"context"
	"io"
	"iter"
	"net/http"

	"github.com/ohseeeye/oci"
)

// AccessKind represents the type of access being performed on a registry.
type AccessKind int

const (
	// AccessRead represents [oci.Reader] methods.
	AccessRead AccessKind = iota

	// AccessWrite represents [oci.Writer] methods.
	AccessWrite

	// AccessDelete represents [oci.Deleter] methods.
	AccessDelete

	// AccessList represents [oci.Lister] and [oci.TagHistory] methods.
	AccessList
)

// AccessChecker returns a wrapper for r that invokes check
// to check access before calling an underlying method. Only if check succeeds will
// the underlying method be called.
//
// The check function is invoked with the name of the repository being
// accessed (or "*" for Repositories), and the kind of access required.
// For some methods (e.g. Mount), check might be invoked more than
// once for a given repository.
//
// When invoking the Repositories method, check is invoked for each repository in
// the iteration - the repository will be omitted if check returns an error.
//
// For authorization policies that inspect caller identity or metadata from the
// request context, use [AccessCheckerContext].
func AccessChecker(r oci.Registry, check func(repoName string, access AccessKind) error) oci.Registry {
	return AccessCheckerContext(r, func(_ context.Context, repoName string, access AccessKind) error {
		return check(repoName, access)
	})
}

// AccessCheckerContext returns a wrapper for r that invokes check with the
// caller's context before calling an underlying method. Only if check succeeds
// will the underlying method be called.
//
// The check function is invoked with the method's context, the name of the
// repository being accessed (or "*" for Repositories), and the kind of access
// required. For some methods (e.g. MountBlob), check is invoked more than once
// (AccessRead on the source repository, then AccessWrite on the destination).
//
// When invoking Repositories, check is first invoked with ("*", AccessList),
// and then with (repo, AccessRead) for each yielded repository; repositories
// for which check returns an error are omitted.
func AccessCheckerContext(r oci.Registry, check func(ctx context.Context, repoName string, access AccessKind) error) oci.Registry {
	return &accessCheckerRegistry{
		check: check,
		r:     r,
	}
}

type accessCheckerRegistry struct {
	// Embed Funcs rather than the interface directly so that
	// if new methods are added and accessCheckerRegistry isn't updated,
	// we fall back to returning an error rather than passing through the method.
	*oci.Funcs
	check func(ctx context.Context, repoName string, kind AccessKind) error
	r     oci.Registry
}

var (
	_ oci.OhSeeEye = (*accessCheckerRegistry)(nil)
	_ redirecter   = (*accessCheckerRegistry)(nil)
)

func (r *accessCheckerRegistry) GetBlob(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return nil, err
	}
	return r.r.GetBlob(ctx, repo, digest)
}

func (r *accessCheckerRegistry) GetBlobRange(ctx context.Context, repo string, digest oci.Digest, offset0, offset1 int64) (oci.BlobReader, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return nil, err
	}
	return r.r.GetBlobRange(ctx, repo, digest, offset0, offset1)
}

func (r *accessCheckerRegistry) GetManifest(ctx context.Context, repo string, digest oci.Digest) (oci.BlobReader, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return nil, err
	}
	return r.r.GetManifest(ctx, repo, digest)
}

func (r *accessCheckerRegistry) GetTag(ctx context.Context, repo string, tagName string) (oci.BlobReader, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return nil, err
	}
	return r.r.GetTag(ctx, repo, tagName)
}

func (r *accessCheckerRegistry) ResolveBlob(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return oci.Descriptor{}, err
	}
	return r.r.ResolveBlob(ctx, repo, digest)
}

func (r *accessCheckerRegistry) ResolveManifest(ctx context.Context, repo string, digest oci.Digest) (oci.Descriptor, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return oci.Descriptor{}, err
	}
	return r.r.ResolveManifest(ctx, repo, digest)
}

func (r *accessCheckerRegistry) ResolveTag(ctx context.Context, repo string, tagName string) (oci.Descriptor, error) {
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return oci.Descriptor{}, err
	}
	return r.r.ResolveTag(ctx, repo, tagName)
}

func (r *accessCheckerRegistry) PushBlob(ctx context.Context, repo string, desc oci.Descriptor, rd io.Reader) (oci.Descriptor, error) {
	if err := r.check(ctx, repo, AccessWrite); err != nil {
		return oci.Descriptor{}, err
	}
	return r.r.PushBlob(ctx, repo, desc, rd)
}

func (r *accessCheckerRegistry) PushBlobChunked(ctx context.Context, repo string, chunkSize int) (oci.BlobWriter, error) {
	if err := r.check(ctx, repo, AccessWrite); err != nil {
		return nil, err
	}
	return r.r.PushBlobChunked(ctx, repo, chunkSize)
}

func (r *accessCheckerRegistry) PushBlobChunkedResume(ctx context.Context, repo, id string, offset int64, chunkSize int) (oci.BlobWriter, error) {
	if err := r.check(ctx, repo, AccessWrite); err != nil {
		return nil, err
	}
	return r.r.PushBlobChunkedResume(ctx, repo, id, offset, chunkSize)
}

func (r *accessCheckerRegistry) MountBlob(ctx context.Context, fromRepo, toRepo string, digest oci.Digest) (oci.Descriptor, error) {
	if err := r.check(ctx, fromRepo, AccessRead); err != nil {
		return oci.Descriptor{}, err
	}
	if err := r.check(ctx, toRepo, AccessWrite); err != nil {
		return oci.Descriptor{}, err
	}
	return r.r.MountBlob(ctx, fromRepo, toRepo, digest)
}

func (r *accessCheckerRegistry) PushManifest(ctx context.Context, repo string, contents []byte, mediaType string, params *oci.PushManifestParameters) (oci.TaggedDescriptor, error) {
	if err := r.check(ctx, repo, AccessWrite); err != nil {
		return oci.TaggedDescriptor{}, err
	}
	return r.r.PushManifest(ctx, repo, contents, mediaType, params)
}

func (r *accessCheckerRegistry) DeleteBlob(ctx context.Context, repo string, digest oci.Digest) error {
	if err := r.check(ctx, repo, AccessDelete); err != nil {
		return err
	}
	return r.r.DeleteBlob(ctx, repo, digest)
}

func (r *accessCheckerRegistry) DeleteManifest(ctx context.Context, repo string, digest oci.Digest) error {
	if err := r.check(ctx, repo, AccessDelete); err != nil {
		return err
	}
	return r.r.DeleteManifest(ctx, repo, digest)
}

func (r *accessCheckerRegistry) DeleteTag(ctx context.Context, repo string, name string) error {
	if err := r.check(ctx, repo, AccessDelete); err != nil {
		return err
	}
	return r.r.DeleteTag(ctx, repo, name)
}

func (r *accessCheckerRegistry) Repositories(ctx context.Context, startAfter string) iter.Seq2[string, error] {
	if err := r.check(ctx, "*", AccessList); err != nil {
		return oci.ErrorSeq[string](err)
	}
	return func(yield func(string, error) bool) {
		for repo, err := range r.r.Repositories(ctx, startAfter) {
			if err != nil {
				yield("", err)
				break
			}
			if r.check(ctx, repo, AccessRead) != nil {
				continue
			}
			if !yield(repo, nil) {
				break
			}
		}
	}
}

func (r *accessCheckerRegistry) Tags(ctx context.Context, repo string, params *oci.TagsParameters) iter.Seq2[string, error] {
	if err := r.check(ctx, repo, AccessList); err != nil {
		return oci.ErrorSeq[string](err)
	}
	return r.r.Tags(ctx, repo, params)
}

func (r *accessCheckerRegistry) Referrers(ctx context.Context, repo string, digest oci.Digest, params *oci.ReferrersParameters) iter.Seq2[oci.Descriptor, error] {
	if err := r.check(ctx, repo, AccessList); err != nil {
		return oci.ErrorSeq[oci.Descriptor](err)
	}
	return r.r.Referrers(ctx, repo, digest, params)
}

func (r *accessCheckerRegistry) TagHistory(ctx context.Context, repo, tag string, params *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	if err := r.check(ctx, repo, AccessList); err != nil {
		return oci.ErrorSeq[oci.Descriptor](err)
	}
	return forwardTagHistory(ctx, r.r, repo, tag, params)
}

func (r *accessCheckerRegistry) Redirect(req *http.Request, desc oci.Descriptor, repo string) (bool, string, error) {
	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	if err := r.check(ctx, repo, AccessRead); err != nil {
		return false, "", err
	}
	return forwardRedirect(req, r.r, desc, repo)
}
