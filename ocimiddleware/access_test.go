// Copyright 2024 CUE Labs AG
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
	"errors"
	"strings"
	"testing"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ohseeeye/oci/ocimem"
)

var testDigest = ocidigest.FromBytes([]byte("test"))

func TestAccessCheckerErrorReturn(t *testing.T) {
	ctx := context.Background()
	testErr := errors.New("some error")
	r1 := AccessChecker(ocimem.New(), func(repoName string, access AccessKind) error {
		assert.Equal(t, "foo/bar", repoName)
		assert.Equal(t, AccessRead, access)
		return testErr
	})
	_, err := r1.GetTag(ctx, "foo/bar", "t1")
	require.ErrorIs(t, err, testErr)
}

func TestAccessCheckerAccessRequest(t *testing.T) {
	assertAccess := func(wantAccess []accessCheck, do func(ctx context.Context, r oci.Registry) error) {
		testErr := errors.New("some error")
		var gotAccess []accessCheck
		r := AccessChecker(&oci.Funcs{
			NewError: func(ctx context.Context, methodName, repo string) error {
				return testErr
			},
		}, func(repoName string, access AccessKind) error {
			gotAccess = append(gotAccess, accessCheck{repoName, access})
			return nil
		})
		err := do(context.Background(), r)
		assert.ErrorIs(t, err, testErr)
		assert.Equal(t, wantAccess, gotAccess)
	}
	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.GetBlob(ctx, "foo/read", testDigest)
		return err
	})
	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		rd, err := r.GetBlobRange(ctx, "foo/read", testDigest, 100, 200)
		if rd != nil {
			rd.Close()
		}
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		rd, err := r.GetManifest(ctx, "foo/read", testDigest)
		if rd != nil {
			rd.Close()
		}
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		rd, err := r.GetTag(ctx, "foo/read", "sometag")
		if rd != nil {
			rd.Close()
		}
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.ResolveBlob(ctx, "foo/read", testDigest)
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.ResolveManifest(ctx, "foo/read", testDigest)
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.ResolveTag(ctx, "foo/read", "sometag")
		return err
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessWrite},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.PushBlob(ctx, "foo/write", oci.Descriptor{
			MediaType: "application/json",
			Digest:    testDigest,
			Size:      3,
		}, strings.NewReader("foo"))
		return err
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessWrite},
	}, func(ctx context.Context, r oci.Registry) error {
		w, err := r.PushBlobChunked(ctx, "foo/write", 0)
		if err != nil {
			return err
		}
		w.Close()
		return nil
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessWrite},
	}, func(ctx context.Context, r oci.Registry) error {
		w, err := r.PushBlobChunkedResume(ctx, "foo/write", "/someid", 3, 0)
		if err != nil {
			return err
		}
		data := []byte("some data")
		if _, err := w.Write(data); err != nil {
			return err
		}
		_, err = w.Commit(ocidigest.FromBytes(data))
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessRead},
		{"foo/write", AccessWrite},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.MountBlob(ctx, "foo/read", "foo/write", testDigest)
		return err
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessWrite},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := r.PushManifest(ctx, "foo/write", []byte("something"), "application/json", &oci.PushManifestParameters{
			Tags: []string{"sometag"},
		})
		return err
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessDelete},
	}, func(ctx context.Context, r oci.Registry) error {
		return r.DeleteBlob(ctx, "foo/write", testDigest)
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessDelete},
	}, func(ctx context.Context, r oci.Registry) error {
		return r.DeleteManifest(ctx, "foo/write", testDigest)
	})

	assertAccess([]accessCheck{
		{"foo/write", AccessDelete},
	}, func(ctx context.Context, r oci.Registry) error {
		return r.DeleteTag(ctx, "foo/write", "sometag")
	})

	assertAccess([]accessCheck{
		{"*", AccessList},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := oci.All(r.Repositories(ctx, ""))
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessList},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := oci.All(r.Tags(ctx, "foo/read", nil))
		return err
	})

	assertAccess([]accessCheck{
		{"foo/read", AccessList},
	}, func(ctx context.Context, r oci.Registry) error {
		_, err := oci.All(r.Referrers(ctx, "foo/read", testDigest, nil))
		return err
	})
}

func TestAccessCheckerContextFiltersRepositoriesByCaller(t *testing.T) {
	type callerKey struct{}

	backend := ocimem.New()
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	for _, repo := range []string{"alice/app", "bob/app", "shared/app"} {
		_, err := backend.PushManifest(t.Context(), repo, manifest, oci.MediaTypeImageIndex, &oci.PushManifestParameters{Tags: []string{"latest"}})
		require.NoError(t, err)
	}

	wrapped := AccessCheckerContext(backend, func(ctx context.Context, repo string, access AccessKind) error {
		caller, _ := ctx.Value(callerKey{}).(string)
		if caller == "" {
			return oci.ErrUnauthorized
		}
		if access == AccessList && repo == "*" {
			if caller == "guest" {
				return oci.ErrDenied
			}
			return nil
		}
		if strings.HasPrefix(repo, caller+"/") || strings.HasPrefix(repo, "shared/") {
			return nil
		}
		return oci.ErrDenied
	})

	aliceCtx := context.WithValue(t.Context(), callerKey{}, "alice")
	bobCtx := context.WithValue(t.Context(), callerKey{}, "bob")
	guestCtx := context.WithValue(t.Context(), callerKey{}, "guest")

	aliceRepos, err := oci.All(wrapped.Repositories(aliceCtx, ""))
	require.NoError(t, err)
	require.Equal(t, []string{"alice/app", "shared/app"}, aliceRepos)

	bobRepos, err := oci.All(wrapped.Repositories(bobCtx, ""))
	require.NoError(t, err)
	require.Equal(t, []string{"bob/app", "shared/app"}, bobRepos)

	_, err = oci.All(wrapped.Repositories(guestCtx, ""))
	require.ErrorIs(t, err, oci.ErrDenied)

	_, err = oci.All(wrapped.Repositories(t.Context(), ""))
	require.ErrorIs(t, err, oci.ErrUnauthorized)

	// Per-repo checks also receive caller context.
	_, err = wrapped.ResolveTag(aliceCtx, "alice/app", "latest")
	require.NoError(t, err)
	_, err = wrapped.ResolveTag(aliceCtx, "bob/app", "latest")
	require.ErrorIs(t, err, oci.ErrDenied)

	// MountBlob checks source read and target write with caller context.
	blobDesc := oci.Descriptor{Digest: testDigest, Size: 4, MediaType: "application/octet-stream"}
	_, err = backend.PushBlob(t.Context(), "bob/app", blobDesc, strings.NewReader("test"))
	require.NoError(t, err)
	_, err = wrapped.MountBlob(aliceCtx, "bob/app", "alice/app", testDigest)
	require.ErrorIs(t, err, oci.ErrDenied)
}

type accessCheck struct {
	Repo  string
	Check AccessKind
}
