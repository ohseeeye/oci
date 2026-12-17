//go:build integration

package ocis3

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ohseeeye/oci/internal/conformance"
	"github.com/ohseeeye/oci/internal/ocitest"
	"github.com/ohseeeye/oci/ociserver"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	pail "github.com/ohseeeye/pail-go"
	"github.com/ohseeeye/pail-go/auth"
	"github.com/stretchr/testify/require"
)

const minioImage = "chainguard/minio@sha256:9dcc028b309030afa86fc1fc8d93907ae373ea3fb75277cca3fc77e4645932b7"

func minioRegistry(t *testing.T) *Registry {
	t.Helper()
	if testing.Short() {
		t.Skip("S3 integration tests require Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "-d", "-p", "127.0.0.1::9000", "-e", "MINIO_ROOT_USER=oci-test", "-e", "MINIO_ROOT_PASSWORD=oci-test-password", minioImage, "server", "/data", "--address", ":9000")
	// A cold runner pulls the image first. Pull progress goes to stderr and
	// must not become part of the container ID printed on stdout.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("starting MinIO: %v\n%s%s", err, out, stderr.String())
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "docker", "stop", id).CombinedOutput()
		if err != nil {
			t.Errorf("stopping MinIO: %v\n%s", err, out)
		}
	})
	out, err = exec.CommandContext(ctx, "docker", "port", id, "9000/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("finding MinIO port: %v\n%s", err, out)
	}
	endpoint := "http://" + strings.TrimSpace(string(out))
	httpClient := &http.Client{Timeout: time.Second}
	ready := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/minio/health/ready", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("MinIO did not become ready")
	}
	client, err := pail.New(&pail.Options{
		Endpoint:  endpoint,
		PathStyle: true,
		Auth:      auth.StaticSigV4("oci-test", "oci-test-password", "", "us-east-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	bucket := "oci-test-" + newID()
	if err := client.CreateBucket(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	r, err := New(client.Bucket(bucket), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("S3 server: %s (%s)", endpoint, minioImage)
	return r
}

func TestOCIConformance(t *testing.T) { conformance.Run(t, "ocis3", minioRegistry(t)) }

func TestS3Integration(t *testing.T) {
	r := minioRegistry(t)
	exerciseUploads(t, r)
	desc := pushTaggedIndex(t, r, "history", "latest", "first")
	// Separate clients/registry instances must coordinate solely through S3.
	other := &Registry{bucket: r.bucket, prefix: r.prefix, partSize: r.partSize, concurrency: r.concurrency}
	if err := other.DeleteTag(t.Context(), "history", "latest"); err != nil {
		t.Fatal(err)
	}
	entries, err := collectHistory(t, r, "history", "latest")
	if err != nil || len(entries) != 2 || entries[0].Digest != desc.Digest {
		t.Fatalf("persistent history: %v %v", entries, err)
	}
	t.Run("concurrent tags", func(t *testing.T) { exerciseConcurrentTags(t, r) })
	t.Run("multi-part blob", func(t *testing.T) {
		data := strings.Repeat("x", r.partSize+17)
		blob := pushBlob(t, r, "large", data)
		br, err := r.GetBlobRange(t.Context(), "large", blob.Digest, int64(r.partSize-3), -1)
		got := readContent(t, br, err)
		if string(got) != strings.Repeat("x", 20) {
			t.Fatalf("range across multipart boundary: %d bytes", len(got))
		}
	})
	t.Run("resumed multipart upload", func(t *testing.T) {
		data := []byte(strings.Repeat("y", r.partSize+19))
		w, err := r.PushBlobChunked(t.Context(), "large", 0)
		require.NoError(t, err)
		_, err = w.Write(data[:r.partSize-7])
		require.NoError(t, err)
		require.NoError(t, w.Close())
		w, err = other.PushBlobChunkedResume(t.Context(), "large", w.ID(), -1, 0)
		require.NoError(t, err)
		_, err = w.Write(data[r.partSize-7:])
		require.NoError(t, err)
		desc, err := w.Commit(digestBytes(t, data, ocidigest.SHA512))
		require.NoError(t, err)
		br, err := r.GetBlob(t.Context(), "large", desc.Digest)
		require.Equal(t, data, readContent(t, br, err))
	})
	t.Run("conditional manifest push", func(t *testing.T) {
		isolated := &Registry{bucket: r.bucket, prefix: "conditional/v1/", partSize: r.partSize, concurrency: r.concurrency}
		ocitest.CheckConditionalManifestPush(t, isolated)
	})
	t.Run("sparse manifests", func(t *testing.T) {
		sparse := &Registry{bucket: r.bucket, prefix: "sparse/v1/", partSize: r.partSize, concurrency: r.concurrency, allowSparseManifests: true}
		ocitest.CheckSparseManifests(t, sparse)
	})
	t.Run("presigned blob redirect", func(t *testing.T) {
		redirectReg := &Registry{bucket: r.bucket, prefix: r.prefix, partSize: r.partSize, concurrency: r.concurrency, redirectTTL: 5 * time.Minute}
		blob := pushBlob(t, redirectReg, "redirect", "0123456789abcdef")
		handler, err := ociserver.New(redirectReg, nil)
		require.NoError(t, err)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/redirect/blobs/"+blob.Digest.String(), nil))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.NotEmpty(t, location)

		// Follow presigned URL directly against MinIO without credentials.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "0123456789abcdef", string(body))

		// Verify byte-range reads work directly against the presigned URL.
		rangeReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location, nil)
		require.NoError(t, err)
		rangeReq.Header.Set("Range", "bytes=4-9")
		rangeResp, err := http.DefaultClient.Do(rangeReq)
		require.NoError(t, err)
		rangeBody, err := io.ReadAll(rangeResp.Body)
		require.NoError(t, rangeResp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusPartialContent, rangeResp.StatusCode)
		require.Equal(t, "456789", string(rangeBody))
	})
	t.Run("streamed server-side compose via ociserver", func(t *testing.T) {
		handler, err := ociserver.New(r, nil)
		require.NoError(t, err)
		data := []byte(strings.Repeat("c", r.partSize+31))
		digest := ocidigest.FromBytes(data)

		// Start upload session.
		postRec := httptest.NewRecorder()
		handler.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/v2/compose/blobs/uploads/", nil))
		require.Equal(t, http.StatusAccepted, postRec.Code)
		uploadLoc := postRec.Header().Get("Location")
		require.NotEmpty(t, uploadLoc)

		// Stream > PartSize body through ociserver's io.Copy (exercises ReadFrom).
		patchReq := httptest.NewRequest(http.MethodPatch, uploadLoc, bytes.NewReader(data))
		patchReq.Header.Set("Content-Type", "application/octet-stream")
		patchRec := httptest.NewRecorder()
		handler.ServeHTTP(patchRec, patchReq)
		require.Equal(t, http.StatusAccepted, patchRec.Code)

		// Finalize via server-side Compose (multi-part UploadPartCopy).
		putReq := httptest.NewRequest(http.MethodPut, uploadLoc+"?digest="+digest.String(), nil)
		putReq.Header.Set("Content-Length", "0")
		putRec := httptest.NewRecorder()
		handler.ServeHTTP(putRec, putReq)
		require.Equal(t, http.StatusCreated, putRec.Code)

		br, err := r.GetBlobRange(t.Context(), "compose", digest, int64(r.partSize-5), int64(r.partSize+5))
		require.Equal(t, strings.Repeat("c", 10), string(readContent(t, br, err)))
	})
}
