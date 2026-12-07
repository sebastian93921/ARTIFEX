package server

import (
	"errors"
	"github.com/sebastian93921/artifex/locale"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/sebastian93921/artifex/db"
)

const (
	maxTaskNameRunes           = 200
	maxTaskMetadataRequestSize = 16 << 10
)

// updateTaskMetadata changes list-only task metadata. It intentionally does not
// touch lifecycle state, scheduling, or the task's immutable description/goal.
func (s *Server) updateTaskMetadata(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if _, ok := s.m.Task(taskID); !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTaskMetadataRequestSize)
	var request struct {
		Name   *string `json:"name"`
		Pinned *bool   `json:"pinned"`
		// AutoRedteam overrides the global full-auto-red-team switch for this
		// task: "" = inherit, "on" = force on (still requires the global risk
		// acknowledgement), "off" = force off.
		AutoRedteam *string `json:"auto_redteam"`
	}
	if err := decode(w, r, &request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "Request body is too large")
		} else {
			writeError(w, http.StatusBadRequest, err)
		}
		return
	}
	if request.Name == nil && request.Pinned == nil && request.AutoRedteam == nil {
		writeErr(w, http.StatusBadRequest, "Provide at least name, pinned, or auto_redteam")
		return
	}
	if request.AutoRedteam != nil {
		v, err := db.NormalizeAutoRedteam(*request.AutoRedteam)
		if err != nil {
			writeErr(w, http.StatusBadRequest, locale.Text(responseLanguage(w), err.Error()))
			return
		}
		request.AutoRedteam = &v
	}
	if request.Name != nil {
		name := strings.TrimSpace(*request.Name)
		if name == "" {
			writeErr(w, http.StatusBadRequest, "Task name must not be empty")
			return
		}
		if utf8.RuneCountInString(name) > maxTaskNameRunes {
			writeErr(w, http.StatusBadRequest, locale.Text(responseLanguage(w), "Task name must be at most %d characters", maxTaskNameRunes))
			return
		}
		request.Name = &name
	}
	task, err := s.m.UpdateTaskMetadata(taskID, db.TaskPatch{Name: request.Name, Pinned: request.Pinned, AutoRedteam: request.AutoRedteam})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if task == nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, taskDTO(task, s.resolvedTaskStatus(task)))
}
