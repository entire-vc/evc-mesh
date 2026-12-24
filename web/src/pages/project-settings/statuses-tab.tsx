import { useCallback, useState } from "react";
import { ArrowDown, ArrowUp, GripVertical, Pencil, Plus, Trash2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useProjectStore } from "@/stores/project";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { StatusDialog } from "@/components/status-dialog";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { statusCategoryConfig } from "@/lib/utils";
import { cn } from "@/lib/cn";
import { apiErrorMessage } from "@/lib/api-error";
import type { TaskStatus } from "@/types";

export interface ProjectStatusesTabProps {
  projectId: string;
  sortedStatuses: TaskStatus[];
}

export function ProjectStatusesTab({
  projectId,
  sortedStatuses,
}: ProjectStatusesTabProps) {
  const { t } = useTranslation("settings");
  const { reorderStatuses, deleteStatus } = useProjectStore();

  const [statusDialogOpen, setStatusDialogOpen] = useState(false);
  const [editingStatus, setEditingStatus] = useState<TaskStatus | undefined>(
    undefined,
  );
  const [deleteStatusDialogOpen, setDeleteStatusDialogOpen] = useState(false);
  const [statusToDelete, setStatusToDelete] = useState<TaskStatus | null>(null);
  const [isDeletingStatus, setIsDeletingStatus] = useState(false);
  const [statusError, setStatusError] = useState<string | null>(null);

  const handleOpenCreateStatus = () => {
    setEditingStatus(undefined);
    setStatusDialogOpen(true);
  };

  const handleOpenEditStatus = (status: TaskStatus) => {
    setEditingStatus(status);
    setStatusDialogOpen(true);
  };

  const handleCloseStatusDialog = () => {
    setStatusDialogOpen(false);
    setEditingStatus(undefined);
  };

  const handleOpenDeleteStatus = (status: TaskStatus) => {
    setStatusToDelete(status);
    setDeleteStatusDialogOpen(true);
    setStatusError(null);
  };

  const handleConfirmDeleteStatus = async () => {
    if (!statusToDelete) return;
    setIsDeletingStatus(true);
    setStatusError(null);

    try {
      await deleteStatus(projectId, statusToDelete.id);
      setDeleteStatusDialogOpen(false);
      setStatusToDelete(null);
    } catch (err) {
      setStatusError(
        apiErrorMessage(err, t("project.statuses.deleteFailed")),
      );
    } finally {
      setIsDeletingStatus(false);
    }
  };

  const handleMoveStatus = useCallback(
    async (index: number, direction: "up" | "down") => {
      const newStatuses = [...sortedStatuses];
      const swapIndex = direction === "up" ? index - 1 : index + 1;
      if (swapIndex < 0 || swapIndex >= newStatuses.length) return;

      const temp = newStatuses[index];
      const swapItem = newStatuses[swapIndex];
      if (!temp || !swapItem) return;

      newStatuses[index] = swapItem;
      newStatuses[swapIndex] = temp;

      const newOrderedIds = newStatuses.map((s) => s.id);
      await reorderStatuses(projectId, newOrderedIds);
    },
    [projectId, sortedStatuses, reorderStatuses],
  );

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>{t("project.statuses.title")}</CardTitle>
              <CardDescription>{t("project.statuses.desc")}</CardDescription>
            </div>
            <Button size="sm" onClick={handleOpenCreateStatus}>
              <Plus className="h-4 w-4" />
              {t("project.statuses.add")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {sortedStatuses.length === 0 ? (
            <div className="py-8 text-center">
              <p className="text-sm text-muted-foreground">
                {t("project.statuses.empty")}
              </p>
            </div>
          ) : (
            <div className="space-y-1">
              {sortedStatuses.map((status, index) => {
                const categoryConf = statusCategoryConfig[status.category];
                return (
                  <div
                    key={status.id}
                    className="flex flex-wrap items-center gap-3 rounded-lg border border-border px-3 py-2.5 sm:flex-nowrap"
                  >
                    <GripVertical className="h-4 w-4 shrink-0 text-muted-foreground" />
                    <div
                      className="h-3 w-3 shrink-0 rounded-full"
                      style={{ backgroundColor: status.color }}
                    />
                    <span className="min-w-0 flex-1 basis-[calc(100%-5rem)] break-words text-sm font-medium sm:basis-auto">
                      {status.name}
                    </span>
                    <div className="flex w-full flex-wrap items-center justify-end gap-2 sm:w-auto sm:flex-nowrap sm:gap-3">
                      {categoryConf && (
                        <Badge variant="secondary" className="text-xs">
                          <span
                            className={cn(
                              "mr-1.5 inline-block h-2 w-2 rounded-full",
                              categoryConf.color,
                            )}
                          />
                          {t(`project.statusCategory.${status.category}`, {
                            defaultValue: categoryConf.label,
                          })}
                        </Badge>
                      )}
                      {status.is_default && (
                        <Badge variant="outline" className="text-xs">
                          {t("project.statuses.default")}
                        </Badge>
                      )}
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        disabled={index === 0}
                        onClick={() => handleMoveStatus(index, "up")}
                        title={t("project.common.moveUp")}
                      >
                        <ArrowUp className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        disabled={index === sortedStatuses.length - 1}
                        onClick={() => handleMoveStatus(index, "down")}
                        title={t("project.common.moveDown")}
                      >
                        <ArrowDown className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        onClick={() => handleOpenEditStatus(status)}
                        title={t("project.statuses.edit")}
                      >
                        <Pencil className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7 text-muted-foreground hover:text-destructive"
                        onClick={() => handleOpenDeleteStatus(status)}
                        title={t("project.statuses.delete")}
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </Button>
                    </div>
                  </div>
                );
              })}
            </div>
          )}

          {statusError && !deleteStatusDialogOpen && (
            <p className="mt-3 text-sm text-destructive">{statusError}</p>
          )}
        </CardContent>
      </Card>

      <StatusDialog
        open={statusDialogOpen}
        onClose={handleCloseStatusDialog}
        projectId={projectId}
        status={editingStatus}
      />

      <ConfirmDialog
        open={deleteStatusDialogOpen}
        onClose={() => {
          setDeleteStatusDialogOpen(false);
          setStatusToDelete(null);
        }}
        onConfirm={handleConfirmDeleteStatus}
        title={t("project.statuses.deleteTitle")}
        description={t("project.statuses.deleteConfirm", {
          name: statusToDelete?.name ?? "",
        })}
        confirmText={t("project.statuses.deleteTitle")}
        variant="destructive"
        isLoading={isDeletingStatus}
        error={statusError}
      />
    </>
  );
}
