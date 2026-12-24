import { AgentShortTag } from "@/components/agent-short-tag";
import { agentLabel } from "@/lib/agent-label";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { ArrowUpCircle, Check, Clock, Layers, Pencil, RefreshCw, Trash2, X } from "lucide-react";
import { cn } from "@/lib/cn";
import { agentStatusConfig, agentTypeConfig, asCapabilityList, getEffectiveStatus, isAgentStale, splitList } from "@/lib/agent-utils";
import { formatDate, formatRelative } from "@/lib/utils";
import { useAgentStore } from "@/stores/agent";
import { useMemberStore } from "@/stores/member";
import { useWorkspaceStore } from "@/stores/workspace";
import { useAgentWorkspaceGrantStore } from "@/stores/agent-workspace-grant";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { AgentRepositoryAccess } from "@/components/agent-repository-access";
import { api } from "@/lib/api";
import type { OperatorAgent } from "@/lib/my-runner";
import { useAuthStore } from "@/stores/auth";
import { AgentRuntimeTabs, type AgentTabId } from "@/components/agent-runtime-tabs";
import { ApiKeyRevealPanel } from "@/components/api-key-reveal";
import type { Agent, AgentProfileUpdateRequest, AgentType } from "@/types";
import { inlineLabel } from "@/lib/user-display";
import { apiErrorMessage } from "@/lib/api-error";

interface AgentDetailDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  agent: Agent | null;
  /** Derived presence from the org-chart payload (GET /agents does not carry it). */
  computedStatus?: string | null;
  /** The tab the dialog opens with (the agent page's `?tab=`). */
  initialTab?: AgentTabId;
}

type DialogMode = "detail" | "regenerate-confirm" | "regenerate-key" | "delete-confirm";

export function AgentDetailDialog({
  open,
  onOpenChange,
  agent,
  computedStatus,
  initialTab,
}: AgentDetailDialogProps) {
  const { t } = useTranslation("integrations");
  const { agents, updateAgent, updateAgentProfile, deleteAgent, regenerateKey } = useAgentStore();
  const { currentWorkspace } = useWorkspaceStore();
  const { workspaceMembers, fetchWorkspaceMembers, myRole, myRoleLoaded, myRoleError, myRoleWorkspaceId } = useMemberStore();
  // The server grants both the agent's workspace list and the runtime catalog to
  // owner/admin only. Asking as a member/viewer is a guaranteed 403, which the
  // browser logs as console.error, so the role is checked first. While the role
  // is still loading nothing is requested; a failed role lookup falls back to asking.
  const roleSettled = myRoleLoaded && myRoleWorkspaceId === currentWorkspace?.id;
  // The error belongs to the settled lookup only: one left over from another workspace says nothing here.
  const privilegedRead: boolean | null = !roleSettled
    ? null
    : myRoleError
      ? true
      : myRole === "owner" || myRole === "admin";
  const currentUserId = useAuthStore((st) => st.user?.id);
  // The server admits the agent's operator (operator_user_id) or an owner/admin of its home workspace.
  // supervisor_user_id is a different field and grants nothing. The operator link is only visible
  // through the caller's own runtime list; until it is confirmed the editor stays read-only.
  const [operatorOf, setOperatorOf] = useState<{ agentId: string; userId: string } | null>(null);
  useEffect(() => {
    if (!open || !agent?.id || !agent.workspace_id || !currentUserId) return;
    let cancelled = false;
    // The list is filtered by the agent's HOME workspace (the server's authorization scope), which for a
    // guest agent differs from the workspace being viewed.
    api<{ agents: OperatorAgent[] | null }>(`/api/v1/me/runtime/agents?workspace_id=${encodeURIComponent(agent.workspace_id)}`)
      .then((r) => {
        if (cancelled) return;
        const mine = (r.agents ?? []).some((a) => a.agent_id === agent.id && a.operator_user_id === currentUserId);
        setOperatorOf(mine ? { agentId: agent.id, userId: currentUserId } : null);
      })
      .catch(() => { if (!cancelled) setOperatorOf(null); });
    return () => { cancelled = true; };
  }, [open, agent?.id, agent?.workspace_id, currentUserId]);
  const isOperator = !!operatorOf && operatorOf.agentId === agent?.id && operatorOf.userId === currentUserId;
  const {
    agentWorkspaces,
    isLoadingAgentWorkspaces,
    agentWorkspacesForbidden,
    fetchAgentWorkspaces,
  } = useAgentWorkspaceGrantStore();

  useEffect(() => {
    if (open && currentWorkspace) {
      void fetchWorkspaceMembers(currentWorkspace.id);
    }
  }, [open, currentWorkspace, fetchWorkspaceMembers]);

  useEffect(() => {
    if (open && agent && privilegedRead) {
      void fetchAgentWorkspaces(agent.id);
    }
    // Keyed on agent?.id rather than the whole agent object: agent comes from
    // a list that gets a new array/object identity on every unrelated field
    // update (heartbeat, status), which would otherwise refetch on every poll.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, agent?.id, fetchAgentWorkspaces, privilegedRead]);

  const [shortTagDraft, setShortTagDraft] = useState(agent?.short_tag ?? "");
  const [isSavingShortTag, setIsSavingShortTag] = useState(false);
  const shortTagPending = useRef(false);
  const shortTagSaved = useRef(agent?.short_tag ?? "");
  const editedAgentId = useRef(agent?.id);
  editedAgentId.current = agent?.id;

  useEffect(() => {
    shortTagSaved.current = agent?.short_tag ?? "";
    setShortTagDraft(shortTagSaved.current);
  }, [open, agent?.id, agent?.short_tag]);

  const handleSaveShortTag = useCallback(async () => {
    if (!agent || shortTagPending.current) return;
    const value = shortTagDraft.trim();
    if (value === shortTagSaved.current) {
      setShortTagDraft(value);
      return;
    }
    const id = agent.id;
    shortTagPending.current = true;
    setIsSavingShortTag(true);
    setError(null);
    try {
      const saved = await updateAgent(id, { short_tag: value || null });
      if (editedAgentId.current === id) {
        shortTagSaved.current = saved.short_tag ?? "";
        setShortTagDraft(shortTagSaved.current);
      }
    } catch (err) {
      if (editedAgentId.current === id) setError(apiErrorMessage(err, t("agentDetail.error.updateShortTag")));
    } finally {
      shortTagPending.current = false;
      setIsSavingShortTag(false);
    }
  }, [agent, shortTagDraft, updateAgent, t]);

  const [mode, setMode] = useState<DialogMode>("detail");
  const [editingName, setEditingName] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [editingDescription, setEditingDescription] = useState(false);
  const [descriptionDraft, setDescriptionDraft] = useState("");
  const [editingRole, setEditingRole] = useState(false);
  const [roleDraft, setRoleDraft] = useState("");
  const [editingModel, setEditingModel] = useState(false);
  const [modelDraft, setModelDraft] = useState("");
  const [editingCallbackUrl, setEditingCallbackUrl] = useState(false);
  const [callbackUrlDraft, setCallbackUrlDraft] = useState("");
  // Five fields new to this form, all routed through
  // PUT /agents/:id/profile — one editing slot instead of 5x the
  // editing-boolean/draft-string pairs above, since only one can be open
  // at a time anyway.
  const [editingProfileField, setEditingProfileField] = useState<
    "responsibility_zone" | "working_hours" | "accepts_from" | "max_concurrent_tasks" | "escalation_to" | "capabilities" | null
  >(null);
  const [profileFieldDraft, setProfileFieldDraft] = useState("");
  const [newApiKey, setNewApiKey] = useState<string | null>(null);
  const [isLoading, setIsLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const resetState = useCallback(() => {
    setMode("detail");
    setEditingName(false);
    setNameDraft("");
    setEditingDescription(false);
    setDescriptionDraft("");
    setEditingRole(false);
    setRoleDraft("");
    setEditingModel(false);
    setModelDraft("");
    setEditingCallbackUrl(false);
    setCallbackUrlDraft("");
    setEditingProfileField(null);
    setProfileFieldDraft("");
    setNewApiKey(null);
    setIsLoading(false);
    setError(null);
  }, []);

  const handleClose = useCallback(() => {
    onOpenChange(false);
    setTimeout(resetState, 200);
  }, [onOpenChange, resetState]);

  const handleStartEditName = useCallback(() => {
    if (!agent) return;
    setNameDraft(agent.name);
    setEditingName(true);
  }, [agent]);

  const handleSaveName = useCallback(async () => {
    if (!agent || !nameDraft.trim()) return;
    setIsLoading(true);
    setError(null);
    try {
      await updateAgent(agent.id, { name: nameDraft.trim() });
      setEditingName(false);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateAgent")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, nameDraft, updateAgent, t]);

  const handleStartEditDescription = useCallback(() => {
    if (!agent) return;
    setDescriptionDraft(agent.profile_description ?? "");
    setEditingDescription(true);
  }, [agent]);

  const handleSaveDescription = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      await updateAgent(agent.id, { profile_description: descriptionDraft.trim() });
      setEditingDescription(false);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateDescription")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, descriptionDraft, updateAgent, t]);

  const handleStartEditRole = useCallback(() => {
    if (!agent) return;
    setRoleDraft(agent.role ?? "");
    setEditingRole(true);
  }, [agent]);

  const handleSaveRole = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      await updateAgent(agent.id, { role: roleDraft.trim() });
      setEditingRole(false);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateRole")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, roleDraft, updateAgent, t]);

  const handleStartEditModel = useCallback(() => {
    if (!agent) return;
    setModelDraft(agent.model ?? "");
    setEditingModel(true);
  }, [agent]);

  const handleSaveModel = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      // "" clears the model back to "not reported" (NULL on the server).
      await updateAgent(agent.id, { model: modelDraft.trim() });
      setEditingModel(false);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateModel")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, modelDraft, updateAgent, t]);

  const handleChangeHarness = useCallback(
    async (agentType: AgentType) => {
      if (!agent) return;
      setError(null);
      try {
        await updateAgent(agent.id, { agent_type: agentType });
      } catch (err) {
        // The select is controlled by agent.agent_type, which the store did not
        // change, so it snaps back to the previous harness on its own.
        setError(apiErrorMessage(err, t("agentDetail.error.updateHarness")));
      }
    },
    [agent, updateAgent, t],
  );

  const handleStartEditCallbackUrl = useCallback(() => {
    if (!agent) return;
    setCallbackUrlDraft(agent.callback_url ?? "");
    setEditingCallbackUrl(true);
  }, [agent]);

  const handleSaveCallbackUrl = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      await updateAgent(agent.id, { callback_url: callbackUrlDraft.trim() });
      setEditingCallbackUrl(false);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateCallbackUrl")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, callbackUrlDraft, updateAgent, t]);

  const handleStartEditProfileField = useCallback(
    (field: NonNullable<typeof editingProfileField>, initialValue: string) => {
      setProfileFieldDraft(initialValue);
      setEditingProfileField(field);
    },
    [],
  );

  const handleSaveProfileField = useCallback(async () => {
    if (!agent || !editingProfileField) return;
    setIsLoading(true);
    setError(null);
    try {
      const req: AgentProfileUpdateRequest = {};
      switch (editingProfileField) {
        case "responsibility_zone":
          req.responsibility_zone = profileFieldDraft.trim();
          break;
        case "working_hours":
          req.working_hours = profileFieldDraft.trim();
          break;
        case "accepts_from": {
          const list = splitList(profileFieldDraft);
          // Same rule as at creation: clearing the field means "accept
          // from anyone", not "not configured" — send an explicit "*"
          // rather than an empty array.
          req.accepts_from = list.length > 0 ? list : ["*"];
          break;
        }
        case "escalation_to":
          req.escalation_to = profileFieldDraft.trim();
          break;
        case "max_concurrent_tasks": {
          const parsed = parseInt(profileFieldDraft, 10);
          if (!Number.isFinite(parsed) || parsed < 0) {
            // The Save button is disabled for this exact condition (see
            // isMaxConcurrentDraftValid below) — reaching here would mean
            // it was clicked anyway (e.g. Enter key). Refuse rather than
            // silently commit 0 ("takes no tasks"), the failure this whole
            // task exists to prevent, just reachable from the edit path.
            setIsLoading(false);
            return;
          }
          req.max_concurrent_tasks = parsed;
          break;
        }
        case "capabilities": {
          const caps = splitList(profileFieldDraft);
          req.capabilities = Object.fromEntries(caps.map((c) => [c, true]));
          break;
        }
      }
      await updateAgentProfile(agent.id, req);
      setEditingProfileField(null);
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.updateAgent")));
    } finally {
      setIsLoading(false);
    }
  }, [agent, editingProfileField, profileFieldDraft, updateAgentProfile, t]);

  const handleRegenerateKey = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      const result = await regenerateKey(agent.id);
      setNewApiKey(result.api_key);
      setMode("regenerate-key");
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.regenerateKey")));
      setMode("detail");
    } finally {
      setIsLoading(false);
    }
  }, [agent, regenerateKey, t]);

  const handleDelete = useCallback(async () => {
    if (!agent) return;
    setIsLoading(true);
    setError(null);
    try {
      await deleteAgent(agent.id);
      handleClose();
    } catch (err) {
      setError(apiErrorMessage(err, t("agentDetail.error.deleteAgent")));
      setMode("detail");
    } finally {
      setIsLoading(false);
    }
  }, [agent, deleteAgent, handleClose, t]);

  // Other agents that can be a parent (exclude self and own children to prevent cycles)
  const parentCandidates = useMemo(
    () => (agent ? agents.filter((a) => a.id !== agent.id) : []),
    [agents, agent],
  );

  if (!agent) return null;

  const effectiveStatus = getEffectiveStatus(agent, computedStatus);
  const statusConfig = agentStatusConfig[effectiveStatus];
  const stale = isAgentStale(agent);
  // A computed status already folds heartbeat freshness in; "stale" next to it would contradict it.
  const showStaleMark = stale && !computedStatus && effectiveStatus === "online";

  const tasksCompleted = agent.total_tasks_completed ?? null;
  const totalErrors = agent.total_errors ?? null;

  // Delete confirmation mode
  if (mode === "delete-confirm") {
    return (
      <Dialog open={open} onOpenChange={handleClose}>
        <DialogContent onClose={handleClose}>
          <DialogHeader>
            <DialogTitle>{t("agentDetail.delete.title")}</DialogTitle>
            <DialogDescription>
              {t("agentDetail.delete.confirmBefore")}<strong>{agent.name}<AgentShortTag tag={agent.short_tag} /></strong>{t("agentDetail.delete.confirmAfter")}
            </DialogDescription>
          </DialogHeader>
          {error && (
            <p className="text-sm text-destructive">{error}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setMode("detail")} disabled={isLoading}>
              {t("agentDetail.cancel")}
            </Button>
            <Button variant="destructive" onClick={() => void handleDelete()} disabled={isLoading}>
              {isLoading ? t("agentDetail.delete.deleting") : t("agentDetail.delete.title")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  // Regenerate key confirmation mode
  if (mode === "regenerate-confirm") {
    return (
      <Dialog open={open} onOpenChange={handleClose}>
        <DialogContent onClose={handleClose}>
          <DialogHeader>
            <DialogTitle>{t("agentDetail.regenerate.title")}</DialogTitle>
            <DialogDescription>
              {t("agentDetail.regenerate.confirmBefore")}<strong>{agent.name}<AgentShortTag tag={agent.short_tag} /></strong>{t("agentDetail.regenerate.confirmAfter")}
            </DialogDescription>
          </DialogHeader>
          {error && (
            <p className="text-sm text-destructive">{error}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setMode("detail")} disabled={isLoading}>
              {t("agentDetail.cancel")}
            </Button>
            <Button onClick={() => void handleRegenerateKey()} disabled={isLoading}>
              {isLoading ? t("agentDetail.regenerate.regenerating") : t("agentDetail.regenerate.action")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  // New key display mode
  if (mode === "regenerate-key") {
    return (
      <Dialog open={open} onOpenChange={handleClose}>
        <DialogContent onClose={handleClose}>
          <DialogHeader>
            <DialogTitle>{t("agentDetail.newKey.title")}</DialogTitle>
            <DialogDescription>
              {t("agentDetail.newKey.description")}
            </DialogDescription>
          </DialogHeader>

          {newApiKey && (
            <ApiKeyRevealPanel apiKey={newApiKey} onClose={handleClose} />
          )}
        </DialogContent>
      </Dialog>
    );
  }

  // Default detail mode
  return (
    <Dialog open={open} onOpenChange={handleClose} className="max-w-[min(96vw,1400px)]">
      <DialogContent
        onClose={handleClose}
        className="max-h-[85vh] overflow-y-auto"
      >
        <DialogHeader>
          <DialogTitle className="flex flex-wrap items-center gap-3 pr-6">
            {editingName ? (
              <div className="flex flex-1 items-center gap-2">
                <Input
                  value={nameDraft}
                  onChange={(e) => setNameDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void handleSaveName();
                    if (e.key === "Escape") { e.stopPropagation(); setEditingName(false); }
                  }}
                  className="h-8 flex-1 text-base font-semibold"
                  autoFocus
                />
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-7 w-7 shrink-0"
                  onClick={() => void handleSaveName()}
                  disabled={isLoading}
                >
                  <Check className="h-4 w-4" />
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-7 w-7 shrink-0"
                  onClick={() => setEditingName(false)}
                >
                  <X className="h-4 w-4" />
                </Button>
              </div>
            ) : (
              <>
                <span className="min-w-0 flex-1 truncate" title={agent.name}>{agent.name}</span>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-7 w-7 shrink-0"
                  onClick={handleStartEditName}
                  title={t("agentDetail.edit.name")}
                >
                  <Pencil className="h-3.5 w-3.5" />
                </Button>
              </>
            )}
            <div className="flex max-w-full flex-wrap items-center gap-3">
            <Select
              value={agent.agent_type}
              onChange={(e) => void handleChangeHarness(e.target.value as AgentType)}
              className="h-6 w-auto min-w-[120px] text-xs"
              aria-label={t("agentDetail.harness")}
              title={t("agentDetail.harness")}
            >
              {Object.entries(agentTypeConfig).map(([key, cfg]) => (
                <option key={key} value={key}>{cfg.label}</option>
              ))}
            </Select>
            <Input
              aria-label={t("agentDetail.shortTag.label")}
              placeholder={t("agentDetail.shortTag.placeholder")}
              maxLength={24}
              value={shortTagDraft}
              disabled={isSavingShortTag}
              onChange={(e) => setShortTagDraft(e.target.value)}
              onBlur={() => void handleSaveShortTag()}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  void handleSaveShortTag();
                }
              }}
              className="h-6 w-36 text-xs font-normal"
            />
            </div>
          </DialogTitle>
        </DialogHeader>

        {error && (
          <p className="text-sm text-destructive">{error}</p>
        )}

        <AgentRuntimeTabs
          agent={agent}
          initialTab={initialTab}
          showStats
          workspaceId={currentWorkspace?.id ?? null}
          canReadRuntime={privilegedRead}
          profile={
        <div className="space-y-5">
          {/* Status */}
          <DetailRow label={t("agentDetail.fields.status")}>
            <div className="flex items-center gap-2">
              <span
                className={cn("h-2.5 w-2.5 rounded-full", statusConfig.dotColor)}
              />
              <span className="text-sm">{t(`agentDetail.status.${effectiveStatus}`, { defaultValue: statusConfig.label })}</span>
              {showStaleMark && (
                <span className="text-xs text-tone-attention-600">{t("agentDetail.stale")}</span>
              )}
            </div>
          </DetailRow>

          {/* Last Heartbeat */}
          <DetailRow label={t("agentDetail.fields.lastHeartbeat")}>
            <span className={cn("text-sm", stale && "text-tone-attention-600")}>
              {agent.last_heartbeat
                ? formatRelative(agent.last_heartbeat)
                : t("agentDetail.never")}
            </span>
          </DetailRow>

          {/* Heartbeat Message */}
          {agent.heartbeat_message && (
            <DetailRow label={t("agentDetail.fields.activity")}>
              <span className="text-sm italic text-muted-foreground">
                {agent.heartbeat_message}
              </span>
            </DetailRow>
          )}

          {/* Statistics — right under heartbeat */}
          {(tasksCompleted !== null || totalErrors !== null) && (
            <div>
              <p className="mb-2 text-xs font-medium uppercase tracking-wider text-muted-foreground">
                {t("agentDetail.statistics.title")}
              </p>
              <div className="grid grid-cols-2 gap-3">
                {tasksCompleted !== null && (
                  <div className="rounded-lg border border-border p-3">
                    <p className="text-xs text-muted-foreground">
                      {t("agentDetail.statistics.tasksCompleted")}
                    </p>
                    <p className="text-lg font-semibold">{tasksCompleted}</p>
                  </div>
                )}
                {totalErrors !== null && (
                  <div className="rounded-lg border border-border p-3">
                    <p className="text-xs text-muted-foreground">
                      {t("agentDetail.statistics.totalErrors")}
                    </p>
                    <p className="text-lg font-semibold">{totalErrors}</p>
                  </div>
                )}
              </div>
            </div>
          )}

          {/* Registered */}
          <DetailRow label={t("agentDetail.fields.registered")}>
            <span className="text-sm">{formatDate(agent.created_at)}</span>
          </DetailRow>

          {/* Supervisor (agent or human) */}
          <DetailRow label={t("agentDetail.fields.supervisor")}>
            <select
              className="h-8 rounded-md border border-input bg-background px-2 text-sm"
              value={
                agent.parent_agent_id
                  ? `agent:${agent.parent_agent_id}`
                  : agent.supervisor_user_id
                    ? `user:${agent.supervisor_user_id}`
                    : ""
              }
              onChange={async (e) => {
                setIsLoading(true);
                setError(null);
                try {
                  const val = e.target.value;
                  if (!val) {
                    await updateAgent(agent.id, { parent_agent_id: "", supervisor_user_id: "" });
                  } else if (val.startsWith("agent:")) {
                    await updateAgent(agent.id, { parent_agent_id: val.slice(6), supervisor_user_id: "" });
                  } else if (val.startsWith("user:")) {
                    await updateAgent(agent.id, { supervisor_user_id: val.slice(5), parent_agent_id: "" });
                  }
                } catch (err) {
                  setError(apiErrorMessage(err, t("agentDetail.error.updateSupervisor")));
                } finally {
                  setIsLoading(false);
                }
              }}
            >
              <option value="">{t("agentDetail.supervisor.none")}</option>
              {parentCandidates.length > 0 && (
                <optgroup label={t("agentDetail.supervisor.agents")}>
                  {parentCandidates.map((a) => (
                    <option key={`agent:${a.id}`} value={`agent:${a.id}`}>
                      {agentLabel(a.name, a.short_tag)}
                    </option>
                  ))}
                </optgroup>
              )}
              {workspaceMembers.length > 0 && (
                <optgroup label={t("agentDetail.supervisor.members")}>
                  {workspaceMembers.map((m) => (
                    <option key={`user:${m.user_id}`} value={`user:${m.user_id}`}>
                      {inlineLabel(m.user)}
                    </option>
                  ))}
                </optgroup>
              )}
            </select>
          </DetailRow>

          {/* Role */}
          <DetailRow label={t("agentDetail.fields.role")}>
            {editingRole ? (
              <div className="flex items-center gap-2">
                <Input
                  value={roleDraft}
                  onChange={(e) => setRoleDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void handleSaveRole();
                    if (e.key === "Escape") { e.stopPropagation(); setEditingRole(false); }
                  }}
                  placeholder={t("agentDetail.role.placeholder")}
                  className="h-7 w-48 text-sm"
                  autoFocus
                />
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={() => void handleSaveRole()}
                  disabled={isLoading}
                >
                  <Check className="h-3 w-3" />
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={() => setEditingRole(false)}
                >
                  <X className="h-3 w-3" />
                </Button>
              </div>
            ) : (
              <div className="flex items-center gap-1.5">
                <span className="text-sm">{agent.role || t("agentDetail.notSet")}</span>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={handleStartEditRole}
                  title={t("agentDetail.edit.role")}
                >
                  <Pencil className="h-3 w-3" />
                </Button>
              </div>
            )}
          </DetailRow>

          {/* Model (the LLM; the select next to the name is the harness) */}
          <DetailRow label={t("agentDetail.fields.model")}>
            {editingModel ? (
              <div className="flex items-center gap-2">
                <Input
                  value={modelDraft}
                  onChange={(e) => setModelDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void handleSaveModel();
                    if (e.key === "Escape") { e.stopPropagation(); setEditingModel(false); }
                  }}
                  placeholder={t("agentDetail.model.placeholder")}
                  maxLength={128}
                  aria-label={t("agentDetail.fields.model")}
                  className="h-7 w-48 text-sm"
                  autoFocus
                />
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={() => void handleSaveModel()}
                  disabled={isLoading}
                  title={t("agentDetail.model.save")}
                >
                  <Check className="h-3 w-3" />
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={() => setEditingModel(false)}
                >
                  <X className="h-3 w-3" />
                </Button>
              </div>
            ) : (
              <div className="flex items-center gap-1.5">
                <span className="text-sm">{agent.model || t("agentDetail.model.notReported")}</span>
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6 shrink-0"
                  onClick={handleStartEditModel}
                  title={t("agentDetail.edit.model")}
                >
                  <Pencil className="h-3 w-3" />
                </Button>
              </div>
            )}
          </DetailRow>

          {/* Responsibility zone */}
          <ProfileFieldRow
            label={t("agentDetail.fields.responsibilityZone")}
            displayValue={
              <span className="text-sm">{agent.responsibility_zone || t("agentDetail.notSet")}</span>
            }
            editing={editingProfileField === "responsibility_zone"}
            draft={profileFieldDraft}
            onDraftChange={setProfileFieldDraft}
            onStartEdit={() =>
              handleStartEditProfileField("responsibility_zone", agent.responsibility_zone ?? "")
            }
            onSave={() => void handleSaveProfileField()}
            onCancel={() => setEditingProfileField(null)}
            isLoading={isLoading}
          />

          {/* Working hours */}
          <ProfileFieldRow
            label={t("agentDetail.fields.workingHours")}
            icon={<Clock className="h-3 w-3" />}
            displayValue={
              <span className="text-sm">{agent.working_hours || t("agentDetail.notSet")}</span>
            }
            editing={editingProfileField === "working_hours"}
            draft={profileFieldDraft}
            onDraftChange={setProfileFieldDraft}
            onStartEdit={() =>
              handleStartEditProfileField("working_hours", agent.working_hours ?? "")
            }
            onSave={() => void handleSaveProfileField()}
            onCancel={() => setEditingProfileField(null)}
            isLoading={isLoading}
            placeholder="24/7"
          />

          {/* Accepts from */}
          <ProfileFieldRow
            label={t("agentDetail.fields.acceptsFrom")}
            displayValue={
              <span className="text-sm">
                {agent.accepts_from && agent.accepts_from.length > 0
                  ? agent.accepts_from.join(", ")
                  : t("agentDetail.notSet")}
              </span>
            }
            editing={editingProfileField === "accepts_from"}
            draft={profileFieldDraft}
            onDraftChange={setProfileFieldDraft}
            onStartEdit={() =>
              handleStartEditProfileField("accepts_from", (agent.accepts_from ?? []).join(", "))
            }
            onSave={() => void handleSaveProfileField()}
            onCancel={() => setEditingProfileField(null)}
            isLoading={isLoading}
            placeholder="*"
          />

          {/* Max concurrent tasks */}
          <ProfileFieldRow
            icon={<Layers className="h-3 w-3" />}
            label={t("agentDetail.fields.maxConcurrentTasks")}
            displayValue={
              <span className="text-sm">
                {agent.max_concurrent_tasks ?? 0}
              </span>
            }
            editing={editingProfileField === "max_concurrent_tasks"}
            draft={profileFieldDraft}
            onDraftChange={setProfileFieldDraft}
            onStartEdit={() =>
              handleStartEditProfileField(
                "max_concurrent_tasks",
                String(agent.max_concurrent_tasks ?? 0),
              )
            }
            onSave={() => void handleSaveProfileField()}
            onCancel={() => setEditingProfileField(null)}
            isLoading={isLoading}
            inputType="number"
            saveDisabled={
              editingProfileField === "max_concurrent_tasks" &&
              (!Number.isFinite(parseInt(profileFieldDraft, 10)) || parseInt(profileFieldDraft, 10) < 0)
            }
          />

          {/* Escalation contact */}
          <ProfileFieldRow
            icon={<ArrowUpCircle className="h-3 w-3" />}
            label={t("agentDetail.fields.escalationContact")}
            displayValue={
              <span className="text-sm">
                {agent.escalation_to || t("agentDetail.notSet")}
              </span>
            }
            editing={editingProfileField === "escalation_to"}
            draft={profileFieldDraft}
            onDraftChange={setProfileFieldDraft}
            onStartEdit={() =>
              handleStartEditProfileField("escalation_to", agent.escalation_to ?? "")
            }
            onSave={() => void handleSaveProfileField()}
            onCancel={() => setEditingProfileField(null)}
            isLoading={isLoading}
          />

          {/* Description */}
          <div>
            <div className="mb-1.5 flex items-center justify-between">
              <span className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
                {t("agentDetail.fields.description")}
              </span>
              {!editingDescription && (
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6"
                  onClick={handleStartEditDescription}
                  title={t("agentDetail.edit.description")}
                >
                  <Pencil className="h-3 w-3" />
                </Button>
              )}
            </div>
            {editingDescription ? (
              <div className="space-y-2">
                <Textarea
                  value={descriptionDraft}
                  onChange={(e) => setDescriptionDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Escape") { e.stopPropagation(); setEditingDescription(false); }
                    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
                      void handleSaveDescription();
                    }
                  }}
                  placeholder={t("agentDetail.description.placeholder")}
                  className="min-h-[80px] resize-none text-sm"
                  autoFocus
                />
                <div className="flex items-center gap-2">
                  <Button
                    size="sm"
                    onClick={() => void handleSaveDescription()}
                    disabled={isLoading}
                    className="h-7 gap-1.5"
                  >
                    <Check className="h-3 w-3" />
                    {t("agentDetail.save")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setEditingDescription(false)}
                    disabled={isLoading}
                    className="h-7 gap-1.5"
                  >
                    <X className="h-3 w-3" />
                    {t("agentDetail.cancel")}
                  </Button>
                </div>
              </div>
            ) : (
              <p
                className={cn(
                  "text-sm",
                  agent.profile_description
                    ? "text-foreground"
                    : "italic text-muted-foreground",
                )}
              >
                {agent.profile_description || t("agentDetail.description.empty")}
              </p>
            )}
          </div>

          {/* Push Notifications */}
          <div>
            <div className="mb-1.5 flex items-center justify-between">
              <span className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
                {t("agentDetail.push.title")}
              </span>
              {!editingCallbackUrl && (
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6"
                  onClick={handleStartEditCallbackUrl}
                  title={t("agentDetail.edit.callbackUrl")}
                >
                  <Pencil className="h-3 w-3" />
                </Button>
              )}
            </div>
            {editingCallbackUrl ? (
              <div className="space-y-2">
                <Input
                  type="url"
                  value={callbackUrlDraft}
                  onChange={(e) => setCallbackUrlDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Escape") { e.stopPropagation(); setEditingCallbackUrl(false); }
                    if (e.key === "Enter") void handleSaveCallbackUrl();
                  }}
                  placeholder="https://your-agent.example.com/webhook"
                  className="text-sm"
                  autoFocus
                />
                <div className="flex items-center gap-2">
                  <Button
                    size="sm"
                    onClick={() => void handleSaveCallbackUrl()}
                    disabled={isLoading}
                    className="h-7 gap-1.5"
                  >
                    <Check className="h-3 w-3" />
                    {t("agentDetail.save")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setEditingCallbackUrl(false)}
                    disabled={isLoading}
                    className="h-7 gap-1.5"
                  >
                    <X className="h-3 w-3" />
                    {t("agentDetail.cancel")}
                  </Button>
                </div>
              </div>
            ) : (
              <div className="space-y-1">
                <p
                  className={cn(
                    "break-all text-sm",
                    agent.callback_url
                      ? "text-foreground"
                      : "italic text-muted-foreground",
                  )}
                >
                  {agent.callback_url || t("agentDetail.push.empty")}
                </p>
                <p className="text-xs text-muted-foreground">
                  {t("agentDetail.push.hint")}
                </p>
              </div>
            )}
          </div>

          {/* Capabilities */}
          <div>
            <div className="mb-1.5 flex items-center justify-between">
              <span className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
                {t("agentDetail.fields.capabilities")}
              </span>
              {editingProfileField !== "capabilities" && (
                <Button
                  size="icon"
                  variant="ghost"
                  className="h-6 w-6"
                  onClick={() =>
                    handleStartEditProfileField(
                      "capabilities",
                      asCapabilityList(agent.capabilities).join(", "),
                    )
                  }
                  title={t("agentDetail.edit.capabilities")}
                >
                  <Pencil className="h-3 w-3" />
                </Button>
              )}
            </div>
            {editingProfileField === "capabilities" ? (
              <div className="space-y-2">
                <Input
                  value={profileFieldDraft}
                  onChange={(e) => setProfileFieldDraft(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void handleSaveProfileField();
                    if (e.key === "Escape") { e.stopPropagation(); setEditingProfileField(null); }
                  }}
                  placeholder="code-review, docs, deploy"
                  className="text-sm"
                  autoFocus
                />
                <div className="flex items-center gap-2">
                  <Button size="sm" onClick={() => void handleSaveProfileField()} disabled={isLoading} className="h-7 gap-1.5">
                    <Check className="h-3 w-3" />
                    {t("agentDetail.save")}
                  </Button>
                  <Button size="sm" variant="ghost" onClick={() => setEditingProfileField(null)} disabled={isLoading} className="h-7 gap-1.5">
                    <X className="h-3 w-3" />
                    {t("agentDetail.cancel")}
                  </Button>
                </div>
              </div>
            ) : (() => {
              const caps = asCapabilityList(agent.capabilities);
              return caps.length > 0 ? (
                <div className="flex flex-wrap gap-1.5">
                  {caps.map((cap) => (
                    <Badge key={cap} variant="outline" className="text-xs">
                      {cap}
                    </Badge>
                  ))}
                </div>
              ) : (
                <p className="text-sm italic text-muted-foreground">{t("agentDetail.notSet")}</p>
              );
            })()}
          </div>

        </div>
          }
          access={
        <div className="space-y-5">
          {/* Workspaces (task U4) — where this agent is connected, home
              marked separately (agent.workspace_id === grant.workspace_id,
              no cross-referencing needed here unlike the Members-tab list).
              Hidden entirely on 403, not shown as an error: this dialog
              opens from org-chart/team-member too, where a
              rank-and-file viewer without manage_members in the agent's
              HOME workspace hitting 403 here is the expected case, not a
              failure to report. */}
          {!agentWorkspacesForbidden &&
            privilegedRead !== false &&
            (isLoadingAgentWorkspaces || agentWorkspaces.length > 0) && (
              <div>
                <p className="mb-1.5 text-xs font-medium uppercase tracking-wider text-muted-foreground">
                  {t("agentDetail.workspaces.title")}
                </p>
                {isLoadingAgentWorkspaces ? (
                  <p className="text-sm text-muted-foreground">{t("agentDetail.workspaces.loading")}</p>
                ) : (
                  <div className="space-y-1.5">
                    {agentWorkspaces.map((grant) => (
                      <div
                        key={grant.id}
                        className="flex items-center justify-between gap-2 rounded-md border border-border px-2.5 py-1.5"
                      >
                        <span className="truncate text-sm">
                          {grant.workspace.name}
                        </span>
                        <div className="flex shrink-0 items-center gap-1.5">
                          {grant.workspace_id === agent.workspace_id && (
                            <Badge variant="outline" className="text-xs">
                              {t("agentDetail.workspaces.home")}
                            </Badge>
                          )}
                          <Badge variant="secondary" className="text-xs capitalize">
                            {grant.role}
                          </Badge>
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            )}
          <AgentRepositoryAccess
            agent={agents.find((a) => a.id === agent.id) ?? agent}
            canEdit={
              // The server authorizes against the agent's home workspace, so an admin of the
              // current workspace edits only agents that live in it, not guests from elsewhere.
              (roleSettled &&
                agent.workspace_id === currentWorkspace?.id &&
                (myRole === "owner" || myRole === "admin")) ||
              isOperator
            }
          />
        </div>
          }
        />

        {/* Management actions */}
        <div className="mt-6 flex items-center justify-between border-t border-border pt-4">
          <Button
            variant="outline"
            size="sm"
            className="gap-2"
            onClick={() => setMode("regenerate-confirm")}
          >
            <RefreshCw className="h-3.5 w-3.5" />
            {t("agentDetail.regenerate.action")}
          </Button>
          <Button
            variant="destructive"
            size="sm"
            className="gap-2"
            onClick={() => setMode("delete-confirm")}
          >
            <Trash2 className="h-3.5 w-3.5" />
            {t("agentDetail.delete.title")}
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}

function DetailRow({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="flex items-center justify-between">
      <span className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
        {label}
      </span>
      {children}
    </div>
  );
}

/**
 * Inline-editable row for one of the five profile fields added in task
 * `label` renders as visible text when set; when omitted, `icon`
 * + `ariaLabel` carry the field's identity instead (input aria-label/title
 * and "Edit …" tooltip). Field-label copy is tier B (§1r.A) — the lead ships
 * it directly, no owner approval gate — so all five profile fields now pass
 * `label`; `ariaLabel`-only stays available for a future field that
 * genuinely has no room for visible text.
 */
function ProfileFieldRow({
  label,
  icon,
  ariaLabel,
  displayValue,
  editing,
  draft,
  onDraftChange,
  onStartEdit,
  onSave,
  onCancel,
  isLoading,
  inputType = "text",
  placeholder,
  saveDisabled = false,
}: {
  label?: string;
  icon?: React.ReactNode;
  ariaLabel?: string;
  displayValue: React.ReactNode;
  editing: boolean;
  draft: string;
  onDraftChange: (v: string) => void;
  onStartEdit: () => void;
  onSave: () => void;
  onCancel: () => void;
  isLoading: boolean;
  inputType?: "text" | "number";
  placeholder?: string;
  /** Extra condition (beyond isLoading) that keeps Save disabled — e.g. an invalid numeric draft. */
  saveDisabled?: boolean;
}) {
  const { t } = useTranslation("integrations");
  return (
    // flex-wrap (not the plain single-line row this used to be): at a
    // narrow viewport, editing max_concurrent_tasks/escalation_to squeezes
    // the label span down to ~80px, and its uppercase tracking-wider text
    // wrapped to THREE lines with the edit Input floating unanchored beside
    // it (second pass — found live at 393px in edit mode).
    // Letting the row wrap moves the value/editor to its own line instead
    // of shrinking the label — the label then renders on one line at the
    // row's full width, which is always enough room for these labels.
    <div className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
      <span className="flex items-center gap-1.5 text-xs font-medium uppercase tracking-wider text-muted-foreground">
        {icon}
        {label}
      </span>
      {editing ? (
        <div className="flex items-center gap-2">
          <Input
            type={inputType}
            value={draft}
            onChange={(e) => onDraftChange(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") onSave();
              if (e.key === "Escape") { e.stopPropagation(); onCancel(); }
            }}
            placeholder={placeholder}
            aria-label={ariaLabel ?? label}
            title={ariaLabel ?? label}
            className="h-7 w-48 text-sm"
            autoFocus
          />
          <Button size="icon" variant="ghost" className="h-6 w-6 shrink-0" onClick={onSave} disabled={isLoading || saveDisabled} aria-label={t("agentDetail.save")} title={t("agentDetail.save")}>
            <Check className="h-3 w-3" />
          </Button>
          {/* Disabled while a save is in flight, not just Save — cancelling
              while isLoading can't actually abort the pending request, and
              switching back to display mode early made the response that
              lands moments later silently overwrite the "cancelled" edit. */}
          <Button size="icon" variant="ghost" className="h-6 w-6 shrink-0" onClick={onCancel} disabled={isLoading} aria-label={t("agentDetail.cancel")} title={t("agentDetail.cancel")}>
            <X className="h-3 w-3" />
          </Button>
        </div>
      ) : (
        <div className="flex items-center gap-1.5">
          {displayValue}
          <Button
            size="icon"
            variant="ghost"
            className="h-6 w-6 shrink-0"
            onClick={onStartEdit}
            title={t("agentDetail.edit.field", { label: ariaLabel ? ariaLabel.toLowerCase() : label })}
          >
            <Pencil className="h-3 w-3" />
          </Button>
        </div>
      )}
    </div>
  );
}
