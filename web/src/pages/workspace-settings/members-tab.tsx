import { useState } from "react";
import * as i18nFmt from "@/i18n/format";
import { Bot, Clock, Pencil, Trash2, Users } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useAuthStore } from "@/stores/auth";
import { useMemberStore } from "@/stores/member";
import { useAgentStore } from "@/stores/agent";
import { useAgentWorkspaceGrantStore } from "@/stores/agent-workspace-grant";
import { AgentShortTag } from "@/components/agent-short-tag";
import { AgentDetailDialog } from "@/components/agent-detail-dialog";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { InviteAgentDialog } from "@/components/invite-agent-dialog";
import { InviteLinkBox } from "@/components/invite-link-box";
import { InviteMemberDialog } from "@/components/invite-member-dialog";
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
import type {
  AgentWorkspaceGrantWithAgent,
  InviteDelivery,
  WorkspaceMemberWithUser,
  WorkspaceRole,
} from "@/types";
import { EditMemberDialog } from "./edit-member-dialog";
import {
  formatWorkspaceDate,
  roleBadgeVariant,
  RoleIcon,
  roleOptions,
} from "./shared";

export interface WorkspaceMembersTabProps {
  workspaceId: string;
  canManageMembers: boolean;
}

export function WorkspaceMembersTab({
  workspaceId,
  canManageMembers,
}: WorkspaceMembersTabProps) {
  const { t } = useTranslation("settings");
  const { user } = useAuthStore();
  const {
    workspaceMembers,
    myRole,
    isLoadingWorkspaceMembers,
    updateWorkspaceMemberRole,
    removeWorkspaceMember,
    workspaceInvites,
    resendInvite,
    revokeInvite,
  } = useMemberStore();
  const { agents } = useAgentStore();
  const {
    workspaceAgentGrants,
    isLoadingWorkspaceAgentGrants,
    revokeAgentGrant,
  } = useAgentWorkspaceGrantStore();

  const [inviteDialogOpen, setInviteDialogOpen] = useState(false);
  const [memberToRemove, setMemberToRemove] =
    useState<WorkspaceMemberWithUser | null>(null);
  const [isRemoving, setIsRemoving] = useState(false);
  const [removeError, setRemoveError] = useState<string | null>(null);

  const [inviteAgentDialogOpen, setInviteAgentDialogOpen] = useState(false);
  const [editAgentId, setEditAgentId] = useState<string | null>(null);
  const [grantToRevoke, setGrantToRevoke] =
    useState<AgentWorkspaceGrantWithAgent | null>(null);
  const [isRevokingGrant, setIsRevokingGrant] = useState(false);
  const [revokeGrantError, setRevokeGrantError] = useState<string | null>(null);
  const [memberToRename, setMemberToRename] =
    useState<WorkspaceMemberWithUser | null>(null);
  const [resendResult, setResendResult] = useState<{
    inviteId: string;
    delivery?: InviteDelivery;
    error?: string;
  } | null>(null);

  const ownerCount = workspaceMembers.filter((m) => m.role === "owner").length;
  const homeAgentIds = new Set(agents.map((a) => a.id));
  const connectedAgentIds = new Set(
    workspaceAgentGrants.map((g) => g.agent_id),
  );

  const handleRoleChange = async (
    member: WorkspaceMemberWithUser,
    newRole: WorkspaceRole,
  ) => {
    try {
      await updateWorkspaceMemberRole(workspaceId, member.user_id, newRole);
    } catch {
      // Silently fail — role will revert in UI since store didn't update
    }
  };

  const handleConfirmRemove = async () => {
    if (!memberToRemove) return;
    setIsRemoving(true);
    setRemoveError(null);
    try {
      await removeWorkspaceMember(workspaceId, memberToRemove.user_id);
      setMemberToRemove(null);
    } catch (err) {
      setRemoveError(apiErrorMessage(err, t("workspace.members.removeFailed")));
    } finally {
      setIsRemoving(false);
    }
  };

  const handleConfirmRevokeGrant = async () => {
    if (!grantToRevoke) return;
    setIsRevokingGrant(true);
    setRevokeGrantError(null);
    try {
      await revokeAgentGrant(workspaceId, grantToRevoke.id);
      setGrantToRevoke(null);
    } catch (err) {
      setRevokeGrantError(
        apiErrorMessage(err, t("workspace.agents.revokeFailed")),
      );
    } finally {
      setIsRevokingGrant(false);
    }
  };

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="min-w-[200px] space-y-1.5">
              <CardTitle>{t("workspace.tabs.members")}</CardTitle>
              <CardDescription>
                {t("workspace.members.description")}
              </CardDescription>
            </div>
            {canManageMembers && (
              <div className="flex items-center gap-2">
                <Button size="sm" onClick={() => setInviteDialogOpen(true)}>
                  <Users className="h-4 w-4" />
                  {t("workspace.members.inviteMember")}
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => setInviteAgentDialogOpen(true)}
                >
                  <Bot className="h-4 w-4" />
                  {t("workspace.members.inviteAgent")}
                </Button>
              </div>
            )}
          </div>
        </CardHeader>
        <CardContent>
          {isLoadingWorkspaceMembers ? (
            <div className="space-y-3">
              {[1, 2, 3].map((i) => (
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
          ) : workspaceMembers.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">
              {t("workspace.members.empty")}
            </p>
          ) : (
            <div className="divide-y divide-border">
              {workspaceMembers.map((member) => {
                const isMe = member.user_id === user?.id;
                const isLastOwner = member.role === "owner" && ownerCount <= 1;
                const canEditRole =
                  canManageMembers && member.role !== "owner";
                const canEditAccount =
                  canManageMembers &&
                  !isMe &&
                  (myRole === "owner" || member.role !== "owner");
                const canRemove = canManageMembers && !isLastOwner;

                return (
                  <div
                    key={member.id}
                    className="flex flex-wrap items-center gap-3 py-3 first:pt-0 last:pb-0"
                  >
                    <Avatar
                      src={member.user.avatar_url || undefined}
                      name={displayName(member.user)}
                      size="md"
                    />
                    <div className="min-w-[140px] flex-1">
                      <div className="flex items-center gap-1.5">
                        <span className="truncate text-sm font-medium">
                          {displayName(member.user)}
                        </span>
                        {isMe && (
                          <span className="text-xs text-muted-foreground">
                            {t("workspace.members.you")}
                          </span>
                        )}
                        <RoleIcon role={member.role} />
                      </div>
                      {isNamePlaceholder(member.user) ? (
                        <p className="truncate text-xs text-muted-foreground italic">
                          {t("workspace.members.noName")}
                          {canManageMembers &&
                            !isMe &&
                            t("workspace.members.noNameHint")}
                        </p>
                      ) : (
                        <p className="truncate text-xs text-muted-foreground">
                          {member.user.email}
                        </p>
                      )}
                      <p className="truncate text-xs text-muted-foreground">
                        {t("workspace.members.joined", {
                          date: formatWorkspaceDate(member.created_at),
                        })}
                      </p>
                    </div>

                    <div className="flex items-center gap-3">
                      {canEditAccount && (
                        <Button
                          variant="ghost"
                          size="icon"
                          className="h-8 w-8 text-muted-foreground hover:text-foreground"
                          onClick={() => setMemberToRename(member)}
                          title={t("workspace.members.editMember")}
                          aria-label={t("workspace.members.editMember")}
                        >
                          <Pencil className="h-4 w-4" />
                        </Button>
                      )}

                      {canEditRole ? (
                        <Select
                          value={member.role}
                          onChange={(e) =>
                            void handleRoleChange(
                              member,
                              e.target.value as WorkspaceRole,
                            )
                          }
                          className="w-28 text-sm"
                        >
                          {roleOptions.map((opt) => (
                            <option key={opt.value} value={opt.value}>
                              {t(opt.labelKey)}
                            </option>
                          ))}
                        </Select>
                      ) : (
                        <Badge
                          variant={roleBadgeVariant(member.role)}
                          className="capitalize"
                        >
                          {member.role}
                        </Badge>
                      )}

                      {canRemove && (
                        <Button
                          variant="ghost"
                          size="icon"
                          className="h-8 w-8 text-muted-foreground hover:text-destructive"
                          onClick={() => {
                            setMemberToRemove(member);
                            setRemoveError(null);
                          }}
                          title={t("workspace.members.remove")}
                          disabled={isMe && isLastOwner}
                        >
                          <Trash2 className="h-4 w-4" />
                        </Button>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          )}

          {/* Connected agents */}
          <div className="mt-6 border-t border-border pt-4">
            <p className="mb-3 text-sm font-medium">
              {t("workspace.team.agentsCount", {
                n: workspaceAgentGrants.length,
              })}
            </p>
            {isLoadingWorkspaceAgentGrants ? (
              <div className="space-y-3">
                {[1, 2].map((i) => (
                  <div key={i} className="flex items-center gap-3">
                    <Skeleton className="h-8 w-8 rounded-full" />
                    <div className="flex-1 space-y-1.5">
                      <Skeleton className="h-4 w-32" />
                    </div>
                    <Skeleton className="h-8 w-20" />
                  </div>
                ))}
              </div>
            ) : workspaceAgentGrants.length === 0 ? (
              <p className="py-4 text-center text-sm text-muted-foreground">
                {t("workspace.agents.empty")}
              </p>
            ) : (
              <div className="divide-y divide-border">
                {workspaceAgentGrants.map((grant) => {
                  const isHome = homeAgentIds.has(grant.agent_id);
                  return (
                    <div
                      key={grant.id}
                      className="flex items-center gap-3 py-3 first:pt-0 last:pb-0"
                    >
                      <Avatar name={grant.agent.name} size="md" />
                      <div className="flex-1 min-w-0">
                        <span className="block truncate text-sm font-medium">
                          {grant.agent.name}
                          <AgentShortTag tag={grant.agent.short_tag} />
                        </span>
                      </div>

                      {isHome && (
                        <Badge
                          variant="outline"
                          className="shrink-0 text-xs"
                          title={t("workspace.agents.homeTitle")}
                        >
                          {t("workspace.agents.home")}
                        </Badge>
                      )}
                      <Badge
                        variant={roleBadgeVariant(grant.role)}
                        className="shrink-0 capitalize"
                      >
                        {grant.role}
                      </Badge>

                      {canManageMembers && isHome && (
                        <Button
                          variant="ghost"
                          size="icon"
                          className="h-8 w-8 shrink-0 text-muted-foreground"
                          onClick={() => setEditAgentId(grant.agent_id)}
                          title={t("workspace.agents.edit")}
                          aria-label={t("workspace.agents.editAria", {
                            name: grant.agent.name,
                          })}
                        >
                          <Pencil className="h-4 w-4" />
                        </Button>
                      )}
                      {canManageMembers && !isHome && (
                        <Button
                          variant="ghost"
                          size="icon"
                          className="h-8 w-8 shrink-0 text-muted-foreground hover:text-destructive"
                          onClick={() => {
                            setGrantToRevoke(grant);
                            setRevokeGrantError(null);
                          }}
                          title={t("workspace.agents.revoke")}
                        >
                          <Trash2 className="h-4 w-4" />
                        </Button>
                      )}
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </CardContent>
      </Card>

      {workspaceInvites.length > 0 && (
        <Card className="mt-4">
          <CardHeader>
            <div className="flex items-center gap-2">
              <Clock className="h-4 w-4 text-muted-foreground" />
              <div className="space-y-1.5">
                <CardTitle>{t("workspace.invites.title")}</CardTitle>
                <CardDescription>
                  {t("workspace.invites.description")}
                </CardDescription>
              </div>
            </div>
          </CardHeader>
          <CardContent>
            <div className="divide-y divide-border">
              {workspaceInvites.map((invite) => (
                <div key={invite.id} className="py-3">
                  <div className="flex items-center gap-3">
                    <div className="flex-1 min-w-0">
                      <p className="truncate text-sm font-medium">
                        {invite.email}
                      </p>
                      <p className="text-xs text-muted-foreground capitalize">
                        {invite.role} ·{" "}
                        {t("workspace.invites.expires", {
                          date: i18nFmt.formatDate(invite.expires_at),
                        })}
                      </p>
                    </div>
                    {canManageMembers && (
                      <div className="flex items-center gap-1 shrink-0">
                        <Button
                          variant="ghost"
                          size="sm"
                          className="h-7 text-xs"
                          onClick={async () => {
                            try {
                              const delivery = await resendInvite(
                                workspaceId,
                                invite.id,
                              );
                              setResendResult({
                                inviteId: invite.id,
                                delivery,
                              });
                            } catch (err) {
                              setResendResult({
                                inviteId: invite.id,
                                error: apiErrorMessage(
                                  err,
                                  t("workspace.invites.resendFailed"),
                                ),
                              });
                            }
                          }}
                        >
                          {t("workspace.invites.resend")}
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          title={t("workspace.invites.revoke")}
                          onClick={async () => {
                            try {
                              await revokeInvite(workspaceId, invite.id);
                            } catch {
                              /* ignore */
                            }
                          }}
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    )}
                  </div>

                  {resendResult?.inviteId === invite.id && (
                    <div className="mt-2 space-y-1.5">
                      {resendResult.error ? (
                        <p className="text-xs text-destructive">
                          {resendResult.error}
                        </p>
                      ) : resendResult.delivery?.email_sent ? (
                        <p className="text-xs text-tone-success-600 dark:text-tone-success-400">
                          {t("workspace.invites.emailSent", {
                            email: invite.email,
                          })}
                        </p>
                      ) : (
                        <>
                          <p className="text-xs text-muted-foreground">
                            {resendResult.delivery?.delivery_status ===
                            "not_configured"
                              ? t("workspace.invites.notConfigured")
                              : t("workspace.invites.sendFailed")}
                          </p>
                          {resendResult.delivery && (
                            <InviteLinkBox
                              url={resendResult.delivery.invite_url}
                            />
                          )}
                        </>
                      )}
                    </div>
                  )}
                </div>
              ))}
            </div>
          </CardContent>
        </Card>
      )}

      <InviteMemberDialog
        open={inviteDialogOpen}
        onClose={() => setInviteDialogOpen(false)}
        workspaceId={workspaceId}
      />

      <ConfirmDialog
        open={!!memberToRemove}
        onClose={() => {
          setMemberToRemove(null);
          setRemoveError(null);
        }}
        onConfirm={handleConfirmRemove}
        title={t("workspace.members.removeTitle")}
        description={
          memberToRemove
            ? t("workspace.members.removeConfirm", {
                name: displayName(memberToRemove.user),
                email: memberToRemove.user.email,
              })
            : ""
        }
        confirmText={t("workspace.members.removeTitle")}
        variant="destructive"
        isLoading={isRemoving}
      />

      <AgentDetailDialog
        open={editAgentId !== null}
        onOpenChange={(open) => {
          if (!open) setEditAgentId(null);
        }}
        agent={agents.find((a) => a.id === editAgentId) ?? null}
      />

      <InviteAgentDialog
        open={inviteAgentDialogOpen}
        onClose={() => setInviteAgentDialogOpen(false)}
        workspaceId={workspaceId}
        connectedAgentIds={connectedAgentIds}
      />

      <ConfirmDialog
        open={!!grantToRevoke}
        onClose={() => {
          setGrantToRevoke(null);
          setRevokeGrantError(null);
        }}
        onConfirm={() => void handleConfirmRevokeGrant()}
        title={t("workspace.agents.revokeTitle")}
        description={
          grantToRevoke
            ? t("workspace.agents.revokeConfirm", {
                agent: agentLabel(
                  grantToRevoke.agent.name,
                  grantToRevoke.agent.short_tag,
                ),
              })
            : ""
        }
        confirmText={t("workspace.agents.revokeConfirmText")}
        variant="destructive"
        isLoading={isRevokingGrant}
      />
      {revokeGrantError && (
        <p className="text-sm text-destructive">{revokeGrantError}</p>
      )}

      <EditMemberDialog
        workspaceId={workspaceId}
        member={memberToRename}
        onClose={() => setMemberToRename(null)}
      />

      {removeError && (
        <p className="text-sm text-destructive">{removeError}</p>
      )}
    </>
  );
}
