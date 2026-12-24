import { useEffect, useState } from "react";
import { ArrowRight, Bot, Plus, Save, Shield, Trash2, Users, X } from "lucide-react";
import { useTranslation } from "react-i18next";
import { AgentShortTag } from "@/components/agent-short-tag";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { toast } from "@/components/ui/toast";
import { agentLabel } from "@/lib/agent-label";
import { apiErrorMessage } from "@/lib/api-error";
import { cn } from "@/lib/cn";
import { inlineLabel } from "@/lib/user-display";
import type {
  Agent,
  TaskStatus,
  TransitionRule,
  WorkflowRulesConfig,
  WorkflowRulesResponse,
  WorkspaceMemberWithUser,
} from "@/types";

const ACTOR_ROLES = ["owner", "admin", "member", "viewer", "agent"] as const;

export interface WorkflowRulesSectionProps {
  workflowRules: WorkflowRulesResponse | null;
  isLoading: boolean;
  onSave: (config: WorkflowRulesConfig) => Promise<void>;
  isSaving: boolean;
  statuses: TaskStatus[];
  agents: Agent[];
  members: WorkspaceMemberWithUser[];
}

function parseAllowed(allowed: string[]): {
  roles: string[];
  agents: string[];
  users: string[];
} {
  const roles: string[] = [];
  const agentIds: string[] = [];
  const userIds: string[] = [];
  for (const a of allowed) {
    if (a.startsWith("agent:")) agentIds.push(a.slice(6));
    else if (a.startsWith("user:")) userIds.push(a.slice(5));
    else if (a.startsWith("role:")) roles.push(a.slice(5));
    else roles.push(a);
  }
  return { roles, agents: agentIds, users: userIds };
}

function buildAllowed(
  roles: string[],
  agentIds: string[],
  userIds: string[],
): string[] {
  return [
    ...roles.map((r) => `role:${r}`),
    ...agentIds.map((id) => `agent:${id}`),
    ...userIds.map((id) => `user:${id}`),
  ];
}

export function WorkflowRulesSection({
  workflowRules,
  isLoading,
  onSave,
  isSaving,
  statuses,
  agents,
  members,
}: WorkflowRulesSectionProps) {
  const { t } = useTranslation("settings");
  const [enforcementMode, setEnforcementMode] = useState(
    workflowRules?.enforcement_mode ?? "advisory",
  );
  const [transitions, setTransitions] = useState<
    { from: string; to: string; allowed: string[]; description: string }[]
  >(
    Object.entries(workflowRules?.transitions ?? {}).map(([key, rule]) => {
      const [from, to] = key.split("->").map((s) => s.trim());
      return {
        from: from ?? key,
        to: to ?? "",
        allowed: (rule as TransitionRule).allowed,
        description: (rule as TransitionRule).description ?? "",
      };
    }),
  );
  const [feedback, setFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);
  const [confirmStrictOpen, setConfirmStrictOpen] = useState(false);

  useEffect(() => {
    setEnforcementMode(workflowRules?.enforcement_mode ?? "advisory");
    setTransitions(
      Object.entries(workflowRules?.transitions ?? {}).map(([key, rule]) => {
        const [from, to] = key.split("->").map((s) => s.trim());
        return {
          from: from ?? key,
          to: to ?? "",
          allowed: (rule as TransitionRule).allowed,
          description: (rule as TransitionRule).description ?? "",
        };
      }),
    );
  }, [workflowRules]);

  const handleSave = async () => {
    setFeedback(null);
    const transitionsMap: Record<string, TransitionRule> = {};
    for (const tr of transitions) {
      if (!tr.from.trim() || !tr.to.trim()) continue;
      const key = `${tr.from.trim()} -> ${tr.to.trim()}`;
      transitionsMap[key] = {
        allowed: tr.allowed.filter(Boolean),
        description: tr.description.trim() || undefined,
      };
    }
    const config: WorkflowRulesConfig = {
      enforcement_mode: enforcementMode,
      transitions: transitionsMap,
    };
    try {
      await onSave(config);
      setFeedback({ type: "success", message: t("project.workflow.saved") });
      toast.success(t("project.workflow.saved"));
    } catch (err) {
      setFeedback({
        type: "error",
        message: apiErrorMessage(err, t("project.rules.saveFailed")),
      });
      toast.error(apiErrorMessage(err, t("project.rules.saveFailed")));
    }
  };

  if (isLoading) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-3/4" />
      </div>
    );
  }

  return (
    <div className="space-y-5">
      {/* Enforcement mode */}
      <div className="space-y-1.5">
        <label className="text-sm font-medium">{t("project.workflow.enforcementMode")}</label>
        <div className="flex gap-2">
          <Button
            type="button"
            variant={enforcementMode === "advisory" ? "default" : "outline"}
            size="sm"
            onClick={() => setEnforcementMode("advisory")}
          >
            {t("project.workflow.advisory")}
          </Button>
          <Button
            type="button"
            variant={enforcementMode === "strict" ? "default" : "outline"}
            size="sm"
            onClick={() => setConfirmStrictOpen(true)}
          >
            {t("project.workflow.strict")}
          </Button>
        </div>
        <p className="text-xs text-muted-foreground">
          {enforcementMode === "strict"
            ? t("project.workflow.strictHint")
            : t("project.workflow.advisoryHint")}
        </p>
      </div>

      <ConfirmDialog
        open={confirmStrictOpen}
        onClose={() => setConfirmStrictOpen(false)}
        onConfirm={() => {
          setEnforcementMode("strict");
          setConfirmStrictOpen(false);
        }}
        title={t("project.workflow.strictConfirmTitle")}
        description={t("project.workflow.strictConfirmDesc")}
        confirmText={t("project.workflow.strictConfirmOk")}
      />

      {/* Transitions table */}
      <div className="space-y-2">
        <div className="flex items-center justify-between">
          <label className="text-sm font-medium">{t("project.workflow.allowedTransitions")}</label>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() =>
              setTransitions((prev) => [
                ...prev,
                { from: "", to: "", allowed: [], description: "" },
              ])
            }
          >
            <Plus className="h-3.5 w-3.5" />
            {t("project.workflow.addTransition")}
          </Button>
        </div>
        {transitions.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            {t("project.workflow.noTransitions")}
          </p>
        ) : (
          <div className="space-y-3">
            {transitions.map((tr, i) => (
              <div
                key={i}
                className="rounded-lg border border-border p-3 space-y-2"
              >
                <div className="flex items-center gap-2">
                  <Select
                    value={tr.from}
                    onChange={(e) =>
                      setTransitions((prev) =>
                        prev.map((r, idx) =>
                          idx === i ? { ...r, from: e.target.value } : r,
                        ),
                      )
                    }
                    className="flex-1 text-sm"
                  >
                    <option value="">{t("project.workflow.selectStatus")}</option>
                    {statuses.map((s) => (
                      <option key={s.id} value={s.name}>
                        {s.name}
                      </option>
                    ))}
                  </Select>
                  <ArrowRight className="h-4 w-4 text-muted-foreground shrink-0" />
                  <Select
                    value={tr.to}
                    onChange={(e) =>
                      setTransitions((prev) =>
                        prev.map((r, idx) =>
                          idx === i ? { ...r, to: e.target.value } : r,
                        ),
                      )
                    }
                    className="flex-1 text-sm"
                  >
                    <option value="">{t("project.workflow.selectStatus")}</option>
                    {statuses.map((s) => (
                      <option key={s.id} value={s.name}>
                        {s.name}
                      </option>
                    ))}
                  </Select>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    className="h-8 w-8 text-muted-foreground hover:text-destructive shrink-0"
                    onClick={() =>
                      setTransitions((prev) => prev.filter((_, idx) => idx !== i))
                    }
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                </div>

                <div className="space-y-2">
                  <span className="text-xs text-muted-foreground font-medium">
                    {t("project.workflow.allowedActors")}
                  </span>
                  <div className="space-y-1">
                    <span className="text-xs text-muted-foreground">
                      {t("project.workflow.roles")}
                    </span>
                    <div className="flex flex-wrap gap-1.5">
                      {ACTOR_ROLES.map((role) => {
                        const parsed = parseAllowed(tr.allowed);
                        const selected = parsed.roles.includes(role);
                        return (
                          <Badge
                            key={role}
                            variant={selected ? "default" : "outline"}
                            className="cursor-pointer select-none capitalize"
                            onClick={() =>
                              setTransitions((prev) =>
                                prev.map((r, idx) => {
                                  if (idx !== i) return r;
                                  const p = parseAllowed(r.allowed);
                                  const nextRoles = selected
                                    ? p.roles.filter((x) => x !== role)
                                    : [...p.roles, role];
                                  return {
                                    ...r,
                                    allowed: buildAllowed(
                                      nextRoles,
                                      p.agents,
                                      p.users,
                                    ),
                                  };
                                }),
                              )
                            }
                          >
                            {t(`project.role.${role}`)}
                          </Badge>
                        );
                      })}
                    </div>
                  </div>

                  <div className="space-y-1.5">
                    <span className="text-xs text-muted-foreground">
                      {t("project.workflow.specificActors")}
                    </span>
                    {(() => {
                      const parsed = parseAllowed(tr.allowed);
                      const hasActors =
                        parsed.agents.length > 0 || parsed.users.length > 0;
                      return (
                        <>
                          {hasActors && (
                            <div className="flex flex-wrap gap-1.5">
                              {parsed.agents.map((agentId) => {
                                const agent = agents.find((a) => a.id === agentId);
                                return (
                                  <Badge
                                    key={agentId}
                                    variant="secondary"
                                    className="gap-1 pr-1"
                                  >
                                    <Bot className="h-3 w-3" />
                                    <span>
                                      {agent?.name ?? agentId.slice(0, 8)}
                                      <AgentShortTag id={agentId} />
                                    </span>
                                    <button
                                      type="button"
                                      className="ml-0.5 rounded-sm hover:bg-muted-foreground/20"
                                      onClick={() =>
                                        setTransitions((prev) =>
                                          prev.map((r, idx) => {
                                            if (idx !== i) return r;
                                            const p = parseAllowed(r.allowed);
                                            return {
                                              ...r,
                                              allowed: buildAllowed(
                                                p.roles,
                                                p.agents.filter((id) => id !== agentId),
                                                p.users,
                                              ),
                                            };
                                          }),
                                        )
                                      }
                                    >
                                      <X className="h-3 w-3" />
                                    </button>
                                  </Badge>
                                );
                              })}
                              {parsed.users.map((userId) => {
                                const member = members.find((m) => m.user_id === userId);
                                return (
                                  <Badge
                                    key={userId}
                                    variant="secondary"
                                    className="gap-1 pr-1"
                                  >
                                    <Users className="h-3 w-3" />
                                    {member?.user?.name ?? userId.slice(0, 8)}
                                    <button
                                      type="button"
                                      className="ml-0.5 rounded-sm hover:bg-muted-foreground/20"
                                      onClick={() =>
                                        setTransitions((prev) =>
                                          prev.map((r, idx) => {
                                            if (idx !== i) return r;
                                            const p = parseAllowed(r.allowed);
                                            return {
                                              ...r,
                                              allowed: buildAllowed(
                                                p.roles,
                                                p.agents,
                                                p.users.filter((id) => id !== userId),
                                              ),
                                            };
                                          }),
                                        )
                                      }
                                    >
                                      <X className="h-3 w-3" />
                                    </button>
                                  </Badge>
                                );
                              })}
                            </div>
                          )}
                          <Select
                            value=""
                            onChange={(e) => {
                              const val = e.target.value;
                              if (!val) return;
                              setTransitions((prev) =>
                                prev.map((r, idx) => {
                                  if (idx !== i) return r;
                                  const p = parseAllowed(r.allowed);
                                  if (val.startsWith("agent:")) {
                                    const id = val.slice(6);
                                    if (p.agents.includes(id)) return r;
                                    return {
                                      ...r,
                                      allowed: buildAllowed(
                                        p.roles,
                                        [...p.agents, id],
                                        p.users,
                                      ),
                                    };
                                  } else if (val.startsWith("user:")) {
                                    const id = val.slice(5);
                                    if (p.users.includes(id)) return r;
                                    return {
                                      ...r,
                                      allowed: buildAllowed(
                                        p.roles,
                                        p.agents,
                                        [...p.users, id],
                                      ),
                                    };
                                  }
                                  return r;
                                }),
                              );
                            }}
                            className="text-sm"
                          >
                            <option value="">
                              {t("project.workflow.addActor")}
                            </option>
                            {agents.length > 0 && (
                              <optgroup label={t("project.common.agents")}>
                                {agents
                                  .filter(
                                    (a) =>
                                      !parseAllowed(tr.allowed).agents.includes(a.id),
                                  )
                                  .map((a) => (
                                    <option key={a.id} value={`agent:${a.id}`}>
                                      {agentLabel(a.name, a.short_tag)}
                                    </option>
                                  ))}
                              </optgroup>
                            )}
                            {members.length > 0 && (
                              <optgroup label={t("project.common.members")}>
                                {members
                                  .filter(
                                    (m) =>
                                      !parseAllowed(tr.allowed).users.includes(m.user_id),
                                  )
                                  .map((m) => (
                                    <option key={m.user_id} value={`user:${m.user_id}`}>
                                      {inlineLabel(m.user)}
                                    </option>
                                  ))}
                              </optgroup>
                            )}
                          </Select>
                        </>
                      );
                    })()}
                  </div>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* My permissions (read-only, from backend) */}
      {workflowRules?.my_permissions && (
        <div className="rounded-lg border border-border bg-muted/30 p-3 space-y-2">
          <div className="flex items-center gap-2">
            <Shield className="h-4 w-4 text-muted-foreground" />
            <span className="text-sm font-medium">
              {t("project.workflow.myPermissions", {
                role: workflowRules.my_permissions.my_role,
              })}
            </span>
          </div>
          <div className="flex flex-wrap gap-2 text-xs">
            {workflowRules.my_permissions.can_create_tasks && (
              <Badge variant="outline">{t("project.workflow.createTasks")}</Badge>
            )}
            {workflowRules.my_permissions.can_delete_tasks && (
              <Badge variant="outline">{t("project.workflow.deleteTasks")}</Badge>
            )}
            {workflowRules.my_permissions.can_reassign && (
              <Badge variant="outline">{t("project.workflow.reassign")}</Badge>
            )}
            {Object.entries(workflowRules.my_permissions.can_transition).map(
              ([key, allowed]) => (
                <Badge
                  key={key}
                  variant={allowed ? "secondary" : "outline"}
                  className={cn(!allowed && "opacity-50")}
                >
                  {allowed ? "" : t("project.workflow.no")}
                  {key.replace("->", "→")}
                </Badge>
              ),
            )}
          </div>
        </div>
      )}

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
