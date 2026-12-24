import { useCallback, useState } from "react";
import { ArrowDown, ArrowUp, Eye, GripVertical, Pencil, Plus, Trash2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import i18n from "@/i18n";
import { useCustomFieldStore } from "@/stores/custom-field";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CustomFieldDialog } from "@/components/custom-field-dialog";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { apiErrorMessage } from "@/lib/api-error";
import type { CustomFieldDefinition } from "@/types";

const FIELD_TYPE_KEYS = [
  "text",
  "number",
  "date",
  "datetime",
  "select",
  "multiselect",
  "url",
  "email",
  "checkbox",
  "user_ref",
  "agent_ref",
  "json",
] as const;

const fieldTypeLabel = (type: string): string =>
  (FIELD_TYPE_KEYS as readonly string[]).includes(type)
    ? i18n.t(`settings:project.fieldType.${type}`)
    : type;

export interface ProjectCustomFieldsTabProps {
  projectId: string;
  sortedFields: CustomFieldDefinition[];
}

export function ProjectCustomFieldsTab({
  projectId,
  sortedFields,
}: ProjectCustomFieldsTabProps) {
  const { t } = useTranslation("settings");
  const { fetchFields, deleteField, reorderFields } = useCustomFieldStore();

  const [fieldDialogOpen, setFieldDialogOpen] = useState(false);
  const [editingField, setEditingField] = useState<
    CustomFieldDefinition | undefined
  >(undefined);
  const [deleteFieldDialogOpen, setDeleteFieldDialogOpen] = useState(false);
  const [fieldToDelete, setFieldToDelete] =
    useState<CustomFieldDefinition | null>(null);
  const [isDeletingField, setIsDeletingField] = useState(false);
  const [fieldError, setFieldError] = useState<string | null>(null);

  const handleOpenCreateField = () => {
    setEditingField(undefined);
    setFieldDialogOpen(true);
  };

  const handleOpenEditField = (field: CustomFieldDefinition) => {
    setEditingField(field);
    setFieldDialogOpen(true);
  };

  const handleCloseFieldDialog = () => {
    setFieldDialogOpen(false);
    setEditingField(undefined);
    fetchFields(projectId);
  };

  const handleOpenDeleteField = (field: CustomFieldDefinition) => {
    setFieldToDelete(field);
    setDeleteFieldDialogOpen(true);
    setFieldError(null);
  };

  const handleConfirmDeleteField = async () => {
    if (!fieldToDelete) return;
    setIsDeletingField(true);
    setFieldError(null);

    try {
      await deleteField(fieldToDelete.id);
      setDeleteFieldDialogOpen(false);
      setFieldToDelete(null);
    } catch (err) {
      setFieldError(apiErrorMessage(err, t("project.fields.deleteFailed")));
    } finally {
      setIsDeletingField(false);
    }
  };

  const handleMoveField = useCallback(
    async (index: number, direction: "up" | "down") => {
      const newFields = [...sortedFields];
      const swapIndex = direction === "up" ? index - 1 : index + 1;
      if (swapIndex < 0 || swapIndex >= newFields.length) return;

      const temp = newFields[index];
      const swapItem = newFields[swapIndex];
      if (!temp || !swapItem) return;

      newFields[index] = swapItem;
      newFields[swapIndex] = temp;

      const newOrderedIds = newFields.map((f) => f.id);
      await reorderFields(projectId, newOrderedIds);
    },
    [projectId, sortedFields, reorderFields],
  );

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>{t("project.fields.title")}</CardTitle>
              <CardDescription>{t("project.fields.desc")}</CardDescription>
            </div>
            <Button size="sm" onClick={handleOpenCreateField}>
              <Plus className="h-4 w-4" />
              {t("project.fields.add")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {sortedFields.length === 0 ? (
            <div className="py-8 text-center">
              <p className="text-sm text-muted-foreground">
                {t("project.fields.empty")}
              </p>
            </div>
          ) : (
            <div className="space-y-1">
              {sortedFields.map((field, index) => (
                <div
                  key={field.id}
                  className="flex items-center gap-3 rounded-lg border border-border px-3 py-2.5"
                >
                  <GripVertical className="h-4 w-4 shrink-0 text-muted-foreground" />

                  <div className="flex-1 min-w-0">
                    <span className="text-sm font-medium">{field.name}</span>
                    {field.description && (
                      <p className="truncate text-xs text-muted-foreground">
                        {field.description}
                      </p>
                    )}
                  </div>

                  <Badge variant="secondary" className="text-xs">
                    {fieldTypeLabel(field.field_type)}
                  </Badge>

                  {field.is_required && (
                    <Badge variant="outline" className="text-xs">
                      {t("project.fields.required")}
                    </Badge>
                  )}

                  {field.is_visible_to_agents && (
                    <Badge variant="outline" className="text-xs">
                      <Eye className="mr-1 h-3 w-3" />
                      {t("project.common.agents")}
                    </Badge>
                  )}

                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-7 w-7"
                    disabled={index === 0}
                    onClick={() => handleMoveField(index, "up")}
                    title={t("project.common.moveUp")}
                  >
                    <ArrowUp className="h-3.5 w-3.5" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-7 w-7"
                    disabled={index === sortedFields.length - 1}
                    onClick={() => handleMoveField(index, "down")}
                    title={t("project.common.moveDown")}
                  >
                    <ArrowDown className="h-3.5 w-3.5" />
                  </Button>

                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-7 w-7"
                    onClick={() => handleOpenEditField(field)}
                    title={t("project.fields.edit")}
                  >
                    <Pencil className="h-3.5 w-3.5" />
                  </Button>

                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-7 w-7 text-muted-foreground hover:text-destructive"
                    onClick={() => handleOpenDeleteField(field)}
                    title={t("project.fields.delete")}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                </div>
              ))}
            </div>
          )}

          {fieldError && (
            <p className="mt-3 text-sm text-destructive">{fieldError}</p>
          )}
        </CardContent>
      </Card>

      <CustomFieldDialog
        open={fieldDialogOpen}
        onClose={handleCloseFieldDialog}
        projectId={projectId}
        field={editingField}
      />

      <ConfirmDialog
        open={deleteFieldDialogOpen}
        onClose={() => {
          setDeleteFieldDialogOpen(false);
          setFieldToDelete(null);
        }}
        onConfirm={handleConfirmDeleteField}
        title={t("project.fields.deleteTitle")}
        description={t("project.fields.deleteConfirm", {
          name: fieldToDelete?.name ?? "",
        })}
        confirmText={t("project.fields.deleteOk")}
        variant="destructive"
        isLoading={isDeletingField}
      />
    </>
  );
}
