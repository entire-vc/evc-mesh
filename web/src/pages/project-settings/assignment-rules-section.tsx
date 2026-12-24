import { useEffect, useState } from "react";
import { ArrowRight, Plus, Save, Trash2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { agentLabel } from "@/lib/agent-label";
import { apiErrorMessage } from "@/lib/api-error";
import { cn } from "@/lib/cn";
import { inlineLabel } from "@/lib/user-display";
import type {
  Agent,
  AssignmentRulesConfig,
  EffectiveAssignmentRules,
  WorkspaceMemberWithUser,
} from "@/types";

const PRIORITIES = ["urgent", "high", "medium", "low", "none"];

function AssigneeSelect({
  value,
  onChange,
  agents,
  members,
  placeholder,
  className,
}: {
  value: string;
  onChange: (value: string) => void;
  agents: Agent[];
  members: WorkspaceMemberWithUser[];
  placeholder?: string;
  className?: string;
}) {
  const { t } = useTranslation("settings");
  return (
    <Select
      value={value}
      onChange={(e) => onChange(e.target.value)}
      className={className}
    >
      <option value="">{placeholder ?? t("project.assign.selectAssignee")}</option>
      {agents.length > 0 && (
        <optgroup label={t("project.common.agents")}>
          {agents.map((a) => (
            <option key={a.id} value={`agent:${a.id}`}>
              {agentLabel(a.name, a.short_tag)}
            </option>
          ))}
        </optgroup>
      )}
      {members.length > 0 && (
        <optgroup label={t("project.common.members")}>
          {members.map((m) => (
            <option key={m.user_id} value={`user:${m.user_id}`}>
              {inlineLabel(m.user)}
            </option>
          ))}
        </optgroup>
      )}
    </Select>
  );
}

export interface ProjectAssignmentRulesSectionProps {
  effectiveRules: EffectiveAssignmentRules | null;
  isLoading: boolean;
  onSave: (config: AssignmentRulesConfig) => Promise<void>;
  isSaving: boolean;
  agents: Agent[];
  members: WorkspaceMemberWithUser[];
}

export function ProjectAssignmentRulesSection({
  effectiveRules,
  isLoading,
  onSave,
  isSaving,
  agents,
  members,
}: ProjectAssignmentRulesSectionProps) {
  const { t } = useTranslation("settings");
  const [defaultAssignee, setDefaultAssignee] = useState(
    effectiveRules?.default_assignee?.value ?? "",
  );
  const [byType, setByType] = useState<{ type: string; assignee: string }[]>(
    Object.entries(effectiveRules?.by_type ?? {}).map(([type, rule]) => ({
      type,
      assignee: rule.value,
    })),
  );
  const [byPriority, setByPriority] = useState<
    { priority: string; assignee: string }[]
  >(
    Object.entries(effectiveRules?.by_priority ?? {}).map(
      ([priority, rule]) => ({ priority, assignee: rule.value }),
    ),
  );
  const [fallbackChain, setFallbackChain] = useState<string[]>(
    effectiveRules?.fallback_chain ?? [],
  );
  const [feedback, setFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);

  useEffect(() => {
    setDefaultAssignee(effectiveRules?.default_assignee?.value ?? "");
    setByType(
      Object.entries(effectiveRules?.by_type ?? {}).map(([type, rule]) => ({
        type,
        assignee: rule.value,
      })),
    );
    setByPriority(
      Object.entries(effectiveRules?.by_priority ?? {}).map(
        ([priority, rule]) => ({ priority, assignee: rule.value }),
      ),
    );
    setFallbackChain(effectiveRules?.fallback_chain ?? []);
  }, [effectiveRules]);

  const handleSave = async () => {
    setFeedback(null);
    const config: AssignmentRulesConfig = {};
    if (defaultAssignee.trim()) {
      config.default_assignee = defaultAssignee.trim();
    }
    if (byType.length > 0) {
      config.by_type = Object.fromEntries(
        byType
          .filter((r) => r.type.trim() && r.assignee.trim())
          .map((r) => [r.type.trim(), r.assignee.trim()]),
      );
    }
    if (byPriority.length > 0) {
      config.by_priority = Object.fromEntries(
        byPriority
          .filter((r) => r.priority && r.assignee.trim())
          .map((r) => [r.priority, r.assignee.trim()]),
      );
    }
    if (fallbackChain.some((v) => v.trim())) {
      config.fallback_chain = fallbackChain.filter((v) => v.trim());
    }
    try {
      await onSave(config);
      setFeedback({ type: "success", message: t("project.assign.saved") });
    } catch (err) {
      setFeedback({
        type: "error",
        message: apiErrorMessage(err, t("project.rules.saveFailed")),
      });
    }
  };

  if (isLoading) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-3/4" />
      </div>
    );
  }

  const SourceBadge = ({ source }: { source?: string }) => {
    if (!source || source === "project") return null;
    return (
      <Badge variant="outline" className="text-xs ml-1.5">
        {t("project.assign.inheritedFrom", { source })}
      </Badge>
    );
  };

  return (
    <div className="space-y-5">
      {/* Default assignee */}
      <div className="space-y-1.5">
        <div className="flex items-center">
          <label className="text-sm font-medium">{t("project.assign.defaultAssignee")}</label>
          <SourceBadge source={effectiveRules?.default_assignee?.source} />
        </div>
        <AssigneeSelect
          value={defaultAssignee}
          onChange={setDefaultAssignee}
          agents={agents}
          members={members}
          placeholder={t("project.assign.noneInherit")}
        />
        <p className="text-xs text-muted-foreground">
          {t("project.assign.overrideHint")}
        </p>
      </div>

      {/* By type rules */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("project.assign.byTaskType")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() =>
              setByType((prev) => [...prev, { type: "", assignee: "" }])
            }
          >
            <Plus className="h-3.5 w-3.5" />
            {t("project.assign.addRule")}
          </Button>
        </div>
        {byType.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {t("project.assign.noTypeRules")}
          </p>
        ) : (
          <div className="space-y-2">
            {byType.map((rule, i) => (
              <div key={i} className="flex items-center gap-2">
                <Input
                  value={rule.type}
                  onChange={(e) =>
                    setByType((prev) =>
                      prev.map((r, idx) =>
                        idx === i ? { ...r, type: e.target.value } : r,
                      ),
                    )
                  }
                  placeholder={t("project.assign.taskType")}
                  className="flex-1"
                />
                <ArrowRight className="h-4 w-4 text-muted-foreground shrink-0" />
                <AssigneeSelect
                  value={rule.assignee}
                  onChange={(val) =>
                    setByType((prev) =>
                      prev.map((r, idx) =>
                        idx === i ? { ...r, assignee: val } : r,
                      ),
                    )
                  }
                  agents={agents}
                  members={members}
                  className="flex-1"
                />
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="h-8 w-8 text-muted-foreground hover:text-destructive shrink-0"
                  onClick={() =>
                    setByType((prev) => prev.filter((_, idx) => idx !== i))
                  }
                >
                  <Trash2 className="h-3.5 w-3.5" />
                </Button>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* By priority */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("project.assign.byPriority")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() =>
              setByPriority((prev) => [
                ...prev,
                { priority: "medium", assignee: "" },
              ])
            }
          >
            <Plus className="h-3.5 w-3.5" />
            {t("project.assign.addRule")}
          </Button>
        </div>
        {byPriority.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {t("project.assign.noPriorityRules")}
          </p>
        ) : (
          <div className="space-y-2">
            {byPriority.map((rule, i) => (
              <div key={i} className="flex items-center gap-2">
                <Select
                  value={rule.priority}
                  onChange={(e) =>
                    setByPriority((prev) =>
                      prev.map((r, idx) =>
                        idx === i ? { ...r, priority: e.target.value } : r,
                      ),
                    )
                  }
                  className="flex-1"
                >
                  {PRIORITIES.map((p) => (
                    <option key={p} value={p} className="capitalize">
                      {t(`project.priority.${p}`)}
                    </option>
                  ))}
                </Select>
                <ArrowRight className="h-4 w-4 text-muted-foreground shrink-0" />
                <AssigneeSelect
                  value={rule.assignee}
                  onChange={(val) =>
                    setByPriority((prev) =>
                      prev.map((r, idx) =>
                        idx === i ? { ...r, assignee: val } : r,
                      ),
                    )
                  }
                  agents={agents}
                  members={members}
                  className="flex-1"
                />
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="h-8 w-8 text-muted-foreground hover:text-destructive shrink-0"
                  onClick={() =>
                    setByPriority((prev) => prev.filter((_, idx) => idx !== i))
                  }
                >
                  <Trash2 className="h-3.5 w-3.5" />
                </Button>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* Fallback chain */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("project.assign.fallbackChain")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setFallbackChain((prev) => [...prev, ""])}
          >
            <Plus className="h-3.5 w-3.5" />
            {t("project.assign.add")}
          </Button>
        </div>
        {fallbackChain.length === 0 ? (
          <p className="text-xs text-muted-foreground">{t("project.assign.noFallback")}</p>
        ) : (
          <div className="space-y-2">
            {fallbackChain.map((val, i) => (
              <div key={i} className="flex items-center gap-2">
                <span className="text-xs text-muted-foreground w-5 shrink-0">
                  {i + 1}.
                </span>
                <AssigneeSelect
                  value={val}
                  onChange={(newVal) =>
                    setFallbackChain((prev) =>
                      prev.map((v, idx) => (idx === i ? newVal : v)),
                    )
                  }
                  agents={agents}
                  members={members}
                  className="flex-1"
                />
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="h-8 w-8 text-muted-foreground hover:text-destructive shrink-0"
                  onClick={() =>
                    setFallbackChain((prev) => prev.filter((_, idx) => idx !== i))
                  }
                >
                  <Trash2 className="h-3.5 w-3.5" />
                </Button>
              </div>
            ))}
          </div>
        )}
      </div>

      {feedback && (
        <p
          className={cn(
            "text-sm",
            feedback.type === "success" ? "text-tone-success-600" : "text-destructive",
          )}
        >
          {feedback.message}
        </p>
      )}

      <div className="flex justify-end">
        <Button type="button" onClick={handleSave} disabled={isSaving}>
          <Save className="h-4 w-4" />
          {isSaving ? t("project.rules.saving") : t("project.rules.save")}
        </Button>
      </div>
    </div>
  );
}
