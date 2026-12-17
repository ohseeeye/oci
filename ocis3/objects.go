package ocis3

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"

	"github.com/ohseeeye/oci"
	pail "github.com/ohseeeye/pail-go"
)

type objectClient interface {
	Stat(ctx context.Context, key string) (pail.ObjectInfo, error)
	Get(ctx context.Context, key string, opts *pail.GetOptions) (pail.ObjectReader, error)
	GetRange(ctx context.Context, key string, offset0, offset1 int64, opts *pail.GetOptions) (pail.ObjectReader, error)
	PutBytes(ctx context.Context, key string, data []byte, opts *pail.PutOptions) (pail.ObjectInfo, error)
	OpenWriter(ctx context.Context, key string, opts *pail.WriterOptions) (pail.ObjectWriter, error)
	Compose(ctx context.Context, dstKey string, sources []pail.ComposeSource, opts *pail.ComposeOptions) (pail.ObjectInfo, error)
	Delete(ctx context.Context, key string) error
	DeleteMany(ctx context.Context, keys []string, opts *pail.DeleteOptions) ([]pail.DeleteError, error)
	List(ctx context.Context, opts *pail.ListOptions) iter.Seq2[pail.ListEntry, error]
	PresignGet(ctx context.Context, key string, expires time.Duration, opts *pail.PresignOptions) (string, error)
}

var _ objectClient = (*pail.Bucket)(nil)

// Operations use in-memory byte slices so pail can sign and retry requests.
func (r *Registry) put(ctx context.Context, key string, data []byte, mediaType, etag string, absent bool) (string, error) {
	opts := &pail.PutOptions{ContentType: mediaType}
	if absent {
		opts.IfNoneMatch = "*"
	} else if etag != "" {
		opts.IfMatch = etag
	}
	info, err := r.bucket.PutBytes(ctx, key, data, opts)
	if err != nil {
		return "", err
	}
	return info.ETag, nil
}

func (r *Registry) putJSON(ctx context.Context, key string, value any, etag string, absent bool) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return r.put(ctx, key, data, "application/json", etag, absent)
}

const maxRecordSize = 16 * 1024 * 1024

func (r *Registry) getJSON(ctx context.Context, key string, value any) (string, error) {
	reader, err := r.bucket.Get(ctx, key, nil)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxRecordSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxRecordSize {
		return "", fmt.Errorf("object record exceeds size limit")
	}
	if err := json.Unmarshal(data, value); err != nil {
		return "", fmt.Errorf("invalid object record: %w", err)
	}
	etag := reader.Info().ETag
	if etag == "" {
		return "", fmt.Errorf("object store did not return an ETag")
	}
	return etag, nil
}

func (r *Registry) head(ctx context.Context, key string) (pail.ObjectInfo, error) {
	return r.bucket.Stat(ctx, key)
}

func (r *Registry) remove(ctx context.Context, key string) error {
	return r.bucket.Delete(ctx, key)
}

func (r *Registry) list(ctx context.Context, prefix, after string, visit func(string) (bool, error)) error {
	opts := &pail.ListOptions{Prefix: prefix, StartAfter: after}
	for entry, err := range r.bucket.List(ctx, opts) {
		if err != nil {
			return err
		}
		if entry.IsPrefix {
			continue
		}
		if !strings.HasPrefix(entry.Key, prefix) {
			return fmt.Errorf("object store returned a key outside the requested prefix")
		}
		more, err := visit(entry.Key)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

type blobReader struct {
	io.ReadCloser
	desc oci.Descriptor
}

func (r *blobReader) Descriptor() oci.Descriptor { return r.desc }
