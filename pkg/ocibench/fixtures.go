package ocibench

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sync"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
)

// BlobFixture holds pre-generated blob bytes alongside their pre-computed OCI descriptor.
type BlobFixture struct {
	Data []byte
	Desc oci.Descriptor
}

// FixtureGen deterministically generates OCI blobs and manifests so that
// hashing and allocation can happen during Seed rather than the timed window.
type FixtureGen struct {
	mu  sync.Mutex
	rng *rand.Rand
}

// NewFixtureGen creates a deterministic [FixtureGen] seeded with seed.
func NewFixtureGen(seed int64) *FixtureGen {
	// #nosec G404 -- deterministic PRNG is intentional for reproducible benchmark fixtures.
	src := rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15)
	return &FixtureGen{
		rng: rand.New(src), // #nosec G404
	}
}

// NewBlob creates a deterministic blob of the given size with pre-computed sha256 digest.
func (g *FixtureGen) NewBlob(size int, mediaType string) BlobFixture {
	if mediaType == "" {
		mediaType = oci.MediaTypeImageLayer
	}
	data := make([]byte, size)
	g.mu.Lock()
	for i := 0; i < len(data); i += 8 {
		v := g.rng.Uint64()
		if i+8 <= len(data) {
			binary.LittleEndian.PutUint64(data[i:i+8], v)
		} else {
			var tail [8]byte
			binary.LittleEndian.PutUint64(tail[:], v)
			copy(data[i:], tail[:])
		}
	}
	g.mu.Unlock()

	return blobFromBytes(data, mediaType)
}

// NewBlobPool pre-generates count unique blobs of the given size.
func (g *FixtureGen) NewBlobPool(count, size int, mediaType string) []BlobFixture {
	pool := make([]BlobFixture, count)
	for i := range count {
		pool[i] = g.NewBlob(size, mediaType)
	}
	return pool
}

// NewConfigBlob creates a minimal valid OCI image config JSON blob.
func (g *FixtureGen) NewConfigBlob(label string) BlobFixture {
	data := fmt.Appendf(nil, `{"architecture":"amd64","os":"linux","config":{"Labels":{"ocibench":"%s"}}}`, label)
	return blobFromBytes(data, oci.MediaTypeImageConfig)
}

// NewManifest builds a valid OCI image manifest JSON referencing config and layers.
func NewManifest(config BlobFixture, layers ...BlobFixture) ([]byte, oci.Descriptor, error) {
	layerDescs := make([]oci.Descriptor, len(layers))
	for i, l := range layers {
		layerDescs[i] = l.Desc
	}
	m := oci.IndexOrManifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeImageManifest,
		Config:        &config.Desc,
		Layers:        layerDescs,
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, oci.Descriptor{}, err
	}
	return data, blobFromBytes(data, oci.MediaTypeImageManifest).Desc, nil
}

// NewTaggedManifest builds a unique OCI image manifest JSON by embedding a
// deterministic annotation so each push produces a distinct manifest digest.
func NewTaggedManifest(config BlobFixture, layer BlobFixture, tag string) ([]byte, oci.Descriptor, error) {
	m := oci.IndexOrManifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeImageManifest,
		Config:        &config.Desc,
		Layers:        []oci.Descriptor{layer.Desc},
		Annotations: map[string]string{
			"org.ohseeeye.ocibench.tag": tag,
		},
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, oci.Descriptor{}, err
	}
	return data, blobFromBytes(data, oci.MediaTypeImageManifest).Desc, nil
}

// NewReferrerManifest builds an OCI 1.1 referrer manifest JSON pointing to subject.
func NewReferrerManifest(subject oci.Descriptor, config BlobFixture, layer BlobFixture, artifactType, id string) ([]byte, oci.Descriptor, error) {
	m := oci.IndexOrManifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeImageManifest,
		ArtifactType:  artifactType,
		Config:        &config.Desc,
		Layers:        []oci.Descriptor{layer.Desc},
		Subject:       &subject,
		Annotations: map[string]string{
			"org.ohseeeye.ocibench.referrer": id,
		},
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, oci.Descriptor{}, err
	}
	return data, blobFromBytes(data, oci.MediaTypeImageManifest).Desc, nil
}

func blobFromBytes(data []byte, mediaType string) BlobFixture {
	sum := sha256.Sum256(data)
	d := ocidigest.Digest("sha256:" + hex.EncodeToString(sum[:]))
	return BlobFixture{
		Data: data,
		Desc: oci.Descriptor{
			MediaType: mediaType,
			Digest:    d,
			Size:      int64(len(data)),
		},
	}
}
