import { useState } from "react";
import { ArrowRight, Plus, Save, Trash2, Zap } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useRulesStore } from "@/stores/rules";
import { useMemberStore } from "@/stores/member";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { agentLabel } from "@/lib/agent-label";
import { apiErrorMessage } from "@/lib/api-error";
import { cn } from "@/lib/cn";
import { inlineLabel } from "@/lib/user-display";
import type {
  AssignmentRulesConfig,
  TeamDirectoryAgent,
  WorkspaceMemberWithUser,
} from "@/types";

const PRIORITIES = ["urgent", "high", "medium", "low", "none"];
const PRIORITY_LABEL_KEYS: Record<string, string> = {
  urgent: "workspace.priority.urgent",
  high: "workspace.priority.high",
  medium: "workspace.priority.medium",
  low: "workspace.priority.low",
  none: "workspace.priority.none",
};

function WsAssigneeSelect({
  value,
  onChange,
  agents,
  members,
  placeholder,
  className,
}: {
  value: string;
  onChange: (value: string) => void;
  agents: TeamDirectoryAgent[];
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
      <option value="">{placeholder ?? t("workspace.assignment.selectAssignee")}</option>
      {agents.length > 0 && (
        <optgroup label={t("workspace.assignment.agents")}>
          {agents.map((a) => (
            <option key={a.id} value={`agent:${a.id}`}>
              {agentLabel(a.name, a.short_tag)}
            </option>
          ))}
        </optgroup>
      )}
      {members.length > 0 && (
        <optgroup label={t("workspace.assignment.members")}>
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

function AssignmentRulesEditor({
  initialConfig,
  onSave,
  isSaving,
  agents,
  members,
}: {
  initialConfig: AssignmentRulesConfig;
  onSave: (config: AssignmentRulesConfig) => Promise<void>;
  isSaving: boolean;
  agents: TeamDirectoryAgent[];
  members: WorkspaceMemberWithUser[];
}) {
  const { t } = useTranslation("settings");
  const [defaultAssignee, setDefaultAssignee] = useState(
    initialConfig.default_assignee ?? "",
  );
  const [byType, setByType] = useState<{ type: string; assignee: string }[]>(
    Object.entries(initialConfig.by_type ?? {}).map(([type, assignee]) => ({
      type,
      assignee,
    })),
  );
  const [byPriority, setByPriority] = useState<
    { priority: string; assignee: string }[]
  >(
    Object.entries(initialConfig.by_priority ?? {}).map(
      ([priority, assignee]) => ({ priority, assignee }),
    ),
  );
  const [fallbackChain, setFallbackChain] = useState<string[]>(
    initialConfig.fallback_chain ?? [],
  );
  const [feedback, setFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);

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
      setFeedback({ type: "success", message: t("workspace.assignment.saved") });
    } catch (err) {
      setFeedback({
        type: "error",
        message: apiErrorMessage(err, t("workspace.assignment.saveFailed")),
      });
    }
  };

  return (
    <div className="space-y-5">
      <div className="space-y-1.5">
        <label className="text-sm font-medium">{t("workspace.assignment.defaultAssignee")}</label>
        <WsAssigneeSelect
          value={defaultAssignee}
          onChange={setDefaultAssignee}
          agents={agents}
          members={members}
          placeholder={t("workspace.assignment.none")}
        />
      </div>

      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("workspace.assignment.byType")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() =>
              setByType((prev) => [...prev, { type: "", assignee: "" }])
            }
          >
            <Plus className="h-3.5 w-3.5" />
            {t("workspace.assignment.addRule")}
          </Button>
        </div>
        {byType.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {t("workspace.assignment.noTypeRules")}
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
                  placeholder={t("workspace.assignment.typePlaceholder")}
                  className="flex-1"
                />
                <ArrowRight className="h-4 w-4 text-muted-foreground shrink-0" />
                <WsAssigneeSelect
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
                  placeholder={t("workspace.assignment.selectAssignee")}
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

      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("workspace.assignment.byPriority")}</label>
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
            {t("workspace.assignment.addRule")}
          </Button>
        </div>
        {byPriority.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {t("workspace.assignment.noPriorityRules")}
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
                      {t(PRIORITY_LABEL_KEYS[p]!)}
                    </option>
                  ))}
                </Select>
                <ArrowRight className="h-4 w-4 text-muted-foreground shrink-0" />
                <WsAssigneeSelect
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
                  placeholder={t("workspace.assignment.selectAssignee")}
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

      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("workspace.assignment.fallbackChain")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setFallbackChain((prev) => [...prev, ""])}
          >
            <Plus className="h-3.5 w-3.5" />
            {t("workspace.assignment.add")}
          </Button>
        </div>
        <p className="text-xs text-muted-foreground">
          {t("workspace.assignment.fallbackHint")}
        </p>
        {fallbackChain.length === 0 ? (
          <p className="text-xs text-muted-foreground">{t("workspace.assignment.noFallback")}</p>
        ) : (
          <div className="space-y-2">
            {fallbackChain.map((val, i) => (
              <div key={i} className="flex items-center gap-2">
                <span className="text-xs text-muted-foreground w-5 shrink-0">
                  {i + 1}.
                </span>
                <WsAssigneeSelect
                  value={val}
                  onChange={(v) =>
                    setFallbackChain((prev) =>
                      prev.map((old, idx) => (idx === i ? v : old)),
                    )
                  }
                  agents={agents}
                  members={members}
                  placeholder={t("workspace.assignment.selectAssignee")}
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
          {isSaving ? t("workspace.assignment.saving") : t("workspace.assignment.saveRules")}
        </Button>
      </div>
    </div>
  );
}

export interface WorkspaceAssignmentTabProps {
  workspaceId: string;
  canManageRules: boolean;
}

export function WorkspaceAssignmentTab({
  workspaceId,
  canManageRules,
}: WorkspaceAssignmentTabProps) {
  const { t } = useTranslation("settings");
  const { workspaceMembers } = useMemberStore();
  const {
    teamDirectory,
    wsAssignmentRules,
    isWsRulesLoading,
    saveWsAssignmentRules,
  } = useRulesStore();
  const [isSavingRules, setIsSavingRules] = useState(false);

  const handleSaveWsRules = async (config: AssignmentRulesConfig) => {
    setIsSavingRules(true);
    try {
      await saveWsAssignmentRules(workspaceId, config);
    } finally {
      setIsSavingRules(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <div className="flex items-center gap-2">
          <Zap className="h-4 w-4 text-muted-foreground" />
          <div className="space-y-1.5">
            <CardTitle>{t("workspace.tabs.assignment")}</CardTitle>
            <CardDescription>
              {t("workspace.assignment.description")}
            </CardDescription>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {isWsRulesLoading ? (
          <div className="space-y-3">
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-3/4" />
          </div>
        ) : !canManageRules ? (
          <p className="text-sm text-muted-foreground">
            {t("workspace.assignment.adminOnly")}
          </p>
        ) : (
          <AssignmentRulesEditor
            initialConfig={wsAssignmentRules ?? {}}
            onSave={handleSaveWsRules}
            isSaving={isSavingRules}
            agents={teamDirectory?.agents ?? []}
            members={workspaceMembers}
          />
        )}
      </CardContent>
    </Card>
  );
}
