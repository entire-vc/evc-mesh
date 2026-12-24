import { useState } from "react";
import { Pencil, Plus, Save, Trash2, X } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useTemplateStore } from "@/stores/template";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { apiErrorMessage } from "@/lib/api-error";
import type { Priority, TaskTemplate } from "@/types";

export interface ProjectTemplatesTabProps {
  projectId: string;
}

export function ProjectTemplatesTab({ projectId }: ProjectTemplatesTabProps) {
  const { t } = useTranslation("settings");
  const { templates, createTemplate, updateTemplate, deleteTemplate } =
    useTemplateStore();

  const [templateDialogOpen, setTemplateDialogOpen] = useState(false);
  const [editingTemplate, setEditingTemplate] = useState<TaskTemplate | null>(
    null,
  );
  const [templateActionLoading, setTemplateActionLoading] = useState<
    string | null
  >(null);
  const [templateForm, setTemplateForm] = useState({
    name: "",
    description: "",
    title_template: "",
    description_template: "",
    priority: "medium" as Priority,
    labels: "",
  });
  const [templateFormError, setTemplateFormError] = useState<string | null>(
    null,
  );

  const openNewTemplate = () => {
    setEditingTemplate(null);
    setTemplateForm({
      name: "",
      description: "",
      title_template: "",
      description_template: "",
      priority: "medium",
      labels: "",
    });
    setTemplateFormError(null);
    setTemplateDialogOpen(true);
  };

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>{t("project.templates.title")}</CardTitle>
              <CardDescription>{t("project.templates.desc")}</CardDescription>
            </div>
            <Button size="sm" onClick={openNewTemplate}>
              <Plus className="h-4 w-4" />
              {t("project.templates.new")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {templates.length === 0 ? (
            <div className="py-10 text-center">
              <Save className="mx-auto mb-3 h-8 w-8 text-muted-foreground opacity-50" />
              <p className="text-sm text-muted-foreground">
                {t("project.templates.empty")}
              </p>
              <Button
                size="sm"
                variant="outline"
                className="mt-4"
                onClick={openNewTemplate}
              >
                <Plus className="h-4 w-4" />
                {t("project.templates.new")}
              </Button>
            </div>
          ) : (
            <div className="divide-y divide-border">
              {templates.map((tmpl) => (
                <div key={tmpl.id} className="py-4 first:pt-0 last:pb-0">
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className="text-sm font-medium truncate">
                          {tmpl.name}
                        </span>
                        <Badge
                          variant="outline"
                          className="text-[10px] capitalize shrink-0"
                        >
                          {t(`project.priorityLc.${tmpl.priority}`, {
                            defaultValue: tmpl.priority,
                          })}
                        </Badge>
                      </div>
                      {tmpl.description && (
                        <p className="mt-0.5 text-xs text-muted-foreground truncate max-w-md">
                          {tmpl.description}
                        </p>
                      )}
                      <div className="mt-1 flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
                        {tmpl.title_template && (
                          <span className="truncate max-w-xs">
                            {t("project.templates.titleLine", {
                              title: tmpl.title_template,
                            })}
                          </span>
                        )}
                        {tmpl.labels && tmpl.labels.length > 0 && (
                          <span>
                            {t("project.templates.labelsLine", {
                              labels: tmpl.labels.join(", "),
                            })}
                          </span>
                        )}
                        {tmpl.estimated_hours != null && (
                          <span>
                            {t("project.templates.estimated", {
                              hours: tmpl.estimated_hours,
                            })}
                          </span>
                        )}
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-8 w-8 text-muted-foreground"
                        title={t("project.templates.edit")}
                        onClick={() => {
                          setEditingTemplate(tmpl);
                          setTemplateForm({
                            name: tmpl.name,
                            description: tmpl.description ?? "",
                            title_template: tmpl.title_template ?? "",
                            description_template:
                              tmpl.description_template ?? "",
                            priority: tmpl.priority,
                            labels: tmpl.labels ? tmpl.labels.join(", ") : "",
                          });
                          setTemplateFormError(null);
                          setTemplateDialogOpen(true);
                        }}
                      >
                        <Pencil className="h-4 w-4" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-8 w-8 text-muted-foreground hover:text-destructive"
                        title={t("project.templates.delete")}
                        disabled={
                          templateActionLoading === `delete-${tmpl.id}`
                        }
                        onClick={async () => {
                          if (
                            !confirm(
                              t("project.templates.deleteConfirm", {
                                name: tmpl.name,
                              }),
                            )
                          ) {
                            return;
                          }
                          setTemplateActionLoading(`delete-${tmpl.id}`);
                          try {
                            await deleteTemplate(tmpl.id);
                          } finally {
                            setTemplateActionLoading(null);
                          }
                        }}
                      >
                        <Trash2 className="h-4 w-4" />
                      </Button>
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      {templateDialogOpen && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50">
          <div className="w-full max-w-lg rounded-lg bg-card border border-border shadow-xl p-6 space-y-4">
            <div className="flex items-center justify-between">
              <h2 className="text-lg font-semibold">
                {editingTemplate
                  ? t("project.templates.editTitle")
                  : t("project.templates.new")}
              </h2>
              <Button
                variant="ghost"
                size="icon"
                className="h-7 w-7"
                onClick={() => setTemplateDialogOpen(false)}
              >
                <X className="h-4 w-4" />
              </Button>
            </div>

            <div className="space-y-3">
              <div className="space-y-1.5">
                <label className="text-sm font-medium">
                  {t("project.general.name")}{" "}
                  <span className="text-destructive">*</span>
                </label>
                <Input
                  placeholder={t("project.templates.namePlaceholder")}
                  value={templateForm.name}
                  onChange={(e) =>
                    setTemplateForm((f) => ({ ...f, name: e.target.value }))
                  }
                  autoFocus
                />
              </div>

              <div className="space-y-1.5">
                <label className="text-sm font-medium">
                  {t("project.general.description")}
                </label>
                <Input
                  placeholder={t("project.templates.descPlaceholder")}
                  value={templateForm.description}
                  onChange={(e) =>
                    setTemplateForm((f) => ({
                      ...f,
                      description: e.target.value,
                    }))
                  }
                />
              </div>

              <div className="space-y-1.5">
                <label className="text-sm font-medium">
                  {t("project.templates.defaultTitle")}
                </label>
                <Input
                  placeholder={t("project.templates.defaultTitlePlaceholder")}
                  value={templateForm.title_template}
                  onChange={(e) =>
                    setTemplateForm((f) => ({
                      ...f,
                      title_template: e.target.value,
                    }))
                  }
                />
              </div>

              <div className="space-y-1.5">
                <label className="text-sm font-medium">
                  {t("project.templates.defaultDesc")}
                </label>
                <Textarea
                  placeholder={t("project.templates.defaultDescPlaceholder")}
                  rows={3}
                  value={templateForm.description_template}
                  onChange={(e) =>
                    setTemplateForm((f) => ({
                      ...f,
                      description_template: e.target.value,
                    }))
                  }
                />
              </div>

              <div className="grid grid-cols-2 gap-3">
                <div className="space-y-1.5">
                  <label className="text-sm font-medium">
                    {t("project.templates.priority")}
                  </label>
                  <Select
                    value={templateForm.priority}
                    onChange={(e) =>
                      setTemplateForm((f) => ({
                        ...f,
                        priority: e.target.value as Priority,
                      }))
                    }
                  >
                    {["none", "low", "medium", "high", "urgent"].map((p) => (
                      <option key={p} value={p} className="capitalize">
                        {t(`project.priorityLc.${p}`)}
                      </option>
                    ))}
                  </Select>
                </div>
                <div className="space-y-1.5">
                  <label className="text-sm font-medium">
                    {t("project.templates.labels")}
                  </label>
                  <Input
                    placeholder={t("project.templates.commaSeparated")}
                    value={templateForm.labels}
                    onChange={(e) =>
                      setTemplateForm((f) => ({ ...f, labels: e.target.value }))
                    }
                  />
                </div>
              </div>
            </div>

            {templateFormError && (
              <p className="text-sm text-destructive">{templateFormError}</p>
            )}

            <div className="flex justify-end gap-2 pt-2">
              <Button
                variant="outline"
                onClick={() => setTemplateDialogOpen(false)}
              >
                {t("project.common.cancel")}
              </Button>
              <Button
                disabled={templateActionLoading === "save"}
                onClick={async () => {
                  if (!templateForm.name.trim()) {
                    setTemplateFormError(t("project.general.nameRequired"));
                    return;
                  }
                  setTemplateFormError(null);
                  setTemplateActionLoading("save");
                  try {
                    const labels = templateForm.labels
                      .split(",")
                      .map((l) => l.trim())
                      .filter(Boolean);
                    if (editingTemplate) {
                      await updateTemplate(editingTemplate.id, {
                        name: templateForm.name.trim(),
                        description: templateForm.description.trim() || undefined,
                        title_template:
                          templateForm.title_template.trim() || undefined,
                        description_template:
                          templateForm.description_template.trim() || undefined,
                        priority: templateForm.priority,
                        labels,
                      });
                    } else {
                      await createTemplate(projectId, {
                        name: templateForm.name.trim(),
                        description: templateForm.description.trim() || undefined,
                        title_template:
                          templateForm.title_template.trim() || undefined,
                        description_template:
                          templateForm.description_template.trim() || undefined,
                        priority: templateForm.priority,
                        labels,
                      });
                    }
                    setTemplateDialogOpen(false);
                  } catch (err) {
                    setTemplateFormError(
                      apiErrorMessage(err, t("project.templates.saveFailed")),
                    );
                  } finally {
                    setTemplateActionLoading(null);
                  }
                }}
              >
                {templateActionLoading === "save"
                  ? t("project.rules.saving")
                  : t("project.templates.save")}
              </Button>
            </div>
          </div>
        </div>
      )}
    </>
  );
}
