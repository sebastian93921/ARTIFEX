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
	maxArtifactBytes          = 25 << 20   // one published file
	maxArtifactFiles          = 200        // registered artifacts per conversation
	maxWorkspaceListEntries   = 500        // entries returned for one directory
	maxWorkspaceWalkFiles     = 5000       // files counted for stats/cleanup
	maxWorkspaceTextPreview   = 2 << 20    // inline text preview
	workspacePreviewCSPPolicy = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
)

var errWorkspaceEscape = errors.New("path is outside the conversation workspace")

// conversationWorkspaceDir is the shared workspace of one conversation. Child
// retest conversations have their own id, so their files stay isolated.
func (s *Server) conversationWorkspaceDir(id int64) string {
	return filepath.Join(s.m.dir, "sessions", s.convBusyKey(id))
}

// within reports whether p is root or lives under it.
func within(root, p string) bool {
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// workspacePath resolves a user/agent supplied relative path inside root.
// Symlinks are followed only when the resolved target also stays inside root.
func workspacePath(root, rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", errWorkspaceEscape
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		rel = "."
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) || filepath.VolumeName(rel) != "" {
		return "", errWorkspaceEscape
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", errWorkspaceEscape
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(rootAbs, clean)
	if !within(rootAbs, abs) {
		return "", errWorkspaceEscape
	}
	// Resolve the root once so a symlinked data directory is not itself an escape.
	realRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		realRoot = rootAbs
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err // does not exist (or a dangling link)
	}
	if !within(realRoot, real) {
		return "", errWorkspaceEscape
	}
	return real, nil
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
	abs, err := workspacePath(root, rel)
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) {
			return agent.ArtifactRef{}, locale.NewError("The path is outside the conversation workspace")
		}
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return agent.ArtifactRef{}, locale.NewError("The file does not exist in the workspace")
	}
	if fi.Size() > maxArtifactBytes {
		return agent.ArtifactRef{}, locale.Errorf("The file is too large to publish (limit %d MB)", maxArtifactBytes>>20)
	}
	if n, err := s.m.pg.CountConversationArtifacts(convID); err == nil && n >= maxArtifactFiles {
		return agent.ArtifactRef{}, locale.Errorf("This conversation reached the artifact limit (%d)", maxArtifactFiles)
	}
	relSlash := filepath.ToSlash(filepath.Clean(rel))
	name := path.Base(relSlash)
	mimeType := artifactMIME(name)
	art, err := s.m.pg.UpsertConversationArtifact(convID, relSlash, name, fi.Size(), mimeType, title)
	if err != nil {
		return agent.ArtifactRef{}, err
	}
	// Wrapped under "artifact" like browser_shot, so transcript cards read one key.
	meta, _ := json.Marshal(map[string]any{"artifact": map[string]any{
		"artifact_id": art.ID, "name": art.Name, "path": art.Path,
		"size": art.Size, "mime": art.Mime, "title": art.Title,
		"preview": artifactPreviewKind(art.Name, art.Mime),
	}})
	_, _ = s.m.pg.AppendConvActivity(convID, db.Activity{
		Worker:  "workspace",
		Kind:    "artifact",
		Summary: art.Name,
		Detail:  string(meta),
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
	s.serveWorkspaceFile(w, r, s.conversationWorkspaceDir(art.ConversationID), art.Path, true)
}

// GET /api/conversations/{id}/artifacts/{aid}/preview
func (s *Server) previewConversationArtifact(w http.ResponseWriter, r *http.Request) {
	art, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, s.conversationWorkspaceDir(art.ConversationID), art.Path, false)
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

// workspaceStats walks the workspace without following symlinks, bounded by
// maxWorkspaceWalkFiles so a huge tree cannot stall a list request.
func workspaceStatsWalk(root string, countArtifacts int) workspaceStats {
	st := workspaceStats{Artifacts: countArtifacts}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if p == root {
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
	root := s.conversationWorkspaceDir(c.ID)
	_ = os.MkdirAll(root, 0o755)
	abs, err := workspacePath(root, r.URL.Query().Get("path"))
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) {
			writeErr(w, 400, locale.Text(responseLanguage(w), "The path is outside the conversation workspace"))
			return
		}
		writeErr(w, 404, locale.Text(responseLanguage(w), "Path not found"))
		return
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		writeErr(w, 404, locale.Text(responseLanguage(w), "Path not found"))
		return
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	relRoot, err := filepath.Rel(realRoot, abs)
	if err != nil || relRoot == ".." || strings.HasPrefix(relRoot, ".."+string(os.PathSeparator)) {
		relRoot = "."
	}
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
		rel := filepath.Join(relRoot, e.Name())
		if relRoot == "." {
			rel = e.Name()
		}
		item := workspaceEntry{
			Name:  e.Name(),
			Path:  filepath.ToSlash(rel),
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
		cur = filepath.ToSlash(relRoot)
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
	s.serveWorkspaceFile(w, r, s.conversationWorkspaceDir(c.ID), r.URL.Query().Get("path"), true)
}

// GET /api/conversations/{id}/workspace/preview?path=<rel>
func (s *Server) previewConversationWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	s.serveWorkspaceFile(w, r, s.conversationWorkspaceDir(c.ID), r.URL.Query().Get("path"), false)
}

// serveWorkspaceFile streams one workspace file. Downloads are always opaque
// attachments; inline previews are restricted to HTML/images/plain text and carry
// a sandbox CSP so an agent-authored document cannot touch the app, its cookies or
// authenticated APIs even when opened directly.
func (s *Server) serveWorkspaceFile(w http.ResponseWriter, r *http.Request, root, rel string, download bool) {
	abs, err := workspacePath(root, rel)
	if err != nil {
		if errors.Is(err, errWorkspaceEscape) {
			writeErr(w, 400, locale.Text(responseLanguage(w), "The path is outside the conversation workspace"))
			return
		}
		writeErr(w, 404, locale.Text(responseLanguage(w), "File not found"))
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "File not found"))
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, 404, locale.Text(responseLanguage(w), "File not found"))
		return
	}
	name := filepath.Base(abs)
	mimeType := artifactMIME(name)
	kind := artifactPreviewKind(name, mimeType)
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	if download || kind == "download" {
		if !download {
			writeErr(w, 415, locale.Text(responseLanguage(w), "Preview is not available for this file type"))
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
			writeErr(w, 413, locale.Text(responseLanguage(w), "The file is too large to preview"))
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
	s.chatMu.Lock()
	running := s.chatBusy[busyKey]
	s.chatMu.Unlock()
	if running {
		writeErr(w, http.StatusConflict, locale.Text(lang, "Stop this conversation before cleaning its workspace"))
		return
	}
	if active, err := pg.ActiveConversationRetest(c.ID); err != nil {
		writeError(w, 500, err)
		return
	} else if active {
		writeErr(w, http.StatusConflict, locale.Text(lang, "Stop the retest queue before cleaning this workspace"))
		return
	}
	root := s.conversationWorkspaceDir(c.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		writeError(w, 500, err)
		return
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	stats := workspaceStatsWalk(root, 0)
	removed := 0
	failures := make([]string, 0)
	for _, e := range ents {
		p := filepath.Join(root, e.Name())
		if e.Type()&fs.ModeSymlink != 0 {
			if err := os.Remove(p); err != nil { // never traverse a link
				failures = append(failures, e.Name()+": "+err.Error())
			} else {
				removed++
			}
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			failures = append(failures, e.Name()+": "+err.Error())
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

// workspaceFileExists reports whether rel resolves to a regular file. Used by
// tests and the preview classifier.
func workspaceFileExists(root, rel string) bool {
	abs, err := workspacePath(root, rel)
	if err != nil {
		return false
	}
	fi, err := os.Stat(abs)
	return err == nil && fi.Mode().IsRegular()
}
