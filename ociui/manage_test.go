package ociui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/ocimem"
	"github.com/ohseeeye/oci/ocimiddleware"
	"github.com/ohseeeye/oci/pkg/ocidigest"
)

func seedManageRegistry(t *testing.T) (*ocimem.Registry, oci.Descriptor) {
	t.Helper()
	ctx := context.Background()
	reg := ocimem.New()

	cfgBytes := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	cfgDesc := oci.Descriptor{
		MediaType: oci.MediaTypeImageConfig,
		Digest:    ocidigest.FromBytes(cfgBytes),
		Size:      int64(len(cfgBytes)),
	}
	if _, err := reg.PushBlob(ctx, "team/widget", cfgDesc, bytes.NewReader(cfgBytes)); err != nil {
		t.Fatalf("push config: %v", err)
	}

	manifest := oci.IndexOrManifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeImageManifest,
		Config:        &cfgDesc,
		Layers:        []oci.Descriptor{},
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	desc, err := reg.PushManifest(ctx, "team/widget", mb, oci.MediaTypeImageManifest, &oci.PushManifestParameters{
		Tags: []string{"v1", "v2", "latest"},
	})
	if err != nil {
		t.Fatalf("push manifest: %v", err)
	}
	return reg, desc.Descriptor
}

func postForm(h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "ociui-manage-test")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func getPage(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("User-Agent", "ociui-manage-test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func listRepoTags(t *testing.T, reg oci.Registry, repo string) []string {
	t.Helper()
	tags, err := oci.All(reg.Tags(context.Background(), repo, nil))
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	slices.Sort(tags)
	return tags
}

func TestManageDisabledByDefault(t *testing.T) {
	reg, desc := seedManageRegistry(t)
	h := New(reg)

	tagResp := getPage(h, "/team/widget:v1")
	if tagResp.Code != http.StatusOK {
		t.Fatalf("GET tag status = %d", tagResp.Code)
	}
	if strings.Contains(tagResp.Body.String(), "/_manage/") {
		t.Fatalf("read-only UI unexpectedly rendered manage forms")
	}

	repoResp := getPage(h, "/team/widget/tags/list")
	if repoResp.Code != http.StatusOK {
		t.Fatalf("GET repo status = %d", repoResp.Code)
	}
	if strings.Contains(repoResp.Body.String(), "/_manage/") {
		t.Fatalf("read-only repo page unexpectedly rendered manage forms")
	}

	delResp := postForm(h, "/_manage/delete-tag", url.Values{
		"repo": {"team/widget"},
		"tag":  {"v1"},
	})
	if delResp.Code == http.StatusSeeOther {
		t.Fatalf("POST /_manage/delete-tag succeeded while AllowManage=false")
	}
	if _, err := reg.ResolveTag(context.Background(), "team/widget", "v1"); err != nil {
		t.Fatalf("tag v1 was modified while AllowManage=false: %v", err)
	}
	if _, err := reg.ResolveManifest(context.Background(), "team/widget", desc.Digest); err != nil {
		t.Fatalf("manifest was modified while AllowManage=false: %v", err)
	}
}

func TestManageConfirmAndDeleteTag(t *testing.T) {
	reg, desc := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{AllowManage: true})

	// Tag page renders manage panel.
	tagResp := getPage(h, "/team/widget:v1")
	if tagResp.Code != http.StatusOK {
		t.Fatalf("GET tag status = %d", tagResp.Code)
	}
	body := tagResp.Body.String()
	for _, want := range []string{"/_manage/retag", "/_manage/confirm", "Delete tag v1", "Delete manifest"} {
		if !strings.Contains(body, want) {
			t.Errorf("tag page missing %q", want)
		}
	}

	// Step 1: confirm page.
	confirmResp := postForm(h, "/_manage/confirm", url.Values{
		"action":    {"delete-tag"},
		"repo":      {"team/widget"},
		"tag":       {"v1"},
		"return_to": {"/team/widget:v1"},
	})
	if confirmResp.Code != http.StatusOK {
		t.Fatalf("confirm status = %d, body = %s", confirmResp.Code, confirmResp.Body.String())
	}
	cbody := confirmResp.Body.String()
	for _, want := range []string{"Delete tag team/widget:v1?", "/_manage/delete-tag", `href="/team/widget:v1"`} {
		if !strings.Contains(cbody, want) {
			t.Errorf("confirm page missing %q", want)
		}
	}

	// Step 2: execute delete tag.
	delResp := postForm(h, "/_manage/delete-tag", url.Values{
		"repo": {"team/widget"},
		"tag":  {"v1"},
	})
	if delResp.Code != http.StatusSeeOther {
		t.Fatalf("delete-tag status = %d, body = %s", delResp.Code, delResp.Body.String())
	}
	loc := delResp.Header().Get("Location")
	if !strings.HasPrefix(loc, "/team/widget/tags/list?notice=") {
		t.Fatalf("unexpected redirect location %q", loc)
	}

	// Tag v1 is gone, others and digest remain.
	got := listRepoTags(t, reg, "team/widget")
	if !slices.Equal(got, []string{"latest", "v2"}) {
		t.Fatalf("tags after delete = %v, want [latest v2]", got)
	}
	if _, err := reg.ResolveManifest(context.Background(), "team/widget", desc.Digest); err != nil {
		t.Fatalf("manifest should remain addressable by digest: %v", err)
	}

	// Following the redirect renders the notice banner.
	afterResp := getPage(h, loc)
	if !strings.Contains(afterResp.Body.String(), "Deleted tag team/widget:v1") {
		t.Errorf("repo page after redirect missing notice banner")
	}
}

func TestManageBulkDeleteTags(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{AllowManage: true})

	repoResp := getPage(h, "/team/widget/tags/list")
	if !strings.Contains(repoResp.Body.String(), "Delete selected tags") {
		t.Fatalf("repo page missing bulk delete UI")
	}

	confirmResp := postForm(h, "/_manage/confirm", url.Values{
		"action": {"delete-tags"},
		"repo":   {"team/widget"},
		"tags":   {"v1", "v2"},
	})
	if confirmResp.Code != http.StatusOK {
		t.Fatalf("confirm bulk status = %d", confirmResp.Code)
	}
	if !strings.Contains(confirmResp.Body.String(), "Delete 2 tag(s) in team/widget?") {
		t.Errorf("confirm bulk body unexpected: %s", confirmResp.Body.String())
	}

	delResp := postForm(h, "/_manage/delete-tags", url.Values{
		"repo": {"team/widget"},
		"tags": {"v1", "v2"},
	})
	if delResp.Code != http.StatusSeeOther {
		t.Fatalf("delete-tags status = %d, body = %s", delResp.Code, delResp.Body.String())
	}
	got := listRepoTags(t, reg, "team/widget")
	if !slices.Equal(got, []string{"latest"}) {
		t.Fatalf("tags after bulk delete = %v, want [latest]", got)
	}
}

func TestManageDeleteManifest(t *testing.T) {
	reg, desc := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{AllowManage: true})

	confirmResp := postForm(h, "/_manage/confirm", url.Values{
		"action":    {"delete-manifest"},
		"repo":      {"team/widget"},
		"digest":    {desc.Digest.String()},
		"return_to": {"https://evil.example/phish"},
	})
	if confirmResp.Code != http.StatusOK {
		t.Fatalf("confirm manifest status = %d", confirmResp.Code)
	}
	// Open redirect attempt must fall back to local repo URL.
	if strings.Contains(confirmResp.Body.String(), "evil.example") {
		t.Fatalf("confirm page leaked external return_to URL")
	}
	if !strings.Contains(confirmResp.Body.String(), `href="/team/widget/tags/list"`) {
		t.Errorf("confirm page did not fall back to local repo URL")
	}

	delResp := postForm(h, "/_manage/delete-manifest", url.Values{
		"repo":   {"team/widget"},
		"digest": {desc.Digest.String()},
	})
	if delResp.Code != http.StatusSeeOther {
		t.Fatalf("delete-manifest status = %d, body = %s", delResp.Code, delResp.Body.String())
	}
	if _, err := reg.ResolveManifest(context.Background(), "team/widget", desc.Digest); err == nil {
		t.Fatalf("expected manifest to be deleted")
	}
}

func TestManageRetagAndRename(t *testing.T) {
	reg, desc := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{AllowManage: true})

	// Retag (keep old tag).
	retagResp := postForm(h, "/_manage/retag", url.Values{
		"repo":       {"team/widget"},
		"source_tag": {"v1"},
		"digest":     {desc.Digest.String()},
		"new_tag":    {"v1-copy"},
	})
	if retagResp.Code != http.StatusSeeOther {
		t.Fatalf("retag status = %d, body = %s", retagResp.Code, retagResp.Body.String())
	}
	if loc := retagResp.Header().Get("Location"); !strings.HasPrefix(loc, "/team/widget:v1-copy?notice=") {
		t.Fatalf("unexpected retag redirect %q", loc)
	}
	gotDesc, err := reg.ResolveTag(context.Background(), "team/widget", "v1-copy")
	if err != nil {
		t.Fatalf("resolve new tag: %v", err)
	}
	if gotDesc.Digest != desc.Digest {
		t.Fatalf("new tag digest = %s, want %s", gotDesc.Digest, desc.Digest)
	}
	if _, err := reg.ResolveTag(context.Background(), "team/widget", "v1"); err != nil {
		t.Fatalf("old tag v1 should still exist after retag: %v", err)
	}

	// Rename (retag + delete_old=1).
	renameResp := postForm(h, "/_manage/retag", url.Values{
		"repo":       {"team/widget"},
		"source_tag": {"v1-copy"},
		"digest":     {desc.Digest.String()},
		"new_tag":    {"v1-renamed"},
		"delete_old": {"1"},
	})
	if renameResp.Code != http.StatusSeeOther {
		t.Fatalf("rename status = %d, body = %s", renameResp.Code, renameResp.Body.String())
	}
	if _, err := reg.ResolveTag(context.Background(), "team/widget", "v1-renamed"); err != nil {
		t.Fatalf("renamed tag missing: %v", err)
	}
	if _, err := reg.ResolveTag(context.Background(), "team/widget", "v1-copy"); err == nil {
		t.Fatalf("old tag v1-copy should have been deleted by rename")
	}
}

func TestManageCSRFRejected(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	h := NewWithOptions(reg, &Options{AllowManage: true})

	form := url.Values{"repo": {"team/widget"}, "tag": {"v1"}}
	req := httptest.NewRequest(http.MethodPost, "/_manage/delete-tag", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "ociui-manage-test")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST status = %d, want 403", rec.Code)
	}
	if _, err := reg.ResolveTag(context.Background(), "team/widget", "v1"); err != nil {
		t.Fatalf("tag v1 was deleted despite CSRF block: %v", err)
	}
}

func TestManageReadOnlyBackendError(t *testing.T) {
	reg, _ := seedManageRegistry(t)
	h := NewWithOptions(ocimiddleware.ReadOnly(reg), &Options{AllowManage: true})

	delResp := postForm(h, "/_manage/delete-tag", url.Values{
		"repo": {"team/widget"},
		"tag":  {"v1"},
	})
	if delResp.Code == http.StatusSeeOther {
		t.Fatalf("expected error on read-only backend, got redirect")
	}
	if !strings.Contains(delResp.Body.String(), "failed:") {
		t.Errorf("expected rendered error message, got %q", delResp.Body.String())
	}
}
