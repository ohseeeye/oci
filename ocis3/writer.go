package ocis3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/ohseeeye/oci/pkg/ociref"
	pail "github.com/ohseeeye/pail-go"
)

// PushBlob verifies the expected size and digest before committing the object.
// Repository membership is published only after content is committed.
func (r *Registry) PushBlob(ctx context.Context, repo string, desc oci.Descriptor, content io.Reader) (oci.Descriptor, error) {
	if err := validateRepo(repo); err != nil {
		return oci.Descriptor{}, err
	}
	if desc.Size < 0 {
		return oci.Descriptor{}, oci.ErrSizeInvalid
	}
	if _, err := r.blobKey(desc.Digest); err != nil {
		return oci.Descriptor{}, err
	}
	dw, err := ocidigest.NewWriter(nil, desc.Digest.Algorithm())
	if err != nil {
		return oci.Descriptor{}, err
	}
	return r.storeBlob(ctx, repo, desc, content, dw)
}

// storeBlob streams content into a pail ObjectWriter and publishes it only
// after size and digest checks succeed. A nil digester is only used for
// immutable upload chunks whose digest was verified from committed hash state.
func (r *Registry) storeBlob(ctx context.Context, repo string, desc oci.Descriptor, content io.Reader, dw *ocidigest.Writer) (oci.Descriptor, error) {
	key, err := r.blobKey(desc.Digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	w, err := r.bucket.OpenWriter(ctx, key, &pail.WriterOptions{
		ContentType: "application/octet-stream",
		IfNoneMatch: "*",
		PartSize:    r.partSize,
		Concurrency: r.concurrency,
	})
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer func() { _ = w.Cancel() }()

	var dst io.Writer = w
	if dw != nil {
		dst = io.MultiWriter(w, dw)
	}
	source := contextReader{ctx: ctx, reader: content}
	buf := make([]byte, 256*1024)
	written, err := io.CopyBuffer(dst, io.LimitReader(source, desc.Size), buf)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := ctx.Err(); err != nil {
		return oci.Descriptor{}, err
	}
	if written != desc.Size {
		return oci.Descriptor{}, oci.ErrSizeInvalid
	}
	var extra [1]byte
	if n, probeErr := source.Read(extra[:]); n > 0 {
		return oci.Descriptor{}, oci.ErrSizeInvalid
	} else if probeErr != nil && probeErr != io.EOF {
		return oci.Descriptor{}, probeErr
	}
	if dw != nil {
		digest, err := dw.Digest()
		if err != nil {
			return oci.Descriptor{}, err
		}
		if digest != desc.Digest {
			return oci.Descriptor{}, oci.ErrDigestInvalid
		}
	}
	_, err = w.Commit()
	if conflict(err) {
		info, headErr := r.head(ctx, key)
		if headErr != nil {
			return oci.Descriptor{}, headErr
		}
		if info.Size != desc.Size {
			return oci.Descriptor{}, oci.ErrSizeInvalid
		}
	} else if err != nil {
		return oci.Descriptor{}, err
	}
	return r.publishBlobMembership(ctx, repo, desc)
}

func (r *Registry) publishBlobMembership(ctx context.Context, repo string, desc oci.Descriptor) (oci.Descriptor, error) {
	if err := r.ensureRepo(ctx, repo); err != nil {
		return oci.Descriptor{}, err
	}
	membership, err := r.membershipKey(repo, desc.Digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if _, err := r.put(ctx, membership, nil, "application/octet-stream", "", true); err != nil && !conflict(err) {
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{Digest: desc.Digest, Size: desc.Size, MediaType: "application/octet-stream"}, nil
}

// MountBlob publishes membership without copying content.
func (r *Registry) MountBlob(ctx context.Context, fromRepo, toRepo string, digest oci.Digest) (oci.Descriptor, error) {
	desc, err := r.ResolveBlob(ctx, fromRepo, digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := r.ensureRepo(ctx, toRepo); err != nil {
		return oci.Descriptor{}, err
	}
	key, err := r.membershipKey(toRepo, digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if _, err := r.put(ctx, key, nil, "application/octet-stream", "", true); err != nil && !conflict(err) {
		return oci.Descriptor{}, err
	}
	return desc, nil
}

// PushManifest publishes a repository manifest, referrer entry, and each tag.
// Objects are committed separately; multiple tags are not updated atomically.
func (r *Registry) PushManifest(ctx context.Context, repo string, data []byte, mediaType string, params *oci.PushManifestParameters) (oci.TaggedDescriptor, error) {
	if err := validateRepo(repo); err != nil {
		return oci.TaggedDescriptor{}, err
	}
	if mediaType == "" || len(mediaType) > oci.MaxMediaTypeLen {
		return oci.TaggedDescriptor{}, oci.ErrManifestInvalid
	}
	if len(data) > 4*1024*1024 {
		return oci.TaggedDescriptor{}, oci.ErrManifestInvalid
	}
	data = slices.Clone(data)
	digest := ocidigest.FromBytes(data)
	var tags []string
	var ifMatch, ifNoneMatch string
	if params != nil {
		ifMatch = params.IfMatch
		ifNoneMatch = params.IfNoneMatch
		if ifMatch != "" && ifNoneMatch != "" {
			return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-Match and If-None-Match cannot both be set", oci.ErrManifestInvalid)
		}
		if ifMatch != "" {
			if len(params.Tags) != 1 {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-Match requires exactly one tag", oci.ErrManifestInvalid)
			}
			unq, err := strconv.Unquote(ifMatch)
			if err != nil || oci.Digest(unq).Validate() != nil {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-Match must be a quoted digest", oci.ErrManifestInvalid)
			}
		}
		if ifNoneMatch != "" {
			if len(params.Tags) != 1 {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-None-Match requires exactly one tag", oci.ErrManifestInvalid)
			}
			if ifNoneMatch != "*" {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-None-Match only supports *", oci.ErrManifestInvalid)
			}
		}
		if params.Digest != "" {
			digest = params.Digest
		}
		tags = slices.Compact(slices.Sorted(slices.Values(params.Tags)))
	}
	for _, tag := range tags {
		if !ociref.IsValidTag(tag) {
			return oci.TaggedDescriptor{}, oci.ErrNameInvalid
		}
	}
	if err := digest.Validate(); err != nil {
		return oci.TaggedDescriptor{}, oci.ErrDigestInvalid
	}
	dw, err := ocidigest.NewWriter(nil, digest.Algorithm())
	if err != nil {
		return oci.TaggedDescriptor{}, err
	}
	if _, err := dw.Write(data); err != nil {
		return oci.TaggedDescriptor{}, err
	}
	got, err := dw.Digest()
	if err != nil {
		return oci.TaggedDescriptor{}, err
	}
	if got != digest {
		return oci.TaggedDescriptor{}, oci.ErrDigestInvalid
	}
	info, err := manifestInfoFromBytes(mediaType, data)
	if err != nil {
		return oci.TaggedDescriptor{}, fmt.Errorf("%w: %v", oci.ErrManifestInvalid, err)
	}
	if ifMatch != "" {
		current, err := r.ResolveTag(ctx, repo, tags[0])
		if err != nil {
			if errors.Is(err, oci.ErrNameUnknown) || errors.Is(err, oci.ErrManifestUnknown) {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-Match does not match the current tag digest", oci.ErrPreconditionFailed)
			}
			return oci.TaggedDescriptor{}, err
		}
		if ifMatch != strconv.Quote(current.Digest.String()) {
			return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-Match does not match the current tag digest", oci.ErrPreconditionFailed)
		}
	}
	if ifNoneMatch != "" {
		_, err := r.ResolveTag(ctx, repo, tags[0])
		if err == nil {
			return oci.TaggedDescriptor{}, fmt.Errorf("%w: If-None-Match failed: tag already exists", oci.ErrPreconditionFailed)
		}
		if !errors.Is(err, oci.ErrNameUnknown) && !errors.Is(err, oci.ErrManifestUnknown) {
			return oci.TaggedDescriptor{}, err
		}
	}
	if !r.allowSparseManifests {
		for _, child := range info.children {
			if !child.manifest && len(child.desc.URLs) > 0 {
				continue
			}
			var desc oci.Descriptor
			if child.manifest {
				desc, err = r.ResolveManifest(ctx, repo, child.desc.Digest)
			} else {
				desc, err = r.ResolveBlob(ctx, repo, child.desc.Digest)
			}
			if err != nil {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: missing child %s: %v", oci.ErrManifestInvalid, child.desc.Digest, err)
			}
			if desc.Size != child.desc.Size || (child.manifest && desc.MediaType != child.desc.MediaType) {
				return oci.TaggedDescriptor{}, fmt.Errorf("%w: child descriptor mismatch", oci.ErrManifestInvalid)
			}
		}
	}
	if err := r.ensureRepo(ctx, repo); err != nil {
		return oci.TaggedDescriptor{}, err
	}
	key, err := r.manifestKey(repo, digest)
	if err != nil {
		return oci.TaggedDescriptor{}, err
	}
	if _, err := r.put(ctx, key, data, mediaType, "", true); err != nil {
		if !conflict(err) {
			return oci.TaggedDescriptor{}, err
		}
		existing, err := r.ResolveManifest(ctx, repo, digest)
		if err != nil {
			return oci.TaggedDescriptor{}, err
		}
		if existing.MediaType != mediaType {
			return oci.TaggedDescriptor{}, fmt.Errorf("%w: manifest media type mismatch", oci.ErrDenied)
		}
	}
	desc := oci.Descriptor{Digest: digest, MediaType: mediaType, Size: int64(len(data))}
	if info.subject != "" {
		refKey, err := r.referrerKey(repo, info.subject, info.artifactType, digest)
		if err != nil {
			return oci.TaggedDescriptor{}, err
		}
		ref := desc
		ref.ArtifactType, ref.Annotations = info.artifactType, info.annotations
		if _, err := r.putJSON(ctx, refKey, ref, "", true); err != nil && !conflict(err) {
			return oci.TaggedDescriptor{}, err
		}
	}
	historyDesc := desc
	historyDesc.ArtifactType = info.artifactType
	var committed []string
	for _, tag := range tags {
		if err := r.changeTag(ctx, repo, tag, historyDesc, oci.TagHistoryEventCreated, "", ifMatch, ifNoneMatch); err != nil {
			return oci.TaggedDescriptor{Descriptor: desc, Tags: committed}, err
		}
		committed = append(committed, tag)
	}
	return oci.TaggedDescriptor{Descriptor: desc, Tags: committed}, nil
}

func artifactTypeKey(artifactType string) string {
	sum := sha256.Sum256([]byte(artifactType))
	return hex.EncodeToString(sum[:])
}

func (r *Registry) referrerPrefix(repo string, subject oci.Digest, artifactType string) (string, error) {
	subjectKey, err := digestKey(subject)
	if err != nil {
		return "", err
	}
	prefix := r.repoKey(repo, "_referrers/"+subjectKey+"/")
	if artifactType != "" {
		prefix += artifactTypeKey(artifactType) + "/"
	}
	return prefix, nil
}

func (r *Registry) referrerKey(repo string, subject oci.Digest, artifactType string, digest oci.Digest) (string, error) {
	subjectKey, err := digestKey(subject)
	if err != nil {
		return "", err
	}
	key, err := digestKey(digest)
	if err != nil {
		return "", err
	}
	return r.repoKey(repo, "_referrers/"+subjectKey+"/"+artifactTypeKey(artifactType)+"/"+key), nil
}
