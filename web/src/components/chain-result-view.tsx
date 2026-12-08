"use client";

import * as React from "react";

import { ArrowRightIcon, FileTextIcon } from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
import { Badge } from "@/components/ui/badge";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n/catalog";
import { translate as swt } from "@/i18n/runtime";
import { api } from "@/lib/api";
import {
  chainAnalysisState,
  chainLinkSignature,
  chainLinkTone,
  chainReportPath,
  chainResultCounts,
} from "@/lib/chain-analysis";
import { openPreviewTicket } from "@/lib/conversation-workspace";
import type { ChainAnalysis, ChainLinkStatus } from "@/lib/types";

const STATUS_LABEL_KEY: Record<string, MessageKey> = {
  pending: "interface.m2971",
  running: "interface.m2972",
  completed: "interface.m2973",
  failed: "interface.m2970",
  stopped: "interface.m2974",
};

const LINK_LABEL_KEY: Record<ChainLinkStatus, MessageKey> = {
  verified: "interface.m2975",
  potential: "interface.m2976",
  blocked: "interface.m2977",
};

export function chainStatusLabel(state: string): string {
  return swt(STATUS_LABEL_KEY[state] ?? "interface.m2970");
}

function chainStatusTone(state: string): "default" | "secondary" | "destructive" | "outline" {
  if (state === "failed") return "destructive";
  if (state === "completed") return "secondary";
  return "outline";
}

// ChainResultView renders one advisory conclusion: link statuses with their
// evidence, unresolved preconditions, the severity rationale and the report.
export function ChainResultView({
  analysis,
  compact = false,
  showConversationLink = true,
}: {
  analysis: ChainAnalysis;
  compact?: boolean;
  showConversationLink?: boolean;
}) {
  "use no memo";
  const { t: swt } = useI18n();
  const state = chainAnalysisState(analysis);
  const result = analysis.result;
  const counts = chainResultCounts(result);
  const reportPath = chainReportPath(analysis);
  const conversationId = analysis.conversation_id;
  const [openingReport, setOpeningReport] = React.useState(false);

  // The preview URL is a short-lived ticket, so it is acquired on click and
  // only then handed to a new page. Failures surface as a toast.
  async function openReport() {
    if (conversationId == null || !reportPath || openingReport) return;
    setOpeningReport(true);
    try {
      await openPreviewTicket(() => api.conversationFilePreviewUrl(conversationId, reportPath));
    } catch (e) {
      toast.error(swt("interface.m1114", { p0: (e as Error).message }));
    } finally {
      setOpeningReport(false);
    }
  }

  return (
    <div className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <Badge variant={chainStatusTone(state)}>{chainStatusLabel(state)}</Badge>
        {counts.total > 0 ? (
          <>
            <Badge variant="default">
              {swt("interface.m2975")} {counts.verified}
            </Badge>
            <Badge variant="secondary">
              {swt("interface.m2976")} {counts.potential}
            </Badge>
            <Badge variant="outline">
              {swt("interface.m2977")} {counts.blocked}
            </Badge>
          </>
        ) : null}
        {showConversationLink && analysis.conversation_id != null ? (
          <a className="ml-auto text-xs text-primary hover:underline" href={`/chat?c=${analysis.conversation_id}`}>
            {swt("interface.m2985")}
          </a>
        ) : null}
      </div>

      {state === "failed" ? (
        <p className="text-destructive text-sm">{analysis.error || swt("interface.m2989")}</p>
      ) : null}
      {state === "pending" || state === "running" ? (
        <p className="text-muted-foreground text-sm">{swt("interface.m2996")}</p>
      ) : null}

      {result ? (
        <>
          {result.links.length > 0 ? (
            <div className="flex flex-col gap-2">
              <p className="text-xs font-medium text-muted-foreground">{swt("interface.m2981")}</p>
              {result.links.map((link) => (
                <div key={chainLinkSignature(link)} className="flex min-w-0 flex-col gap-1 rounded-md border px-3 py-2">
                  <div className="flex flex-wrap items-center gap-2 text-sm">
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs">#{link.from_finding_id}</code>
                    <ArrowRightIcon className="size-3.5 text-muted-foreground" />
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs">#{link.to_finding_id}</code>
                    <Badge variant={chainLinkTone(link.status)}>{swt(LINK_LABEL_KEY[link.status])}</Badge>
                  </div>
                  {link.precondition ? (
                    <p className="text-xs whitespace-pre-wrap break-words">
                      <span className="text-muted-foreground">{swt("interface.m2982")}: </span>
                      {link.precondition}
                    </p>
                  ) : null}
                  {link.evidence ? (
                    <p className="text-xs whitespace-pre-wrap break-words">
                      <span className="text-muted-foreground">{swt("interface.m2983")}: </span>
                      {link.evidence}
                    </p>
                  ) : null}
                </div>
              ))}
            </div>
          ) : (
            <p className="text-sm text-muted-foreground">{swt("interface.m2980")}</p>
          )}

          {result.preconditions.length > 0 ? (
            <div className="flex flex-col gap-1">
              <p className="text-xs font-medium text-muted-foreground">{swt("interface.m2978")}</p>
              <ul className="list-disc pl-5 text-sm">
                {result.preconditions.map((precondition, index) => (
                  <li key={`${index}-${precondition}`} className="break-words">
                    {precondition}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}

          <div className="flex flex-wrap items-center gap-2 text-sm">
            <span className="text-xs font-medium text-muted-foreground">{swt("interface.m2979")}</span>
            {result.severity.recommended ? (
              <Badge variant="outline">{result.severity.recommended}</Badge>
            ) : (
              <span className="text-muted-foreground text-xs">{swt("interface.m3000")}</span>
            )}
          </div>
          {result.severity.demonstrated_impact ? (
            <p className="text-xs whitespace-pre-wrap break-words">
              <span className="text-muted-foreground">{swt("interface.m2983")}: </span>
              {result.severity.demonstrated_impact}
            </p>
          ) : null}
          {result.severity.rationale ? (
            <p className="text-sm whitespace-pre-wrap break-words">{result.severity.rationale}</p>
          ) : null}

          {result.summary ? (
            <div className="flex flex-col gap-1">
              <p className="text-xs font-medium text-muted-foreground">{swt("interface.m2984")}</p>
              <div className="min-w-0 break-words rounded-md border bg-background px-3 py-2 text-sm [&_pre]:whitespace-pre-wrap">
                <Markdown text={result.summary} />
              </div>
            </div>
          ) : null}

          {reportPath && conversationId != null ? (
            <button
              type="button"
              className="inline-flex items-center gap-1 self-start text-xs text-primary hover:underline disabled:opacity-60"
              onClick={() => void openReport()}
              disabled={openingReport}
            >
              <FileTextIcon className="size-3.5" />
              {swt("interface.m2986")}
            </button>
          ) : null}
        </>
      ) : null}
      {!compact && analysis.notes ? (
        <p className="text-muted-foreground text-xs whitespace-pre-wrap break-words">{analysis.notes}</p>
      ) : null}
    </div>
  );
}
