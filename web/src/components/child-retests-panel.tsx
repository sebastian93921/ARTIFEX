"use client";

import { translate as swt } from "@/i18n/runtime";
import { useI18n } from "@/i18n";
import * as React from "react";

import { ChevronDownIcon, ChevronRightIcon, ListChecksIcon, SquareIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { api } from "@/lib/api";
import {
  childRetestConversationHref,
  childRetestCounts,
  childRetestEffectiveStatus,
  childRetestEvidence,
  childRetestFindingHref,
  childRetestIsActive,
  childRetestLabel,
  childRetestOrder,
  childRetestPollStep,
  childRetestProgress,
  childRetestTone,
} from "@/lib/child-retests";
import type { ConversationRetest } from "@/lib/types";
import { cn } from "@/lib/utils";

const POLL_MS = 2000;

// labelText maps a queue status or verdict to its translated badge text.
function labelText(label: ReturnType<typeof childRetestLabel>): string {
  switch (label) {
    case "pending":
      return swt("interface.m2216");
    case "running":
      return swt("interface.m0330");
    case "completed":
      return swt("interface.m0809");
    case "failed":
      return swt("interface.m2217");
    case "stopped":
      return swt("interface.m2218");
    case "skipped":
      return swt("interface.m2906");
    case "reproduced":
      return swt("interface.m2219");
    case "fixed":
      return swt("interface.m2220");
    case "inconclusive":
      return swt("interface.m2221");
  }
}

// ChildRetestsPanel shows the sequential retests a chat queued: status, verdict,
// evidence preview and links to each child conversation and the finding.
export function ChildRetestsPanel({
  conversationId,
  activityRevision,
  onOpenConversation,
}: {
  conversationId: number;
  // Monotonic marker for the parent chat's loaded steps. A settled panel reloads
  // when it moves so a batch queued later is discovered.
  activityRevision: number;
  onOpenConversation: (id: number) => void;
}) {
  "use no memo";
  const { t: swt } = useI18n();

  const [items, setItems] = React.useState<ConversationRetest[]>([]);
  const [collapsed, setCollapsed] = React.useState(false);
  const [stopping, setStopping] = React.useState(false);
  const requestSeq = React.useRef(0);
  const itemsRef = React.useRef<ConversationRetest[]>([]);
  const latestRevision = React.useRef(activityRevision);
  const observedRevision = React.useRef(activityRevision);

  const load = React.useCallback(async () => {
    const seq = ++requestSeq.current;
    const revision = latestRevision.current;
    try {
      const rows = await api.conversationRetests(conversationId);
      if (seq !== requestSeq.current) return;
      const ordered = childRetestOrder(rows);
      itemsRef.current = ordered;
      observedRevision.current = revision;
      setItems(ordered);
    } catch {
      // A transient poll failure keeps the last rendered queue.
    }
  }, [conversationId]);

  React.useEffect(() => {
    setItems([]);
    itemsRef.current = [];
    setCollapsed(false);
    void load();
    return () => {
      requestSeq.current++;
    };
  }, [load]);

  const active = items.some(childRetestIsActive);

  // A later batch may be queued after this panel's list settled — including
  // while it renders nothing — so a new activity revision forces one reload.
  // While rows are still active the interval below covers it; once they settle,
  // the same check runs again because `active` changed.
  React.useEffect(() => {
    latestRevision.current = activityRevision;
    if (active) return;
    if (observedRevision.current === activityRevision) return;
    void load();
  }, [active, activityRevision, load]);

  // Poll on a fixed interval while the queue can still advance. The next tick is
  // re-armed from inside the running tick, so an unchanged response never stops
  // the loop; only terminal rows (or unmount) clear the timer.
  React.useEffect(() => {
    if (!active) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const tick = async () => {
      await load();
      if (cancelled) return;
      const step = childRetestPollStep({
        items: itemsRef.current,
        activityRevision: latestRevision.current,
        observedRevision: observedRevision.current,
      });
      if (step.reschedule) timer = setTimeout(() => void tick(), POLL_MS);
    };
    timer = setTimeout(() => void tick(), POLL_MS);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [active, load]);

  if (items.length === 0) return null;

  const counts = childRetestCounts(items);
  const progress = childRetestProgress(items);

  async function stopQueue() {
    if (stopping) return;
    setStopping(true);
    try {
      await api.stopConversationRetests(conversationId);
      await load();
    } catch (e) {
      toast.error(swt("interface.m2914", { p0: (e as Error).message }));
    } finally {
      setStopping(false);
    }
  }

  return (
    <div className="border-b bg-muted/20">
      <div className="flex min-w-0 flex-wrap items-center gap-2 px-4 py-2">
        <button
          type="button"
          className="flex min-w-0 items-center gap-1.5 text-sm font-medium"
          onClick={() => setCollapsed((value) => !value)}
          aria-expanded={!collapsed}
        >
          {collapsed ? <ChevronRightIcon className="size-4 shrink-0" /> : <ChevronDownIcon className="size-4 shrink-0" />}
          <ListChecksIcon className="text-muted-foreground size-4 shrink-0" />
          {swt("interface.m2907")}
        </button>
        <Badge variant="outline" className="px-1.5 py-0 text-[10px] tabular-nums">
          {swt("interface.m2908", { p0: progress.done, p1: progress.total })}
        </Badge>
        {counts.reproduced > 0 && (
          <Badge variant="destructive" className="px-1.5 py-0 text-[10px] tabular-nums">
            {swt("interface.m2219")} {counts.reproduced}
          </Badge>
        )}
        {counts.fixed > 0 && (
          <Badge variant="secondary" className="px-1.5 py-0 text-[10px] tabular-nums">
            {swt("interface.m2220")} {counts.fixed}
          </Badge>
        )}
        {counts.failed > 0 && (
          <Badge variant="outline" className="text-destructive px-1.5 py-0 text-[10px] tabular-nums">
            {swt("interface.m2217")} {counts.failed}
          </Badge>
        )}
        {active && (
          <Button
            size="sm"
            variant="ghost"
            className="ml-auto"
            disabled={stopping}
            onClick={() => void stopQueue()}
            title={swt("interface.m2911")}
          >
            {stopping ? <Spinner data-icon="inline-start" aria-hidden="true" /> : <SquareIcon data-icon="inline-start" className="size-3 fill-current" />}
            {stopping ? swt("interface.m2912") : swt("interface.m2911")}
          </Button>
        )}
      </div>
      {!collapsed && (
        <ul className="flex min-w-0 flex-col gap-1.5 px-4 pb-2">
          {items.map((item) => {
            const evidence = childRetestEvidence(item);
            const childHref = childRetestConversationHref(item);
            return (
              <li key={item.id} className="flex min-w-0 flex-col gap-1 rounded-md border bg-background p-2">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <Badge variant={childRetestTone(item)} className="shrink-0 px-1.5 py-0 text-[10px]">
                    {labelText(childRetestLabel(item))}
                  </Badge>
                  <span className="shrink-0 font-mono text-[11px] text-muted-foreground">#{item.position}</span>
                  <a
                    href={childRetestFindingHref(item)}
                    className="min-w-0 max-w-72 truncate text-xs font-medium hover:underline"
                    title={swt("interface.m2910")}
                  >
                    #{item.finding_id}
                    {item.finding_title ? ` · ${item.finding_title}` : ""}
                  </a>
                  {item.finding_severity && (
                    <span className="text-muted-foreground shrink-0 text-[10px] uppercase">{item.finding_severity}</span>
                  )}
                  {childHref && (
                    <Button asChild size="sm" variant="ghost" className="ml-auto h-6 shrink-0 px-2 text-xs">
                      <a
                        href={childHref}
                        onClick={(event) => {
                          // Keep the SPA on one page: switch the open conversation instead of reloading.
                          event.preventDefault();
                          onOpenConversation(item.conversation_id as number);
                        }}
                      >
                        {swt("interface.m2909")}
                      </a>
                    </Button>
                  )}
                </div>
                {item.summary && (
                  <p className="whitespace-pre-wrap break-words text-xs">{item.summary}</p>
                )}
                {item.error && (
                  <p
                    className={cn(
                      "whitespace-pre-wrap break-words text-xs",
                      childRetestEffectiveStatus(item) === "failed" && "text-destructive",
                    )}
                  >
                    {item.error}
                  </p>
                )}
                {evidence.text && (
                  <details className="min-w-0">
                    <summary className="cursor-pointer text-xs">{swt("interface.m2913")}</summary>
                    <pre className="mt-1 max-h-48 overflow-auto whitespace-pre-wrap break-words rounded bg-muted/40 p-2 text-[11px]">
                      {evidence.text}
                    </pre>
                    {evidence.truncated && (
                      <p className="mt-1 text-[10px] text-muted-foreground">{swt("interface.m2915")}</p>
                    )}
                  </details>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
