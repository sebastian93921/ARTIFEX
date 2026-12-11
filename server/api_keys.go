package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sebastianmkk/artifex/db"
)

const apiKeyPrefix = "artifex_key_"

// API-key scopes. tasks:* cover the task REST surface; mcp:* authorise the
// remote MCP endpoint (/mcp) and the extra routes its tools need. A key only
// reaches /mcp when it carries mcp:read, so tasks:* keys never gain MCP access.
const (
	scopeTasksRead  = "tasks:read"
	scopeTasksWrite = "tasks:write"
	scopeMCPRead    = "mcp:read"
	scopeMCPWrite   = "mcp:write"
	maxAPIKeyScopes = 4
)

func validAPIKeyScopes(scopes []string) bool {
	seen := map[string]bool{}
	for _, scope := range scopes {
		switch scope {
		case scopeTasksRead, scopeTasksWrite, scopeMCPRead, scopeMCPWrite:
		default:
			return false
		}
		if seen[scope] {
			return false
		}
		seen[scope] = true
	}
	// mcp:write alone would grant writes without the read surface they build on.
	return !seen[scopeMCPWrite] || seen[scopeMCPRead]
}

type apiPrincipalContextKey struct{}

func apiKeyPrincipal(r *http.Request) *db.APIKey {
	k, _ := r.Context().Value(apiPrincipalContextKey{}).(*db.APIKey)
	return k
}

func apiKeyHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func jwtOwner(token string, key []byte) (string, bool) {
	claims := new(jwt.RegisteredClaims)
	parsed, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return key, nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	return claims.Subject, err == nil && parsed.Valid && claims.Subject == "ARTIFEX"
}

func (s *Server) apiKeyManagementOwner(w http.ResponseWriter, r *http.Request) (string, bool) {
	if apiKeyPrincipal(r) != nil || r.Header.Get("X-API-Key") != "" {
		writeErr(w, 403, "API keys cannot manage keys")
		return "", false
	}
	owner, ok := jwtOwner(extractToken(r), s.jwtKey)
	if !ok {
		writeErr(w, 401, "Unauthorized")
	}
	return owner, ok
}

func (s *Server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.apiKeyManagementOwner(w, r)
	if !ok {
		return
	}
	var req struct {
		Name      string     `json:"name"`
		Scopes    []string   `json:"scopes"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || len(req.Name) > 200 || len(req.Scopes) == 0 || len(req.Scopes) > maxAPIKeyScopes {
		writeErr(w, 400, "Invalid API key request")
		return
	}
	if !validAPIKeyScopes(req.Scopes) {
		writeErr(w, 400, "Invalid or duplicate scope")
		return
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		writeErr(w, 400, "Expiry must be in the future")
		return
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		writeErr(w, 500, "Key generation failed")
		return
	}
	raw := apiKeyPrefix + hex.EncodeToString(buf)
	k, err := s.m.pg.CreateAPIKey(r.Context(), apiKeyHash(raw), owner, req.Name, req.Scopes, req.ExpiresAt)
	if err != nil {
		writeErr(w, 503, "Key storage unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, struct {
		*db.APIKey
		Key string `json:"key"`
	}{k, raw})
}

func (s *Server) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.apiKeyManagementOwner(w, r)
	if !ok {
		return
	}
	keys, err := s.m.pg.ListAPIKeys(r.Context(), owner)
	if err != nil {
		writeErr(w, 503, "Key storage unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"keys": keys})
}

// apiKeyTargetID parses the {id} path segment shared by revoke and delete.
func apiKeyTargetID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 404, "Key not found")
		return 0, false
	}
	return id, true
}

func (s *Server) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.apiKeyManagementOwner(w, r)
	if !ok {
		return
	}
	id, ok := apiKeyTargetID(w, r)
	if !ok {
		return
	}
	found, err := s.m.pg.RevokeAPIKey(r.Context(), id, owner)
	if err != nil {
		writeErr(w, 503, "Key storage unavailable")
		return
	}
	if !found {
		writeErr(w, 404, "Key not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"revoked": true})
}

// deleteAPIKey permanently removes a key, active or already revoked. The row
// disappears from list responses and authentication rejects it immediately.
func (s *Server) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.apiKeyManagementOwner(w, r)
	if !ok {
		return
	}
	id, ok := apiKeyTargetID(w, r)
	if !ok {
		return
	}
	deleted, err := s.m.pg.DeleteAPIKey(r.Context(), id, owner)
	if err != nil {
		writeErr(w, 503, "Key storage unavailable")
		return
	}
	if !deleted {
		writeErr(w, 404, "Key not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"deleted": true})
}

func (s *Server) authenticateKeyRequest(w http.ResponseWriter, r *http.Request, h http.Handler, raw string) {
	k, ok := s.authenticateAPIKey(w, r, raw)
	if !ok {
		return
	}
	scopes := apiKeyRouteScopes(r.Method, r.URL.Path)
	if len(scopes) == 0 {
		writeErr(w, 403, "API key is not permitted on this endpoint")
		return
	}
	permitted := false
	for _, want := range scopes {
		for _, v := range k.Scopes {
			if v == want {
				permitted = true
			}
		}
	}
	if !permitted {
		writeErr(w, 403, "API key scope is insufficient")
		return
	}
	// Task ownership is enforced only on the task sub-routes: exploration
	// findings are not task-scoped, and the segment after /api/tasks/ is a
	// task ID everywhere else.
	if r.URL.Path != "/api/tasks" && strings.HasPrefix(r.URL.Path, "/api/tasks/") {
		id := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/tasks/"), "/")[0]
		owned, err := s.m.pg.TaskOwnedBy(r.Context(), id, k.Owner)
		if err != nil {
			writeErr(w, 503, "Task storage unavailable")
			return
		}
		if !owned {
			writeErr(w, 404, "Task not found")
			return
		}
	}
	h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), apiPrincipalContextKey{}, k)))
}

// authenticateAPIKey validates the raw artifex_key_* credential. Both the REST
// middleware and the /mcp endpoint share it so revocation, expiry and owner
// checks stay identical across surfaces.
func (s *Server) authenticateAPIKey(w http.ResponseWriter, r *http.Request, raw string) (*db.APIKey, bool) {
	if !strings.HasPrefix(raw, apiKeyPrefix) || len(raw) != len(apiKeyPrefix)+64 {
		writeErr(w, 401, "Invalid API key")
		return nil, false
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "Key storage unavailable")
		return nil, false
	}
	k, err := s.m.pg.AuthenticateAPIKey(r.Context(), apiKeyHash(raw))
	if err != nil {
		writeErr(w, 503, "Key storage unavailable")
		return nil, false
	}
	if k == nil || k.Owner != "ARTIFEX" {
		writeErr(w, 401, "Invalid or expired API key")
		return nil, false
	}
	return k, true
}

// apiKeyRouteScopes returns the scopes that authorise one API-key request, or
// nil when the route is outside the key surface. mcp:read/mcp:write cover the
// endpoints the remote MCP tools need (coverage, findings, task control, task
// creation) while the pre-existing tasks:* mappings are unchanged.
func apiKeyRouteScopes(method, path string) []string {
	if path == "/api/tasks" {
		if method == "GET" {
			return []string{scopeTasksRead, scopeMCPRead}
		}
		if method == "POST" {
			return []string{scopeTasksWrite, scopeMCPWrite}
		}
		return nil
	}
	if method == "GET" {
		if path == "/api/exploration/findings" {
			return []string{scopeMCPRead}
		}
		if id, ok := singleNumericSegment(path, "/api/exploration/findings/"); ok && id != "" {
			return []string{scopeMCPRead}
		}
	}
	if method == "PATCH" {
		if rest, ok := strings.CutPrefix(path, "/api/exploration/findings/"); ok {
			parts := strings.Split(rest, "/")
			if len(parts) == 2 && parts[1] == "status" {
				if id, err := strconv.ParseInt(parts[0], 10, 64); err == nil && id > 0 && strconv.FormatInt(id, 10) == parts[0] {
					return []string{scopeMCPWrite}
				}
			}
		}
	}
	if !strings.HasPrefix(path, "/api/tasks/") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/tasks/"), "/")

	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != parts[0] {
		return nil
	}
	if method == "POST" && len(parts) == 2 {
		switch parts[1] {
		case "cancel":
			return []string{scopeTasksWrite}
		case "control":
			return []string{scopeMCPWrite}
		}
		return nil
	}
	if method != "GET" {
		return nil
	}
	if len(parts) == 2 && parts[1] == "coverage" {
		return []string{scopeMCPRead}
	}
	if len(parts) == 1 || (len(parts) == 2 && (parts[1] == "status" || parts[1] == "report" || parts[1] == "findings")) {
		return []string{scopeTasksRead, scopeMCPRead}
	}
	if len(parts) == 3 && parts[1] == "findings" {
		fid, err := strconv.ParseInt(parts[2], 10, 64)
		if err == nil && fid > 0 && strconv.FormatInt(fid, 10) == parts[2] {
			return []string{scopeTasksRead, scopeMCPRead}
		}
	}
	return nil
}

// singleNumericSegment reports whether path is exactly prefix followed by one
// positive integer segment.
func singleNumericSegment(path, prefix string) (string, bool) {
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(path, prefix)
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != rest {
		return "", false
	}
	return rest, true
}

// requireAPIKeyTaskOwner enforces the same task-ownership boundary the /api/tasks
// middleware applies, for API-key requests on routes outside /api/tasks (the
// exploration findings surface). Admin JWT/cookie requests are unaffected.
func (s *Server) requireAPIKeyTaskOwner(w http.ResponseWriter, r *http.Request, taskID string) bool {
	key := apiKeyPrincipal(r)
	taskID = strings.TrimSpace(taskID)
	if key == nil || taskID == "" {
		return true
	}
	owned, err := s.m.pg.TaskOwnedBy(r.Context(), taskID, key.Owner)
	if err != nil {
		writeErr(w, 503, "Task storage unavailable")
		return false
	}
	if !owned {
		writeErr(w, 404, "Task not found")
		return false
	}
	return true
}

func (s *Server) taskStatusAPI(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "Task not found")
		return
	}
	dto := taskDTO(t, s.resolvedTaskStatus(t))
	writeJSON(w, 200, map[string]any{"id": dto.ID, "status": dto.Status, "paused": dto.Paused, "queued": dto.Queued})
}
