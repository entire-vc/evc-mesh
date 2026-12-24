import { Check, Loader2, Pencil } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { RichTextEditor } from "@/components/rich-text-editor";
import { MarkdownWithRelay } from "@/components/MarkdownWithRelay";
import type { PendingImage } from "@/lib/task-artifacts";

export interface TaskDescriptionSectionProps {
  isCreateMode?: boolean;
  projId?: string;
  taskId?: string;
  description?: string | null;
  draftDescription?: string;
  onDraftDescriptionChange?: (value: string) => void;
  onPendingImage?: (pending: PendingImage) => void;
  editingDescription?: boolean;
  descDraft?: string;
  descSaving?: boolean;
  descSaved?: boolean;
  onDescDraftChange?: (value: string) => void;
  onStartEdit?: () => void;
  onDoneEdit?: () => void;
  onCancelEdit?: () => void;
}

/**
 * Shared description viewer and inline Milkdown editor used by TaskPanel
 * (create and edit modes) and TaskSlideOver.
 */
export function TaskDescriptionSection({
  isCreateMode = false,
  projId,
  taskId,
  description,
  draftDescription = "",
  onDraftDescriptionChange,
  onPendingImage,
  editingDescription = false,
  descDraft = "",
  descSaving = false,
  descSaved = false,
  onDescDraftChange,
  onStartEdit,
  onDoneEdit,
  onCancelEdit,
}: TaskDescriptionSectionProps) {
  const { t } = useTranslation("task");

  if (isCreateMode) {
    return (
      <div>
        <h3 className="mb-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          {t("panel.description.title")}
        </h3>
        <RichTextEditor
          value={draftDescription}
          onChange={(val) => onDraftDescriptionChange?.(val)}
          placeholder={t("panel.description.placeholder")}
          projId={projId}
          minHeight="5rem"
          onPendingImage={onPendingImage}
        />
      </div>
    );
  }

  return (
    <div>
      <div className="mb-1.5 flex items-center justify-between">
        <h3 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">
          {t("panel.description.title")}
        </h3>
        <div className="flex items-center gap-2">
          {editingDescription ? (
            <>
              {descSaving && (
                <span className="flex items-center gap-1 text-[11px] text-muted-foreground">
                  <Loader2 className="h-3 w-3 animate-spin" />
                  {t("panel.description.saving")}
                </span>
              )}
              {descSaved && !descSaving && (
                <span className="flex items-center gap-1 text-[11px] text-tone-success-600">
                  <Check className="h-3 w-3" />
                  {t("panel.description.saved")}
                </span>
              )}
              <Button size="sm" variant="ghost" onClick={onDoneEdit}>
                {t("actions.done")}
              </Button>
              <Button size="sm" variant="ghost" onClick={onCancelEdit}>
                {t("actions.cancel")}
              </Button>
            </>
          ) : (
            <button
              type="button"
              className="flex items-center gap-1 rounded px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              onClick={onStartEdit}
            >
              <Pencil className="h-3 w-3" />
              {t("actions.edit")}
            </button>
          )}
        </div>
      </div>
      {editingDescription ? (
        <RichTextEditor
          value={descDraft}
          onChange={(val) => onDescDraftChange?.(val)}
          placeholder={t("panel.description.placeholder")}
          projId={projId}
          taskId={taskId}
        />
      ) : (
        <div className="min-h-[60px] rounded-lg border border-border p-3 text-sm">
          {description ? (
            <MarkdownWithRelay content={description} projId={projId} />
          ) : (
            <span
              className="cursor-text text-muted-foreground hover:text-foreground"
              onClick={onStartEdit}
            >
              {t("panel.description.placeholder")}
            </span>
          )}
        </div>
      )}
    </div>
  );
}
