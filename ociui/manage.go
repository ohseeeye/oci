package ociui

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ohseeeye/oci"
	"github.com/ohseeeye/oci/pkg/ocidigest"
	"github.com/ohseeeye/oci/pkg/ociref"
)

func (h *handler) forgetRepoTags(repo string) {
	h.Lock()
	delete(h.sawTags, repo)
	h.Unlock()
}

func renderNotice(w io.Writer, r *http.Request) {
	notice := strings.TrimSpace(r.URL.Query().Get("notice"))
	if notice == "" {
		return
	}
	fmt.Fprintf(w, `<p style="border:1px solid #999;padding:6px 10px;border-radius:4px;">%s</p>`+"\n", html.EscapeString(notice))
}

func renderManifestManage(w io.Writer, ref ociref.Reference, desc oci.Descriptor, returnTo string) {
	repoEsc := html.EscapeString(ref.Repository)
	digestEsc := html.EscapeString(desc.Digest.String())
	returnEsc := html.EscapeString(safeReturnPath(returnTo, repoURL(ref.Repository)))

	fmt.Fprintf(w, `<details style="margin:0.75em 0;border:1px solid #999;padding:6px 10px;border-radius:4px;">`+"\n")
	fmt.Fprintf(w, `<summary style="cursor:pointer;">Manage</summary>`+"\n")

	// Retag / Rename form.
	fmt.Fprintf(w, `<form action="/_manage/retag" method="POST" autocomplete="off" spellcheck="false" style="margin:0.5em 0;">`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="repo" value="%s"/>`+"\n", repoEsc)
	fmt.Fprintf(w, `<input type="hidden" name="digest" value="%s"/>`+"\n", digestEsc)
	if ref.Tag != "" {
		fmt.Fprintf(w, `<input type="hidden" name="source_tag" value="%s"/>`+"\n", html.EscapeString(ref.Tag))
	}
	fmt.Fprintf(w, `<label>New tag <input type="text" name="new_tag" placeholder="v2" required/></label> `)
	fmt.Fprintf(w, `<input type="submit" value="Retag"/>`+"\n")
	if ref.Tag != "" {
		fmt.Fprintf(w, `<br/><label><input type="checkbox" name="delete_old" value="1"/> Delete old tag (%s) after retagging (rename)</label>`+"\n", html.EscapeString(ref.Tag))
	}
	fmt.Fprintf(w, `</form>`+"\n")

	// Delete tag form (only when viewing a tag).
	if ref.Tag != "" {
		fmt.Fprintf(w, `<form action="/_manage/confirm" method="POST" style="display:inline-block;margin:0.5em 0.5em 0.5em 0;">`+"\n")
		fmt.Fprintf(w, `<input type="hidden" name="action" value="delete-tag"/>`+"\n")
		fmt.Fprintf(w, `<input type="hidden" name="repo" value="%s"/>`+"\n", repoEsc)
		fmt.Fprintf(w, `<input type="hidden" name="tag" value="%s"/>`+"\n", html.EscapeString(ref.Tag))
		fmt.Fprintf(w, `<input type="hidden" name="return_to" value="%s"/>`+"\n", returnEsc)
		fmt.Fprintf(w, `<input type="submit" value="Delete tag %s"/>`+"\n", html.EscapeString(ref.Tag))
		fmt.Fprintf(w, `</form>`+"\n")
	}

	// Delete manifest by digest form.
	fmt.Fprintf(w, `<form action="/_manage/confirm" method="POST" style="display:inline-block;margin:0.5em 0;">`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="action" value="delete-manifest"/>`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="repo" value="%s"/>`+"\n", repoEsc)
	fmt.Fprintf(w, `<input type="hidden" name="digest" value="%s"/>`+"\n", digestEsc)
	fmt.Fprintf(w, `<input type="hidden" name="return_to" value="%s"/>`+"\n", returnEsc)
	fmt.Fprintf(w, `<input type="submit" value="Delete manifest"/>`+"\n")
	fmt.Fprintf(w, `</form>`+"\n")

	fmt.Fprintf(w, `</details>`+"\n")
}

func renderRepoManage(w io.Writer, repo string, tags []string, returnTo string) {
	if len(tags) == 0 {
		return
	}
	repoEsc := html.EscapeString(repo)
	returnEsc := html.EscapeString(safeReturnPath(returnTo, repoURL(repo)))

	fmt.Fprintf(w, `<details style="margin:1em 0;border:1px solid #999;padding:6px 10px;border-radius:4px;">`+"\n")
	fmt.Fprintf(w, `<summary style="cursor:pointer;">Manage tags</summary>`+"\n")
	fmt.Fprintf(w, `<form action="/_manage/confirm" method="POST" style="margin:0.5em 0;">`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="action" value="delete-tags"/>`+"\n")
	fmt.Fprintf(w, `<input type="hidden" name="repo" value="%s"/>`+"\n", repoEsc)
	fmt.Fprintf(w, `<input type="hidden" name="return_to" value="%s"/>`+"\n", returnEsc)
	fmt.Fprintf(w, `<div style="margin:0.5em 0;">`+"\n")
	for _, tag := range tags {
		tagEsc := html.EscapeString(tag)
		fmt.Fprintf(w, `<label style="display:block;"><input type="checkbox" name="tags" value="%s"/> %s</label>`+"\n", tagEsc, tagEsc)
	}
	fmt.Fprintf(w, `</div>`+"\n")
	fmt.Fprintf(w, `<input type="submit" value="Delete selected tags"/>`+"\n")
	fmt.Fprintf(w, `</form>`+"\n")
	fmt.Fprintf(w, `</details>`+"\n")
}

func safeReturnPath(candidate, fallback string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || !strings.HasPrefix(candidate, "/") || strings.HasPrefix(candidate, "//") {
		return fallback
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return fallback
	}
	return u.RequestURI()
}

func validateTagName(repo, tag string) error {
	if tag == "" {
		return fmt.Errorf("tag is required")
	}
	ref, err := ociref.ParseRelative(repo + ":" + tag)
	if err != nil || ref.Repository != repo || ref.Tag != tag || ref.Digest != "" {
		return fmt.Errorf("invalid tag %q", tag)
	}
	return nil
}

func redirectWithNotice(w http.ResponseWriter, r *http.Request, target, notice string) {
	u, err := url.Parse(target)
	if err != nil {
		u = &url.URL{Path: "/"}
	}
	q := u.Query()
	q.Set("notice", notice)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (h *handler) handleManageConfirm(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return nil
	}
	action := r.PostForm.Get("action")
	repo := strings.TrimSpace(r.PostForm.Get("repo"))
	if !ociref.IsValidRepository(repo) {
		http.Error(w, "invalid repository", http.StatusBadRequest)
		return nil
	}
	cancelURL := safeReturnPath(r.PostForm.Get("return_to"), repoURL(repo))

	var title, summary, note, postAction string
	var hiddenFields [][2]string
	var items []string

	switch action {
	case "delete-tag":
		tag := strings.TrimSpace(r.PostForm.Get("tag"))
		if err := validateTagName(repo, tag); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil
		}
		title = "Confirm delete tag"
		summary = fmt.Sprintf("Delete tag %s:%s?", repo, tag)
		note = "Only the tag reference is removed; the underlying manifest remains addressable by digest."
		postAction = "/_manage/delete-tag"
		hiddenFields = [][2]string{{"repo", repo}, {"tag", tag}}

	case "delete-tags":
		rawTags := r.PostForm["tags"]
		seen := make(map[string]struct{}, len(rawTags))
		for _, t := range rawTags {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if err := validateTagName(repo, t); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return nil
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			items = append(items, t)
		}
		if len(items) == 0 {
			http.Error(w, "no tags selected", http.StatusBadRequest)
			return nil
		}
		slices.Sort(items)
		title = "Confirm delete tags"
		summary = fmt.Sprintf("Delete %d tag(s) in %s?", len(items), repo)
		note = "Only the selected tag references are removed; underlying manifests remain addressable by digest."
		postAction = "/_manage/delete-tags"
		hiddenFields = append(hiddenFields, [2]string{"repo", repo})
		for _, t := range items {
			hiddenFields = append(hiddenFields, [2]string{"tags", t})
		}

	case "delete-manifest":
		digestStr := strings.TrimSpace(r.PostForm.Get("digest"))
		d, err := ocidigest.Parse(digestStr)
		if err != nil {
			http.Error(w, "invalid digest", http.StatusBadRequest)
			return nil
		}
		title = "Confirm delete manifest"
		summary = fmt.Sprintf("Delete manifest %s@%s?", repo, d.String())
		note = "Any tags pointing to this manifest may also be removed. Deletion will fail if the manifest is still referenced by an index."
		postAction = "/_manage/delete-manifest"
		hiddenFields = [][2]string{{"repo", repo}, {"digest", d.String()}}

	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return nil
	}

	w.Header().Set("Cache-Control", "no-store")
	if err := headerTmpl.Execute(w, TitleData{title}); err != nil {
		return err
	}
	header := HeaderData{
		Repo:      repo,
		Reference: title,
	}
	if err := bodyTmpl.Execute(w, header); err != nil {
		return err
	}

	fmt.Fprintf(w, "<p><strong>%s</strong></p>\n", html.EscapeString(summary))
	fmt.Fprintf(w, "<p>%s</p>\n", html.EscapeString(note))
	if len(items) > 0 {
		fmt.Fprintf(w, "<ul>\n")
		for _, item := range items {
			fmt.Fprintf(w, "<li>%s:%s</li>\n", html.EscapeString(repo), html.EscapeString(item))
		}
		fmt.Fprintf(w, "</ul>\n")
	}

	fmt.Fprintf(w, `<form action="%s" method="POST" style="display:inline-block;margin-right:1em;">`+"\n", html.EscapeString(postAction))
	for _, kv := range hiddenFields {
		fmt.Fprintf(w, `<input type="hidden" name="%s" value="%s"/>`+"\n", html.EscapeString(kv[0]), html.EscapeString(kv[1]))
	}
	fmt.Fprintf(w, `<input type="submit" value="Confirm delete"/>`+"\n")
	fmt.Fprintf(w, `</form>`+"\n")
	fmt.Fprintf(w, `<a href="%s">Cancel</a>`+"\n", html.EscapeString(cancelURL))
	fmt.Fprintf(w, footer)
	return nil
}

func (h *handler) handleDeleteTag(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return nil
	}
	repo := strings.TrimSpace(r.PostForm.Get("repo"))
	tag := strings.TrimSpace(r.PostForm.Get("tag"))
	if !ociref.IsValidRepository(repo) {
		http.Error(w, "invalid repository", http.StatusBadRequest)
		return nil
	}
	if err := validateTagName(repo, tag); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil
	}
	if err := h.registry.DeleteTag(r.Context(), repo, tag); err != nil {
		return fmt.Errorf("delete tag %s:%s: %w", repo, tag, err)
	}
	h.forgetRepoTags(repo)
	redirectWithNotice(w, r, repoURL(repo), fmt.Sprintf("Deleted tag %s:%s", repo, tag))
	return nil
}

func (h *handler) handleDeleteTags(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return nil
	}
	repo := strings.TrimSpace(r.PostForm.Get("repo"))
	if !ociref.IsValidRepository(repo) {
		http.Error(w, "invalid repository", http.StatusBadRequest)
		return nil
	}
	var tags []string
	seen := map[string]struct{}{}
	for _, t := range r.PostForm["tags"] {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if err := validateTagName(repo, t); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		tags = append(tags, t)
	}
	if len(tags) == 0 {
		http.Error(w, "no tags selected", http.StatusBadRequest)
		return nil
	}

	var deleted []string
	var failed []string
	for _, tag := range tags {
		if err := h.registry.DeleteTag(r.Context(), repo, tag); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", tag, err))
			continue
		}
		deleted = append(deleted, tag)
	}
	h.forgetRepoTags(repo)
	if len(failed) > 0 {
		return fmt.Errorf("deleted %d tag(s), failed %d: %s", len(deleted), len(failed), strings.Join(failed, "; "))
	}
	redirectWithNotice(w, r, repoURL(repo), fmt.Sprintf("Deleted %d tag(s) in %s", len(deleted), repo))
	return nil
}

func (h *handler) handleDeleteManifest(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return nil
	}
	repo := strings.TrimSpace(r.PostForm.Get("repo"))
	digestStr := strings.TrimSpace(r.PostForm.Get("digest"))
	if !ociref.IsValidRepository(repo) {
		http.Error(w, "invalid repository", http.StatusBadRequest)
		return nil
	}
	d, err := ocidigest.Parse(digestStr)
	if err != nil {
		http.Error(w, "invalid digest", http.StatusBadRequest)
		return nil
	}
	if err := h.registry.DeleteManifest(r.Context(), repo, d); err != nil {
		return fmt.Errorf("delete manifest %s@%s: %w", repo, d, err)
	}
	h.forgetRepoTags(repo)
	redirectWithNotice(w, r, repoURL(repo), fmt.Sprintf("Deleted manifest %s@%s", repo, d))
	return nil
}

func (h *handler) handleRetag(w http.ResponseWriter, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return nil
	}
	repo := strings.TrimSpace(r.PostForm.Get("repo"))
	sourceTag := strings.TrimSpace(r.PostForm.Get("source_tag"))
	digestStr := strings.TrimSpace(r.PostForm.Get("digest"))
	newTag := strings.TrimSpace(r.PostForm.Get("new_tag"))
	deleteOld := r.PostForm.Get("delete_old") == "1"

	if !ociref.IsValidRepository(repo) {
		http.Error(w, "invalid repository", http.StatusBadRequest)
		return nil
	}
	if err := validateTagName(repo, newTag); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil
	}
	if sourceTag != "" {
		if err := validateTagName(repo, sourceTag); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil
		}
	}

	var ref ociref.Reference
	if digestStr != "" {
		d, err := ocidigest.Parse(digestStr)
		if err != nil {
			http.Error(w, "invalid digest", http.StatusBadRequest)
			return nil
		}
		ref = ociref.Reference{Repository: repo, Digest: d}
	} else if sourceTag != "" {
		ref = ociref.Reference{Repository: repo, Tag: sourceTag}
	} else {
		http.Error(w, "source tag or digest is required", http.StatusBadRequest)
		return nil
	}

	data, err := h.fetchManifest(w, r, ref)
	if err != nil {
		return fmt.Errorf("fetch manifest for retag: %w", err)
	}
	if _, err := h.registry.PushManifest(r.Context(), repo, data.Manifest, data.MediaType, &oci.PushManifestParameters{
		Tags: []string{newTag},
	}); err != nil {
		return fmt.Errorf("push tag %s:%s: %w", repo, newTag, err)
	}

	notice := fmt.Sprintf("Tagged %s:%s", repo, newTag)
	if deleteOld && sourceTag != "" && sourceTag != newTag {
		if err := h.registry.DeleteTag(r.Context(), repo, sourceTag); err != nil {
			h.forgetRepoTags(repo)
			return fmt.Errorf("created %s:%s, but failed to delete old tag %s: %w", repo, newTag, sourceTag, err)
		}
		notice = fmt.Sprintf("Renamed %s:%s to %s:%s", repo, sourceTag, repo, newTag)
	}
	h.forgetRepoTags(repo)
	redirectWithNotice(w, r, imageURL(repo+":"+newTag), notice)
	return nil
}
