package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sebastianmkk/artifex/locale"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sebastianmkk/artifex/db"
)

// maxChatUpload caps a single chat-attachment upload request (memory + spill).
const maxChatUpload = 128 << 20 // 128 MiB

// chatUploadMultipartOverhead covers multipart framing around the file data.
const chatUploadMultipartOverhead = 1 << 20 // 1 MiB

// safeChatID guards the {id} path segment against traversal — task ids are numeric,
// session ids are alnum/_/- ; anything with "/" or ".." is rejected.
var safeChatID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// chatAttachment is one uploaded file as the frontend + agent see it. Path is relative
// to the chat's working dir (e.g. "uploads/report.txt"), which is the agent's CWD, so
// it can Read/Bash the file directly; Name/Size drive the UI card.
type chatAttachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Abs is the persisted absolute path (m.dir is already absolute). Before task creation, staging uploads use it
	// in the frontend task description; task/session uploads use backend composeAgentMessage and do not depend on this field.
	Abs string `json:"abs,omitempty"`
}

// chatUpload implements method-1 file support: it saves one or more files into a chat's
// working dir under uploads/, so the agent opens them with its existing Read/Bash tools
// and the sent message carries their paths. No LLM-layer change, no multimodal.
//
// POST /api/chat/upload?scope=task|session|staging&id=<id>, multipart field "file"
// (repeatable). Returns {attachments:[{name,path,size,abs}]}. Target dir mirrors the
// agent CWD layout:
//
//	scope=task    → <workDir>/tasks/<id>/uploads/
//	scope=session → <workDir>/sessions/<id>/uploads/
//
// scope=staging -> <workDir>/drafts/<id>/uploads/ (before task creation, when no task ID exists;
//
//	files land here and the frontend inserts the returned absolute path into the description).
func (s *Server) chatUpload(w http.ResponseWriter, r *http.Request) {
	var sub string
	taskScoped := false
	switch r.URL.Query().Get("scope") {
	case "task":
		sub = "tasks"
		taskScoped = true
	case "session":
		s.chatUploadSession(w, r, r.URL.Query().Get("id"))
		return
	case "staging":
		sub = "drafts"
	default:
		writeErr(w, 400, "scope must be task / session / staging")
		return
	}
	id := r.URL.Query().Get("id")
	if !safeChatID.MatchString(id) {
		writeErr(w, 400, "Invalid ID")
		return
	}
	if taskScoped {
		if s.m.ResolveTask(id) == nil {
			writeErr(w, 404, "task not found")
			return
		}
		if !s.engine.beginTaskOperation(id) {
			writeErr(w, http.StatusConflict, "The task is being deleted; attachments cannot be uploaded")
			return
		}
		defer s.engine.decInflight(id)
	}
	dir := filepath.Join(s.m.dir, sub, id, "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, 500, locale.Errorf("Create directory failed: %w", err))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, 400, locale.Errorf("Could not parse upload or upload exceeds size limit: %w", err))
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "Missing upload file (form field file)")
		return
	}
	out := make([]chatAttachment, 0, len(files))
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		dest := uniqueUploadPath(dir, name)
		if err := saveUpload(hdr, dest); err != nil {
			writeError(w, 500, locale.Errorf("Save failed: %w", err))
			return
		}
		base := filepath.Base(dest)
		out = append(out, chatAttachment{Name: base, Path: "uploads/" + base, Size: hdr.Size, Abs: dest})
	}
	writeJSON(w, 200, map[string]any{"attachments": out})
}

// chatUploadSession stores session-scope attachments inside the owning
// conversation workspace. The workspace is pinned with os.Root, so neither a
// symlinked uploads directory nor a symlinked conversation root can redirect the
// write, and the request holds the conversation admission for its whole lifetime
// so a cleanup cannot delete what it just saved. Participant sessions
// (conv-<id>-p-<agentKey>) share the owning conversation's workspace.
func (s *Server) chatUploadSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	lang := responseLanguage(w)
	convID, _, ok := db.ParseConversationSession(sessionID)
	if !ok {
		writeErr(w, 400, "Invalid ID")
		return
	}
	// Match scope=task and the /api/conversations/{id} handlers: a session upload
	// must belong to an existing conversation, otherwise the request would create
	// an orphan workspace for an id that can never be deleted or cleaned.
	conv, err := s.m.pg.GetConversation(convID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if conv == nil {
		writeErr(w, http.StatusNotFound, locale.Text(lang, "conversation not found"))
		return
	}
	busyKey := s.convBusyKey(convID)
	if !s.beginConversationCleaning(busyKey) {
		writeErr(w, http.StatusConflict, locale.Text(lang, "This conversation is processing the previous message; please wait"))
		return
	}
	defer s.endConversationCleaning(busyKey)

	root, err := s.openConversationWorkspace(convID, true)
	if err != nil {
		s.writeSessionUploadError(w, err, lang)
		return
	}
	defer root.Close()
	if err := root.Mkdir("uploads", 0o755); err != nil && !os.IsExist(err) {
		writeError(w, 500, locale.Errorf("Create directory failed: %w", err))
		return
	}
	info, err := root.Lstat("uploads")
	if err != nil {
		s.writeSessionUploadError(w, err, lang)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		writeErr(w, http.StatusBadRequest, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, 400, locale.Errorf("Could not parse upload or upload exceeds size limit: %w", err))
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "Missing upload file (form field file)")
		return
	}
	out := make([]chatAttachment, 0, len(files))
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		dst, base, err := createSessionUpload(root, name)
		if err != nil {
			s.writeSessionUploadError(w, err, lang)
			return
		}
		if err := copySessionUpload(root, dst, "uploads/"+base, hdr); err != nil {
			s.writeSessionUploadError(w, err, lang)
			return
		}
		out = append(out, chatAttachment{
			Name: base,
			Path: "uploads/" + base,
			Size: hdr.Size,
			Abs:  filepath.Join(root.Name(), "uploads", base),
		})
	}
	writeJSON(w, 200, map[string]any{"attachments": out})
}

// createSessionUpload picks the first free upload name and creates it through
// the pinned root with O_CREATE|O_EXCL. The Lstat only selects the candidate
// name; the exclusive creation is what makes it safe, so a file or symlink
// planted after the check is never followed or truncated.
func createSessionUpload(root *os.Root, name string) (*os.File, string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; ; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		rel := "uploads/" + candidate
		if _, err := root.Lstat(rel); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return nil, "", err
		}
		f, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			return f, candidate, nil
		}
		if os.IsExist(err) {
			continue // another upload took this name; try the next one
		}
		return nil, "", err
	}
}

// copySessionUpload streams hdr into the file created by createSessionUpload and
// removes the partial file if the copy fails, so a failed upload never leaves a
// truncated attachment behind.
func copySessionUpload(root *os.Root, dst *os.File, rel string, hdr *multipart.FileHeader) error {
	src, err := hdr.Open()
	if err != nil {
		dst.Close()
		_ = root.Remove(rel)
		return err
	}
	defer src.Close()
	_, copyErr := io.Copy(dst, src)
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = root.Remove(rel)
		return copyErr
	}
	return nil
}

// writeSessionUploadError maps a confined-workspace failure to 400 and every
// other filesystem failure to 500.
func (s *Server) writeSessionUploadError(w http.ResponseWriter, err error, lang locale.Lang) {
	if isRootEscape(err) || errors.Is(err, errWorkspaceEscape) ||
		errors.Is(err, errWorkspaceRootSymlink) || errors.Is(err, errWorkspaceRootChanged) {
		writeErr(w, http.StatusBadRequest, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	writeError(w, 500, locale.Errorf("Save failed: %w", err))
}

// uniqueUploadPath returns dir/name, or dir/name-1, dir/name-2… when it already exists,
// so re-uploading the same filename never clobbers a prior attachment.
func uniqueUploadPath(dir, name string) string {
	dest := filepath.Join(dir, name)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		return dest
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

// composeAgentMessage appends an attachment manifest to the user's message so the agent
// knows which files were uploaded and where to Read them. baseDir is the agent's working
// dir (its CWD); we emit ABSOLUTE paths (baseDir + relative) so the agent can Read/Bash
// them unambiguously regardless of how it interprets relative paths.
func composeAgentMessage(msg string, atts []chatAttachment, baseDir string) string {
	return composeAgentMessageForLanguage(msg, atts, baseDir, locale.ServerDefault())
}

// composeAgentMessageForLanguage localizes only the authored attachment guidance.
func composeAgentMessageForLanguage(msg string, atts []chatAttachment, baseDir string, lang locale.Lang) string {
	if len(atts) == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	b.WriteString(locale.Text(lang, "\n\n[User-uploaded attachments] (absolute paths; inspect with Read/Bash when needed):"))
	for _, a := range atts {
		fmt.Fprintf(&b, "\n- %s (%s)", filepath.Join(baseDir, a.Path), humanBytes(a.Size))
	}
	return b.String()
}

// userActivityWithAttachments builds the persisted 'user' activity. With attachments,
// Detail holds JSON {text, attachments} so the transcript renders text + attachment
// cards; Summary stays the plain text (the list payload omits Detail, lazy-loaded).
func userActivityWithAttachments(worker, text string, atts []chatAttachment) db.Activity {
	a := db.Activity{Worker: worker, Kind: "user", Summary: text}
	if len(atts) > 0 {
		blob, _ := json.Marshal(map[string]any{"text": text, "attachments": atts})
		a.Detail = string(blob)
	}
	return a
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
