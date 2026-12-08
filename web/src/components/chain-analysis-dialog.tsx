"use client";

import * as React from "react";

import { useRouter } from "next/navigation";

import { CheckIcon, SearchIcon, WaypointsIcon, XIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import {
  buildChainAnalysisRequest,
  CHAIN_ANALYST_KEY,
  chainAnalysisSubmitAllowed,
  chainFindingCandidates,
  chainFindingKey,
  chainFindingLabel,
  chainSpecialistOptions,
  defaultChainParticipants,
  MAX_CHAIN_PARTICIPANTS,
  MAX_CHAIN_RELATED_FINDINGS,
  toggleChainParticipant,
} from "@/lib/chain-analysis";
import type { Agent, ChainAnalysis, Finding } from "@/lib/types";

interface ChainAnalysisDialogProps {
  finding: Finding;
  onClose: () => void;
  onStarted?: (analysis: ChainAnalysis) => void;
}

// The dialog is the confirmation step: it reads the registry and existing
// findings, but the only write happens when the operator confirms.
export function ChainAnalysisDialog({ finding, onClose, onStarted }: ChainAnalysisDialogProps) {
  "use no memo";
  const { t: swt } = useI18n();
  const router = useRouter();

  const notesId = React.useId();
  const sourceId = chainFindingKey(finding);
  const [agents, setAgents] = React.useState<Agent[]>([]);
  const [participants, setParticipants] = React.useState<string[]>([CHAIN_ANALYST_KEY]);
  const [candidates, setCandidates] = React.useState<Finding[] | null>(null);
  const [candidateError, setCandidateError] = React.useState("");
  const [search, setSearch] = React.useState("");
  const [selected, setSelected] = React.useState<string[]>([]);
  const [notes, setNotes] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);
  const [pickerOpen, setPickerOpen] = React.useState(false);
  const submitLock = React.useRef(false);

  React.useEffect(() => {
    api
      .agents()
      .then((items) => {
        setAgents(items);
        setParticipants(defaultChainParticipants(items));
      })
      .catch(() => {
        // Without the registry, fall back to the same default the server uses.
        setParticipants([CHAIN_ANALYST_KEY, "pentest"]);
      });
  }, []);

  const loadCandidates = React.useCallback(() => {
    setCandidates(null);
    setCandidateError("");
    api
      .findingsPage({ page: 1, pageSize: 100, sort: "severity" })
      .then((page) => setCandidates(chainFindingCandidates(page.items, sourceId)))
      .catch((e: Error) => setCandidateError(e.message));
  }, [sourceId]);

  React.useEffect(() => {
    loadCandidates();
  }, [loadCandidates]);

  const analyst = agents.find((agent) => agent.key === CHAIN_ANALYST_KEY);
  const specialists = participants.filter((key) => key !== CHAIN_ANALYST_KEY);
  const options = chainSpecialistOptions(agents);
  const visibleCandidates = React.useMemo(() => {
    const list = candidates ?? [];
    const q = search.trim().toLowerCase();
    if (!q) return list;
    return list.filter((item) =>
      [item.name, item.vulnclass, item.summary, item.task_description, item.finding_id]
        .filter(Boolean)
        .some((value) => String(value).toLowerCase().includes(q)),
    );
  }, [candidates, search]);

  function toggleFinding(id: string) {
    setSelected((current) => {
      if (current.includes(id)) return current.filter((item) => item !== id);
      if (current.length >= MAX_CHAIN_RELATED_FINDINGS) return current;
      return [...current, id];
    });
  }

  function request() {
    return buildChainAnalysisRequest({ findingId: sourceId, relatedFindingIds: selected, participants, notes });
  }

  async function start() {
    if (submitLock.current) return;
    const built = request();
    if (
      !chainAnalysisSubmitAllowed({
        confirmed: true,
        submitting,
        findingId: sourceId,
        relatedFindingIds: selected,
        participants,
        notes,
      }) ||
      !built.body
    ) {
      return;
    }
    submitLock.current = true;
    setSubmitting(true);
    try {
      const result = await api.startFindingChainAnalysis(sourceId, built.body);
      onStarted?.(result.analysis);
      onClose();
      toast.success(result.created ? swt("interface.m2965") : swt("interface.m2966"));
      if (result.analysis.conversation_id != null) router.push(`/chat?c=${result.analysis.conversation_id}`);
    } catch (e) {
      toast.error(swt("interface.m2967", { p0: (e as Error).message }));
    } finally {
      submitLock.current = false;
      setSubmitting(false);
    }
  }

  const invalid = request().error;
  const canStart = chainAnalysisSubmitAllowed({
    confirmed: true,
    submitting,
    findingId: sourceId,
    relatedFindingIds: selected,
    participants,
    notes,
  });

  return (
    <Dialog open onOpenChange={(open) => !open && !submitLock.current && onClose()}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {swt("interface.m2949")}
            {sourceId}
          </DialogTitle>
          <DialogDescription className="break-words">
            {finding.name ? <span className="mb-2 block">{finding.name}</span> : null}
            {swt("interface.m2950")}
          </DialogDescription>
        </DialogHeader>
        <FieldGroup>
          <Field>
            <FieldLabel>{swt("interface.m2951")}</FieldLabel>
            <div className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/40 px-3 py-2">
              <Badge variant="outline">#{sourceId}</Badge>
              <span className="min-w-0 flex-1 truncate text-sm">
                {chainFindingLabel(finding, swt("interface.m2994"))}
              </span>
              <Badge variant="secondary">{finding.severity}</Badge>
              <Badge variant="outline">{finding.status}</Badge>
            </div>
          </Field>

          <Field data-disabled={submitting}>
            <FieldLabel>{swt("interface.m2957")}</FieldLabel>
            <div className="flex flex-wrap items-center gap-1.5">
              <Badge variant="secondary" className="gap-1">
                <WaypointsIcon className="size-3" />
                {analyst?.name ?? swt("interface.m2997")}
              </Badge>
              {specialists.map((key) => (
                <Badge key={key} variant="outline" className="gap-1">
                  <span className="max-w-40 truncate">{agents.find((agent) => agent.key === key)?.name ?? key}</span>
                  <button
                    type="button"
                    disabled={submitting}
                    aria-label={swt("interface.m2901")}
                    onClick={() => setParticipants((current) => toggleChainParticipant(current, key))}
                  >
                    <XIcon className="size-3" />
                  </button>
                </Badge>
              ))}
              <Popover open={pickerOpen} onOpenChange={setPickerOpen}>
                <PopoverTrigger asChild>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={submitting || participants.length >= MAX_CHAIN_PARTICIPANTS}
                  >
                    {swt("interface.m2958", { p0: MAX_CHAIN_PARTICIPANTS })}
                  </Button>
                </PopoverTrigger>
                <PopoverContent align="start" className="w-64 p-1">
                  {options.length === 0 ? (
                    <p className="px-2 py-1 text-xs text-muted-foreground">{swt("interface.m2955")}</p>
                  ) : (
                    options.map((agent) => {
                      const active = participants.includes(agent.key);
                      return (
                        <button
                          key={agent.key}
                          type="button"
                          className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent"
                          onClick={() => {
                            setParticipants((current) => toggleChainParticipant(current, agent.key));
                            setPickerOpen(false);
                          }}
                        >
                          <CheckIcon className={active ? "size-3.5 shrink-0" : "size-3.5 shrink-0 opacity-0"} />
                          <span className="min-w-0 flex-1 truncate">{agent.name}</span>
                          <span className="shrink-0 font-mono text-muted-foreground text-[11px]">{agent.key}</span>
                        </button>
                      );
                    })
                  )}
                </PopoverContent>
              </Popover>
            </div>
            <FieldDescription>{swt("interface.m2959")}</FieldDescription>
          </Field>

          <Field data-disabled={submitting}>
            <FieldLabel>
              {swt("interface.m2952", { p0: MAX_CHAIN_RELATED_FINDINGS })}
              {selected.length > 0 ? (
                <span className="ml-2 font-normal text-muted-foreground">
                  {swt("interface.m2956", { p0: selected.length })}
                </span>
              ) : null}
            </FieldLabel>
            {selected.length > 0 ? (
              <div className="flex flex-wrap gap-1.5">
                {selected.map((id) => {
                  const item = candidates?.find((candidate) => chainFindingKey(candidate) === id);
                  return (
                    <Badge key={id} variant="secondary" className="gap-1">
                      <span className="max-w-52 truncate">
                        #{id}
                        {item ? ` · ${chainFindingLabel(item, "")}` : ""}
                      </span>
                      <button
                        type="button"
                        disabled={submitting}
                        aria-label={swt("interface.m2901")}
                        onClick={() => toggleFinding(id)}
                      >
                        <XIcon className="size-3" />
                      </button>
                    </Badge>
                  );
                })}
              </div>
            ) : null}
            <div className="relative">
              <SearchIcon className="-translate-y-1/2 pointer-events-none absolute top-1/2 left-2.5 size-3.5 text-muted-foreground" />
              <Input
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder={swt("interface.m2954")}
                className="pl-8"
                disabled={submitting || candidates === null}
              />
            </div>
            {candidateError ? (
              <FieldDescription className="text-destructive">
                {swt("interface.m2968", { p0: candidateError })}
                <Button variant="outline" size="sm" className="ml-2" onClick={loadCandidates}>
                  {swt("interface.m0682")}
                </Button>
              </FieldDescription>
            ) : null}
            {!candidateError && candidates === null ? (
              <div className="h-10 animate-pulse rounded-md border bg-muted/40" />
            ) : null}
            {!candidateError && candidates !== null ? (
              <ScrollArea className="max-h-52 rounded-md border">
                <div className="flex flex-col p-1">
                  {visibleCandidates.length === 0 ? (
                    <p className="px-2 py-3 text-center text-xs text-muted-foreground">{swt("interface.m2955")}</p>
                  ) : (
                    visibleCandidates.map((item) => {
                      const id = chainFindingKey(item);
                      const active = selected.includes(id);
                      return (
                        <button
                          key={chainFindingKey(item)}
                          type="button"
                          disabled={submitting}
                          className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent"
                          onClick={() => toggleFinding(id)}
                        >
                          <span
                            className={
                              active
                                ? "flex size-4 shrink-0 items-center justify-center rounded border bg-primary text-primary-foreground"
                                : "flex size-4 shrink-0 items-center justify-center rounded border"
                            }
                          >
                            {active ? <CheckIcon className="size-3" /> : null}
                          </span>
                          <span className="shrink-0">
                            <Badge variant="outline">{item.severity}</Badge>
                          </span>
                          <span className="min-w-0 flex-1 truncate">{chainFindingLabel(item, `#${id}`)}</span>
                          <span className="shrink-0 font-mono text-muted-foreground text-[11px]">#{id}</span>
                        </button>
                      );
                    })
                  )}
                </div>
              </ScrollArea>
            ) : null}
            <FieldDescription>{swt("interface.m2953")}</FieldDescription>
          </Field>

          <Field data-disabled={submitting}>
            <FieldLabel htmlFor={notesId}>{swt("interface.m2960")}</FieldLabel>
            <Textarea
              id={notesId}
              value={notes}
              rows={3}
              maxLength={4000}
              disabled={submitting}
              onChange={(event) => setNotes(event.target.value)}
              placeholder={swt("interface.m2961")}
            />
            <FieldDescription>{swt("interface.m2962")}</FieldDescription>
          </Field>
        </FieldGroup>
        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={onClose}>
            {swt("interface.m0063")}
          </Button>
          <Button disabled={!canStart || submitting || Boolean(invalid)} onClick={() => void start()}>
            {submitting ? <Spinner data-icon="inline-start" /> : <WaypointsIcon data-icon="inline-start" />}
            {submitting ? swt("interface.m2964") : swt("interface.m2963")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function ChainAnalysisButton({ onClick, disabled }: { onClick: () => void; disabled?: boolean }) {
  "use no memo";
  const { t: swt } = useI18n();
  return (
    <Button size="sm" variant="ghost" onClick={onClick} disabled={disabled} title={swt("interface.m2948")}>
      <WaypointsIcon data-icon="inline-start" />
      {swt("interface.m2947")}
    </Button>
  );
}
