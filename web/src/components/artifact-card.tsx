"use client";
import * as React from "react";

import { DownloadIcon, ExternalLinkIcon, EyeIcon, FileCodeIcon, FileIcon, FileTextIcon, ImageIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Spinner } from "@/components/ui/spinner";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import {
  conversationPreviewCookie,
  fileTypeLabel,
  formatBytes,
  humanMime,
  isPreviewable,
  type PreviewKind,
  previewKindFor,
} from "@/lib/conversation-workspace";
import type { ArtifactMeta, ConversationPreviewKind } from "@/lib/types";

// PreviewTarget is either a registered artifact (artifactId) or a tree file (path).
export interface PreviewTarget {
  name: string;
  title?: string;
  mime: string;
  path?: string;
  artifactId?: number;
  preview?: ConversationPreviewKind;
}

export function targetPreviewKind(target: PreviewTarget): PreviewKind {
  return previewKindFor(target.name, target.preview);
}

function PreviewIcon({ name }: { name: string }) {
  const kind = previewKindFor(name);
  if (kind === "html") return <FileCodeIcon className="size-4 shrink-0 text-primary" />;
  if (kind === "image") return <ImageIcon className="size-4 shrink-0 text-primary" />;
  if (kind === "text") return <FileTextIcon className="size-4 shrink-0 text-primary" />;
  return <FileIcon className="size-4 shrink-0 text-muted-foreground" />;
}

function enablePreviewCookie() {
  if (typeof window === "undefined") return;
  const token = localStorage.getItem("artifex_token");
  if (!token) return;
  document.cookie = conversationPreviewCookie(token, window.location.protocol === "https:");
}

// openPreviewPage opens the sandboxed preview as a top-level page. Mock previews
// are data: URLs, which browsers refuse to navigate to, so they become blobs.
async function openPreviewPage(url: string) {
  let target = url;
  if (url.startsWith("data:")) {
    const html = await fetch(url).then((r) => r.text());
    target = URL.createObjectURL(new Blob([html], { type: "text/html" }));
  } else {
    enablePreviewCookie();
  }
  window.open(target, "_blank", "noopener,noreferrer");
}

function previewUrl(conversationId: number, target: PreviewTarget): string {
  enablePreviewCookie();
  if (target.artifactId != null) return api.conversationArtifactPreviewUrl(conversationId, target.artifactId);
  return api.conversationFilePreviewUrl(conversationId, target.path ?? target.name);
}

async function downloadTarget(conversationId: number, target: PreviewTarget) {
  if (target.artifactId != null)
    return api.downloadConversationArtifact(conversationId, target.artifactId, target.name);
  return api.downloadConversationFile(conversationId, target.path ?? target.name, target.name);
}

// PreviewBody renders the file itself: HTML only ever inside a sandboxed iframe.
function PreviewBody({
  kind,
  url,
  name,
  text,
  error,
}: {
  kind: PreviewKind;
  url: string;
  name?: string;
  text: string | null;
  error: string;
}) {
  "use no memo";
  const { t: swt } = useI18n();

  if (kind === "html") {
    return (
      <iframe
        key={url}
        src={url}
        title={name || swt("interface.m2918")}
        sandbox=""
        referrerPolicy="no-referrer"
        className="h-[62svh] w-full bg-white"
      />
    );
  }
  if (kind === "image") {
    return (
      <div className="flex h-[62svh] items-center justify-center overflow-auto p-2">
        {/* biome-ignore lint/performance/noImgElement: artifacts are arbitrary user files, not Next image assets */}
        <img src={url} alt={name ?? ""} className="max-h-full max-w-full object-contain" />
      </div>
    );
  }
  if (kind === "text") {
    return (
      <pre className="h-[62svh] overflow-auto p-3 text-xs whitespace-pre-wrap [overflow-wrap:anywhere]">
        {error ? error : (text ?? swt("interface.m2938"))}
      </pre>
    );
  }
  return <p className="text-muted-foreground p-6 text-sm">{swt("interface.m2940")}</p>;
}

// FilePreviewDialog renders HTML in a sandboxed iframe (opaque origin, no scripts,
// no same-origin access), images in an <img> and text as preformatted text. Agent
// HTML is never injected into the React DOM.
export function FilePreviewDialog({
  conversationId,
  target,
  open,
  onOpenChange,
}: {
  conversationId: number;
  target: PreviewTarget | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  "use no memo";
  const { t: swt } = useI18n();

  const kind = target ? targetPreviewKind(target) : "download";
  const url = target && open ? previewUrl(conversationId, target) : "";
  const [text, setText] = React.useState<string | null>(null);
  const [error, setError] = React.useState("");
  const [downloading, setDownloading] = React.useState(false);

  React.useEffect(() => {
    if (!open || !target || kind !== "text") return;
    let live = true;
    setText(null);
    setError("");
    api
      .conversationFileText(conversationId, target.path ?? target.name)
      .then((value) => live && setText(value))
      .catch((e: Error) => live && setError(e.message));
    return () => {
      live = false;
    };
  }, [open, target, kind, conversationId]);

  async function download() {
    if (!target || downloading) return;
    setDownloading(true);
    try {
      await downloadTarget(conversationId, target);
    } catch (e) {
      toast.error(swt("interface.m2936", { p0: (e as Error).message }));
    } finally {
      setDownloading(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[90svh] flex-col sm:max-w-5xl">
        <DialogHeader>
          <DialogTitle className="truncate">{target?.title ?? target?.name}</DialogTitle>
          <DialogDescription className="truncate">
            {target ? `${target.path ?? target.name} · ${target.mime ? humanMime(target.mime) : fileTypeLabel(target.name)}` : ""}
            {kind === "html" ? ` · ${swt("interface.m2935")}` : ""}
          </DialogDescription>
        </DialogHeader>
        <div className="min-h-0 flex-1 overflow-hidden rounded-md border bg-muted/20">
          <PreviewBody kind={kind} url={url} name={target?.name} text={text} error={error} />
        </div>
        <DialogFooter className="gap-2 sm:justify-between">
          <span className="text-muted-foreground text-xs">{target ? fileTypeLabel(target.name) : ""}</span>
          <div className="flex items-center gap-2">
            {kind === "html" && (
              <Button variant="outline" size="sm" onClick={() => void openPreviewPage(url)}>
                <ExternalLinkIcon data-icon="inline-start" />
                {swt("interface.m2920")}
              </Button>
            )}
            <Button size="sm" onClick={() => void download()} disabled={downloading}>
              {downloading ? <Spinner data-icon="inline-start" /> : <DownloadIcon data-icon="inline-start" />}
              {swt("interface.m2919")}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// ArtifactCard is the transcript card for one published file.
export function ArtifactCard({ conversationId, artifact }: { conversationId: number; artifact: ArtifactMeta }) {
  "use no memo";
  const { t: swt } = useI18n();

  const [open, setOpen] = React.useState(false);
  const [downloading, setDownloading] = React.useState(false);
  const target: PreviewTarget = {
    name: artifact.name,
    title: artifact.title,
    mime: artifact.mime,
    path: artifact.path,
    artifactId: artifact.artifact_id,
    preview: artifact.preview,
  };
  const previewable = isPreviewable(previewKindFor(artifact.name, artifact.preview));

  async function download() {
    if (downloading) return;
    setDownloading(true);
    try {
      await downloadTarget(conversationId, target);
    } catch (e) {
      toast.error(swt("interface.m2936", { p0: (e as Error).message }));
    } finally {
      setDownloading(false);
    }
  }

  return (
    <div className="my-2 mr-4 flex min-w-0 items-center gap-2.5 rounded-lg border bg-card px-3 py-2 shadow-sm">
      <PreviewIcon name={artifact.name} />
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm font-medium">{artifact.title ?? artifact.name}</div>
        <div className="text-muted-foreground truncate font-mono text-[11px]">
          {artifact.path} · {formatBytes(artifact.size)} · {humanMime(artifact.mime)}
        </div>
      </div>
      {previewable && (
        <Button variant="outline" size="sm" onClick={() => setOpen(true)}>
          <EyeIcon data-icon="inline-start" />
          {swt("interface.m2918")}
        </Button>
      )}
      <Button variant="outline" size="sm" onClick={() => void download()} disabled={downloading}>
        {downloading ? <Spinner data-icon="inline-start" /> : <DownloadIcon data-icon="inline-start" />}
        {swt("interface.m2919")}
      </Button>
      <FilePreviewDialog conversationId={conversationId} target={target} open={open} onOpenChange={setOpen} />
    </div>
  );
}
