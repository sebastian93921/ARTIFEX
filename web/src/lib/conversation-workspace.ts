// Pure helpers for the chat workspace sidebar and transcript artifact cards.
// Kept free of React so behaviour is unit-testable with node:test.

export type PreviewKind = "html" | "image" | "text" | "download";

export interface WorkspaceEntryLike {
  name: string;
  path: string;
  dir: boolean;
  size: number;
  mtime: number;
  preview?: PreviewKind;
  too_large?: boolean;
}

export interface WorkspaceStats {
  files: number;
  dirs: number;
  bytes: number;
  artifacts: number;
  truncated?: boolean;
}

// Mirrors the backend limits (server/conversation_artifacts.go).
export const WORKSPACE_MAX_ARTIFACT_FILES = 200;
export const WORKSPACE_MAX_ARTIFACT_BYTES = 25 * 1024 * 1024;

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "0 B";
  if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(1)} GB`;
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KB`;
  return `${n} B`;
}

const extensionKinds: Record<string, PreviewKind> = {
  html: "html",
  htm: "html",
  png: "image",
  jpg: "image",
  jpeg: "image",
  gif: "image",
  webp: "image",
  svg: "image",
  txt: "text",
  log: "text",
  md: "text",
  markdown: "text",
  json: "text",
  csv: "text",
  xml: "text",
  yaml: "text",
  yml: "text",
  pdf: "download",
};

export function fileExtension(name: string): string {
  const base = name.split("/").pop() ?? name;
  const dot = base.lastIndexOf(".");
  return dot > 0 ? base.slice(dot + 1).toLowerCase() : "";
}

// previewKindFor prefers the backend's classification and falls back to the
// extension, so a tree entry and a registered artifact agree on how to open.
export function previewKindFor(name: string, declared?: string): PreviewKind {
  if (declared === "html" || declared === "image" || declared === "text" || declared === "download") return declared;
  return extensionKinds[fileExtension(name)] ?? "download";
}

export function isPreviewable(kind: PreviewKind): boolean {
  return kind !== "download";
}

// artifactTitle never renders a blank card: an empty or whitespace-only published
// title falls back to the file name.
export function artifactTitle(title: string | null | undefined, name: string): string {
  const trimmed = (title ?? "").trim();
  return trimmed || name;
}

// previewRequestKey is the stable identity of a preview target. The dialog keys
// ticket acquisition on it so a late response for a previous target can never
// replace the file the user is looking at now.
export function previewRequestKey(target: { artifactId?: number; path?: string; name: string }): string {
  if (target.artifactId != null) return `artifact:${target.artifactId}`;
  return `file:${target.path ?? target.name}`;
}

export type PreviewWindowOpener = (url: string, target: string, features: string) => unknown;

// openPreviewTicket awaits the short-lived preview ticket, then opens the file
// as a new top-level page without handing the opener to that page. A ticket
// failure rejects, so the caller can surface it instead of a dead link.
export async function openPreviewTicket(loadUrl: () => Promise<string>, opener?: PreviewWindowOpener): Promise<void> {
  const url = await loadUrl();
  const open = opener ?? ((u: string, t: string, f: string) => window.open(u, t, f));
  open(url, "_blank", "noopener,noreferrer");
}

export function fileTypeLabel(name: string): string {
  const ext = fileExtension(name);
  switch (ext) {
    case "html":
    case "htm":
      return "HTML";
    case "md":
    case "markdown":
      return "Markdown";
    case "txt":
    case "log":
      return "Text";
    case "json":
      return "JSON";
    case "csv":
      return "CSV";
    case "xml":
      return "XML";
    case "yaml":
    case "yml":
      return "YAML";
    case "png":
    case "jpg":
    case "jpeg":
    case "gif":
    case "webp":
    case "svg":
      return `${ext.toUpperCase()} image`;
    case "pdf":
      return "PDF";
    case "zip":
      return "ZIP";
    case "":
      return "File";
    default:
      return ext.toUpperCase();
  }
}

export function humanMime(mime: string): string {
  if (!mime) return "File";
  if (mime === "text/html") return "HTML";
  if (mime.startsWith("image/")) return `${mime.slice(6).toUpperCase()} image`;
  if (mime === "application/pdf") return "PDF";
  if (mime === "application/octet-stream") return "File";
  const sub = mime.split("/").pop() ?? mime;
  return sub.toUpperCase();
}

export function joinWorkspacePath(dir: string, name: string): string {
  const clean = dir.replace(/^\/+|\/+$/g, "");
  return clean ? `${clean}/${name}` : name;
}

export function parentWorkspacePath(path: string): string {
  const clean = path.replace(/^\/+|\/+$/g, "");
  const at = clean.lastIndexOf("/");
  return at > 0 ? clean.slice(0, at) : "";
}

export function isWorkspaceRoot(path: string): boolean {
  return path.replace(/^\/+|\/+$/g, "") === "";
}

export function workspaceBreadcrumb(path: string): string[] {
  return path
    .replace(/^\/+|\/+$/g, "")
    .split("/")
    .filter(Boolean);
}

// sortEntries mirrors the backend: folders first, then case-insensitive names.
export function sortEntries<T extends { name: string; dir: boolean }>(entries: T[]): T[] {
  return [...entries].sort((a, b) => {
    if (a.dir !== b.dir) return a.dir ? -1 : 1;
    return a.name.toLowerCase().localeCompare(b.name.toLowerCase());
  });
}

export function fileNameFromPath(path: string): string {
  return path.split("/").pop() ?? path;
}

// toggleExpanded adds/removes one folder from the open set.
export function toggleExpanded(expanded: readonly string[], dir: string): string[] {
  return expanded.includes(dir) ? expanded.filter((item) => item !== dir) : [...expanded, dir];
}

export interface TreeRow<T> {
  entry: T;
  depth: number;
}

// visibleTreeRows flattens the loaded listings into the rows to render: children
// of the root, then children of every expanded folder (recursively, in order).
export function visibleTreeRows<T extends WorkspaceEntryLike>(
  listings: Record<string, T[]>,
  expanded: readonly string[],
): TreeRow<T>[] {
  const rows: TreeRow<T>[] = [];
  const walk = (dir: string, depth: number) => {
    for (const entry of sortEntries(listings[dir] ?? [])) {
      rows.push({ entry, depth });
      if (entry.dir && expanded.includes(entry.path)) walk(entry.path, depth + 1);
    }
  };
  walk("", 0);
  return rows;
}

// cleanPreviewReset is the state after a confirmed cleanup: nothing selected,
// nothing cached, every folder collapsed.
export function cleanPreviewReset(): { listings: Record<string, never[]>; expanded: string[]; selected: null } {
  return { listings: {}, expanded: [], selected: null };
}
