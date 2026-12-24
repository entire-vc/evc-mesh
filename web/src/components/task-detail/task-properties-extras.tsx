import { Fragment, type KeyboardEvent, type RefObject } from "react";
import {
  CheckCircle2,
  Circle,
  Loader2,
  Lock,
  SlidersHorizontal,
  Tag,
  X,
  XCircle,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Separator } from "@/components/ui/separator";
import { CustomFieldRenderer } from "@/components/custom-field-renderer";
import { formatRelative } from "@/lib/utils";
import type {
  CustomFieldDefinition,
  DodCheck,
  DodGateConfig,
  Task,
  User as AuthUser,
} from "@/types";

export function isEmptyPropertyValue(value: unknown): boolean {
  if (value == null || value === "") return true;
  if (Array.isArray(value)) return value.length === 0;
  return false;
}

export function TaskHumanGateRow({
  currentTask,
  user,
  clearingGate,
  onClearHumanGate,
}: {
  currentTask: Task;
  user: AuthUser | null;
  clearingGate: boolean;
  onClearHumanGate?: () => void;
}) {
  const { t } = useTranslation("task");

  return (
    <>
      <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
        <Lock className="h-3 w-3 text-tone-warning-600 dark:text-tone-warning-400" />
        {t("panel.humanGate.label")}
      </label>
      <div className="flex flex-col items-start gap-1 pt-0.5">
        <Badge
          variant="secondary"
          className="gap-1 border-tone-warning-300 bg-tone-warning-100 text-[10px] font-medium text-tone-warning-800 dark:border-tone-warning-900 dark:bg-tone-warning-950/40 dark:text-tone-warning-300"
          data-testid="human-gate-badge"
          data-human-gate-class={currentTask.human_gate_class ?? "hard"}
        >
          {currentTask.human_gate_class === "soft"
            ? t("panel.humanGate.soft")
            : t("panel.humanGate.hard")}
        </Badge>
        {currentTask.human_gate_info?.owner_name && (
          <span className="text-[11px] text-muted-foreground">
            {t("panel.humanGate.raisedBy", {
              name: currentTask.human_gate_info.owner_name,
            })}
            {currentTask.human_gate_info.marker_created_at && (
              <>
                {" "}
                · {formatRelative(currentTask.human_gate_info.marker_created_at)}
              </>
            )}
          </span>
        )}
        {user && (
          <Button
            size="sm"
            variant="outline"
            className="h-6 px-2 text-[11px]"
            data-testid="human-gate-clear-button"
            disabled={clearingGate}
            onClick={onClearHumanGate}
          >
            {clearingGate ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              t("panel.humanGate.clear")
            )}
          </Button>
        )}
      </div>
    </>
  );
}

export function TaskLabelsRow({
  labels,
  addingLabel,
  labelDraft,
  labelInputRef,
  onRemoveLabel,
  onStartAddLabel,
  onLabelDraftChange,
  onAddLabel,
  onCancelAddLabel,
}: {
  labels: string[];
  addingLabel: boolean;
  labelDraft: string;
  labelInputRef?: RefObject<HTMLInputElement | null>;
  onRemoveLabel?: (label: string) => void;
  onStartAddLabel?: () => void;
  onLabelDraftChange?: (value: string) => void;
  onAddLabel?: () => void;
  onCancelAddLabel?: () => void;
}) {
  const { t } = useTranslation("task");

  return (
    <>
      <label className="flex items-center gap-1 pt-1 text-xs text-muted-foreground">
        <Tag className="h-3 w-3" />
        {t("panel.props.labels")}
      </label>
      <div className="flex flex-wrap items-center gap-1">
        {labels.map((label) => (
          <Badge
            key={label}
            variant="secondary"
            className="cursor-pointer gap-1 text-[10px] hover:bg-destructive/20"
            onClick={() => onRemoveLabel?.(label)}
            title={t("panel.props.clickToRemove")}
          >
            {label}
            <X className="h-2 w-2" />
          </Badge>
        ))}
        {addingLabel ? (
          <Input
            ref={labelInputRef}
            value={labelDraft}
            onChange={(e) => onLabelDraftChange?.(e.target.value)}
            onBlur={onAddLabel}
            onKeyDown={(e: KeyboardEvent<HTMLInputElement>) => {
              if (e.key === "Enter") {
                e.preventDefault();
                onAddLabel?.();
              }
              if (e.key === "Escape") onCancelAddLabel?.();
            }}
            className="h-5 w-20 px-1 text-[10px]"
            placeholder={t("panel.props.labelPlaceholder")}
          />
        ) : (
          <button
            type="button"
            className="rounded border border-dashed border-border px-1.5 py-0.5 text-[10px] text-muted-foreground hover:border-primary hover:text-foreground"
            onClick={onStartAddLabel}
          >
            {t("panel.props.addLabel")}
          </button>
        )}
      </div>
    </>
  );
}

export function TaskCustomFieldsRows({
  customFieldDefs,
  customFieldValues,
  hideEmpty,
  onFieldChange,
}: {
  customFieldDefs: CustomFieldDefinition[];
  customFieldValues: Record<string, unknown>;
  hideEmpty: boolean;
  onFieldChange?: (slug: string, val: unknown) => void;
}) {
  const { t } = useTranslation("task");
  if (customFieldDefs.length === 0) return null;

  return (
    <>
      <div className="my-1 sm:col-span-2">
        <Separator />
      </div>
      <label className="flex items-center gap-1 text-xs font-medium text-muted-foreground sm:col-span-2">
        <SlidersHorizontal className="h-3 w-3" />
        {t("panel.props.customFields")}
      </label>
      {[...customFieldDefs]
        .sort((a, b) => a.position - b.position)
        .filter(
          (field) =>
            !hideEmpty || !isEmptyPropertyValue(customFieldValues[field.slug]),
        )
        .map((field) => (
          <Fragment key={field.id}>
            <label className="pt-1 text-xs text-muted-foreground">
              {field.name}
              {field.is_required && (
                <span className="ml-0.5 text-destructive">*</span>
              )}
            </label>
            <CustomFieldRenderer
              field={field}
              value={customFieldValues[field.slug]}
              onChange={(val) => onFieldChange?.(field.slug, val)}
            />
          </Fragment>
        ))}
    </>
  );
}

export function TaskDodGatesSection({
  dodGates,
  dodChecks,
}: {
  dodGates: DodGateConfig[];
  dodChecks?: Record<string, DodCheck>;
}) {
  const { t } = useTranslation("task");
  if (dodGates.length === 0) return null;

  return (
    <>
      <div className="my-1 sm:col-span-2">
        <Separator />
      </div>
      <div className="sm:col-span-2">
        <p className="mb-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          {t("panel.props.dod")}
        </p>
        <div className="flex flex-col gap-1">
          {dodGates.map((gate) => {
            const check: DodCheck | undefined = dodChecks?.[gate.name];
            const status = check?.status ?? "pending";
            return (
              <div key={gate.name} className="flex items-center gap-2 text-xs">
                {status === "pass" ? (
                  <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-tone-success-500" />
                ) : status === "fail" ? (
                  <XCircle className="h-3.5 w-3.5 shrink-0 text-tone-danger-500" />
                ) : (
                  <Circle className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
                )}
                <span
                  className={
                    status === "pass"
                      ? "text-muted-foreground line-through"
                      : "text-foreground"
                  }
                >
                  {gate.name}
                </span>
                {gate.required && status !== "pass" && (
                  <Badge
                    variant="outline"
                    className="border-tone-high-300 px-1 py-0 text-[9px] text-tone-high-600"
                  >
                    {t("panel.props.required")}
                  </Badge>
                )}
              </div>
            );
          })}
        </div>
      </div>
    </>
  );
}
