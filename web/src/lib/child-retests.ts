// Pure helpers for the chat's sequential child-retest panel. The component maps
// the returned tokens to translated labels; keeping the logic here makes the
// status/verdict/link rules testable without a DOM.
import type { ConversationRetest, ConversationRetestStatus } from "@/lib/types";

export type ChildRetestLabel = ConversationRetestStatus | "reproduced" | "fixed" | "inconclusive";
export type ChildRetestTone = "default" | "secondary" | "destructive" | "outline";

const activeStatuses: ConversationRetestStatus[] = ["pending", "running"];

// childRetestEffectiveStatus projects the linked retest's state onto a queue row
// that was skipped because an identical retest was already active or finished.
// Only skipped rows are overridden; every other row owns its status.
export function childRetestEffectiveStatus(item: ConversationRetest): ConversationRetestStatus {
  const linked = item.retest_status ?? item.linked_status;
  if (item.status === "skipped" && linked) return linked;
  return item.status;
}

export function childRetestIsActive(item: ConversationRetest): boolean {
  return activeStatuses.includes(childRetestEffectiveStatus(item));
}

// childRetestOrder keeps request order stable (position, then id) regardless of
// how the API or a test supplied the rows.
export function childRetestOrder(items: ConversationRetest[]): ConversationRetest[] {
  return [...items].sort((a, b) => (a.position === b.position ? a.id - b.id : a.position - b.position));
}

export interface ChildRetestCounts {
  total: number;
  pending: number;
  running: number;
  completed: number;
  failed: number;
  stopped: number;
  skipped: number;
  active: number;
  done: number;
  reproduced: number;
  fixed: number;
  inconclusive: number;
}

export function childRetestCounts(items: ConversationRetest[]): ChildRetestCounts {
  const counts: ChildRetestCounts = {
    total: items.length,
    pending: 0,
    running: 0,
    completed: 0,
    failed: 0,
    stopped: 0,
    skipped: 0,
    active: 0,
    done: 0,
    reproduced: 0,
    fixed: 0,
    inconclusive: 0,
  };
  for (const item of items) {
    const status = childRetestEffectiveStatus(item);
    counts[status] += 1;
    if (childRetestIsActive(item)) counts.active += 1;
    else counts.done += 1;
    if (status === "completed") {
      if (item.verdict === "reproduced") counts.reproduced += 1;
      else if (item.verdict === "fixed") counts.fixed += 1;
      else if (item.verdict === "inconclusive") counts.inconclusive += 1;
    }
  }
  return counts;
}

// childRetestLabel prefers the verdict once a retest completed; every other
// state is named by its queue status.
export function childRetestLabel(item: ConversationRetest): ChildRetestLabel {
  const status = childRetestEffectiveStatus(item);
  if (status === "completed" && (item.verdict === "reproduced" || item.verdict === "fixed" || item.verdict === "inconclusive")) {
    return item.verdict;
  }
  return status;
}

// childRetestTone picks a badge variant: reproduced and failed stand out,
// fixed is reassuring, everything else is neutral.
export function childRetestTone(item: ConversationRetest): ChildRetestTone {
  const status = childRetestEffectiveStatus(item);
  if (status === "completed") {
    if (item.verdict === "fixed") return "secondary";
    if (item.verdict === "reproduced") return "destructive";
    return "outline";
  }
  switch (status) {
    case "running":
      return "default";
    case "failed":
      return "destructive";
    case "pending":
      return "secondary";
    default:
      return "outline";
  }
}

export function childRetestProgress(items: ConversationRetest[]): { done: number; total: number; percent: number } {
  const counts = childRetestCounts(items);
  const percent = counts.total === 0 ? 0 : Math.round((counts.done / counts.total) * 100);
  return { done: counts.done, total: counts.total, percent };
}

// childRetestConversationHref opens the child thread in the chat page; an item
// whose child conversation was deleted (or never started) has no link.
export function childRetestConversationHref(item: ConversationRetest): string | null {
  return item.conversation_id ? `/chat?c=${item.conversation_id}` : null;
}

export function childRetestFindingHref(item: ConversationRetest): string {
  return `/function/findings/detail?id=${encodeURIComponent(item.finding_id)}`;
}

// childRetestEvidence returns the bounded preview the list API sends, flagging
// truncation so the panel can point at the child conversation for the rest.
export function childRetestEvidence(item: ConversationRetest): { text: string; truncated: boolean } {
  return { text: (item.evidence ?? "").trim(), truncated: Boolean(item.evidence_truncated) };
}

// childRetestPollStep is one tick of the panel's poll loop. Any queued or
// running row — including a skipped row linked to an active retest — keeps the
// interval armed even when two responses are identical. A settled or empty
// queue only fetches again once the conversation's activity revision moves.
export function childRetestPollStep(input: {
  items: ConversationRetest[];
  activityRevision: number;
  observedRevision: number;
}): { reload: boolean; reschedule: boolean } {
  const active = input.items.some(childRetestIsActive);
  return {
    reload: active || input.activityRevision !== input.observedRevision,
    reschedule: active,
  };
}

// childRetestSignature changes whenever a row's display state changes.
export function childRetestSignature(items: ConversationRetest[]): string {
  return items.map((item) => `${item.id}:${childRetestEffectiveStatus(item)}:${item.verdict ?? ""}`).join("|");
}
