"use client";
import * as React from "react";

import {
  ChevronDownIcon,
  ChevronRightIcon,
  DownloadIcon,
  EyeIcon,
  FileCodeIcon,
  FileIcon,
  FileTextIcon,
  FolderIcon,
  FolderOpenIcon,
  ImageIcon,
  Loader2Icon,
  RefreshCwIcon,
  Trash2Icon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import { FilePreviewDialog, type PreviewTarget } from "@/components/artifact-card";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import {
  cleanPreviewReset,
  fileTypeLabel,
  formatBytes,
  humanMime,
  isPreviewable,
  previewKindFor,
  sortEntries,
  toggleExpanded,
  visibleTreeRows,
} from "@/lib/conversation-workspace";
import type { ConversationArtifact, ConversationWorkspaceEntry, ConversationWorkspaceStats } from "@/lib/types";
import { cn } from "@/lib/utils";

function EntryIcon({ entry }: { entry: ConversationWorkspaceEntry }) {
  if (entry.dir) return <FolderIcon className="size-3.5 shrink-0 text-amber-500" />;
  const kind = previewKindFor(entry.name, entry.preview);
  if (kind === "html") return <FileCodeIcon className="size-3.5 shrink-0 text-primary" />;
  if (kind === "image") return <ImageIcon className="size-3.5 shrink-0 text-primary" />;
  if (kind === "text") return <FileTextIcon className="size-3.5 shrink-0 text-muted-foreground" />;
  return <FileIcon className="size-3.5 shrink-0 text-muted-foreground" />;
}

// TreeChevron shows the folder state and reserves the chevron slot for files.
function TreeChevron({ entry, open }: { entry: ConversationWorkspaceEntry; open: boolean }) {
  if (!entry.dir) return <span className="w-3 shrink-0" />;
  if (open) return <ChevronDownIcon className="text-muted-foreground size-3 shrink-0" />;
  return <ChevronRightIcon className="text-muted-foreground size-3 shrink-0" />;
}

// WorkspacePanel is the right-docked tree of the conversation workspace: published
// artifacts, every writable file and the cleanup action.
export function WorkspacePanel({
  conversationId,
  conversationTitle,
  running,
  activityCount,
  className,
  onClose,
}: {
  conversationId: number;
  conversationTitle: string;
  running: boolean;
  activityCount?: number;
  className?: string;
  onClose?: () => void;
}) {
  "use no memo";
  const { t: swt } = useI18n();

  const [listings, setListings] = React.useState<Record<string, ConversationWorkspaceEntry[]>>({});
  const [expanded, setExpanded] = React.useState<string[]>([]);
  const [stats, setStats] = React.useState<ConversationWorkspaceStats | null>(null);
  const [artifacts, setArtifacts] = React.useState<ConversationArtifact[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [refreshing, setRefreshing] = React.useState(false);
  const [error, setError] = React.useState("");
  const [cleanOpen, setCleanOpen] = React.useState(false);
  const [cleaning, setCleaning] = React.useState(false);
  const [preview, setPreview] = React.useState<PreviewTarget | null>(null);
  const [previewOpen, setPreviewOpen] = React.useState(false);
  const requestSeq = React.useRef(0);
  const artifactRequestSeq = React.useRef(0);

  const loadDir = React.useCallback(
    async (dir: string, bump = false) => {
      const token = bump ? ++requestSeq.current : requestSeq.current;
      const listing = await api.conversationWorkspace(conversationId, dir);
      if (token !== requestSeq.current) return null;
      setListings((prev) => ({ ...prev, [dir]: sortEntries(listing.entries) }));
      if (dir === "") setStats(listing.stats);
      return listing;
    },
    [conversationId],
  );

  const loadArtifacts = React.useCallback(async () => {
    const token = ++artifactRequestSeq.current;
    const items = await api.conversationArtifacts(conversationId);
    // Artifact and directory loads have independent sequences: a directory
    // expansion must not discard a late artifact response, while a newer
    // artifact refresh (or another conversation) still invalidates this one.
    if (token !== artifactRequestSeq.current) return null;
    setArtifacts(items);
    return items;
  }, [conversationId]);

  const refresh = React.useCallback(
    async (bump = true) => {
      if (bump) setRefreshing(true);
      try {
        await Promise.all([loadDir("", bump), loadArtifacts(), ...expanded.map((dir) => loadDir(dir, false))]);
        setError("");
      } catch (e) {
        setError((e as Error).message);
      } finally {
        if (bump) setRefreshing(false);
        setLoading(false);
      }
    },
    [loadDir, loadArtifacts, expanded],
  );

  // Reset when the thread changes, then load the root listing.
  React.useEffect(() => {
    requestSeq.current += 1;
    artifactRequestSeq.current += 1;
    setListings({});
    setExpanded([]);
    setStats(null);
    setArtifacts([]);
    setError("");
    setLoading(true);
    void refresh(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [conversationId]);

  // A finished turn (or a new artifact activity) is the signal that the agent may
  // have written files; refresh then, when the panel is visible.
  const lastActivity = React.useRef(activityCount ?? 0);
  React.useEffect(() => {
    if (activityCount === undefined) return;
    if (activityCount === lastActivity.current) return;
    lastActivity.current = activityCount;
    void refresh();
  }, [activityCount, refresh]);
  const lastRunning = React.useRef(running);
  React.useEffect(() => {
    if (lastRunning.current && !running) void refresh();
    lastRunning.current = running;
  }, [running, refresh]);

  function toggle(dir: string) {
    const next = toggleExpanded(expanded, dir);
    setExpanded(next);
    if (next.includes(dir) && !listings[dir]) {
      void loadDir(dir, true).catch((e: Error) => setError(e.message));
    }
  }

  function chooseFile(entry: ConversationWorkspaceEntry) {
    if (entry.dir) {
      toggle(entry.path);
      return;
    }
    const target: PreviewTarget = {
      name: entry.name,
      path: entry.path,
      mime: "",
      preview: previewKindFor(entry.name, entry.preview),
    };
    if (isPreviewable(previewKindFor(entry.name, entry.preview))) {
      setPreview(target);
      setPreviewOpen(true);
      return;
    }
    void downloadFile(entry.path, entry.name);
  }

  async function downloadFile(path: string, name: string) {
    try {
      await api.downloadConversationFile(conversationId, path, name);
    } catch (e) {
      toast.error(swt("interface.m2936", { p0: (e as Error).message }));
    }
  }

  async function downloadArtifact(artifact: ConversationArtifact) {
    try {
      await api.downloadConversationArtifact(conversationId, artifact.id, artifact.name);
    } catch (e) {
      toast.error(swt("interface.m2936", { p0: (e as Error).message }));
    }
  }

  async function clean() {
    if (cleaning) return;
    setCleaning(true);
    try {
      const result = await api.cleanConversationWorkspace(conversationId);
      const reset = cleanPreviewReset();
      setListings(reset.listings);
      setExpanded(reset.expanded);
      setPreview(reset.selected);
      setPreviewOpen(false);
      setCleanOpen(false);
      if (result.errors.length > 0) {
        toast.error(swt("interface.m2946", { p0: String(result.errors.length) }));
      } else {
        toast.success(swt("interface.m2933", { p0: String(result.removed_files) }));
      }
      await refresh(false);
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setCleaning(false);
    }
  }

  const rows = visibleTreeRows(listings, expanded);
  const empty = !loading && rows.length === 0;
  const statsLabel = stats ? swt("interface.m2934", { p0: String(stats.files), p1: formatBytes(stats.bytes) }) : "";

  return (
    <section
      className={cn("flex min-h-0 min-w-0 flex-col bg-background", className)}
      aria-label={swt("interface.m2921")}
    >
      <div className="flex items-center gap-1.5 border-b px-2.5 py-2">
        <FolderOpenIcon className="size-4 shrink-0 text-muted-foreground" />
        <span className="min-w-0 flex-1 truncate text-sm font-medium">{swt("interface.m2921")}</span>
        <Button
          size="icon-sm"
          variant="ghost"
          onClick={() => void refresh()}
          disabled={refreshing}
          title={swt("interface.m2922")}
          aria-label={swt("interface.m2922")}
        >
          {refreshing ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
        </Button>
        <Button
          size="icon-sm"
          variant="ghost"
          onClick={() => setCleanOpen(true)}
          disabled={running || cleaning}
          title={running ? swt("interface.m2931") : swt("interface.m2923")}
          aria-label={swt("interface.m2923")}
          className="text-muted-foreground hover:text-destructive"
        >
          <Trash2Icon />
        </Button>
        {onClose && (
          <Button
            size="icon-sm"
            variant="ghost"
            onClick={onClose}
            title={swt("interface.m2939")}
            aria-label={swt("interface.m2939")}
          >
            <XIcon />
          </Button>
        )}
      </div>

      <div className="min-h-0 flex-1 overflow-auto px-1.5 py-2">
        {error && (
          <p className="text-destructive px-1 pb-2 text-xs" role="alert">
            {swt("interface.m2932", { p0: error })}
          </p>
        )}
        {artifacts.length > 0 && (
          <div className="mb-2">
            <div className="text-muted-foreground px-1 pb-1 text-[10px] font-medium tracking-wide uppercase">
              {swt("interface.m2941")}
            </div>
            {artifacts.map((artifact) => {
              const previewTarget: PreviewTarget = {
                name: artifact.name,
                title: artifact.title,
                path: artifact.path,
                artifactId: artifact.id,
                mime: artifact.mime,
                preview: artifact.preview,
              };
              const previewable = isPreviewable(previewKindFor(artifact.name, artifact.preview));
              const select = () => {
                if (!previewable) {
                  void downloadArtifact(artifact);
                  return;
                }
                setPreview(previewTarget);
                setPreviewOpen(true);
              };
              return (
                <div
                  key={artifact.id}
                  className="flex min-w-0 items-center gap-1.5 rounded px-1 py-1 hover:bg-accent/60"
                >
                  <button
                    type="button"
                    className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
                    title={`${artifact.path} · ${humanMime(artifact.mime)}`}
                    onClick={select}
                  >
                    <FileCodeIcon className="size-3.5 shrink-0 text-primary" />
                    <span className="min-w-0 flex-1 truncate text-xs">{artifact.title || artifact.name}</span>
                    <span className="text-muted-foreground shrink-0 text-[10px] tabular-nums">
                      {formatBytes(artifact.size)}
                    </span>
                  </button>
                  {previewable && (
                    <button
                      type="button"
                      className="text-muted-foreground hover:text-foreground shrink-0"
                      title={swt("interface.m2918")}
                      aria-label={`${swt("interface.m2918")} ${artifact.name}`}
                      onClick={select}
                    >
                      <EyeIcon className="size-3.5" />
                    </button>
                  )}
                  <button
                    type="button"
                    className="text-muted-foreground hover:text-foreground shrink-0"
                    title={swt("interface.m2919")}
                    aria-label={`${swt("interface.m2919")} ${artifact.name}`}
                    onClick={() => void downloadArtifact(artifact)}
                  >
                    <DownloadIcon className="size-3.5" />
                  </button>
                </div>
              );
            })}
          </div>
        )}

        <div className="text-muted-foreground flex items-center justify-between px-1 pb-1 text-[10px] font-medium tracking-wide uppercase">
          <span>{swt("interface.m2942")}</span>
          {stats?.truncated && <span className="normal-case">…</span>}
        </div>
        {loading && (
          <div className="flex items-center gap-2 px-1 py-3 text-xs text-muted-foreground">
            <Spinner className="size-3" /> {swt("interface.m2938")}
          </div>
        )}
        {empty && (
          <div className="px-1 py-6 text-center">
            <FolderIcon className="text-muted-foreground/40 mx-auto size-6" />
            <p className="mt-1 text-xs font-medium">{swt("interface.m2929")}</p>
            <p className="text-muted-foreground mt-0.5 text-[11px]">{swt("interface.m2930")}</p>
          </div>
        )}
        {!loading && !empty && (
          <ul className="flex min-w-0 flex-col">
            {rows.map(({ entry, depth }) => (
              <li key={entry.path} className="min-w-0">
                <div
                  className="group flex min-w-0 items-center gap-1 rounded px-1 py-0.5 hover:bg-accent/60"
                  style={{ paddingLeft: 4 + depth * 12 }}
                >
                  <button
                    type="button"
                    className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
                    title={
                      entry.dir
                        ? entry.path
                        : `${entry.path} · ${fileTypeLabel(entry.name)} · ${formatBytes(entry.size)}`
                    }
                    onClick={() => chooseFile(entry)}
                  >
                    <TreeChevron entry={entry} open={expanded.includes(entry.path)} />
                    <EntryIcon entry={entry} />
                    <span className="min-w-0 flex-1 truncate text-xs">{entry.name}</span>
                    {!entry.dir && (
                      <span className="text-muted-foreground shrink-0 text-[10px] tabular-nums">
                        {formatBytes(entry.size)}
                      </span>
                    )}
                  </button>
                  {!entry.dir && (
                    <>
                      <button
                        type="button"
                        className="text-muted-foreground hover:text-foreground shrink-0 opacity-0 group-hover:opacity-100 focus-visible:opacity-100"
                        title={swt("interface.m2944")}
                        aria-label={`${swt("interface.m2944")} ${entry.name}`}
                        onClick={() => chooseFile(entry)}
                      >
                        <EyeIcon className="size-3.5" />
                      </button>
                      <button
                        type="button"
                        className="text-muted-foreground hover:text-foreground shrink-0 opacity-0 group-hover:opacity-100 focus-visible:opacity-100"
                        title={swt("interface.m2919")}
                        aria-label={`${swt("interface.m2919")} ${entry.name}`}
                        onClick={() => void downloadFile(entry.path, entry.name)}
                      >
                        <DownloadIcon className="size-3.5" />
                      </button>
                    </>
                  )}
                </div>
                {entry.dir && expanded.includes(entry.path) && !listings[entry.path] && (
                  <div
                    className="text-muted-foreground flex items-center gap-1 px-2 py-1 text-[10px]"
                    style={{ paddingLeft: 20 + depth * 12 }}
                  >
                    <Spinner className="size-3" /> {swt("interface.m2938")}
                  </div>
                )}
              </li>
            ))}
          </ul>
        )}
      </div>

      <div className="flex flex-wrap items-center gap-1.5 border-t px-2.5 py-1.5">
        <Badge variant="outline" className="px-1.5 py-0 text-[10px] tabular-nums">
          {statsLabel}
        </Badge>
        {artifacts.length > 0 && (
          <Badge variant="secondary" className="px-1.5 py-0 text-[10px] tabular-nums">
            {swt("interface.m2917")} {artifacts.length}
          </Badge>
        )}
        <span
          className="text-muted-foreground ml-auto max-w-[55%] min-w-0 truncate text-[10px]"
          title={conversationTitle}
        >
          {conversationTitle}
        </span>
      </div>

      <FilePreviewDialog
        conversationId={conversationId}
        target={preview}
        open={previewOpen}
        onOpenChange={setPreviewOpen}
      />

      <AlertDialog open={cleanOpen} onOpenChange={setCleanOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{swt("interface.m2924")}</AlertDialogTitle>
            <AlertDialogDescription className="space-y-2">
              <span className="block">{swt("interface.m2925")}</span>
              <span className="block font-medium text-foreground">{conversationTitle}</span>
              <span className="block tabular-nums">{statsLabel}</span>
              <span className="block text-[11px]">{swt("interface.m2945")}</span>
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={cleaning}>{swt("interface.m2926")}</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              disabled={cleaning}
              onClick={(event) => {
                event.preventDefault();
                void clean();
              }}
            >
              {cleaning ? (
                <Loader2Icon data-icon="inline-start" className="animate-spin" />
              ) : (
                <Trash2Icon data-icon="inline-start" />
              )}
              {cleaning ? swt("interface.m2928") : swt("interface.m2927")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
