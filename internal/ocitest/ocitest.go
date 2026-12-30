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

// Package ocitest provides shared helpers for this project's OCI-related
// tests. It's designed to be used alongside [stretchr/testify].
//
// [stretchr/testify]: https://pkg.go.dev/github.com/stretchr/testify
package ocitest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/require"
)

// Registry wraps an [oci.Registry] with convenience methods for
// pushing and verifying content in tests.
type Registry struct {
	T *testing.T
	R oci.Registry
}

// NewRegistry returns a Registry instance that wraps r, providing
// convenience methods for pushing and checking content
// inside the given test instance.
//
// When a Must* method fails, it will fail using t.
func NewRegistry(t *testing.T, r oci.Registry) Registry {
	return Registry{t, r}
}

// RegistryContent specifies the contents of a registry: a map from
// repository name to the contents of that repository.
type RegistryContent map[string]RepoContent

// RepoContent specifies the content of a repository.
// manifests and blobs are keyed by symbolic identifiers,
// not used inside the registry itself, but instead
// placeholders for the digest of the associated content.
//
// Digest strings inside manifests that are not valid digests
// will be replaced by the calculated digest of the manifest or
// blob with that identifier; the size and media type fields will also be
// filled in.
type RepoContent struct {
	// Manifests maps from manifest identifier to the contents of the manifest.
	// TODO support manifest indexes too.
	Manifests map[string]oci.IndexOrManifest

	// Blobs maps from blob identifer to the contents of the blob.
	Blobs map[string]string

	// Tags maps from tag name to manifest identifier.
	Tags map[string]string
}

// PushedRepoContent mirrors RepoContent but, instead
// of describing content that is to be pushed, describes the
// content that has been pushed.
type PushedRepoContent struct {
	// Manifests holds an entry for each manifest identifier
	// with the descriptor for that manifest.
	Manifests map[string]oci.Descriptor

	// ManifestData holds the actually pushed data for each manifest.
	ManifestData map[string][]byte

	// Blobs holds an entry for each blob identifier
	// with the descriptor for that manifest.
	Blobs map[string]oci.Descriptor
}

// DigestRef returns a deterministic digest used as a symbolic content
// reference in RepoContent manifests before PushContent resolves descriptors.
func DigestRef(id string) oci.Digest {
	return ocidigest.FromBytes([]byte("ocitest-ref:" + id))
}

// PushContent pushes all the content in rc to r.
//
// It returns a map mapping repository name to the descriptors
// describing the content that has actually been pushed.
func PushContent(r oci.Registry, rc RegistryContent) (map[string]PushedRepoContent, error) {
	regContent := make(map[string]PushedRepoContent)
	for repo, repoc := range rc {
		prc, err := PushRepoContent(r, repo, repoc)
		if err != nil {
			return nil, fmt.Errorf("cannot push content for repository %q: %v", repo, err)
		}
		regContent[repo] = prc
	}
	return regContent, nil
}

// PushRepoContent pushes the content for a single repository.
func PushRepoContent(r oci.Registry, repo string, repoc RepoContent) (PushedRepoContent, error) {
	ctx := context.Background()
	prc := PushedRepoContent{
		Manifests:    make(map[string]oci.Descriptor),
		ManifestData: make(map[string][]byte),
		Blobs:        make(map[string]oci.Descriptor),
	}

	for id, blob := range repoc.Blobs {
		prc.Blobs[id] = oci.Descriptor{
			Digest:    ocidigest.FromBytes([]byte(blob)),
			Size:      int64(len(blob)),
			MediaType: "application/binary",
		}
	}
	blobRefs := make(map[string]oci.Descriptor)
	for id, desc := range prc.Blobs {
		blobRefs[id] = desc
		blobRefs[DigestRef(id).String()] = desc
	}
	manifests, manifestSeq, err := completedManifests(repoc, blobRefs)
	if err != nil {
		return PushedRepoContent{}, err
	}
	for id, content := range manifests {
		prc.Manifests[id] = content.desc
		prc.ManifestData[id] = content.data
	}
	// First push all the blobs:
	for id, content := range repoc.Blobs {
		_, err := r.PushBlob(ctx, repo, prc.Blobs[id], strings.NewReader(content))
		if err != nil {
			return PushedRepoContent{}, fmt.Errorf("cannot push blob %q in repo %q: %v", id, repo, err)
		}
	}
	// Then push the manifests that refer to the blobs.
	for _, mc := range manifestSeq {
		_, err := r.PushManifest(ctx, repo, mc.data, mc.desc.MediaType, nil)
		if err != nil {
			return PushedRepoContent{}, fmt.Errorf("cannot push manifest %q in repo %q: %v", mc.id, repo, err)
		}
	}
	// Then push any tags.
	for tag, id := range repoc.Tags {
		mc, ok := manifests[id]
		if !ok {
			return PushedRepoContent{}, fmt.Errorf("tag %q refers to unknown manifest id %q", tag, id)
		}
		_, err := r.PushManifest(ctx, repo, mc.data, mc.desc.MediaType, &oci.PushManifestParameters{
			Tags: []string{tag},
		})
		if err != nil {
			return PushedRepoContent{}, fmt.Errorf("cannot push tag %q in repo %q: %v", id, repo, err)
		}
	}
	return prc, nil
}

// MustPushContent pushes all the content in rc to r.
//
// It returns a map mapping repository name to the descriptors
// describing the content that has actually been pushed.
func (r Registry) MustPushContent(rc RegistryContent) map[string]PushedRepoContent {
	prc, err := PushContent(r.R, rc)
	require.NoError(r.T, err)
	return prc
}

type manifestContent struct {
	id   string
	data []byte
	desc oci.Descriptor
}

// completedManifests calculates the content of all the manifests and returns
// them all, keyed by id, and a partially ordered sequence suitable
// for pushing to a registry in bottom-up order.
func completedManifests(repoc RepoContent, blobs map[string]oci.Descriptor) (map[string]manifestContent, []manifestContent, error) {
	manifests := make(map[string]manifestContent)
	manifestRefs := make(map[string]manifestContent)
	manifestSeq := make([]manifestContent, 0, len(repoc.Manifests))
	// subject relationships can be arbitrarily deep, so continue iterating until
	// all the levels are completed. If at any point we can't make progress, we
	// know there's a problem and panic.
	required := make(map[string]bool)
	for {
		madeProgress := false
		needMore := false
		need := func(digest oci.Digest) {
			needMore = true
			if !required[digest.String()] {
				required[digest.String()] = true
				madeProgress = true
			}
		}
		for id, m := range repoc.Manifests {
			if _, ok := manifests[id]; ok {
				continue
			}
			m1 := m
			if m1.Subject != nil {
				mc, ok := manifests[m1.Subject.Digest.String()]
				if !ok {
					mc, ok = manifestRefs[m1.Subject.Digest.String()]
				}
				if !ok {
					need(m1.Subject.Digest)
					continue
				}
				m1.Subject = ref(*m1.Subject)
				*m1.Subject = mc.desc
				madeProgress = true
			}
			m1 = fillManifestDescriptors(m1, blobs)
			data, err := json.Marshal(m1)
			if err != nil {
				panic(err)
			}
			mc := manifestContent{
				id:   id,
				data: data,
				desc: oci.Descriptor{
					Digest:    ocidigest.FromBytes(data),
					Size:      int64(len(data)),
					MediaType: m.MediaType,
				},
			}
			manifests[id] = mc
			manifestRefs[DigestRef(id).String()] = mc
			madeProgress = true
			manifestSeq = append(manifestSeq, mc)
		}
		if !needMore {
			return manifests, manifestSeq, nil
		}
		if !madeProgress {
			for m := range required {
				if _, ok := manifests[m]; ok {
					delete(required, m)
				}
				if _, ok := manifestRefs[m]; ok {
					delete(required, m)
				}
			}
			return nil, nil, fmt.Errorf("no manifest found for ids %s", strings.Join(mapKeys(required), ", "))
		}
	}
}

func fillManifestDescriptors(m oci.IndexOrManifest, blobs map[string]oci.Descriptor) oci.IndexOrManifest {
	if m.Config != nil {
		config := fillBlobDescriptor(*m.Config, blobs)
		m.Config = &config
	}
	m.Layers = slices.Clone(m.Layers)
	for i, desc := range m.Layers {
		m.Layers[i] = fillBlobDescriptor(desc, blobs)
	}
	return m
}

func fillBlobDescriptor(d oci.Descriptor, blobs map[string]oci.Descriptor) oci.Descriptor {
	blobDesc, ok := blobs[d.Digest.String()]
	if !ok {
		panic(fmt.Errorf("no blob found with id %q", d.Digest))
	}
	d.Digest = blobDesc.Digest
	d.Size = blobDesc.Size
	if d.MediaType == "" {
		d.MediaType = blobDesc.MediaType
	}
	return d
}

// MustPushBlob pushes a blob to the given repository and fails the test if it encounters an error.
func (r Registry) MustPushBlob(repo string, data []byte) oci.Descriptor {
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes(data),
		Size:      int64(len(data)),
		MediaType: "application/octet-stream",
	}
	desc1, err := r.R.PushBlob(context.Background(), repo, desc, bytes.NewReader(data))
	require.NoError(r.T, err)
	return desc1
}

// MustPushManifest marshals jsonObject as a manifest, pushes it to the given repository
// with the given tag, and fails the test if it encounters an error.
func (r Registry) MustPushManifest(repo string, jsonObject any, tag string) ([]byte, oci.Descriptor) {
	data, err := json.Marshal(jsonObject)
	require.NoError(r.T, err)
	var mt struct {
		MediaType string `json:"mediaType,omitempty"`
	}
	err = json.Unmarshal(data, &mt)
	require.NoError(r.T, err)
	require.NotEmpty(r.T, mt.MediaType)
	desc := oci.Descriptor{
		Digest:    ocidigest.FromBytes(data),
		Size:      int64(len(data)),
		MediaType: mt.MediaType,
	}
	var params *oci.PushManifestParameters
	if tag != "" {
		params = &oci.PushManifestParameters{
			Tags: []string{tag},
		}
	}
	desc1, err := r.R.PushManifest(context.Background(), repo, data, mt.MediaType, params)
	require.NoError(r.T, err)
	require.Equal(r.T, desc.Digest, desc1.Digest)
	require.Equal(r.T, desc.Size, desc1.Size)
	require.Equal(r.T, desc.MediaType, desc1.MediaType)
	return data, desc1.Descriptor
}

// Repo holds the information needed to interact with a specific repository
// within a registry during tests.
type Repo struct {
	T    *testing.T
	Name string
	R    oci.Registry
}

// AssertBlobContent checks that r matches the expected data and has the
// expected content type. If wantMediaType is empty, "application/octet-stream"
// will be expected.
func AssertBlobContent(t *testing.T, r oci.BlobReader, wantData []byte, wantMediaType string) {
	t.Helper()
	if wantMediaType == "" {
		wantMediaType = "application/octet-stream"
	}
	desc := r.Descriptor()
	gotData, err := io.ReadAll(r)
	require.NoError(t, err, "error reading data")
	require.Equal(t, int64(len(wantData)), desc.Size, "mismatched content length")
	require.Equal(t, ocidigest.FromBytes(wantData), desc.Digest, "mismatched digest")
	require.Equal(t, wantData, gotData, "mismatched content")
	require.Equal(t, wantMediaType, desc.MediaType, "media type mismatch")
}

// CheckConditionalManifestPush verifies conditional tag updates, rejection
// without manifest or history changes, and atomic updates by concurrent writers.
// The registry must be empty and support both IfMatch and oci.TagHistory.
func CheckConditionalManifestPush(t *testing.T, r oci.Registry) {
	t.Helper()
	ctx := t.Context()
	first := conditionalIndex("first")
	old, err := r.PushManifest(ctx, "example/app", first, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, Digest: ocidigest.SHA512.FromBytes(first)})
	require.NoError(t, err)
	second := conditionalIndex("second")
	for _, tc := range []struct {
		condition string
		tags      []string
		want      error
	}{
		{strconv.Quote(ocidigest.FromBytes(second).String()), []string{"latest"}, oci.ErrPreconditionFailed},
		{"W/" + strconv.Quote(old.Digest.String()), []string{"latest"}, oci.ErrManifestInvalid},
		{`"other", ` + strconv.Quote(old.Digest.String()), []string{"latest"}, oci.ErrManifestInvalid},
		{"*", []string{"latest"}, oci.ErrManifestInvalid},
		{strconv.Quote(old.Digest.String()), []string{"missing"}, oci.ErrPreconditionFailed},
		{`""`, []string{"missing"}, oci.ErrManifestInvalid},
		{old.Digest.String(), []string{"latest"}, oci.ErrManifestInvalid},
		{strconv.Quote(old.Digest.String()), nil, oci.ErrManifestInvalid},
		{strconv.Quote(old.Digest.String()), []string{"latest", "extra"}, oci.ErrManifestInvalid},
	} {
		_, err := r.PushManifest(ctx, "example/app", second, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: tc.tags, IfMatch: tc.condition})
		require.ErrorIs(t, err, tc.want)
	}
	current, err := r.ResolveTag(ctx, "example/app", "latest")
	require.NoError(t, err)
	require.Equal(t, old.Digest, current.Digest)
	_, err = r.ResolveManifest(ctx, "example/app", ocidigest.FromBytes(second))
	require.ErrorIs(t, err, oci.ErrManifestUnknown, "failed conditions must not publish the new manifest")
	history, ok := r.(oci.TagHistory)
	require.True(t, ok)
	entries, err := oci.All(history.TagHistory(ctx, "example/app", "latest", nil))
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed conditions must not append history")
	_, err = r.PushManifest(ctx, "absent/app", second, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(old.Digest.String())})
	require.ErrorIs(t, err, oci.ErrPreconditionFailed)
	next, err := r.PushManifest(ctx, "example/app", second, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(old.Digest.String())})
	require.NoError(t, err)
	entries, err = oci.All(history.TagHistory(ctx, "example/app", "latest", nil))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, next.Digest, entries[0].Digest)
	_, err = r.PushManifest(ctx, "example/app", conditionalIndex("third"), oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(next.Digest.String())})
	require.NoError(t, err)

	t.Run("concurrent writers", func(t *testing.T) {
		initial, err := r.ResolveTag(ctx, "example/app", "latest")
		require.NoError(t, err)
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() {
				<-start
				_, err := r.PushManifest(ctx, "example/app", conditionalIndex(fmt.Sprint(i)), oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}, IfMatch: strconv.Quote(initial.Digest.String())})
				errs <- err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		succeeded, rejected := 0, 0
		for err := range errs {
			if err == nil {
				succeeded++
			} else if errors.Is(err, oci.ErrPreconditionFailed) {
				rejected++
			} else {
				t.Fatalf("unexpected push error: %v", err)
			}
		}
		require.Equal(t, 1, succeeded)
		require.Equal(t, 1, rejected)
		entries, err := oci.All(history.TagHistory(ctx, "example/app", "latest", nil))
		require.NoError(t, err)
		require.Len(t, entries, 4, "only the winning writer adds history")
	})

	t.Run("if-none-match", func(t *testing.T) {
		// Invalid IfNoneMatch combinations return ErrManifestInvalid.
		for _, params := range []*oci.PushManifestParameters{
			{Tags: []string{"fresh"}, IfNoneMatch: `"sha256:abc"`},
			{Tags: nil, IfNoneMatch: "*"},
			{Tags: []string{"fresh", "extra"}, IfNoneMatch: "*"},
			{Tags: []string{"latest"}, IfMatch: strconv.Quote(old.Digest.String()), IfNoneMatch: "*"},
		} {
			_, err := r.PushManifest(ctx, "example/app", conditionalIndex("inm-bad"), oci.MediaTypeImageIndex, params)
			require.ErrorIs(t, err, oci.ErrManifestInvalid)
		}

		// Existing tag fails with ErrPreconditionFailed without publishing manifest or history.
		blocked := conditionalIndex("inm-blocked")
		_, err := r.PushManifest(ctx, "example/app", blocked, oci.MediaTypeImageIndex, &oci.PushManifestParameters{
			Tags:        []string{"latest"},
			IfNoneMatch: "*",
		})
		require.ErrorIs(t, err, oci.ErrPreconditionFailed)
		_, err = r.ResolveManifest(ctx, "example/app", ocidigest.FromBytes(blocked))
		require.ErrorIs(t, err, oci.ErrManifestUnknown)

		// Creating a brand-new tag succeeds, and a second IfNoneMatch="*" fails.
		created, err := r.PushManifest(ctx, "example/app", conditionalIndex("inm-v1"), oci.MediaTypeImageIndex, &oci.PushManifestParameters{
			Tags:        []string{"created-once"},
			IfNoneMatch: "*",
		})
		require.NoError(t, err)
		_, err = r.PushManifest(ctx, "example/app", conditionalIndex("inm-v2"), oci.MediaTypeImageIndex, &oci.PushManifestParameters{
			Tags:        []string{"created-once"},
			IfNoneMatch: "*",
		})
		require.ErrorIs(t, err, oci.ErrPreconditionFailed)

		// Deleting the tag allows IfNoneMatch="*" to create it again cleanly.
		require.NoError(t, r.DeleteTag(ctx, "example/app", "created-once"))
		recreated, err := r.PushManifest(ctx, "example/app", conditionalIndex("inm-v3"), oci.MediaTypeImageIndex, &oci.PushManifestParameters{
			Tags:        []string{"created-once"},
			IfNoneMatch: "*",
		})
		require.NoError(t, err)
		require.NotEqual(t, created.Digest, recreated.Digest)

		// Concurrent IfNoneMatch="*" creates on a brand-new tag: exactly one wins.
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() {
				<-start
				_, err := r.PushManifest(ctx, "example/inm-race", conditionalIndex(fmt.Sprintf("race-%d", i)), oci.MediaTypeImageIndex, &oci.PushManifestParameters{
					Tags:        []string{"init"},
					IfNoneMatch: "*",
				})
				errs <- err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		succeeded, rejected := 0, 0
		for err := range errs {
			if err == nil {
				succeeded++
			} else if errors.Is(err, oci.ErrPreconditionFailed) {
				rejected++
			} else {
				t.Fatalf("unexpected IfNoneMatch push error: %v", err)
			}
		}
		require.Equal(t, 1, succeeded)
		require.Equal(t, 1, rejected)
	})
}

func conditionalIndex(version string) []byte {
	return []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[],"annotations":{"version":%q}}`, oci.MediaTypeImageIndex, version))
}

func ref[T any](x T) *T {
	return &x
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// CheckSparseManifests checks out-of-order publication and independent eviction.
// r must have AllowSparseManifests enabled.
func CheckSparseManifests(t *testing.T, r oci.Registry) {
	t.Helper()
	ctx := t.Context()
	const repo = "sparse/app"
	blob := []byte("config content")
	config := oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: ocidigest.FromBytes(blob), Size: int64(len(blob))}
	data, err := json.Marshal(oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: &config, Layers: []oci.Descriptor{}})
	require.NoError(t, err)
	child := oci.Descriptor{MediaType: oci.MediaTypeImageManifest, Digest: ocidigest.FromBytes(data), Size: int64(len(data))}
	index, err := json.Marshal(oci.IndexOrManifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Manifests: []oci.Descriptor{child}})
	require.NoError(t, err)
	parent, err := r.PushManifest(ctx, repo, index, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}})
	require.NoError(t, err)
	_, err = r.ResolveManifest(ctx, repo, child.Digest)
	require.ErrorIs(t, err, oci.ErrManifestUnknown)
	_, err = r.GetManifest(ctx, repo, child.Digest)
	require.ErrorIs(t, err, oci.ErrManifestUnknown)
	_, err = r.PushManifest(ctx, repo, data, child.MediaType, &oci.PushManifestParameters{Tags: []string{"child"}})
	require.NoError(t, err)
	_, err = r.ResolveBlob(ctx, repo, config.Digest)
	require.ErrorIs(t, err, oci.ErrBlobUnknown)
	_, err = r.PushBlob(ctx, repo, config, bytes.NewReader(blob))
	require.NoError(t, err)
	require.NoError(t, r.DeleteBlob(ctx, repo, config.Digest))
	_, err = r.ResolveBlob(ctx, repo, config.Digest)
	require.ErrorIs(t, err, oci.ErrBlobUnknown)
	require.NoError(t, r.DeleteManifest(ctx, repo, child.Digest))
	_, err = r.ResolveTag(ctx, repo, "child")
	require.ErrorIs(t, err, oci.ErrManifestUnknown, "evicting a manifest also removes its tags")
	_, err = r.ResolveManifest(ctx, repo, child.Digest)
	require.ErrorIs(t, err, oci.ErrManifestUnknown)
	reader, err := r.GetManifest(ctx, repo, parent.Digest)
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, index, got)
	_, err = r.PushManifest(ctx, repo, data, child.MediaType, nil)
	require.NoError(t, err)
	_, err = r.PushBlob(ctx, repo, config, bytes.NewReader(blob))
	require.NoError(t, err)
	_, err = r.ResolveManifest(ctx, repo, child.Digest)
	require.NoError(t, err)
	_, err = r.ResolveBlob(ctx, repo, config.Digest)
	require.NoError(t, err)
	_, err = r.PushManifest(ctx, repo, data, child.MediaType, &oci.PushManifestParameters{Digest: parent.Digest})
	require.Error(t, err, "digest validation is still required")
	for _, invalid := range []string{
		`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`,
		strings.Replace(string(data), config.Digest.String(), "sha256:invalid", 1),
		strings.Replace(string(data), fmt.Sprintf(`"size":%d`, config.Size), `"size":-1`, 1),
		strings.Replace(string(data), config.MediaType, "", 1),
	} {
		_, err = r.PushManifest(ctx, repo, []byte(invalid), child.MediaType, nil)
		require.Error(t, err, "sparse mode must retain validation: %s", invalid)
	}
}
