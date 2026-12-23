# ocimiddleware

Registry wrappers for access control, restricted views, repository routing,
read-through caching, and operation logging. Wrappers compose through `oci.Registry`.

## Cache

`ocimiddleware.Cache` wraps an upstream `oci.Registry` with another registry
as a read-through cache. It is part of the core module and adds no runtime dependencies.

```go
cache := ocimem.NewWithConfig(&ocimem.Config{AllowSparseManifests: true})
registry, err := ocimiddleware.Cache(upstream, cache, &ocimiddleware.CacheOptions{
    CacheTags: false, // default: resolve every tag upstream
    FallbackTagsOnError: true, // optional: use the last saved tag on network failure
})
if err != nil {
    return err
}
handler, err := ociserver.New(registry, nil)
```

Import `github.com/ohseeeye/oci/ocimiddleware`, `ocimem`, and `ociserver` for this
example. `upstream` can be any registry, including an `ociclient` connected to
a remote server. The caller owns and closes both backends.

### Reads

- Manifests and blobs are cached by repository and digest. The cache must accept
  parents before their children; enable `AllowSparseManifests` on `ocimem`,
  `ocilayout`, or `ocisqlite`.
- Tags are resolved upstream by default, then their content is read by digest.
  `CacheOptions.TagTTL` caches resolved tag assignments in memory for up to the
  configured duration before revalidating upstream (and shares one revalidation
  across concurrent expired requests). `CacheOptions.CacheTags` enables cached
  tag lookups without an in-memory TTL when `TagTTL` is zero — in that mode,
  expiration belongs to the cache backend and tags remain cached until changed
  or invalidated through this wrapper, or evicted from the cache.
- `FallbackTagsOnError` remembers successful tag lookups while still resolving
  upstream first when `CacheTags` is false and `TagTTL` is zero (or once a
  `TagTTL` entry expires). Connection failures, DNS failures, transport
  timeouts, unexpected connection EOFs, and `ErrNoPeers` can use the saved
  assignment. HTTP errors (including 404, 401, 403, and 5xx), certificate
  verification failures, and caller cancellation or deadline expiry do not
  trigger fallback. An upstream not-found response invalidates the saved tag so
  a later outage cannot revive it. This option defaults to false and can serve
  stale tags with no age limit; backend expiration or eviction removes them. It
  does not provide offline listings or content that has never been cached.
- A cached tag lookup miss fetches the manifest to assign the tag because
  `oci.Registry` has no tag-only write. Digest-only HEAD misses forward upstream
  without fetching bodies.
- Tag and repository listings, referrers, and tag history always go upstream.
- Blobs stream to the caller and a temporary file, then populate the cache only
  after EOF verifies their size and digest. Callers must consume or close readers;
  interrupted downloads are discarded. `CacheOptions.TempDir` selects the temporary
  directory. Manifests are buffered and verified before returning them.
- Concurrent misses for the same repository and digest share one fill. A waiting
  request can cancel independently. Partial range misses forward upstream without
  populating; a full cached blob serves range requests locally.
- If the cache backend implements `ociserver.Redirecter`, cached blob downloads
  delegate redirect generation to the cache backend. Cache misses and invalidated
  entries return `false` so downloads stream from upstream and populate the cache.

Only not-found cache errors trigger an upstream read. Other cache read errors propagate.
Population and invalidation are best effort: `CacheOptions.OnError` reports failures
without failing a successful upstream operation. It also reports upstream network
errors recovered by tag fallback. If no usable saved tag exists, the original
upstream error is returned. There are no background retries
or automatic capacity limits; eviction is the cache backend's responsibility.

### Writes and scope

Writes, upload sessions, and mounts go upstream. Manifest pushes and deletes
invalidate affected cached entries. In-progress fills cannot republish entries
invalidated through the same wrapper. `IfMatch` conditions are evaluated by the
upstream; conditional pushes also perform an authoritative tag lookup for HTTP
ETag discovery.

Invalidation coordination is local to this wrapper instance. Changes made
upstream outside it, or through another instance, do not invalidate its cached
tags; backend expiration or explicit eviction must handle those changes.

Dedicate the cache to one upstream and authorization domain. Apply access-control
middleware outside `Cache` so permissions are checked on cache hits as well.
This package does not add authentication to an upstream client.

## Pool

`ocimiddleware.Pool` distributes operations across a dynamic set of equivalent
upstream `oci.Registry` peers (for example, multiple stateless primary registry
instances sharing object storage) using round-robin selection:

```go
pool, err := ocimiddleware.Pool(peerProvider, &ocimiddleware.PoolOptions{
    OnFailover: func(err error) {
        slog.Warn("upstream peer failed over", "error", err)
    },
})
if err != nil {
    return err
}
cached, err := ocimiddleware.Cache(pool, regionalCache, &ocimiddleware.CacheOptions{
    TagTTL:              30 * time.Second,
    FallbackTagsOnError: true,
})
```

- **Failover**: Read, resolve, list, tag-history, and redirect operations fail
  over across remaining peers on transport/network errors. Authoritative
  upstream responses (404, 401, 403, HTTP errors, TLS verification errors) and
  caller context cancellation return immediately without retrying other peers.
  Iterators only fail over if a network error happens before the first item is
  yielded.
- **Writes and deletes**: Delegated to a single selected peer without automatic
  retry to avoid duplicating non-idempotent mutations or partially consumed
  `io.Reader` streams.
- **Empty pool**: Returning no non-nil peers fails with `ErrNoPeers`, which
  `CacheOptions.FallbackTagsOnError` treats as an upstream connectivity failure.
- **Capabilities**: Preserves `oci.TagHistory` and `ociserver.Redirecter`.
