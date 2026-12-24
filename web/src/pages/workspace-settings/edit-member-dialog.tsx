import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMemberStore } from "@/stores/member";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { api, ApiRequestError } from "@/lib/api";
import { apiErrorMessage } from "@/lib/api-error";
import { isNamePlaceholder } from "@/lib/user-display";
import type { WorkspaceMemberWithUser } from "@/types";

interface MemberAccountChanges {
  name?: string;
  email?: string;
  username?: string;
  password?: string;
}

export interface EditMemberDialogProps {
  workspaceId: string;
  member: WorkspaceMemberWithUser | null;
  onClose: () => void;
}

/**
 * Dialog for workspace admins/owners to edit another member's display name,
 * email, username, or password (sending only modified fields).
 */
export function EditMemberDialog({
  workspaceId,
  member,
  onClose,
}: EditMemberDialogProps) {
  const { t } = useTranslation("settings");
  const [renameValue, setRenameValue] = useState("");
  const [editEmail, setEditEmail] = useState("");
  const [editUsername, setEditUsername] = useState("");
  const [editPassword, setEditPassword] = useState("");
  const [editPasswordConfirm, setEditPasswordConfirm] = useState("");
  const [isRenaming, setIsRenaming] = useState(false);
  const [renameError, setRenameError] = useState<string | null>(null);

  useEffect(() => {
    if (!member) return;
    setRenameValue(isNamePlaceholder(member.user) ? "" : member.user.name);
    setEditEmail(member.user.email);
    setEditUsername(member.user.username ?? "");
    setEditPassword("");
    setEditPasswordConfirm("");
    setRenameError(null);
  }, [member]);

  const handleConfirmRename = async () => {
    if (!member) return;
    const original = member.user;
    const changes: MemberAccountChanges = {};
    const trimmed = renameValue.trim();
    const originalName = isNamePlaceholder(original) ? "" : original.name;
    if (trimmed !== originalName) {
      if (!trimmed) {
        setRenameError(t("workspace.general.nameRequired"));
        return;
      }
      changes.name = trimmed;
    }
    const email = editEmail.trim().toLowerCase();
    if (email !== original.email.toLowerCase()) {
      if (!email) {
        setRenameError(t("workspace.members.emailRequired"));
        return;
      }
      changes.email = email;
    }
    const username = editUsername.trim();
    if (username && username !== (original.username ?? "")) {
      changes.username = username;
    }
    if (editPassword || editPasswordConfirm) {
      if (editPassword !== editPasswordConfirm) {
        setRenameError(t("workspace.members.passwordMismatch"));
        return;
      }
      changes.password = editPassword;
    }
    if (Object.keys(changes).length === 0) {
      onClose();
      return;
    }
    setIsRenaming(true);
    setRenameError(null);
    try {
      const updated = await api<WorkspaceMemberWithUser>(
        `/api/v1/workspaces/${workspaceId}/members/${member.user_id}`,
        { method: "PATCH", body: changes },
      );
      useMemberStore.setState((state) => ({
        workspaceMembers: state.workspaceMembers.map((m) =>
          m.user_id === updated.user_id ? updated : m,
        ),
      }));
      onClose();
    } catch (err) {
      if (err instanceof ApiRequestError && err.status === 403) {
        setRenameError(t("workspace.members.editForbidden"));
      } else if (err instanceof ApiRequestError && err.status === 409) {
        setRenameError(t("workspace.members.editConflict"));
      } else if (
        err instanceof ApiRequestError &&
        err.status === 400 &&
        err.message
      ) {
        setRenameError(err.message);
      } else {
        setRenameError(apiErrorMessage(err, t("workspace.members.editFailed")));
      }
    } finally {
      setIsRenaming(false);
    }
  };

  return (
    <Dialog
      open={!!member}
      onOpenChange={(next) => {
        if (!next) onClose();
      }}
    >
      <DialogContent className="max-h-[90vh] overflow-y-auto" onClose={onClose}>
        <DialogHeader>
          <DialogTitle>{t("workspace.members.editMember")}</DialogTitle>
          <DialogDescription>
            {member
              ? t("workspace.members.editDescription", {
                  email: member.user.email,
                })
              : ""}
          </DialogDescription>
        </DialogHeader>

        <form
          className="mt-4 space-y-4"
          onSubmit={(e) => {
            e.preventDefault();
            void handleConfirmRename();
          }}
        >
          <div className="space-y-1.5">
            <label htmlFor="ws-rename" className="text-sm font-medium">
              {t("workspace.members.nameLabel")}{" "}
              <span className="text-destructive">*</span>
            </label>
            <Input
              id="ws-rename"
              value={renameValue}
              onChange={(e) => setRenameValue(e.target.value)}
              placeholder={t("workspace.members.namePlaceholder")}
              autoFocus
              maxLength={100}
            />
            <p className="text-xs text-muted-foreground">
              {t("workspace.members.renameHint")}
            </p>
          </div>

          <div className="space-y-1.5">
            <label htmlFor="ws-edit-email" className="text-sm font-medium">
              {t("workspace.members.emailLabel")}
            </label>
            <Input
              id="ws-edit-email"
              type="email"
              value={editEmail}
              onChange={(e) => setEditEmail(e.target.value)}
              autoComplete="off"
            />
          </div>

          <div className="space-y-1.5">
            <label htmlFor="ws-edit-username" className="text-sm font-medium">
              {t("workspace.members.usernameLabel")}
            </label>
            <Input
              id="ws-edit-username"
              value={editUsername}
              onChange={(e) => setEditUsername(e.target.value)}
              autoComplete="off"
              maxLength={40}
            />
          </div>

          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <label htmlFor="ws-edit-password" className="text-sm font-medium">
                {t("workspace.members.newPasswordLabel")}
              </label>
              <Input
                id="ws-edit-password"
                type="password"
                value={editPassword}
                onChange={(e) => setEditPassword(e.target.value)}
                autoComplete="new-password"
                maxLength={72}
              />
            </div>
            <div className="space-y-1.5">
              <label
                htmlFor="ws-edit-password-confirm"
                className="text-sm font-medium"
              >
                {t("workspace.members.confirmPasswordLabel")}
              </label>
              <Input
                id="ws-edit-password-confirm"
                type="password"
                value={editPasswordConfirm}
                onChange={(e) => setEditPasswordConfirm(e.target.value)}
                autoComplete="new-password"
                maxLength={72}
              />
            </div>
          </div>
          <p className="text-xs text-muted-foreground">
            {t("workspace.members.passwordHint")}
          </p>

          {renameError && (
            <p className="text-sm text-destructive">{renameError}</p>
          )}

          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              onClick={onClose}
              disabled={isRenaming}
            >
              {t("workspace.cancel")}
            </Button>
            <Button type="submit" disabled={isRenaming}>
              {isRenaming
                ? t("workspace.members.savingName")
                : t("workspace.members.saveMember")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
