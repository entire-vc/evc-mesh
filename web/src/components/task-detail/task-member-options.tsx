import { useTranslation } from "react-i18next";
import { agentLabel, agentOptionLabel } from "@/lib/agent-label";
import { inlineLabel } from "@/lib/user-display";
import type { ProjectMemberWithUser, TeamDirectory, User, Workspace } from "@/types";

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export interface TaskMemberSelectOptionsProps {
  emptyLabel: string;
  keyPrefix: string;
  projectMembers: ProjectMemberWithUser[];
  user: User | null;
  currentWorkspace: Workspace | null;
  teamDirectory: TeamDirectory | null;
  /** Non-member fallback (edit mode only): preserves an assignee/reviewer who is no longer a project member. */
  selectedId?: string | null;
  selectedType?: string | null;
  selectedName?: string | null;
}

/**
 * Renders shared `<option>` elements for assignee and reviewer `<Select>` controls
 * across create mode, TaskPanel edit mode, and TaskSlideOver.
 */
export function TaskMemberSelectOptions({
  emptyLabel,
  keyPrefix,
  projectMembers,
  user,
  currentWorkspace,
  teamDirectory,
  selectedId,
  selectedType,
  selectedName,
}: TaskMemberSelectOptionsProps) {
  const { t } = useTranslation("task");

  const ownerId = currentWorkspace?.owner_id;
  const showOwnerFallback =
    Boolean(ownerId) &&
    user?.id !== ownerId &&
    !projectMembers.some((m) => m.user_id === ownerId);
  const ownerName = showOwnerFallback
    ? teamDirectory?.humans.find((h) => h.id === ownerId)?.name
    : undefined;

  const showNonMemberFallback =
    Boolean(selectedId) &&
    !projectMembers.some((m) => m.user_id === selectedId || m.agent_id === selectedId) &&
    currentWorkspace?.owner_id !== selectedId;

  const nonMemberResolved = showNonMemberFallback
    ? (teamDirectory?.agents.find((a) => a.id === selectedId)?.name ??
        teamDirectory?.humans.find((h) => h.id === selectedId)?.name ??
        (selectedName && !UUID_RE.test(selectedName) ? selectedName : null))
    : null;

  return (
    <>
      <option value="unassigned">{emptyLabel}</option>
      {user && !projectMembers.some((m) => m.user_id === user.id) && (
        <option value={`user:${user.id}`}>
          {user.name}
          {t("panel.props.youSuffix")}
        </option>
      )}
      {ownerId && ownerName && (
        <option key={`${keyPrefix}owner-${ownerId}`} value={`user:${ownerId}`}>
          {ownerName}
        </option>
      )}
      {projectMembers.map((m) => {
        const memberUserId = m.user_id ?? m.user?.id;
        if (memberUserId && m.user) {
          const isSelf = user?.id === memberUserId;
          return (
            <option key={`${keyPrefix}${m.id}`} value={`user:${memberUserId}`}>
              {inlineLabel(m.user)}
              {isSelf ? t("panel.props.youSuffix") : ""} — {m.role}
            </option>
          );
        }
        if (m.agent_id) {
          const desc = [m.agent_role, m.agent_description].filter(Boolean).join(" · ");
          return (
            <option key={`${keyPrefix}${m.id}`} value={`agent:${m.agent_id}`}>
              {agentOptionLabel(
                m.agent_name ?? "",
                teamDirectory?.agents.find((a) => a.id === m.agent_id)?.short_tag,
                desc,
              )}
            </option>
          );
        }
        return null;
      })}
      {selectedId && selectedType && nonMemberResolved && (
        <option value={`${selectedType}:${selectedId}`}>
          {agentLabel(
            nonMemberResolved,
            selectedType === "agent"
              ? teamDirectory?.agents.find((a) => a.id === selectedId)?.short_tag
              : null,
          )}{" "}
          {t("panel.props.notProjectMember")}
        </option>
      )}
    </>
  );
}
