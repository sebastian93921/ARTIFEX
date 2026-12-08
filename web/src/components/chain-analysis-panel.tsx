"use client";

import * as React from "react";

import { WaypointsIcon } from "lucide-react";

import { ChainResultView } from "@/components/chain-result-view";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Spinner } from "@/components/ui/spinner";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { chainAnalysisIsActive } from "@/lib/chain-analysis";
import type { ChainAnalysis } from "@/lib/types";

const POLL_MS = 3000;

// Chat view: when the open conversation is a chain analysis, show the advisory
// link statuses and the report beside the transcript.
export function ChainAnalysisPanel({ conversationId }: { conversationId: number }) {
  "use no memo";
  const { t: swt } = useI18n();
  const [analysis, setAnalysis] = React.useState<ChainAnalysis | null>(null);
  const requestSeq = React.useRef(0);

  const load = React.useCallback(async () => {
    const seq = ++requestSeq.current;
    try {
      const row = await api.conversationChainAnalysis(conversationId);
      if (seq === requestSeq.current) setAnalysis(row);
    } catch {
      // A transient poll failure keeps the last rendered analysis.
    }
  }, [conversationId]);

  React.useEffect(() => {
    setAnalysis(null);
    void load();
    return () => {
      requestSeq.current++;
    };
  }, [load]);

  const active = chainAnalysisIsActive(analysis);
  React.useEffect(() => {
    if (!chainAnalysisIsActive(analysis)) return;
    const timer = setTimeout(() => void load(), POLL_MS);
    return () => clearTimeout(timer);
  }, [analysis, load]);

  if (!analysis) return null;
  return (
    <div className="border-b px-4 py-3">
      <Card>
        <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-3">
          <div className="flex flex-col gap-1.5">
            <CardTitle className="flex items-center gap-2 text-sm">
              <WaypointsIcon className="size-4" />
              {swt("interface.m2947")}
            </CardTitle>
            <CardDescription>{swt("interface.m2969")}</CardDescription>
          </div>
          {active ? <Spinner /> : null}
        </CardHeader>
        <CardContent>
          <ChainResultView analysis={analysis} showConversationLink={false} />
        </CardContent>
      </Card>
    </div>
  );
}
