package ocis3

import (
	"context"
	"encoding/json"
	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/require"
	"io"
	"strings"
	"testing"
)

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
	r = &Registry{client: r.client, bucket: r.bucket, prefix: r.prefix, partSize: r.partSize}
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
