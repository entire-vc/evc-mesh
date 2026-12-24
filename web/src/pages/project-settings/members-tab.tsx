import { useState } from "react";
import { Bot, Plus, Trash2, Users } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useAgentShortTag } from "@/hooks/use-agent-short-tag";
import { useAuthStore } from "@/stores/auth";
import { useMemberStore } from "@/stores/member";
import { useAgentWorkspaceGrantStore } from "@/stores/agent-workspace-grant";
import { AgentShortTag } from "@/components/agent-short-tag";
import { AddProjectMemberDialog } from "@/components/add-project-member-dialog";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { Avatar } from "@/components/ui/avatar";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Select } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { agentLabel } from "@/lib/agent-label";
import { apiErrorMessage } from "@/lib/api-error";
import { displayName, isNamePlaceholder } from "@/lib/user-display";
import type { ProjectMemberWithUser, ProjectRole } from "@/types";

export interface ProjectMembersTabProps {
  projectId: string;
}

export function ProjectMembersTab({ projectId }: ProjectMembersTabProps) {
  const { t } = useTranslation("settings");
  const { user } = useAuthStore();
  const {
    workspaceMembers,
    projectMembers,
    isLoadingProjectMembers,
    updateProjectMemberRole,
    removeProjectMember,
    addProjectAgentMember,
    removeProjectAgentMember,
  } = useMemberStore();
  const { workspaceAgentGrants } = useAgentWorkspaceGrantStore();

  const [addMemberDialogOpen, setAddMemberDialogOpen] = useState(false);
  const [memberToRemove, setMemberToRemove] =
    useState<ProjectMemberWithUser | null>(null);
  const removeMemberTag = useAgentShortTag(memberToRemove?.agent_id, "agent");
  const [isRemovingMember, setIsRemovingMember] = useState(false);
  const [memberError, setMemberError] = useState<string | null>(null);

  const [addAgentMemberOpen, setAddAgentMemberOpen] = useState(false);
  const [selectedAgentId, setSelectedAgentId] = useState("");
  const [isAddingAgent, setIsAddingAgent] = useState(false);

  const userMembers = projectMembers.filter((m) => m.user_id);
  const agentMembers = projectMembers.filter((m) => m.agent_id);

  const handleProjectMemberRoleChange = async (
    member: ProjectMemberWithUser,
    newRole: ProjectRole,
  ) => {
    if (!member.user_id) return;
    try {
      await updateProjectMemberRole(projectId, member.user_id, newRole);
    } catch {
      // Silently fail — role will revert in UI since store didn't update
    }
  };

  const handleOpenRemoveMember = (member: ProjectMemberWithUser) => {
    setMemberToRemove(member);
    setMemberError(null);
  };

  const handleConfirmRemoveMember = async () => {
    if (!memberToRemove) return;
    setIsRemovingMember(true);
    setMemberError(null);
    try {
      if (memberToRemove.agent_id) {
        await removeProjectAgentMember(projectId, memberToRemove.agent_id);
      } else if (memberToRemove.user_id) {
        await removeProjectMember(projectId, memberToRemove.user_id);
      }
      setMemberToRemove(null);
    } catch (err) {
      setMemberError(apiErrorMessage(err, t("project.members.removeFailed")));
    } finally {
      setIsRemovingMember(false);
    }
  };

  const handleAddAgentMember = async () => {
    if (!selectedAgentId) return;
    setIsAddingAgent(true);
    setMemberError(null);
    try {
      await addProjectAgentMember(projectId, selectedAgentId, "member");
      setSelectedAgentId("");
      setAddAgentMemberOpen(false);
    } catch (err) {
      setMemberError(apiErrorMessage(err, t("project.members.addAgentFailed")));
    } finally {
      setIsAddingAgent(false);
    }
  };

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>
                <Users className="inline h-4 w-4 mr-1.5" />
                {t("project.members.userMembers")}
              </CardTitle>
              <CardDescription>
                {t("project.members.userMembersDesc")}
              </CardDescription>
            </div>
            <Button size="sm" onClick={() => setAddMemberDialogOpen(true)}>
              <Plus className="h-4 w-4" />
              {t("project.members.addUser")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {isLoadingProjectMembers ? (
            <div className="space-y-3">
              {[1, 2].map((i) => (
                <div key={i} className="flex items-center gap-3">
                  <Skeleton className="h-8 w-8 rounded-full" />
                  <div className="flex-1 space-y-1.5">
                    <Skeleton className="h-4 w-32" />
                    <Skeleton className="h-3 w-48" />
                  </div>
                  <Skeleton className="h-8 w-24" />
                </div>
              ))}
            </div>
          ) : userMembers.length === 0 ? (
            <div className="py-6 text-center">
              <Users className="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
              <p className="text-sm text-muted-foreground">
                {t("project.members.noUsers")}
              </p>
            </div>
          ) : (
            <div className="divide-y divide-border">
              {userMembers.map((member) => {
                const isMe = member.user_id === user?.id;
                return (
                  <div
                    key={member.id}
                    className="flex items-center gap-3 py-3 first:pt-0 last:pb-0"
                  >
                    <Avatar
                      src={member.user?.avatar_url || undefined}
                      name={displayName(member.user)}
                      size="md"
                    />
                    <div className="flex-1 min-w-0">
                      <div className="flex items-center gap-1.5">
                        <span className="truncate text-sm font-medium">
                          {displayName(member.user)}
                        </span>
                        {isMe && (
                          <span className="text-xs text-muted-foreground">
                            {t("project.members.you")}
                          </span>
                        )}
                      </div>
                      {isNamePlaceholder(member.user) ? (
                        <p className="truncate text-xs text-muted-foreground italic">
                          {t("project.members.noName")}
                        </p>
                      ) : (
                        <p className="truncate text-xs text-muted-foreground">
                          {member.user?.email}
                        </p>
                      )}
                    </div>
                    <Select
                      value={member.role}
                      onChange={(e) =>
                        void handleProjectMemberRoleChange(
                          member,
                          e.target.value as ProjectRole,
                        )
                      }
                      className="w-28 text-sm"
                    >
                      <option value="admin">{t("project.members.roleAdmin")}</option>
                      <option value="member">{t("project.members.roleMember")}</option>
                      <option value="viewer">{t("project.members.roleViewer")}</option>
                    </Select>
                    <Button
                      variant="ghost"
                      size="icon"
                      className="h-8 w-8 text-muted-foreground hover:text-destructive"
                      onClick={() => handleOpenRemoveMember(member)}
                      title={t("project.members.removeFromProject")}
                    >
                      <Trash2 className="h-4 w-4" />
                    </Button>
                  </div>
                );
              })}
            </div>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>
                <Bot className="inline h-4 w-4 mr-1.5" />
                {t("project.members.agentMembers")}
              </CardTitle>
              <CardDescription>
                {t("project.members.agentMembersDesc")}
              </CardDescription>
            </div>
            <Button size="sm" onClick={() => setAddAgentMemberOpen(true)}>
              <Plus className="h-4 w-4" />
              {t("project.members.addAgent")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {agentMembers.length === 0 ? (
            <div className="py-6 text-center">
              <Bot className="mx-auto mb-2 h-8 w-8 text-muted-foreground" />
              <p className="text-sm text-muted-foreground">
                {t("project.members.noAgents")}
              </p>
            </div>
          ) : (
            <div className="divide-y divide-border">
              {agentMembers.map((member) => (
                <div
                  key={member.id}
                  className="flex items-center gap-3 py-3 first:pt-0 last:pb-0"
                >
                  <div className="flex h-8 w-8 items-center justify-center rounded-full bg-muted">
                    <Bot className="h-4 w-4 text-muted-foreground" />
                  </div>
                  <div className="flex-1 min-w-0">
                    <span className="truncate text-sm font-medium">
                      {member.agent_name || member.agent_id?.slice(0, 8)}
                      <AgentShortTag id={member.agent_id} />
                    </span>
                    <p className="text-xs text-muted-foreground">
                      {t("project.members.agent")}
                    </p>
                  </div>
                  <Badge variant="secondary" className="text-xs">
                    {t(`project.role.${member.role}`, {
                      defaultValue: member.role,
                    })}
                  </Badge>
                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-8 w-8 text-muted-foreground hover:text-destructive"
                    onClick={() => handleOpenRemoveMember(member)}
                    title={t("project.members.removeAgent")}
                  >
                    <Trash2 className="h-4 w-4" />
                  </Button>
                </div>
              ))}
            </div>
          )}

          {addAgentMemberOpen && (
            <div className="mt-4 rounded-md border border-border p-4 space-y-3">
              <p className="text-sm font-medium">
                {t("project.members.addAgentToProject")}
              </p>
              <Select
                value={selectedAgentId}
                onChange={(e) => setSelectedAgentId(e.target.value)}
                className="w-full text-sm"
              >
                <option value="">{t("project.members.selectAgent")}</option>
                {workspaceAgentGrants
                  .filter(
                    (g) => !agentMembers.some((m) => m.agent_id === g.agent.id),
                  )
                  .map((g) => (
                    <option key={g.agent.id} value={g.agent.id}>
                      {agentLabel(g.agent.name, g.agent.short_tag)}
                    </option>
                  ))}
              </Select>
              <div className="flex gap-2 justify-end">
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    setAddAgentMemberOpen(false);
                    setSelectedAgentId("");
                  }}
                >
                  {t("project.common.cancel")}
                </Button>
                <Button
                  size="sm"
                  disabled={!selectedAgentId || isAddingAgent}
                  onClick={() => void handleAddAgentMember()}
                >
                  {isAddingAgent
                    ? t("project.members.adding")
                    : t("project.assign.add")}
                </Button>
              </div>
            </div>
          )}

          {memberError && (
            <p className="mt-3 text-sm text-destructive">{memberError}</p>
          )}
        </CardContent>
      </Card>

      <AddProjectMemberDialog
        open={addMemberDialogOpen}
        onClose={() => setAddMemberDialogOpen(false)}
        projectId={projectId}
        workspaceMembers={workspaceMembers}
      />

      <ConfirmDialog
        open={!!memberToRemove}
        onClose={() => {
          setMemberToRemove(null);
          setMemberError(null);
        }}
        onConfirm={handleConfirmRemoveMember}
        title={t("project.members.removeTitle")}
        description={
          memberToRemove
            ? t("project.members.removeConfirm", {
                who: memberToRemove.agent_id
                  ? agentLabel(
                      memberToRemove.agent_name || t("project.members.thisAgent"),
                      removeMemberTag,
                    )
                  : memberToRemove.user?.name || t("project.members.thisMember"),
              })
            : ""
        }
        confirmText={t("project.members.removeTitle")}
        variant="destructive"
        isLoading={isRemovingMember}
      />
    </>
  );
}
