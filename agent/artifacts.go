package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
)

// ArtifactRef is one workspace file published to a conversation transcript.
type ArtifactRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Mime string `json:"mime"`
}

// ArtifactPublisher persists a file written under root and returns its card
// identity. The server wires it for chat turns only (it owns the DB + workspace
// confinement); nil disables the tool.
type ArtifactPublisher func(ctx context.Context, root, relPath, title string) (ArtifactRef, error)

type artifactPublisherKey struct{}
type workspaceRootKey struct{}

// WithArtifactPublisher attaches the publisher used by the publish_artifact tool.
func WithArtifactPublisher(ctx context.Context, fn ArtifactPublisher) context.Context {
	return context.WithValue(ctx, artifactPublisherKey{}, fn)
}

// WithWorkspaceRoot overrides the per-session working directory. Chat turns use it
// so every participant of one conversation shares that conversation's workspace.
func WithWorkspaceRoot(ctx context.Context, root string) context.Context {
	return context.WithValue(ctx, workspaceRootKey{}, root)
}

// WorkspaceRootFrom reports the workspace override, or "" when none is attached.
func WorkspaceRootFrom(ctx context.Context) string {
	if v, ok := ctx.Value(workspaceRootKey{}).(string); ok {
		return v
	}
	return ""
}

func artifactPublisherFrom(ctx context.Context) ArtifactPublisher {
	if v, ok := ctx.Value(artifactPublisherKey{}).(ArtifactPublisher); ok {
		return v
	}
	return nil
}

// artifactTool publishes a file the agent already wrote into its workspace, so the
// user can preview or download it from the transcript instead of locating a host
// path. Re-publishing the same path refreshes the existing card.
func artifactTool() actool.CoreTool {
	return writeTool("publish_artifact",
		"Publish a file from your workspace to the user's conversation. Call this after writing a deliverable (report.html, an image, CSV, PDF) so the chat shows a card with download and, for HTML, an inline sandboxed preview. path is relative to the working directory. HTML must be one self-contained file: inline CSS/SVG only, no scripts or external resources (they are blocked). Re-publishing the same path refreshes that artifact's card.",
		obj(map[string]any{
			"path":  str("Workspace-relative file path, for example report.html"),
			"title": str("Optional short label shown on the artifact card"),
		}, "path"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var req struct {
				Path  string `json:"path"`
				Title string `json:"title"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return actool.Errorf(fmt.Sprintf("Invalid arguments: %v", err)), nil
			}
			publish := artifactPublisherFrom(ctx)
			if publish == nil {
				return actool.Errorf("publish_artifact is only available in a chat conversation"), nil
			}
			rel := strings.TrimSpace(req.Path)
			if rel == "" {
				return actool.Errorf("path is required"), nil
			}
			if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") {
				return actool.Errorf("path must be relative to the working directory"), nil
			}
			root := WorkspaceRootFrom(ctx)
			if root == "" {
				return actool.Errorf("this session has no workspace"), nil
			}
			ref, err := publish(ctx, root, rel, strings.TrimSpace(req.Title))
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(map[string]any{
				"artifact": ref,
				"note":     "Published. The user can download it and preview HTML inline.",
			})
		})
}
