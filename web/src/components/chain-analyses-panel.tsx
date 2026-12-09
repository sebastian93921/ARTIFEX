"use client";

import * as React from "react";

import { WaypointsIcon } from "lucide-react";

import { ChainResultView } from "@/components/chain-result-view";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { getIntlLocale } from "@/i18n/runtime";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { chainAnalysisIsActive } from "@/lib/chain-analysis";
import type { ChainAnalysis } from "@/lib/types";

// Finding detail: the chain-analysis history with the action that opens the
// confirmation dialog. Starting an analysis never changes the finding.
export function ChainAnalysesPanel({
  findingId,
  onOpenAnalysis,
  readOnly = false,
}: {
  findingId: string;
  onOpenAnalysis: () => void;
  readOnly?: boolean;
}) {
  "use no memo";
  const { t: swt } = useI18n();
  const [items, setItems] = React.useState<ChainAnalysis[] | null>(null);
  const [error, setError] = React.useState("");
  const requestSeq = React.useRef(0);

  const load = React.useCallback(async () => {
    const seq = ++requestSeq.current;
    try {
      const rows = await api.findingChainAnalyses(findingId);
      if (seq !== requestSeq.current) return;
      setItems(rows);
      setError("");
    } catch (e) {
      if (seq === requestSeq.current) setError((e as Error).message);
    }
  }, [findingId]);

  React.useEffect(() => {
    setItems(null);
    void load();
    return () => {
      requestSeq.current++;
    };
  }, [load]);

  const active = Boolean(items?.some(chainAnalysisIsActive));
  React.useEffect(() => {
    if (!active) return;
    const timer = setTimeout(() => void load(), 3000);
    return () => clearTimeout(timer);
  }, [active, load]);

  return (
    <Card>
      <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-3">
        <div className="flex flex-col gap-1.5">
          <CardTitle>{swt("interface.m2947")}</CardTitle>
          <CardDescription>{swt("interface.m2969")}</CardDescription>
        </div>
        {!readOnly ? (
          <Button size="sm" variant="ghost" onClick={onOpenAnalysis} title={swt("interface.m2948")}>
            <WaypointsIcon data-icon="inline-start" />
            {swt("interface.m2947")}
          </Button>
        ) : null}
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {error ? (
          <p className="text-destructive text-sm">
            {swt("interface.m2968", { p0: error })}
            <Button variant="outline" size="sm" className="ml-2" onClick={() => void load()}>
              {swt("interface.m0682")}
            </Button>
          </p>
        ) : null}
        {!error && items === null ? <Skeleton className="h-16 w-full" /> : null}
        {!error && items?.length === 0 ? (
          <Empty>
            <EmptyHeader>
              <EmptyTitle>{swt("interface.m2988")}</EmptyTitle>
              <EmptyDescription>{swt("interface.m2969")}</EmptyDescription>
            </EmptyHeader>
          </Empty>
        ) : null}
        {!error && items
          ? items.map((analysis) => (
              <div key={analysis.id} className="flex min-w-0 flex-col gap-2 rounded-lg border p-3">
                <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                  <span>
                    #{analysis.id} · {new Date(analysis.created_at).toLocaleString(getIntlLocale())}
                  </span>
                </div>
                <ChainResultView analysis={analysis} compact />
              </div>
            ))
          : null}
      </CardContent>
    </Card>
  );
}
