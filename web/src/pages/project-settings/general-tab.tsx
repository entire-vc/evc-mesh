import { type FormEvent, useEffect, useState } from "react";
import { useNavigate } from "react-router";
import { useTranslation } from "react-i18next";
import { useProjectStore } from "@/stores/project";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { IconPicker } from "@/components/ui/icon-picker";
import { Separator } from "@/components/ui/separator";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { cn } from "@/lib/cn";
import { apiErrorMessage } from "@/lib/api-error";
import type { Project } from "@/types";

export interface ProjectGeneralTabProps {
  currentProject: Project;
  wsSlug?: string;
}

export function ProjectGeneralTab({
  currentProject,
  wsSlug,
}: ProjectGeneralTabProps) {
  const { t } = useTranslation("settings");
  const navigate = useNavigate();
  const { updateProject, deleteProject, archiveProject, unarchiveProject } =
    useProjectStore();

  const [name, setName] = useState(currentProject.name);
  const [slug, setSlug] = useState(currentProject.slug);
  const [description, setDescription] = useState(
    currentProject.description || "",
  );
  const [icon, setIcon] = useState(currentProject.icon || "");
  const [isSavingGeneral, setIsSavingGeneral] = useState(false);
  const [generalFeedback, setGeneralFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);

  const [archiveDialogOpen, setArchiveDialogOpen] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [isArchiving, setIsArchiving] = useState(false);
  const [isDeleting, setIsDeleting] = useState(false);

  useEffect(() => {
    setName(currentProject.name);
    setSlug(currentProject.slug);
    setDescription(currentProject.description || "");
    setIcon(currentProject.icon || "");
  }, [currentProject]);

  const handleSaveGeneral = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setGeneralFeedback({
        type: "error",
        message: t("project.general.nameRequired"),
      });
      return;
    }

    setIsSavingGeneral(true);
    setGeneralFeedback(null);

    try {
      await updateProject(currentProject.id, {
        name: name.trim(),
        slug: slug.trim(),
        description: description.trim() || undefined,
        icon,
      });
      setGeneralFeedback({
        type: "success",
        message: t("project.general.saved"),
      });
    } catch (err) {
      setGeneralFeedback({
        type: "error",
        message: apiErrorMessage(err, t("project.general.saveFailed")),
      });
    } finally {
      setIsSavingGeneral(false);
    }
  };

  const handleArchiveProject = async () => {
    setIsArchiving(true);
    try {
      if (currentProject.is_archived) {
        await unarchiveProject(currentProject.id);
        setArchiveDialogOpen(false);
        setIsArchiving(false);
      } else {
        await archiveProject(currentProject.id);
        setArchiveDialogOpen(false);
        navigate(`/w/${wsSlug}`);
      }
    } catch {
      setIsArchiving(false);
    }
  };

  const handleDeleteProject = async () => {
    setIsDeleting(true);
    try {
      await deleteProject(currentProject.id);
      setDeleteDialogOpen(false);
      navigate(`/w/${wsSlug}`);
    } catch {
      setIsDeleting(false);
    }
  };

  return (
    <>
      <Card>
        <CardHeader>
          <CardTitle>{t("project.general.title")}</CardTitle>
          <CardDescription>{t("project.general.desc")}</CardDescription>
        </CardHeader>
        <CardContent>
          <form onSubmit={handleSaveGeneral} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="ps-name" className="text-sm font-medium">
                {t("project.general.name")}{" "}
                <span className="text-destructive">*</span>
              </label>
              <Input
                id="ps-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={t("project.general.namePlaceholder")}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="ps-slug" className="text-sm font-medium">
                {t("project.general.slug")}
              </label>
              <Input
                id="ps-slug"
                value={slug}
                onChange={(e) => setSlug(e.target.value)}
                placeholder="project-slug"
              />
              <p className="text-xs text-muted-foreground">
                {t("project.general.slugHint")}
              </p>
            </div>

            <div className="space-y-1.5">
              <label htmlFor="ps-description" className="text-sm font-medium">
                {t("project.general.description")}
              </label>
              <Textarea
                id="ps-description"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
                placeholder={t("project.general.descriptionPlaceholder")}
                rows={3}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="ps-icon" className="text-sm font-medium">
                {t("project.general.icon")}
              </label>
              <div className="flex items-center gap-3">
                <IconPicker id="ps-icon" value={icon} onChange={setIcon} />
                <p className="text-xs text-muted-foreground">
                  {t("project.general.iconHint")}
                </p>
              </div>
            </div>

            {generalFeedback && (
              <p
                className={cn(
                  "text-sm",
                  generalFeedback.type === "success"
                    ? "text-tone-success-600"
                    : "text-destructive",
                )}
              >
                {generalFeedback.message}
              </p>
            )}

            <div className="flex justify-end">
              <Button type="submit" disabled={isSavingGeneral}>
                {isSavingGeneral
                  ? t("project.rules.saving")
                  : t("project.general.saveChanges")}
              </Button>
            </div>
          </form>
        </CardContent>
      </Card>

      <Card className="border-destructive/50">
        <CardHeader>
          <CardTitle className="text-destructive">
            {t("project.danger.title")}
          </CardTitle>
          <CardDescription>{t("project.danger.desc")}</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="flex items-center justify-between rounded-lg border border-border p-4">
            <div>
              <p className="text-sm font-medium">
                {currentProject.is_archived
                  ? t("project.danger.unarchiveProject")
                  : t("project.danger.archiveProject")}
              </p>
              <p className="text-sm text-muted-foreground">
                {currentProject.is_archived
                  ? t("project.danger.archivedHint")
                  : t("project.danger.archiveHint")}
              </p>
            </div>
            <Button
              variant="outline"
              className="border-destructive/50 text-destructive hover:bg-destructive/10"
              onClick={() => setArchiveDialogOpen(true)}
            >
              {currentProject.is_archived
                ? t("project.danger.unarchive")
                : t("project.danger.archive")}
            </Button>
          </div>

          <Separator />

          <div className="flex items-center justify-between rounded-lg border border-destructive/30 p-4">
            <div>
              <p className="text-sm font-medium">
                {t("project.danger.deleteProject")}
              </p>
              <p className="text-sm text-muted-foreground">
                {t("project.danger.deleteHint")}
              </p>
            </div>
            <Button
              variant="destructive"
              onClick={() => setDeleteDialogOpen(true)}
            >
              {t("project.common.delete")}
            </Button>
          </div>
        </CardContent>
      </Card>

      <ConfirmDialog
        open={archiveDialogOpen}
        onClose={() => setArchiveDialogOpen(false)}
        onConfirm={handleArchiveProject}
        title={
          currentProject.is_archived
            ? t("project.danger.unarchiveProject")
            : t("project.danger.archiveProject")
        }
        description={
          currentProject.is_archived
            ? t("project.danger.unarchiveConfirm", { name: currentProject.name })
            : t("project.danger.archiveConfirm", { name: currentProject.name })
        }
        confirmText={
          currentProject.is_archived
            ? t("project.danger.unarchiveProject")
            : t("project.danger.archiveProject")
        }
        variant="destructive"
        isLoading={isArchiving}
      />

      <ConfirmDialog
        open={deleteDialogOpen}
        onClose={() => setDeleteDialogOpen(false)}
        onConfirm={handleDeleteProject}
        title={t("project.danger.deleteProject")}
        description={t("project.danger.deleteConfirm", {
          name: currentProject.name,
        })}
        confirmText={t("project.danger.deleteProject")}
        variant="destructive"
        requireText={currentProject.name}
        isLoading={isDeleting}
      />
    </>
  );
}
