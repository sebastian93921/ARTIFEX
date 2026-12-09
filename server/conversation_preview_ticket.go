package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sebastianmkk/artifex/locale"
)

// Sandboxed preview frames run in an opaque origin, so the SameSite=Strict
// session cookie is never sent with their requests. Instead of weakening the
// cookie, the authorised page exchanges its session for a short-lived ticket that
// authorises exactly one preview route and one resource. The ticket is HMAC-signed
// with the existing JWT key but is deliberately NOT a JWT: verifyJWT only accepts
// three-part tokens, so a ticket can never be replayed as a session credential.
const (
	previewTicketParam = "preview_ticket"
	previewTicketTTL   = 2 * time.Minute
	previewTicketV1    = 1
	// previewTicketDomain separates the ticket MAC from every other use of the
	// JWT key (a domain-separated HMAC cannot be transplanted across protocols).
	previewTicketDomain = "artifex-preview-ticket-v1\x00"
)

type previewTicketClaims struct {
	Version   int    `json:"v"`
	Method    string `json:"m"`
	Path      string `json:"p"`
	Resource  string `json:"r"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

func artifactPreviewPath(convID, aid int64) string {
	return "/api/conversations/" + strconv.FormatInt(convID, 10) + "/artifacts/" + strconv.FormatInt(aid, 10) + "/preview"
}

func workspacePreviewPath(convID int64) string {
	return "/api/conversations/" + strconv.FormatInt(convID, 10) + "/workspace/preview"
}

func artifactPreviewResource(aid int64) string {
	return "artifact:" + strconv.FormatInt(aid, 10)
}

// normalizePreviewPath is the identity a workspace ticket is bound to. Minting and
// validation must agree on it, so both sides run the raw query value through it.
func normalizePreviewPath(rel string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	if clean == "" {
		return "."
	}
	return clean
}

func workspacePreviewResource(rel string) string {
	return "workspace:" + normalizePreviewPath(rel)
}

func (s *Server) previewTicketSignature(body string) string {
	mac := hmac.New(sha256.New, s.jwtKey)
	mac.Write([]byte(previewTicketDomain))
	mac.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// signPreviewTicket binds a ticket to one method, one exact route and one resource
// for ttl. now/ttl are parameters so expiry is directly testable.
func (s *Server) signPreviewTicket(method, path, resource string, now time.Time, ttl time.Duration) (string, error) {
	payload, err := json.Marshal(previewTicketClaims{
		Version:   previewTicketV1,
		Method:    method,
		Path:      path,
		Resource:  resource,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
	})
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + s.previewTicketSignature(body), nil
}

// previewTicketTarget parses the request into the exact scope a ticket must carry.
// Only the two preview routes are recognised; everything else is unrepresentable.
func previewTicketTarget(r *http.Request) (method, path, resource string, ok bool) {
	if r.Method != http.MethodGet {
		return "", "", "", false
	}
	path = r.URL.Path
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(parts) == 6 && parts[0] == "api" && parts[1] == "conversations" && parts[3] == "artifacts" && parts[5] == "preview":
		if _, err := strconv.ParseInt(parts[2], 10, 64); err != nil {
			return "", "", "", false
		}
		aid, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil || aid <= 0 {
			return "", "", "", false
		}
		return http.MethodGet, path, artifactPreviewResource(aid), true
	case len(parts) == 5 && parts[0] == "api" && parts[1] == "conversations" && parts[3] == "workspace" && parts[4] == "preview":
		if _, err := strconv.ParseInt(parts[2], 10, 64); err != nil {
			return "", "", "", false
		}
		rel := r.URL.Query().Get("path")
		if rel == "" {
			return "", "", "", false
		}
		return http.MethodGet, path, workspacePreviewResource(rel), true
	}
	return "", "", "", false
}

// previewTicketValid fails closed: a missing, duplicated, malformed, expired or
// out-of-scope ticket is never allowed to fall back to the session cookie/header.
func (s *Server) previewTicketValid(r *http.Request) bool {
	values, present := r.URL.Query()[previewTicketParam]
	if !present || len(values) != 1 || values[0] == "" {
		return false
	}
	method, path, resource, ok := previewTicketTarget(r)
	if !ok {
		return false
	}
	body, sig, ok := strings.Cut(values[0], ".")
	if !ok || body == "" || sig == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(sig), []byte(s.previewTicketSignature(body))) != 1 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	var claims previewTicketClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return false
	}
	if claims.Version != previewTicketV1 || claims.Method != method || claims.Path != path || claims.Resource != resource {
		return false
	}
	return time.Now().Unix() < claims.ExpiresAt
}

func (s *Server) writePreviewTicket(w http.ResponseWriter, r *http.Request, target string, query url.Values, resource string) {
	ticket, err := s.signPreviewTicket(http.MethodGet, target, resource, time.Now(), previewTicketTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set(previewTicketParam, ticket)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"preview_url": target + "?" + query.Encode(),
		"expires_in":  int(previewTicketTTL.Seconds()),
	})
}

// POST /api/conversations/{id}/artifacts/{aid}/preview-ticket
// Normal JWT/API-key authentication; returns a relative preview_url for a frame.
func (s *Server) mintConversationArtifactPreviewTicket(w http.ResponseWriter, r *http.Request) {
	art, ok := s.artifactFor(w, r)
	if !ok {
		return
	}
	if artifactPreviewKind(art.Name, art.Mime) == "download" {
		writeErr(w, http.StatusUnsupportedMediaType, locale.Text(responseLanguage(w), "Preview is not available for this file type"))
		return
	}
	s.writePreviewTicket(w, r, artifactPreviewPath(art.ConversationID, art.ID), nil, artifactPreviewResource(art.ID))
}

// POST /api/conversations/{id}/workspace/preview-ticket?path=<rel>
func (s *Server) mintConversationWorkspacePreviewTicket(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	lang := responseLanguage(w)
	rel := r.URL.Query().Get("path")
	// Resolve and classify through the pinned workspace root, exactly like the
	// serving path, so a symlinked root or link cannot mint a ticket for a file
	// the preview route would refuse (or serve under another type).
	root, err := s.openConversationWorkspace(c.ID, false)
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
		writeErr(w, http.StatusNotFound, locale.Text(lang, "File not found"))
		return
	}
	clean, err := workspaceRel(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, locale.Text(lang, "The path is outside the conversation workspace"))
		return
	}
	name, err := workspaceDisplayName(root, clean)
	if err != nil {
		s.writeWorkspaceAccessError(w, err, "File not found", lang)
		return
	}
	if artifactPreviewKind(name, artifactMIME(name)) == "download" {
		writeErr(w, http.StatusUnsupportedMediaType, locale.Text(lang, "Preview is not available for this file type"))
		return
	}
	q := url.Values{}
	q.Set("path", rel)
	s.writePreviewTicket(w, r, workspacePreviewPath(c.ID), q, workspacePreviewResource(rel))
}
