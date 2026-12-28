import { type FormEvent, useEffect, useState } from "react";
import { useNavigate } from "react-router";
import { useTranslation } from "react-i18next";
import { useWorkspaceStore } from "@/stores/workspace";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { apiErrorMessage } from "@/lib/api-error";
import type { Workspace } from "@/types";
import { WorkspaceIconCard } from "./workspace-icon-card";

export interface WorkspaceGeneralTabProps {
  currentWorkspace: Workspace;
  canDeleteWorkspace: boolean;
  showIconUpload?: boolean;
}

export function WorkspaceGeneralTab({
  currentWorkspace,
  canDeleteWorkspace,
  showIconUpload = false,
}: WorkspaceGeneralTabProps) {
  const { t } = useTranslation("settings");
  const navigate = useNavigate();
  const { updateWorkspace, deleteWorkspace } = useWorkspaceStore();

  const [wsName, setWsName] = useState(currentWorkspace.name);
  const [isSavingGeneral, setIsSavingGeneral] = useState(false);
  const [generalFeedback, setGeneralFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);

  const [deleteWorkspaceDialogOpen, setDeleteWorkspaceDialogOpen] =
    useState(false);
  const [isDeletingWorkspace, setIsDeletingWorkspace] = useState(false);
  const [deleteWorkspaceError, setDeleteWorkspaceError] = useState<
    string | null
  >(null);

  useEffect(() => {
    setWsName(currentWorkspace.name);
  }, [currentWorkspace]);

  const handleSaveGeneral = async (e: FormEvent) => {
    e.preventDefault();
    if (!wsName.trim()) {
      setGeneralFeedback({
        type: "error",
        message: t("workspace.general.nameRequired"),
      });
      return;
    }
    setIsSavingGeneral(true);
    setGeneralFeedback(null);
    try {
      await updateWorkspace(currentWorkspace.id, { name: wsName.trim() });
      setGeneralFeedback({
        type: "success",
        message: t("workspace.general.saved"),
      });
    } catch (err) {
      setGeneralFeedback({
        type: "error",
        message: apiErrorMessage(err, t("workspace.general.saveFailed")),
      });
    } finally {
      setIsSavingGeneral(false);
    }
  };

  const handleDeleteWorkspace = async () => {
    setIsDeletingWorkspace(true);
    setDeleteWorkspaceError(null);
    try {
      await deleteWorkspace(currentWorkspace.id);
      navigate("/", { replace: true });
    } catch (err) {
      setDeleteWorkspaceError(
        apiErrorMessage(err, t("workspace.danger.deleteFailed")),
      );
      setIsDeletingWorkspace(false);
    }
  };

  return (
    <>
      <Card>
        <CardHeader>
          <CardTitle>{t("workspace.tabs.general")}</CardTitle>
          <CardDescription>
            {t("workspace.general.description")}
          </CardDescription>
        </CardHeader>
        <CardContent>
          <form onSubmit={handleSaveGeneral} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="ws-name" className="text-sm font-medium">
                {t("workspace.general.name")}{" "}
                <span className="text-destructive">*</span>
              </label>
              <Input
                id="ws-name"
                value={wsName}
                onChange={(e) => setWsName(e.target.value)}
                placeholder={t("workspace.general.namePlaceholder")}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="ws-slug" className="text-sm font-medium">
                {t("workspace.general.slug")}
              </label>
              <Input
                id="ws-slug"
                value={currentWorkspace.slug}
                disabled
                className="bg-muted text-muted-foreground"
              />
              <p className="text-xs text-muted-foreground">
                {t("workspace.general.slugHint")}
              </p>
            </div>

            {generalFeedback && (
              <p
                className={
                  generalFeedback.type === "success"
                    ? "text-sm text-tone-success-600"
                    : "text-sm text-destructive"
                }
              >
                {generalFeedback.message}
              </p>
            )}

            <div className="flex justify-end">
              <Button type="submit" disabled={isSavingGeneral}>
                {isSavingGeneral
                  ? t("workspace.assignment.saving")
                  : t("workspace.general.saveChanges")}
              </Button>
            </div>
          </form>
        </CardContent>
      </Card>

      {showIconUpload && (
        <WorkspaceIconCard currentWorkspace={currentWorkspace} />
      )}

      {canDeleteWorkspace && (
        <Card className="mt-4 border-destructive/50">
          <CardHeader>
            <CardTitle className="text-destructive">
              {t("workspace.danger.title")}
            </CardTitle>
            <CardDescription>
              {t("workspace.danger.description")}
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-3">
            <div className="flex items-center justify-between rounded-lg border border-destructive/30 p-4">
              <div>
                <p className="text-sm font-medium">
                  {t("workspace.danger.deleteTitle")}
                </p>
                <p className="text-sm text-muted-foreground">
                  {t("workspace.danger.deleteDescription")}
                </p>
              </div>
              <Button
                variant="destructive"
                onClick={() => setDeleteWorkspaceDialogOpen(true)}
              >
                {t("workspace.danger.delete")}
              </Button>
            </div>
            {deleteWorkspaceError && (
              <p className="text-sm text-destructive">{deleteWorkspaceError}</p>
            )}
          </CardContent>
        </Card>
      )}

      <ConfirmDialog
        open={deleteWorkspaceDialogOpen}
        onClose={() => {
          setDeleteWorkspaceDialogOpen(false);
          setDeleteWorkspaceError(null);
        }}
        onConfirm={() => void handleDeleteWorkspace()}
        title={t("workspace.danger.deleteTitle")}
        description={t("workspace.danger.deleteConfirm", {
          name: currentWorkspace.name,
        })}
        confirmText={t("workspace.danger.deleteTitle")}
        variant="destructive"
        requireText={currentWorkspace.name}
        isLoading={isDeletingWorkspace}
      />
    </>
  );
}
