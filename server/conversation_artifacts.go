package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

// Conversation workspace: every chat thread owns <data>/sessions/conv-<id>/.
// Agents write there (their CWD) and publish_artifact registers individual files
// so the transcript shows a card. All routes are confined to that directory:
// absolute paths, "..", drive/UNC prefixes and escaping symlinks are rejected.
const (
	maxArtifactBytes          = 25 << 20                    // one published file
	maxArtifactFiles          = db.MaxConversationArtifacts // registered artifacts per conversation
	maxWorkspaceListEntries   = 500                         // entries returned for one directory
	maxWorkspaceWalkFiles     = 5000                        // files counted for stats/cleanup
	maxWorkspaceTextPreview   = 2 << 20                     // inline text preview
	workspacePreviewCSPPolicy = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
)

var (
	errWorkspaceEscape      = errors.New("path is outside the conversation workspace")
	errWorkspaceRootSymlink = errors.New("the conversation workspace root is a symbolic link")
	errWorkspaceRootChanged = errors.New("the conversation workspace changed while opening")
)

// os.Root does not export a sentinel for an escape; on Unix its methods report
// "path escapes from parent" for any name that would leave the pinned tree.
func isRootEscape(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

// conversationWorkspaceDir is the shared workspace of one conversation. Child
// retest conversations have their own id, so their files stay isolated.
func (s *Server) conversationWorkspaceDir(id int64) string {
	return filepath.Join(s.m.dir, "sessions", s.convBusyKey(id))
}

// workspaceRel validates a caller supplied path and returns the cleaned,
// slash-separated relative name. It performs no filesystem access: callers must
// open the result through an *os.Root so a path swap cannot escape between the
// check and the operation.
func workspaceRel(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", errWorkspaceEscape
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		rel = "."
	}
	if strings.ContainsRune(rel, '\\') || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", errWorkspaceEscape
	}
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) {
		return "", errWorkspaceEscape
	}
	return filepath.ToSlash(clean), nil
}

// openConversationWorkspace pins one conversation workspace with os.Root. The
// parent sessions directory is opened first and the conversation root is
// descended through it, so the root cannot be replaced between a check and a
// later reopen. A symlinked conversation root is rejected, while symlinked
// ancestors (the configured data directory) keep working.
func (s *Server) openConversationWorkspace(id int64, create bool) (*os.Root, error) {
	if s.m == nil || strings.TrimSpace(s.m.dir) == "" {
		return nil, errors.New("conversation workspace is not configured")
	}
	sessions := filepath.Join(s.m.dir, "sessions")
	if create {
		if err := os.MkdirAll(sessions, 0o755); err != nil {
			return nil, err
		}
	}
	parent, err := os.OpenRoot(sessions)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	name := s.convBusyKey(id)
	info, err := parent.Lstat(name)
	if err != nil {
		if !os.IsNotExist(err) || !create {
			return nil, err
		}
		if err := parent.Mkdir(name, 0o755); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if info, err = parent.Lstat(name); err != nil {
			return nil, err
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errWorkspaceRootSymlink
	}
	if !info.IsDir() {
		return nil, errors.New("conversation workspace is not a directory")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		if isRootEscape(err) {
			return nil, errWorkspaceRootSymlink
		}
		return nil, err
	}
	// Compare the pinned descriptor with the directory just inspected. A swap to
	// a symlink pointing elsewhere inside the sessions tree fails this check.
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		root.Close()
		return nil, errWorkspaceRootChanged
	}
	return root, nil
}

// absoluteWorkspaceRel maps an absolute symlink target back to a relative name
// when (and only when) its resolved location stays inside the pinned workspace.
func absoluteWorkspaceRel(root *os.Root, target string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		realRoot = root.Name()
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errWorkspaceEscape
	}
	return rel, nil
}

// resolveWorkspaceLinks rewrites rel into a symlink-free relative name. os.Root
// follows relative links itself, but refuses absolute links even when they point
// back inside the workspace; this pass translates those and rejects every target
// that leaves the tree.
func resolveWorkspaceLinks(root *os.Root, rel string) (string, error) {
	if rel == "." {
		return ".", nil
	}
	pending := strings.Split(filepath.ToSlash(rel), "/")
	resolved := make([]string, 0, len(pending))
	for hops := 0; len(pending) > 0; {
		part := pending[0]
		pending = pending[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(resolved) == 0 {
				return "", errWorkspaceEscape
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		candidate := filepath.Join(append(append([]string{}, resolved...), part)...)
		info, err := root.Lstat(candidate)
		if os.IsNotExist(err) {
			resolved = append(resolved, part)
			continue
		}
		if err != nil {
			if isRootEscape(err) {
				return "", errWorkspaceEscape
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = append(resolved, part)
			continue
		}
		hops++
		if hops > 40 {
			return "", errWorkspaceEscape
		}
		target, err := root.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			if target, err = absoluteWorkspaceRel(root, target); err != nil {
				return "", errWorkspaceEscape
			}
			// The translated target is workspace-root relative, so the link's own
			// directory no longer applies to it.
			resolved = resolved[:0]
		} else if target == "" || filepath.VolumeName(target) != "" || strings.ContainsAny(target, "\\\x00") {
			return "", errWorkspaceEscape
		}
		// A relative target is anchored at the symlink's own directory; ".."
		// segments pop resolved parts, so escape is still rejected step by step.
		pending = append(strings.Split(filepath.ToSlash(target), "/"), pending...)
	}
	if len(resolved) == 0 {
		return ".", nil
	}
	return filepath.Join(resolved...), nil
}

// openWorkspaceFile opens rel through the held root in one confined operation.
// Only when os.Root reports an escape (an absolute link that may point back
// inside) does it retry with a symlink-free relative name.
func openWorkspaceFile(root *os.Root, rel string) (*os.File, error) {
	clean, err := workspaceRel(rel)
	if err != nil {
		return nil, err
	}
	f, err := root.Open(clean)
	if err == nil {
		return f, nil
	}
	if !isRootEscape(err) {
		return nil, err
	}
	resolved, rerr := resolveWorkspaceLinks(root, clean)
	if rerr != nil {
		return nil, rerr
	}
	if resolved == clean {
		return nil, errWorkspaceEscape
	}
	f, err = root.Open(resolved)
	if err != nil {
		if isRootEscape(err) {
			return nil, errWorkspaceEscape
		}
		return nil, err
	}
	return f, nil
}

// workspaceDisplayName keeps the historical preview classification: a link is
// served with the resolved target's name, so renaming a link cannot change how
// its bytes are previewed. A resolution failure is an error: callers must fail
// closed instead of classifying the link's own name.
func workspaceDisplayName(root *os.Root, rel string) (string, error) {
	resolved, err := resolveWorkspaceLinks(root, rel)
	if err != nil {
		return "", err
	}
	if resolved == "." {
		return path.Base(rel), nil
	}
	return path.Base(filepath.ToSlash(resolved)), nil
}

// workspacePath is kept for callers that only need a lexical path after a
// confined existence check (tests and diagnostics). Serving code must hold an
// *os.Root instead.
func workspacePath(root, rel string) (string, error) {
	if info, err := os.Lstat(root); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", errWorkspaceRootSymlink
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := openWorkspaceFile(r, rel)
	if err != nil {
		return "", err
	}
	f.Close()
	clean, err := workspaceRel(rel)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, filepath.FromSlash(clean)), nil
}

// artifactMIME derives the type from the file name only; agent-declared types are
// never trusted. Unknown extensions are opaque downloads.
func artifactMIME(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".htm":
		return "text/html"
	case ".md", ".markdown":
		return "text/markdown"
	case ".txt", ".log":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".csv":
		return "text/csv"
	case ".xml":
		return "application/xml"
	case ".yaml", ".yml":
		return "text/yaml"
	case ".css":
		return "text/css"
	case ".js", ".mjs":
		return "text/javascript"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".zip":
		return "application/zip"
	}
	return "application/octet-stream"
}

// artifactPreviewKind classifies how the UI may show a file: html is sandboxed
// inline, images render in an <img>, text opens as plain text, anything else is
// download-only.
func artifactPreviewKind(name, mime string) string {
	switch mime {
	case "text/html":
		return "html"
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/svg+xml":
		return "image"
	case "text/plain", "text/markdown", "text/csv", "application/json", "text/xml", "application/xml", "text/yaml":
		return "text"
	}
	if strings.HasPrefix(mime, "text/") {
		return "text"
	}
	_ = name
	return "download"
}

type conversationArtifactDTO struct {
	db.ConversationArtifact
	Preview    string `json:"preview"`
	Download   string `json:"download_url"`
	PreviewURL string `json:"preview_url,omitempty"`
}

func artifactDTO(a db.ConversationArtifact) conversationArtifactDTO {
	kind := artifactPreviewKind(a.Name, a.Mime)
	d := conversationArtifactDTO{
		ConversationArtifact: a,
		Preview:              kind,
		Download:             fmt.Sprintf("/api/conversations/%d/artifacts/%d/download", a.ConversationID, a.ID),
	}
	if kind != "download" {
		d.PreviewURL = fmt.Sprintf("/api/conversations/%d/artifacts/%d/preview", a.ConversationID, a.ID)
	}
	return d
}

// publishConversationArtifact is wired into ChatAgent: it validates the path
// against the live workspace, enforces size/count limits, records the artifact and
// appends the transcript card in one place.
func (s *Server) publishConversationArtifact(ctx context.Context, root, rel, title string) (agent.ArtifactRef, error) {
	convID := intercept.ConvIDFromContext(ctx)
	if convID <= 0 || s.m.pg == nil {
		return agent.ArtifactRef{}, locale.NewError("Artifacts are only available in a chat conversation")
	}
	if filepath.Clean(root) != filepath.Clean(s.conversationWorkspaceDir(convID)) {
		return agent.ArtifactRef{}, locale.NewError("The workspace does not belong to this conversation")
	}
	ws, err := s.openConversationWorkspace(convID, false)
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) || errors.Is(err, errWorkspaceRootSymlink) || errors.Is(err, errWorkspaceRootChanged) {
			return agent.ArtifactRef{}, locale.NewError("The path is outside the conversation workspace")
		}
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	defer ws.Close()
	f, err := openWorkspaceFile(ws, rel)
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) {
			return agent.ArtifactRef{}, locale.NewError("The path is outside the conversation workspace")
		}
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	if fi.Size() > maxArtifactBytes {
		return agent.ArtifactRef{}, locale.Errorf("The file is too large to publish (limit %d MB)", maxArtifactBytes>>20)
	}
	relSlash := filepath.ToSlash(filepath.Clean(rel))
	name, err := workspaceDisplayName(ws, relSlash)
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) {
			return agent.ArtifactRef{}, locale.NewError("The path is outside the conversation workspace")
		}
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	mimeType := artifactMIME(name)
	art, err := s.m.pg.UpsertConversationArtifact(convID, relSlash, name, fi.Size(), mimeType, title)
	if err != nil {
		if errors.Is(err, db.ErrConversationArtifactLimit) {
			return agent.ArtifactRef{}, locale.Errorf("This conversation reached the artifact limit (%d)", maxArtifactFiles)
		}
		return agent.ArtifactRef{}, err
	}
	// Wrapped under "artifact" like browser_shot, so transcript cards read one key.
	meta, _ := json.Marshal(map[string]any{"artifact": map[string]any{
		"artifact_id": art.ID, "name": art.Name, "path": art.Path,
		"size": art.Size, "mime": art.Mime, "title": art.Title,
		"preview": artifactPreviewKind(art.Name, art.Mime),
	}})
	_, _ = s.m.pg.AppendConvActivity(convID, db.Activity{
		Worker:   "workspace",
		Kind:     "artifact",
		Summary:  art.Name,
		Detail:   string(meta),
		Metadata: meta,
	})
	return agent.ArtifactRef{ID: art.ID, Name: art.Name, Path: art.Path, Size: art.Size, Mime: art.Mime}, nil
}

// GET /api/conversations/{id}/artifacts
func (s *Server) listConversationArtifacts(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	arts, err := pg.ListConversationArtifacts(c.ID)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	out := make([]conversationArtifactDTO, 0, len(arts))
	for _, a := range arts {
		out = append(out, artifactDTO(a))
	}
	writeJSON(w, 200, map[string]any{"artifacts": out, "max_files": maxArtifactFiles, "max_bytes": maxArtifactBytes})
}

// artifactFor resolves {aid} inside {id}'s conversation and its workspace file.
func (s *Server) artifactFor(w http.ResponseWriter, r *http.Request) (*db.ConversationArtifact, bool) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return nil, false
	}
	aid, ok := pathInt(r, "aid")
	if !ok {
		writeErr(w, 400, locale.Text(responseLanguage(w), "bad artifact id"))
		return nil, false
	}
	art, err := pg.GetConversationArtifact(c.ID, aid)
	if err != nil {
		writeError(w, 500, err)
		return nil, false
	}
	if art == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "Artifact not found"))
		return nil, false
	}
	return art, true
}

// GET /api/conversations/{id}/artifacts/{aid}/download
func (s *Server) downloadConversationArtifact(w http.ResponseWriter, r *http.Request) {
	art, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, art.ConversationID, art.Path, true)
}

// GET /api/conversations/{id}/artifacts/{aid}/preview
func (s *Server) previewConversationArtifact(w http.ResponseWriter, r *http.Request) {
	art, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, art.ConversationID, art.Path, false)
}

type workspaceEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Dir      bool   `json:"dir"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"`
	Preview  string `json:"preview,omitempty"`
	Symlink  bool   `json:"symlink,omitempty"`
	TooLarge bool   `json:"too_large,omitempty"`
}

type workspaceStats struct {
	Files     int   `json:"files"`
	Dirs      int   `json:"dirs"`
	Bytes     int64 `json:"bytes"`
	Artifacts int   `json:"artifacts"`
	Truncated bool  `json:"truncated"`
}

// workspaceStats walks the workspace through the pinned root without following
// symlinks, bounded by maxWorkspaceWalkFiles so a huge tree cannot stall a list
// request.
func workspaceStatsWalk(root *os.Root, countArtifacts int) workspaceStats {
	st := workspaceStats{Artifacts: countArtifacts}
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() && p != "." {
				return fs.SkipDir
			}
			return nil
		}
		if p == "." {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			st.Dirs++
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if st.Files >= maxWorkspaceWalkFiles {
			st.Truncated = true
			return fs.SkipAll
		}
		if info, err := d.Info(); err == nil {
			st.Bytes += info.Size()
		}
		st.Files++
		return nil
	})
	return st
}

// GET /api/conversations/{id}/workspace?path=<rel>
func (s *Server) listConversationWorkspace(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	lang := responseLanguage(w)
	root, err := s.openConversationWorkspace(c.ID, true)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "Path not found", lang)
		return
	}
	defer root.Close()
	rel, err := workspaceRel(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, 400, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	dir, err := openWorkspaceFile(root, rel)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "Path not found", lang)
		return
	}
	defer dir.Close()
	fi, err := dir.Stat()
	if err != nil || !fi.IsDir() {
		writeErr(w, 404, locale.Text(lang, "Path not found"))
		return
	}
	ents, err := dir.ReadDir(-1)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	relRoot := rel
	out := make([]workspaceEntry, 0, len(ents))
	truncated := false
	for _, e := range ents {
		if e.Type()&fs.ModeSymlink != 0 {
			continue // symlinks are neither listed nor followed
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		relEntry := e.Name()
		if relRoot != "." {
			relEntry = path.Join(relRoot, e.Name())
		}
		item := workspaceEntry{
			Name:  e.Name(),
			Path:  relEntry,
			Dir:   e.IsDir(),
			Size:  info.Size(),
			MTime: info.ModTime().UnixMilli(),
		}
		if !item.Dir {
			item.Preview = artifactPreviewKind(item.Name, artifactMIME(item.Name))
			item.TooLarge = info.Size() > maxArtifactBytes
		}
		out = append(out, item)
		if len(out) >= maxWorkspaceListEntries {
			truncated = true
			break
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	n, _ := pg.CountConversationArtifacts(c.ID)
	cur := ""
	if relRoot != "." {
		cur = relRoot
	}
	writeJSON(w, 200, map[string]any{
		"path":    cur,
		"entries": out, "truncated": truncated,
		"stats": workspaceStatsWalk(root, n),
		"limits": map[string]any{
			"max_files": maxArtifactFiles, "max_bytes": maxArtifactBytes,
			"max_list_entries": maxWorkspaceListEntries,
		},
	})
}

// GET /api/conversations/{id}/workspace/download?path=<rel>
func (s *Server) downloadConversationWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, c.ID, r.URL.Query().Get("path"), true)
}

// GET /api/conversations/{id}/workspace/preview?path=<rel>
func (s *Server) previewConversationWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, c.ID, r.URL.Query().Get("path"), false)
}

// writeWorkspaceAccessError maps a missing root/path to 404 and an escape or
// unsafe root to 400.
func (s *Server) writeWorkspaceAccessError(w http.ResponseWriter, err error, notFound string, lang locale.Lang) {
	if errors.Is(err, errWorkspaceEscape) || errors.Is(err, errWorkspaceRootSymlink) || errors.Is(err, errWorkspaceRootChanged) {
		writeErr(w, http.StatusBadRequest, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	writeErr(w, http.StatusNotFound, locale.Text(lang, notFound))
}

// serveWorkspaceFile streams one workspace file. Downloads are always opaque
// attachments; inline previews are restricted to HTML/images/plain text and carry
// a sandbox CSP so an agent-authored document cannot touch the app, its cookies or
// authenticated APIs even when opened directly.
func (s *Server) serveWorkspaceFile(w http.ResponseWriter, r *http.Request, convID int64, rel string, download bool) {
	lang := responseLanguage(w)
	root, err := s.openConversationWorkspace(convID, false)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "File not found", lang)
		return
	}
	defer root.Close()
	f, err := openWorkspaceFile(root, rel)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "File not found", lang)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, 404, locale.Text(lang, "File not found"))
		return
	}
	clean, err := workspaceRel(rel)
	if err != nil {
		writeErr(w, 400, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	name, err := workspaceDisplayName(root, clean)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "File not found", lang)
		return
	}
	mimeType := artifactMIME(name)
	kind := artifactPreviewKind(name, mimeType)
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	if download || kind == "download" {
		if !download {
			writeErr(w, 415, locale.Text(lang, "Preview is not available for this file type"))
			return
		}
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", "attachment; filename=\""+sanitizeFilename(name)+"\"; filename*=UTF-8''"+url.PathEscape(name))
		http.ServeContent(w, r, "", fi.ModTime(), f)
		return
	}
	switch kind {
	case "html":
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Disposition", "inline; filename=\""+sanitizeFilename(name)+"\"; filename*=UTF-8''"+url.PathEscape(name))
		h.Set("Content-Security-Policy", workspacePreviewCSPPolicy)
	case "image":
		h.Set("Content-Type", mimeType)
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	case "text":
		if fi.Size() > maxWorkspaceTextPreview {
			writeErr(w, 413, locale.Text(lang, "The file is too large to preview"))
			return
		}
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// POST /api/conversations/{id}/workspace/clean — trash every file in the
// conversation workspace while keeping the root so later writes still work.
func (s *Server) cleanConversationWorkspace(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	lang := responseLanguage(w)
	busyKey := s.convBusyKey(c.ID)
	// Hold the cleaning admission for the whole deletion so a message admitted
	// after this point cannot create output that this cleanup then removes.
	if !s.beginConversationCleaning(busyKey) {
		writeErr(w, http.StatusConflict, locale.Text(lang, "Stop this conversation before cleaning its workspace"))
		return
	}
	defer s.endConversationCleaning(busyKey)
	if active, err := pg.ActiveConversationRetest(c.ID); err != nil {
		writeError(w, 500, err)
		return
	} else if active {
		writeErr(w, http.StatusConflict, locale.Text(lang, "Stop the retest queue before cleaning this workspace"))
		return
	}
	root, err := s.openConversationWorkspace(c.ID, true)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "Workspace unavailable", lang)
		return
	}
	defer root.Close()
	dir, err := openWorkspaceFile(root, ".")
	if err != nil {
		writeError(w, 500, err)
		return
	}
	ents, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	stats := workspaceStatsWalk(root, 0)
	removed := 0
	failures := make([]string, 0)
	for _, e := range ents {
		name := e.Name()
		if e.Type()&fs.ModeSymlink != 0 {
			if err := root.Remove(name); err != nil { // never traverse a link
				failures = append(failures, name+": "+err.Error())
			} else {
				removed++
			}
			continue
		}
		if err := root.RemoveAll(name); err != nil {
			failures = append(failures, name+": "+err.Error())
			continue
		}
		removed++
	}
	if _, err := pg.DeleteConversationArtifacts(c.ID); err != nil {
		writeError(w, 500, err)
		return
	}
	summary := locale.Text(lang, "Workspace cleaned: %d files (%s) removed", stats.Files, humanBytes(stats.Bytes))
	if len(failures) > 0 {
		summary = locale.Text(lang, "Workspace cleaned with %d errors: %d files (%s) removed", len(failures), stats.Files, humanBytes(stats.Bytes))
	}
	meta, _ := json.Marshal(map[string]any{
		"removed": stats.Files, "bytes": stats.Bytes, "errors": failures,
	})
	_, _ = pg.AppendConvActivity(c.ID, db.Activity{
		Worker: "workspace", Kind: "workspace", Summary: summary, Detail: string(meta), Metadata: meta,
	})
	writeJSON(w, 200, map[string]any{
		"removed_files": stats.Files, "removed_dirs": stats.Dirs, "removed_bytes": stats.Bytes,
		"removed": removed, "errors": failures,
		"stats": workspaceStatsWalk(root, 0),
	})
}

// workspaceFileExists reports whether rel resolves to a regular file inside root.
// Used by tests and the preview classifier.
func workspaceFileExists(root *os.Root, rel string) bool {
	f, err := openWorkspaceFile(root, rel)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	return err == nil && fi.Mode().IsRegular()
}
