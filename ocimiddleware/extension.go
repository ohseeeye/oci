package ocimiddleware

import (
	"context"
	"iter"
	"net/http"

	"github.com/ohseeeye/oci"
)

// redirecter matches ociserver.Redirecter without importing ociserver.
type redirecter interface {
	Redirect(r *http.Request, desc oci.Descriptor, repo string) (bool, string, error)
}

func forwardTagHistory(ctx context.Context, r oci.Registry, repo, tag string, params *oci.TagHistoryParameters) iter.Seq2[oci.Descriptor, error] {
	history, ok := oci.As[oci.TagHistory](r)
	if !ok {
		return oci.ErrorSeq[oci.Descriptor](oci.ErrUnsupported)
	}
	return history.TagHistory(ctx, repo, tag, params)
}

func forwardRedirect(req *http.Request, r oci.Registry, desc oci.Descriptor, repo string) (bool, string, error) {
	rd, ok := oci.As[redirecter](r)
	if !ok {
		return false, "", nil
	}
	return rd.Redirect(req, desc, repo)
}
