package ocibench

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
)

// ScenarioOptions customizes parameters of the built-in benchmark scenarios.
type ScenarioOptions struct {
	// SmallBlobSize is the byte size used by push-blob-small (default 4 KiB).
	SmallBlobSize int

	// LargeBlobSize is the byte size used by push-blob-large and push-blob-chunked (default 1 MiB).
	LargeBlobSize int

	// ChunkSize is the chunk size hint for push-blob-chunked (default 256 KiB).
	ChunkSize int

	// HotBlobSize is the byte size used by pull-blob-hot (default 256 KiB).
	HotBlobSize int

	// ColdBlobSize is the byte size used by pull-blob-cold (default 64 KiB).
	ColdBlobSize int

	// ColdBlobCount is the number of distinct blobs seeded for pull-blob-cold (default 64).
	ColdBlobCount int

	// TagCount is the number of tags seeded for tag-list (default 200).
	TagCount int

	// ReferrerCount is the number of referrer manifests seeded for referrers (default 16).
	ReferrerCount int
}

func (o *ScenarioOptions) normalize() {
	if o.SmallBlobSize <= 0 {
		o.SmallBlobSize = 4 * 1024
	}
	if o.LargeBlobSize <= 0 {
		o.LargeBlobSize = 1024 * 1024
	}
	if o.ChunkSize <= 0 {
		o.ChunkSize = 256 * 1024
	}
	if o.HotBlobSize <= 0 {
		o.HotBlobSize = 256 * 1024
	}
	if o.ColdBlobSize <= 0 {
		o.ColdBlobSize = 64 * 1024
	}
	if o.ColdBlobCount <= 0 {
		o.ColdBlobCount = 64
	}
	if o.TagCount <= 0 {
		o.TagCount = 200
	}
	if o.ReferrerCount <= 0 {
		o.ReferrerCount = 16
	}
}

// BuiltinScenarios returns the full default suite of OCI registry benchmark scenarios.
func BuiltinScenarios(opts ScenarioOptions) []Scenario {
	opts.normalize()
	return []Scenario{
		&pushBlobScenario{
			name: "push-blob-small",
			desc: fmt.Sprintf("Monolithic push of unique %d-byte blobs", opts.SmallBlobSize),
			size: opts.SmallBlobSize,
		},
		&pushBlobScenario{
			name: "push-blob-large",
			desc: fmt.Sprintf("Monolithic push of unique %d-byte blobs", opts.LargeBlobSize),
			size: opts.LargeBlobSize,
		},
		&pushBlobChunkedScenario{
			size:      opts.LargeBlobSize,
			chunkSize: opts.ChunkSize,
		},
		&pushManifestScenario{},
		&pullBlobHotScenario{
			size: opts.HotBlobSize,
		},
		&pullBlobColdScenario{
			size:  opts.ColdBlobSize,
			count: opts.ColdBlobCount,
		},
		&pullManifestHotScenario{},
		&pullManifestDigestScenario{},
		&resolveBlobScenario{},
		&resolveTagScenario{},
		&tagListScenario{
			tagCount: opts.TagCount,
		},
		&referrersScenario{
			referrerCount: opts.ReferrerCount,
		},
		&mixedScenario{
			blobSize: opts.HotBlobSize,
			tagCount: min(opts.TagCount, 50),
		},
	}
}

// ScenariosByName selects built-in scenarios matching names.
// If names is empty or contains "all", all built-in scenarios are returned.
func ScenariosByName(opts ScenarioOptions, names []string) ([]Scenario, error) {
	all := BuiltinScenarios(opts)
	if len(names) == 0 {
		return all, nil
	}
	byName := make(map[string]Scenario, len(all))
	for _, sc := range all {
		byName[sc.Name()] = sc
	}
	selected := make([]Scenario, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if name == "all" {
			return all, nil
		}
		sc, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown scenario %q", name)
		}
		selected = append(selected, sc)
	}
	if len(selected) == 0 {
		return all, nil
	}
	return selected, nil
}

// --- push-blob-small / push-blob-large ---

type pushBlobScenario struct {
	name    string
	desc    string
	size    int
	repo    string
	buffers [][]byte
}

func (s *pushBlobScenario) Name() string        { return s.name }
func (s *pushBlobScenario) Description() string { return s.desc }

func (s *pushBlobScenario) Seed(_ context.Context, env *Env) error {
	s.repo = env.Repo("blobs")
	base := env.Fixtures.NewBlob(max(s.size, 16), oci.MediaTypeImageLayer).Data
	s.buffers = make([][]byte, env.Concurrency)
	for i := range env.Concurrency {
		buf := make([]byte, len(base))
		copy(buf, base)
		s.buffers[i] = buf
	}
	return nil
}

func (s *pushBlobScenario) RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error) {
	buf := s.buffers[workerID]
	// Stamp workerID + iter into the first 16 bytes so every push is unique.
	binary.LittleEndian.PutUint64(buf[0:8], uint64(workerID))
	binary.LittleEndian.PutUint64(buf[8:16], iter)
	sum := sha256.Sum256(buf)
	desc := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    ocidigest.Digest("sha256:" + hex.EncodeToString(sum[:])),
		Size:      int64(len(buf)),
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, desc, bytes.NewReader(buf)); err != nil {
		return OpResult{}, err
	}
	return OpResult{Bytes: int64(len(buf))}, nil
}

// --- push-blob-chunked ---

type pushBlobChunkedScenario struct {
	size      int
	chunkSize int
	repo      string
	buffers   [][]byte
}

func (s *pushBlobChunkedScenario) Name() string { return "push-blob-chunked" }
func (s *pushBlobChunkedScenario) Description() string {
	return fmt.Sprintf("Chunked push of unique %d-byte blobs (%d-byte chunks)", s.size, s.chunkSize)
}

func (s *pushBlobChunkedScenario) Seed(_ context.Context, env *Env) error {
	s.repo = env.Repo("chunked")
	base := env.Fixtures.NewBlob(max(s.size, 16), oci.MediaTypeImageLayer).Data
	s.buffers = make([][]byte, env.Concurrency)
	for i := range env.Concurrency {
		buf := make([]byte, len(base))
		copy(buf, base)
		s.buffers[i] = buf
	}
	return nil
}

func (s *pushBlobChunkedScenario) RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error) {
	buf := s.buffers[workerID]
	binary.LittleEndian.PutUint64(buf[0:8], uint64(workerID))
	binary.LittleEndian.PutUint64(buf[8:16], iter)
	sum := sha256.Sum256(buf)
	digest := ocidigest.Digest("sha256:" + hex.EncodeToString(sum[:]))

	bw, err := env.Registry.PushBlobChunked(ctx, s.repo, s.chunkSize)
	if err != nil {
		return OpResult{}, err
	}
	defer func() {
		_ = bw.Cancel()
	}()

	step := max(bw.ChunkSize(), s.chunkSize)
	for off := 0; off < len(buf); off += step {
		end := min(off+step, len(buf))
		if _, err := bw.Write(buf[off:end]); err != nil {
			return OpResult{}, err
		}
	}
	if _, err := bw.Commit(digest); err != nil {
		return OpResult{}, err
	}
	return OpResult{Bytes: int64(len(buf))}, nil
}

// --- push-manifest ---

type pushManifestScenario struct {
	repo   string
	config BlobFixture
	layer  BlobFixture
}

func (s *pushManifestScenario) Name() string { return "push-manifest" }
func (s *pushManifestScenario) Description() string {
	return "Push unique tagged OCI image manifests referencing seeded blobs"
}

func (s *pushManifestScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("manifests")
	s.config = env.Fixtures.NewConfigBlob("push-manifest")
	s.layer = env.Fixtures.NewBlob(4096, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, s.config.Desc, bytes.NewReader(s.config.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, s.layer.Desc, bytes.NewReader(s.layer.Data)); err != nil {
		return err
	}
	return nil
}

func (s *pushManifestScenario) RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error) {
	tag := fmt.Sprintf("w%d-i%d", workerID, iter)
	data, desc, err := NewTaggedManifest(s.config, s.layer, tag)
	if err != nil {
		return OpResult{}, err
	}
	params := &oci.PushManifestParameters{
		Digest: desc.Digest,
		Tags:   []string{tag},
	}
	if _, err := env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, params); err != nil {
		return OpResult{}, err
	}
	return OpResult{Bytes: int64(len(data))}, nil
}

// --- pull-blob-hot ---

type pullBlobHotScenario struct {
	size int
	repo string
	blob BlobFixture
}

func (s *pullBlobHotScenario) Name() string { return "pull-blob-hot" }
func (s *pullBlobHotScenario) Description() string {
	return fmt.Sprintf("Concurrent pulls of a single hot %d-byte blob", s.size)
}

func (s *pullBlobHotScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("hotblob")
	s.blob = env.Fixtures.NewBlob(s.size, oci.MediaTypeImageLayer)
	_, err := env.Registry.PushBlob(ctx, s.repo, s.blob.Desc, bytes.NewReader(s.blob.Data))
	return err
}

func (s *pullBlobHotScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	br, err := env.Registry.GetBlob(ctx, s.repo, s.blob.Desc.Digest)
	if err != nil {
		return OpResult{}, err
	}
	n, copyErr := io.Copy(io.Discard, br)
	closeErr := br.Close()
	if copyErr != nil {
		return OpResult{}, copyErr
	}
	if closeErr != nil {
		return OpResult{}, closeErr
	}
	return OpResult{Bytes: n}, nil
}

// --- pull-blob-cold ---

type pullBlobColdScenario struct {
	size  int
	count int
	repo  string
	blobs []BlobFixture
}

func (s *pullBlobColdScenario) Name() string { return "pull-blob-cold" }
func (s *pullBlobColdScenario) Description() string {
	return fmt.Sprintf("Concurrent pulls spread across %d distinct %d-byte blobs", s.count, s.size)
}

func (s *pullBlobColdScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("coldblobs")
	s.blobs = env.Fixtures.NewBlobPool(s.count, s.size, oci.MediaTypeImageLayer)
	for _, b := range s.blobs {
		if _, err := env.Registry.PushBlob(ctx, s.repo, b.Desc, bytes.NewReader(b.Data)); err != nil {
			return err
		}
	}
	return nil
}

func (s *pullBlobColdScenario) RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error) {
	idx := (int(iter) + workerID*13) % len(s.blobs)
	b := s.blobs[idx]
	br, err := env.Registry.GetBlob(ctx, s.repo, b.Desc.Digest)
	if err != nil {
		return OpResult{}, err
	}
	n, copyErr := io.Copy(io.Discard, br)
	closeErr := br.Close()
	if copyErr != nil {
		return OpResult{}, copyErr
	}
	if closeErr != nil {
		return OpResult{}, closeErr
	}
	return OpResult{Bytes: n}, nil
}

// --- pull-manifest-hot ---

type pullManifestHotScenario struct {
	repo string
	tag  string
}

func (s *pullManifestHotScenario) Name() string { return "pull-manifest-hot" }
func (s *pullManifestHotScenario) Description() string {
	return "Concurrent GetTag pulls of a single hot OCI image manifest"
}

func (s *pullManifestHotScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("hotmanifest")
	s.tag = "latest"
	cfg := env.Fixtures.NewConfigBlob("pull-manifest-hot")
	layer := env.Fixtures.NewBlob(4096, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, cfg.Desc, bytes.NewReader(cfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, layer.Desc, bytes.NewReader(layer.Data)); err != nil {
		return err
	}
	data, desc, err := NewManifest(cfg, layer)
	if err != nil {
		return err
	}
	_, err = env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
		Digest: desc.Digest,
		Tags:   []string{s.tag},
	})
	return err
}

func (s *pullManifestHotScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	br, err := env.Registry.GetTag(ctx, s.repo, s.tag)
	if err != nil {
		return OpResult{}, err
	}
	n, copyErr := io.Copy(io.Discard, br)
	closeErr := br.Close()
	if copyErr != nil {
		return OpResult{}, copyErr
	}
	if closeErr != nil {
		return OpResult{}, closeErr
	}
	return OpResult{Bytes: n}, nil
}

// --- pull-manifest-digest ---

type pullManifestDigestScenario struct {
	repo   string
	digest ocidigest.Digest
}

func (s *pullManifestDigestScenario) Name() string { return "pull-manifest-digest" }
func (s *pullManifestDigestScenario) Description() string {
	return "Concurrent GetManifest pulls of a single OCI image manifest by digest"
}

func (s *pullManifestDigestScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("digestmanifest")
	cfg := env.Fixtures.NewConfigBlob("pull-manifest-digest")
	layer := env.Fixtures.NewBlob(4096, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, cfg.Desc, bytes.NewReader(cfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, layer.Desc, bytes.NewReader(layer.Data)); err != nil {
		return err
	}
	data, desc, err := NewManifest(cfg, layer)
	if err != nil {
		return err
	}
	pushed, err := env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
		Digest: desc.Digest,
	})
	if err != nil {
		return err
	}
	s.digest = pushed.Digest
	return nil
}

func (s *pullManifestDigestScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	br, err := env.Registry.GetManifest(ctx, s.repo, s.digest)
	if err != nil {
		return OpResult{}, err
	}
	n, copyErr := io.Copy(io.Discard, br)
	closeErr := br.Close()
	if copyErr != nil {
		return OpResult{}, copyErr
	}
	if closeErr != nil {
		return OpResult{}, closeErr
	}
	return OpResult{Bytes: n}, nil
}

// --- resolve-blob ---

type resolveBlobScenario struct {
	repo string
	blob BlobFixture
}

func (s *resolveBlobScenario) Name() string { return "resolve-blob" }
func (s *resolveBlobScenario) Description() string {
	return "Concurrent HEAD ResolveBlob existence/descriptor checks"
}

func (s *resolveBlobScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("resolveblob")
	s.blob = env.Fixtures.NewBlob(4096, oci.MediaTypeImageLayer)
	_, err := env.Registry.PushBlob(ctx, s.repo, s.blob.Desc, bytes.NewReader(s.blob.Data))
	return err
}

func (s *resolveBlobScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	_, err := env.Registry.ResolveBlob(ctx, s.repo, s.blob.Desc.Digest)
	return OpResult{}, err
}

// --- resolve-tag ---

type resolveTagScenario struct {
	repo string
	tag  string
}

func (s *resolveTagScenario) Name() string { return "resolve-tag" }
func (s *resolveTagScenario) Description() string {
	return "Concurrent HEAD ResolveTag existence/digest checks"
}

func (s *resolveTagScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("resolvetag")
	s.tag = "latest"
	cfg := env.Fixtures.NewConfigBlob("resolve-tag")
	layer := env.Fixtures.NewBlob(1024, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, cfg.Desc, bytes.NewReader(cfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, layer.Desc, bytes.NewReader(layer.Data)); err != nil {
		return err
	}
	data, desc, err := NewManifest(cfg, layer)
	if err != nil {
		return err
	}
	_, err = env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
		Digest: desc.Digest,
		Tags:   []string{s.tag},
	})
	return err
}

func (s *resolveTagScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	_, err := env.Registry.ResolveTag(ctx, s.repo, s.tag)
	return OpResult{}, err
}

// --- tag-list ---

type tagListScenario struct {
	tagCount int
	repo     string
}

func (s *tagListScenario) Name() string { return "tag-list" }
func (s *tagListScenario) Description() string {
	return fmt.Sprintf("List all tags in a repository seeded with %d tags", s.tagCount)
}

func (s *tagListScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("taglist")
	cfg := env.Fixtures.NewConfigBlob("tag-list")
	layer := env.Fixtures.NewBlob(1024, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, cfg.Desc, bytes.NewReader(cfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, layer.Desc, bytes.NewReader(layer.Data)); err != nil {
		return err
	}
	data, desc, err := NewManifest(cfg, layer)
	if err != nil {
		return err
	}
	for i := range s.tagCount {
		tag := fmt.Sprintf("v0.0.%06d", i)
		if _, err := env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
			Digest: desc.Digest,
			Tags:   []string{tag},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *tagListScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	for _, err := range env.Registry.Tags(ctx, s.repo, nil) {
		if err != nil {
			return OpResult{}, err
		}
	}
	return OpResult{}, nil
}

// --- referrers ---

type referrersScenario struct {
	referrerCount int
	repo          string
	subject       oci.Descriptor
}

func (s *referrersScenario) Name() string { return "referrers" }
func (s *referrersScenario) Description() string {
	return fmt.Sprintf("List OCI 1.1 referrers for a subject manifest with %d referrers", s.referrerCount)
}

func (s *referrersScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("referrers")
	cfg := env.Fixtures.NewConfigBlob("referrers-subject")
	layer := env.Fixtures.NewBlob(1024, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, cfg.Desc, bytes.NewReader(cfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, layer.Desc, bytes.NewReader(layer.Data)); err != nil {
		return err
	}
	subjData, subjDesc, err := NewManifest(cfg, layer)
	if err != nil {
		return err
	}
	pushed, err := env.Registry.PushManifest(ctx, s.repo, subjData, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
		Digest: subjDesc.Digest,
		Tags:   []string{"subject"},
	})
	if err != nil {
		return err
	}
	s.subject = pushed.Descriptor

	refCfg := env.Fixtures.NewConfigBlob("referrers-artifact")
	refLayer := env.Fixtures.NewBlob(512, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, refCfg.Desc, bytes.NewReader(refCfg.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, refLayer.Desc, bytes.NewReader(refLayer.Data)); err != nil {
		return err
	}

	artifactTypes := []string{
		"application/vnd.example.sbom+json",
		"application/vnd.example.signature+json",
	}
	for i := range s.referrerCount {
		artType := artifactTypes[i%len(artifactTypes)]
		refData, refDesc, err := NewReferrerManifest(s.subject, refCfg, refLayer, artType, fmt.Sprintf("ref-%04d", i))
		if err != nil {
			return err
		}
		if _, err := env.Registry.PushManifest(ctx, s.repo, refData, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
			Digest: refDesc.Digest,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *referrersScenario) RunOnce(ctx context.Context, env *Env, _ int, _ uint64) (OpResult, error) {
	for _, err := range env.Registry.Referrers(ctx, s.repo, s.subject.Digest, nil) {
		if err != nil {
			return OpResult{}, err
		}
	}
	return OpResult{}, nil
}

// --- mixed ---

type mixedScenario struct {
	blobSize int
	tagCount int
	repo     string
	config   BlobFixture
	layer    BlobFixture
	hotTag   string
}

func (s *mixedScenario) Name() string { return "mixed" }
func (s *mixedScenario) Description() string {
	return "Weighted mix: 50% manifest pull, 25% blob pull, 15% resolve tag, 5% tag list, 5% manifest push"
}

func (s *mixedScenario) Seed(ctx context.Context, env *Env) error {
	s.repo = env.Repo("mixed")
	s.hotTag = "v0.0.000000"
	s.config = env.Fixtures.NewConfigBlob("mixed")
	s.layer = env.Fixtures.NewBlob(s.blobSize, oci.MediaTypeImageLayer)
	if _, err := env.Registry.PushBlob(ctx, s.repo, s.config.Desc, bytes.NewReader(s.config.Data)); err != nil {
		return err
	}
	if _, err := env.Registry.PushBlob(ctx, s.repo, s.layer.Desc, bytes.NewReader(s.layer.Data)); err != nil {
		return err
	}
	data, desc, err := NewManifest(s.config, s.layer)
	if err != nil {
		return err
	}
	for i := range max(s.tagCount, 1) {
		tag := fmt.Sprintf("v0.0.%06d", i)
		if _, err := env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
			Digest: desc.Digest,
			Tags:   []string{tag},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *mixedScenario) RunOnce(ctx context.Context, env *Env, workerID int, iter uint64) (OpResult, error) {
	slot := (iter + uint64(workerID)*7) % 20
	switch {
	case slot < 10: // 50% manifest pull
		br, err := env.Registry.GetTag(ctx, s.repo, s.hotTag)
		if err != nil {
			return OpResult{}, err
		}
		n, copyErr := io.Copy(io.Discard, br)
		closeErr := br.Close()
		if copyErr != nil {
			return OpResult{}, copyErr
		}
		return OpResult{Bytes: n}, closeErr
	case slot < 15: // 25% blob pull
		br, err := env.Registry.GetBlob(ctx, s.repo, s.layer.Desc.Digest)
		if err != nil {
			return OpResult{}, err
		}
		n, copyErr := io.Copy(io.Discard, br)
		closeErr := br.Close()
		if copyErr != nil {
			return OpResult{}, copyErr
		}
		return OpResult{Bytes: n}, closeErr
	case slot < 18: // 15% resolve tag
		_, err := env.Registry.ResolveTag(ctx, s.repo, s.hotTag)
		return OpResult{}, err
	case slot == 18: // 5% tag list
		for _, err := range env.Registry.Tags(ctx, s.repo, nil) {
			if err != nil {
				return OpResult{}, err
			}
		}
		return OpResult{}, nil
	default: // 5% manifest push
		tag := fmt.Sprintf("push-w%d-i%d", workerID, iter)
		data, desc, err := NewTaggedManifest(s.config, s.layer, tag)
		if err != nil {
			return OpResult{}, err
		}
		_, err = env.Registry.PushManifest(ctx, s.repo, data, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
			Digest: desc.Digest,
			Tags:   []string{tag},
		})
		if err != nil {
			return OpResult{}, err
		}
		return OpResult{Bytes: int64(len(data))}, nil
	}
}
