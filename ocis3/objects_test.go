package ocis3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pail "github.com/ohseeeye/pail-go"
)

// memoryObjects models conditional object operations for failure/concurrency
// tests. Integration tests exercise the same paths through a real S3 server.
type memoryObjects struct {
	mu               sync.Mutex
	objects          map[string]storedObject
	failKey          string
	failSuffix       string
	failAfter        bool
	failPrecondition bool
	chunkGETs        int
	referrerGETs     int
	catalogStats     int
	writerOpens      int
	composeCalls     int
	presignErr       error
}

var _ objectClient = (*memoryObjects)(nil)

type storedObject struct {
	data            []byte
	mediaType, etag string
}

func newRegistry(t *testing.T) *Registry {
	t.Helper()
	return &Registry{
		prefix:   "v1/",
		partSize: pail.MinPartSize,
		bucket:   &memoryObjects{objects: map[string]storedObject{}},
	}
}

func apiError(status int, code string) error {
	return &pail.Error{StatusCode: status, Code: code, Message: code}
}

func objectETag(data []byte) string { return fmt.Sprintf(`"%x"`, sha256.Sum256(data)) }

type memoryObjectReader struct {
	io.ReadCloser
	info pail.ObjectInfo
}

func (r *memoryObjectReader) Info() pail.ObjectInfo { return r.info }

type contextBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *contextBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func (m *memoryObjects) PutBytes(ctx context.Context, key string, data []byte, opts *pail.PutOptions) (pail.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return pail.ObjectInfo{}, err
	}
	data = slices.Clone(data)
	m.mu.Lock()
	defer m.mu.Unlock()
	old, exists := m.objects[key]
	if opts != nil {
		if opts.IfNoneMatch != "" && exists || opts.IfMatch != "" && (!exists || old.etag != opts.IfMatch) {
			return pail.ObjectInfo{}, apiError(http.StatusPreconditionFailed, "PreconditionFailed")
		}
	}
	fail := key == m.failKey || m.failSuffix != "" && strings.HasSuffix(key, m.failSuffix)
	if fail {
		m.failKey = ""
		m.failSuffix = ""
		if !m.failAfter {
			return pail.ObjectInfo{}, fmt.Errorf("injected PUT failure")
		}
	}
	mediaType := ""
	if opts != nil {
		mediaType = opts.ContentType
	}
	etag := objectETag(data)
	m.objects[key] = storedObject{data: data, etag: etag, mediaType: mediaType}
	if fail {
		if m.failPrecondition {
			return pail.ObjectInfo{}, apiError(http.StatusPreconditionFailed, "PreconditionFailed")
		}
		return pail.ObjectInfo{}, fmt.Errorf("injected lost response")
	}
	return pail.ObjectInfo{Key: key, Size: int64(len(data)), ETag: etag, ContentType: mediaType}, nil
}

func (m *memoryObjects) Get(ctx context.Context, key string, opts *pail.GetOptions) (pail.ObjectReader, error) {
	return m.GetRange(ctx, key, 0, -1, opts)
}

func (m *memoryObjects) GetRange(ctx context.Context, key string, offset0, offset1 int64, opts *pail.GetOptions) (pail.ObjectReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	obj, ok := m.objects[key]
	if strings.Contains(key, "/chunks/") {
		m.chunkGETs++
	}
	if strings.Contains(key, "/_referrers/") {
		m.referrerGETs++
	}
	m.mu.Unlock()
	if !ok {
		return nil, apiError(http.StatusNotFound, "NoSuchKey")
	}
	if opts != nil && opts.IfMatch != "" && obj.etag != opts.IfMatch {
		return nil, apiError(http.StatusPreconditionFailed, "PreconditionFailed")
	}
	fullSize := int64(len(obj.data))
	if offset0 < 0 || (offset1 >= 0 && offset1 < offset0) || offset0 > fullSize {
		return nil, apiError(http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
	}
	end := fullSize
	if offset1 >= 0 && offset1 < end {
		end = offset1
	}
	slice := obj.data[offset0:end]
	return &memoryObjectReader{
		ReadCloser: &contextBody{ReadCloser: io.NopCloser(bytes.NewReader(slice)), ctx: ctx},
		info:       pail.ObjectInfo{Key: key, Size: fullSize, ETag: obj.etag, ContentType: obj.mediaType},
	}, nil
}

func (m *memoryObjects) Stat(ctx context.Context, key string) (pail.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return pail.ObjectInfo{}, err
	}
	m.mu.Lock()
	if strings.Contains(key, "/catalog/") || strings.HasPrefix(key, "v1/catalog/") {
		m.catalogStats++
	}
	obj, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return pail.ObjectInfo{}, apiError(http.StatusNotFound, "NotFound")
	}
	return pail.ObjectInfo{Key: key, Size: int64(len(obj.data)), ETag: obj.etag, ContentType: obj.mediaType}, nil
}

func (m *memoryObjects) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memoryObjects) DeleteMany(ctx context.Context, keys []string, _ *pail.DeleteOptions) ([]pail.DeleteError, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		delete(m.objects, key)
	}
	return nil, nil
}

func (m *memoryObjects) List(ctx context.Context, opts *pail.ListOptions) iter.Seq2[pail.ListEntry, error] {
	return func(yield func(pail.ListEntry, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(pail.ListEntry{}, err)
			return
		}
		var prefix, after string
		var limit int
		if opts != nil {
			prefix = opts.Prefix
			after = opts.StartAfter
			limit = opts.Limit
		}
		yielded := 0
		for {
			if err := ctx.Err(); err != nil {
				yield(pail.ListEntry{}, err)
				return
			}
			m.mu.Lock()
			var keys []string
			for key := range m.objects {
				if strings.HasPrefix(key, prefix) && key > after {
					keys = append(keys, key)
				}
			}
			m.mu.Unlock()
			slices.Sort(keys)
			if len(keys) == 0 {
				return
			}
			// Page 2 keys at a time to exercise multi-page listing.
			page := keys[:min(2, len(keys))]
			for _, key := range page {
				if !yield(pail.ListEntry{ObjectInfo: pail.ObjectInfo{Key: key}}, nil) {
					return
				}
				yielded++
				if limit > 0 && yielded >= limit {
					return
				}
			}
			if len(keys) <= 2 {
				return
			}
			after = page[len(page)-1]
		}
	}
}

func (m *memoryObjects) PresignGet(ctx context.Context, key string, expires time.Duration, _ *pail.PresignOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.Lock()
	err := m.presignErr
	m.mu.Unlock()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("https://storage.example.test/test/%s?expires=%d", key, int(expires.Seconds())), nil
}

func (m *memoryObjects) Compose(ctx context.Context, dstKey string, sources []pail.ComposeSource, opts *pail.ComposeOptions) (pail.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return pail.ObjectInfo{}, err
	}
	if len(sources) == 0 {
		return pail.ObjectInfo{}, fmt.Errorf("compose requires at least one source")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.composeCalls++
	var combined []byte
	for _, src := range sources {
		obj, ok := m.objects[src.Key]
		if !ok {
			return pail.ObjectInfo{}, apiError(http.StatusNotFound, "NoSuchKey")
		}
		if src.IfMatch != "" && obj.etag != src.IfMatch {
			return pail.ObjectInfo{}, apiError(http.StatusPreconditionFailed, "PreconditionFailed")
		}
		combined = append(combined, obj.data...)
	}
	old, exists := m.objects[dstKey]
	if opts != nil {
		if opts.IfNoneMatch != "" && exists || opts.IfMatch != "" && (!exists || old.etag != opts.IfMatch) {
			return pail.ObjectInfo{}, apiError(http.StatusPreconditionFailed, "PreconditionFailed")
		}
	}
	mediaType := ""
	if opts != nil {
		mediaType = opts.ContentType
	}
	etag := objectETag(combined)
	m.objects[dstKey] = storedObject{data: combined, etag: etag, mediaType: mediaType}
	return pail.ObjectInfo{Key: dstKey, Size: int64(len(combined)), ETag: etag, ContentType: mediaType}, nil
}

func (m *memoryObjects) OpenWriter(ctx context.Context, key string, opts *pail.WriterOptions) (pail.ObjectWriter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.writerOpens++
	m.mu.Unlock()
	var o pail.WriterOptions
	if opts != nil {
		o = *opts
	}
	if o.PartSize <= 0 {
		o.PartSize = pail.DefaultPartSize
	}
	return &memoryObjectWriter{m: m, ctx: ctx, key: key, opts: o}, nil
}

type memoryObjectWriter struct {
	m         *memoryObjects
	ctx       context.Context
	key       string
	opts      pail.WriterOptions
	id        string
	buf       bytes.Buffer
	closed    bool
	committed bool
	canceled  bool
}

func (w *memoryObjectWriter) Write(p []byte) (int, error) {
	if w.committed || w.canceled || w.closed {
		return 0, fmt.Errorf("write to closed ObjectWriter")
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.buf.Write(p)
}

func (w *memoryObjectWriter) Close() error {
	w.closed = true
	return nil
}

func (w *memoryObjectWriter) Size() int64    { return int64(w.buf.Len()) }
func (w *memoryObjectWriter) ChunkSize() int { return w.opts.PartSize }
func (w *memoryObjectWriter) ID() string {
	if w.id == "" {
		w.id = newID()
	}
	return w.id
}

func (w *memoryObjectWriter) Commit() (pail.ObjectInfo, error) {
	if w.committed || w.canceled || w.closed {
		return pail.ObjectInfo{}, fmt.Errorf("ObjectWriter cannot be committed")
	}
	info, err := w.m.PutBytes(w.ctx, w.key, w.buf.Bytes(), &pail.PutOptions{
		ContentType: w.opts.ContentType,
		Metadata:    w.opts.Metadata,
		IfMatch:     w.opts.IfMatch,
		IfNoneMatch: w.opts.IfNoneMatch,
	})
	if err != nil {
		return pail.ObjectInfo{}, err
	}
	w.committed = true
	return info, nil
}

func (w *memoryObjectWriter) Cancel() error {
	if w.committed || w.canceled {
		return nil
	}
	w.canceled = true
	w.buf.Reset()
	return nil
}
