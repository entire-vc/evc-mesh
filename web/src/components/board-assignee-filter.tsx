import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { ChevronDown, Users, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { AssigneeAvatar } from "@/components/assignee-avatar";
import { AgentShortTag } from "@/components/agent-short-tag";
import { cn } from "@/lib/cn";
import type { AssigneeCandidate } from "@/components/board-toolbar";

interface Props {
  typeFilter: string;
  onTypeChange: (type: string) => void;
  candidates: AssigneeCandidate[];
  selectedIds: string[];
  onChange: (ids: string[]) => void;
}

/** Type AND selected ids: keep the saved-view contract, including legacy
 * `unassigned` inside the ids union, without listing Unassigned twice. */
export function BoardAssigneeFilter({ typeFilter, onTypeChange, candidates, selectedIds, onChange }: Props) {
  const { t } = useTranslation("board");
  const id = useId();
  const [open, setOpen] = useState(false);
  const [position, setPosition] = useState({ shift: 0, maxHeight: 512, above: false });
  const root = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const active = typeFilter !== "all" || selectedIds.length > 0;
  const legacyUnassigned = selectedIds.includes("unassigned");
  const typeLabel = (type: string) => t(type === "unassigned" ? "toolbar.assignee.unassigned" : `toolbar.assigneeFilter.${type}`);

  useEffect(() => {
    if (!open) return;
    const closeOutside = (event: MouseEvent) => {
      if (!root.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", closeOutside);
    return () => document.removeEventListener("mousedown", closeOutside);
  }, [open]);

  useLayoutEffect(() => {
    if (!open || !panel.current) return;
    const place = () => {
      if (!trigger.current || !panel.current || !root.current) return;
      const rect = trigger.current.getBoundingClientRect();
      const viewport = window.visualViewport;
      // The board scrolls inside main; opening above must also stay below its
      // clipping edge (the project header), rather than behind the header.
      const container = root.current.closest("main")?.getBoundingClientRect();
      const top = Math.max(viewport?.offsetTop ?? 0, container?.top ?? 0);
      const left = viewport?.offsetLeft ?? 0;
      const right = left + (viewport?.width ?? window.innerWidth);
      const bottom = Math.min((viewport?.offsetTop ?? 0) + (viewport?.height ?? window.innerHeight), container?.bottom ?? window.innerHeight);
      const below = bottom - rect.bottom - 16;
      const above = rect.top - top - 16;
      const opensAbove = below < 240 && above > below;
      // The list must end inside the viewport, including the header and padding.
      // Recalculate when the page moves or the mobile viewport changes while open.
      const next = {
        shift: Math.max(left + 8, Math.min(rect.left, right - 8 - panel.current.offsetWidth)) - root.current.getBoundingClientRect().left,
        maxHeight: Math.max(0, Math.min(512, opensAbove ? above : below)),
        above: opensAbove,
      };
      setPosition((previous) => previous.shift === next.shift && previous.maxHeight === next.maxHeight && previous.above === next.above ? previous : next);
    };
    place();
    panel.current.querySelector<HTMLInputElement>('input[type="radio"]:checked')?.focus({ preventScroll: true });
    window.addEventListener("resize", place);
    window.addEventListener("scroll", place, true);
    window.visualViewport?.addEventListener("resize", place);
    window.visualViewport?.addEventListener("scroll", place);
    return () => {
      window.removeEventListener("resize", place);
      window.removeEventListener("scroll", place, true);
      window.visualViewport?.removeEventListener("resize", place);
      window.visualViewport?.removeEventListener("scroll", place);
    };
  }, [open]);

  return (
    <div
      ref={root}
      className="relative inline-block"
      onBlur={(event) => {
        // Label activation briefly blurs the input to null before focusing its control.
        // Dismiss only when focus actually moves outside; outside clicks close separately.
        if (event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) setOpen(false);
      }}
      onKeyDown={(event) => {
        if (event.key === "Escape" && open) {
          event.preventDefault();
          event.stopPropagation();
          setOpen(false);
          trigger.current?.focus();
        }
        if ((event.key === "ArrowDown" || event.key === "ArrowUp") && event.target === trigger.current) {
          event.preventDefault();
          setOpen(true);
        }
      }}
    >
      <Button
        ref={trigger}
        variant="outline"
        size="sm"
        aria-expanded={open}
        aria-haspopup="dialog"
        aria-controls={open ? id : undefined}
        className={cn("h-8 gap-1.5 px-2.5 text-xs", active && "border-primary/50 bg-primary/10 text-primary")}
        onClick={() => setOpen(!open)}
      >
        <Users className="h-3.5 w-3.5" aria-hidden="true" />
        {t("toolbar.assigneeFilter.button")}
        {typeFilter !== "all" && <span className="max-w-28 truncate">: {typeLabel(typeFilter)}</span>}
        {selectedIds.length > 0 && <Badge variant="secondary" className="h-4 px-1 text-[10px]">{selectedIds.length}</Badge>}
        <ChevronDown className="h-3 w-3 opacity-60" aria-hidden="true" />
      </Button>
      {open && (
        <div
          ref={panel}
          id={id}
          role="dialog"
          aria-labelledby={`${id}-title`}
          style={{
            transform: `translateX(${position.shift}px)`,
            maxHeight: position.maxHeight,
            ...(position.above ? { bottom: "calc(100% + 8px)" } : { top: "calc(100% + 8px)" }),
          }}
          className="absolute left-0 z-50 flex w-72 max-w-[calc(100vw-1rem)] flex-col rounded-lg border border-border bg-popover p-2 text-popover-foreground shadow-lg"
        >
          <div className="mb-1 flex shrink-0 items-center justify-between gap-2 px-1">
            <span id={`${id}-title`} className="text-xs font-semibold">{t("toolbar.assigneeFilter.title")}</span>
            {active && (
              <button type="button" className="flex items-center gap-1 rounded px-1 text-xs text-muted-foreground hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring" onClick={() => {
                onTypeChange("all");
                onChange([]);
                // This button disappears after reset; keep keyboard focus in the panel.
                panel.current?.querySelector<HTMLInputElement>('input[value="all"]')?.focus();
              }}>
                <X className="h-3 w-3" aria-hidden="true" />{t("toolbar.assigneeFilter.clear")}
              </button>
            )}
          </div>
          <div className="min-h-0 overflow-y-auto overscroll-contain">
            <div role="radiogroup" aria-label={t("toolbar.assigneeFilter.type")}>
              {["all", "user", "agent", "unassigned"].map((type) => (
                <div key={type}>
                  <label className="flex min-h-11 cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-accent hover:text-accent-foreground focus-within:bg-accent focus-within:text-accent-foreground sm:min-h-0">
                    <input type="radio" name={`${id}-type`} value={type} checked={typeFilter === type} onChange={() => onTypeChange(type)} className="h-3.5 w-3.5 shrink-0 accent-primary" />
                    <span>{typeLabel(type)}</span>
                  </label>
                  {type === "unassigned" && legacyUnassigned && (
                    <button type="button" className="ml-7 flex items-center gap-1 rounded text-xs text-muted-foreground hover:text-foreground" aria-label={t("toolbar.assigneeFilter.clearUnassigned")} onClick={() => {
                      onChange(selectedIds.filter((v) => v !== "unassigned"));
                      panel.current?.querySelector<HTMLInputElement>('input[value="unassigned"]')?.focus();
                    }}>
                      {t("toolbar.assigneeFilter.legacyUnassigned")}<X className="h-3 w-3 shrink-0" aria-hidden="true" />
                    </button>
                  )}
                </div>
              ))}
            </div>
            <div role="separator" className="my-2 h-px bg-border" />
            <div role="group" aria-label={t("toolbar.assigneeFilter.people")}>
              {candidates.filter((c) => c.id !== "unassigned").map((candidate) => (
                <label key={candidate.id} title={candidate.name} className="flex min-h-11 min-w-0 cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-accent hover:text-accent-foreground focus-within:bg-accent focus-within:text-accent-foreground sm:min-h-0">
                  <input type="checkbox" aria-label={candidate.name} checked={selectedIds.includes(candidate.id)} onChange={() => onChange(selectedIds.includes(candidate.id) ? selectedIds.filter((v) => v !== candidate.id) : [...selectedIds, candidate.id])} className="h-3.5 w-3.5 shrink-0 rounded border-input accent-primary" />
                  <AssigneeAvatar id={candidate.id} name={candidate.name} type={candidate.type} size="sm" />
                  <span className="min-w-0 truncate">{candidate.name}<AgentShortTag id={candidate.id} type={candidate.type} /></span>
                </label>
              ))}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
