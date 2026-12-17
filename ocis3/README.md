# ocis3

An experimental `oci.Registry` backed entirely by S3 objects using
[`github.com/ohseeeye/pail-go`](https://github.com/ohseeeye/pail-go), including
`oci.TagHistory`. No metadata database, local staging files, or aggregate index
file is required. This is a separate Go module so the root `oci` module remains
standard-library-only at runtime.

## Usage

Create the bucket first. Supply a `*pail.Bucket` configured with your endpoint,
credentials, addressing style, and retry behavior:

```go
client, err := pail.New(&pail.Options{
    Endpoint: "https://s3.us-east-1.amazonaws.com",
    Auth:     auth.NewSigV4(auth.DefaultAWS("us-east-1"), "us-east-1", nil),
})
if err != nil {
    return err
}
backend, err := ocis3.New(client.Bucket("registry"), &ocis3.Options{
    Prefix: "oci",
})
if err != nil {
    return err
}
handler, err := ociserver.New(backend, nil)
```

The imports in this example are `github.com/ohseeeye/pail-go`,
`github.com/ohseeeye/pail-go/auth`, `github.com/ohseeeye/oci/ocis3`, and
`github.com/ohseeeye/oci/ociserver`. Because `pail-go` is standard-library-only,
`ocis3` brings no third-party runtime dependencies beyond `pail-go` itself.

The client and bucket belong to the caller. The backend needs GET, HEAD, PUT,
DELETE, LIST, multipart creation/upload/completion/abort, and permission to use
conditional writes. The object store must support `If-Match` and `If-None-Match`
on PUT, `If-Match` on GET, `If-None-Match` on multipart completion, range reads, and strongly
consistent reads/listing. Integration tests use MinIO; AWS S3 has not been tested
by this prototype.

## Object layout

Keys below the configured prefix are versioned with `v1/`. Repository names can
contain slashes; reserved components begin with `_`, which is not a valid start
of a repository name component.

```text
v1/catalog/<repo>                                      repository marker
v1/blobs/<algorithm>/<digest>                          shared content
v1/repositories/<repo>/_blobs/<algorithm>/<digest>      membership marker
v1/repositories/<repo>/_manifests/<algorithm>/<digest>  manifest bytes
v1/repositories/<repo>/_tags/<tag>                      current event pointer
v1/repositories/<repo>/_tag_history/<tag>/<event-id>     immutable history event
v1/repositories/<repo>/_referrers/<subject-algorithm>/<subject-digest>/<sha256(artifactType)>/<algorithm>/<digest>
v1/repositories/<repo>/_uploads/<session>/session       committed offset/chunks
v1/repositories/<repo>/_uploads/<session>/chunks/<id>   immutable upload chunk
```

Manifest media types are stored as object `Content-Type`. Referrer objects hold
individual descriptors with artifact types and annotations, bucketed under the
hex-encoded SHA-256 of their `artifactType` (or `sha256("")` when empty) so
`?artifactType=` queries list only matching referrers while unfiltered queries
list the full subject prefix. Listings use S3 prefixes and continuation tokens.
Mounts add a membership marker without copying content.

## Tag history and concurrent writers

Each history event contains its descriptor, event type, timestamp, and previous
event ID. A writer first creates the immutable event, then conditionally updates
the tag pointer using its previous ETag (or creates it with `If-None-Match: *`).
That pointer change commits both the assignment and history event. Conflicting
writers retry from the new pointer. History follows only reachable events, so
an unsuccessful writer's orphan event never appears in results.

Tag deletion publishes a tombstone and retains history. Manifest deletion also
records deletion events for its current tags. Timestamps strictly increase along
each chain, and history supports exclusive before/since bounds, digest filters,
and limits. An iterator takes a snapshot of the head pointer when iteration
starts, so later writes do not change its chain.

Conditional manifest pushes accept `PushManifestParameters.IfMatch` for exactly
one tag (a single quoted digest). `PushManifest` pre-checks the tag before
creating the repository or manifest, and enforces the condition atomically via
S3 ETag CAS when updating `_tags/<tag>`; a mismatch returns
`oci.ErrManifestInvalid`.

Set `Options.AllowSparseManifests` to accept manifests before their child
content is present and allow deleting referenced blobs or manifests
independently (for example, when using `ocis3` as a read-through cache backend).
Manifest structure, descriptors, and digests are still validated.

Set `Options.RedirectTTL` to a positive duration to enable presigned S3 GET
redirects for blob downloads through `Registry.Redirect` (which satisfies
`ociserver.Redirecter`). Redirects are disabled by default (`0`), and fall back
to proxying if the configured `pail` authorizer does not support presigning.
Only enable redirects when OCI clients can reach the S3 endpoint directly.

## Uploads

Direct pushes stream through `pail.ObjectWriter`, using a single `PutObject`
for small blobs (up to `Options.PartSize`) and multipart uploads for larger
blobs; only verified size and digest allow completion and repository membership
publication. Transfer memory is bounded by `Options.PartSize` (default 8 MiB,
configurable from 5 to 64 MiB), with optional parallel part uploads via
`Options.Concurrency`. The maximum direct blob size is 10,000 configured parts.

Resumable writes publish immutable chunk objects and hash their bytes with
`ocidigest` for both SHA-256 and SHA-512. Each conditional session update commits
the chunk list, byte offset, and serialized digest state together. Failed writes
discard their advanced local hash state. A stale writer cannot overwrite another
writer's offset or digest state. Closing leaves the session resumable, including
across registry instances. Resume restores the persisted hash state and checks
that its offsets match the session and chunk records.

Commit verifies the requested SHA-256 or SHA-512 digest from that state before
freezing the session. A mismatch leaves an active session writable. For
single-chunk uploads or multi-chunk uploads whose non-final chunks are
equal-sized and at least 5 MiB (the common path when streaming through
`io.Copy` / `ReadFrom`), assembly composes the final blob server-side via
`pail.Bucket.Compose` (`CopyObject` or parallel `UploadPartCopy`) with
`X-Amz-Copy-Source-If-Match` checking each chunk's saved ETag—avoiding any
download/re-upload through the registry. Multi-chunk uploads with smaller or
uneven non-final chunks fall back to streaming assembly with conditional chunk
GETs and byte-count verification. Commit then marks the session complete and
cleans up staged chunks via `DeleteMany`. It can be retried with the same digest
after a storage failure. A committing session cannot be canceled because content
publication may already be underway. Completed/canceled session tombstones
remain to reject stale writers. Sessions permit up to 10,000 chunks.

Digest state is mandatory for these new sessions; missing, inconsistent, or
unsupported state is rejected rather than reconstructed from chunks. Serialized
state is intended for the same library version and algorithm implementation, as
documented by `ocidigest`.

## Prototype limits

- S3 has no transaction across keys. Manifest bytes, referrer entries, and each
  tag commit separately. A failed push can leave a visible untagged manifest or
  a partial set of tag assignments; retrying the operation completes the work.
  For concurrent `IfMatch` races where two writers observe the same initial tag
  and push different manifests, only one writer updates the tag and history,
  while the losing writer's immutable manifest object may remain untagged.
- Deletion protects referenced content by scanning repository manifests. This
  can be expensive and is not atomic with concurrent pushes. Serialize
  destructive maintenance with writers when reference safety is required.
- Concurrent updates to one tag are safe. Multi-tag updates, concurrent deletion
  and repush of the same manifest, and multiple simultaneous upload commits do
  not provide transactional guarantees.
- Blob deletion removes repository membership, retaining shared content. There
  is no garbage collector yet for unreferenced blobs, orphan history events,
  failed-write chunks, abandoned uploads, or session tombstones. Lifecycle rules
  must not expire reachable history or live upload chunks independently.
- A transport failure with an inconclusive readback may still have committed.
  Resume uploads to discover the durable offset; inspect tag state/history
  before retrying a tag write when avoiding duplicate assignment events matters.
- Repository markers persist after the last object is deleted. Listing tags,
  listing referrers, and traversing long tag histories issue per-entry S3 object
  requests; while this works cleanly for smaller registries without external
  infrastructure, larger registries with high tag or referrer counts should use
  a dedicated metadata store.

## Testing

```sh
go test -race ./...
go test -tags=integration -count=1 -v ./...
```

Integration tests start isolated containers using `chainguard/minio` pinned to
its image digest and create a temporary bucket. Docker must be running. The
conformance harness uses the same pinned upstream runner as the other backends.
Run `task conformance:ocis3` from the repository root to retain reports under
`results/ocis3/`.

Release tags use `ocis3/vX.Y.Z` and are created only when a push to `main`
changes this directory. The local `replace github.com/ohseeeye/oci => ..`
directive keeps development and tests aligned with the root checkout.
