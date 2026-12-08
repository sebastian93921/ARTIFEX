"use client";

import { translate as swt } from "@/i18n/runtime";
import { useI18n } from "@/i18n";
import * as React from "react";

import { CheckIcon, RotateCcwIcon, UsersIcon, XIcon } from "lucide-react";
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
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { Agent, FindingRetest } from "@/lib/types";
import { cn } from "@/lib/utils";

// The retest agent always owns the lifecycle tools, so it leads a joint retest.
const RETEST_AGENT_KEY = "retester";
const MAX_EXTRA_AGENTS = 2;

interface FindingRetestDialogProps {
  findingId: string;
  findingName?: string;
  onClose: () => void;
  onStarted?: (retest: FindingRetest) => void;
}

// Mount only while open and clear notes on close. List/details share submission locking and errors; remain on page after starting.
export function FindingRetestDialog({ findingId, findingName, onClose, onStarted }: FindingRetestDialogProps) {
  "use no memo";
  const { t: swt, locale: swLocale } = useI18n();

  const notesId = React.useId();
  const [notes, setNotes] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);
  const [agents, setAgents] = React.useState<Agent[]>([]);
  const [extraAgents, setExtraAgents] = React.useState<string[]>([]);
  const [pickerOpen, setPickerOpen] = React.useState(false);
  const submitLock = React.useRef(false);

  React.useEffect(() => {
    api
      .agents()
      .then((items) =>
        setAgents(
          items.filter((item) => item.enabled && item.key !== RETEST_AGENT_KEY && (!item.builtin || item.role === "assistant")),
        ),
      )
      .catch(() => {
        /* Without the registry the dialog still starts a single-agent retest. */
      });
  }, []);

  function toggleAgent(key: string) {
    setExtraAgents((current) => (current.includes(key) ? current.filter((item) => item !== key) : [...current, key].slice(0, MAX_EXTRA_AGENTS)));
  }

  async function start() {
    if (submitLock.current) return;
    submitLock.current = true;
    setSubmitting(true);
    try {
      const participants = extraAgents.length ? [RETEST_AGENT_KEY, ...extraAgents] : undefined;
      const result = await api.startFindingRetest(findingId, notes.trim(), participants);
      onStarted?.(result.retest);
      onClose();
      toast.success(result.created ? swt("interface.m2206") : swt("interface.m2207"));
    } catch (e) {
      toast.error(swt("interface.m2208", { p0: (e as Error).message }));
    } finally {
      submitLock.current = false;
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitLock.current && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{swt("interface.m2209")}{findingId}</DialogTitle>
          <DialogDescription className="break-words">
            {findingName ? <span className="mb-2 block">{findingName}</span> : null}
            {swt("interface.m2210")}</DialogDescription>
        </DialogHeader>
        <FieldGroup>
          <Field data-disabled={submitting}>
            <FieldLabel htmlFor={notesId}>{swt("interface.m2211")}</FieldLabel>
            <Textarea
              id={notesId}
              value={notes}
              maxLength={4000}
              rows={4}
              disabled={submitting}
              onChange={(e) => setNotes(e.target.value)}
              placeholder={swt("interface.m2212")}
            />
            <FieldDescription>{swt("interface.m2213")}</FieldDescription>
          </Field>
          {agents.length > 0 && (
            <Field data-disabled={submitting}>
              <FieldLabel>{swt("interface.m2899")}</FieldLabel>
              <div className="flex flex-wrap items-center gap-1.5">
                <Badge variant="secondary" className="gap-1">
                  {swt("interface.m2900")}
                </Badge>
                {extraAgents.map((key) => (
                  <Badge key={key} variant="outline" className="gap-1">
                    <span className="max-w-40 truncate">{agents.find((agent) => agent.key === key)?.name ?? key}</span>
                    <button
                      type="button"
                      disabled={submitting}
                      aria-label={swt("interface.m2901")}
                      onClick={() => toggleAgent(key)}
                    >
                      <XIcon className="size-3" />
                    </button>
                  </Badge>
                ))}
                <Popover open={pickerOpen} onOpenChange={setPickerOpen}>
                  <PopoverTrigger asChild>
                    <Button size="sm" variant="outline" disabled={submitting || extraAgents.length >= MAX_EXTRA_AGENTS}>
                      <UsersIcon data-icon="inline-start" />
                      {swt("interface.m2903", { p0: MAX_EXTRA_AGENTS })}
                    </Button>
                  </PopoverTrigger>
                  <PopoverContent align="start" className="w-64 p-1">
                    <p className="text-muted-foreground px-2 py-1 text-[11px] font-medium">{swt("interface.m2905")}</p>
                    {agents.map((agent) => {
                      const selected = extraAgents.includes(agent.key);
                      return (
                        <button
                          key={agent.key}
                          type="button"
                          className={cn(
                            "flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent",
                            selected && "bg-accent",
                          )}
                          onClick={() => toggleAgent(agent.key)}
                        >
                          <CheckIcon className={cn("size-3.5 shrink-0", !selected && "opacity-0")} />
                          <span className="min-w-0 flex-1 truncate">{agent.name}</span>
                          <span className="shrink-0 font-mono text-muted-foreground text-[11px]">{agent.key}</span>
                        </button>
                      );
                    })}
                  </PopoverContent>
                </Popover>
              </div>
              <FieldDescription>{swt("interface.m2904")}</FieldDescription>
            </Field>
          )}
        </FieldGroup>
        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={onClose}>
            {swt("interface.m0063")}</Button>
          <Button disabled={submitting} onClick={() => void start()}>
            {submitting ? <Spinner data-icon="inline-start" /> : <RotateCcwIcon data-icon="inline-start" />}
            {submitting ? swt("interface.m2214") : swt("interface.m2215")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
