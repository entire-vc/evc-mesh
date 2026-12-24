import type { KeyboardEvent, RefObject } from "react";
import { Pencil } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Input } from "@/components/ui/input";

export interface TaskTitleEditorProps {
  isCreateMode?: boolean;
  draftTitle?: string;
  onDraftTitleChange?: (value: string) => void;
  title?: string;
  editingTitle?: boolean;
  titleDraft?: string;
  titleInputRef?: RefObject<HTMLInputElement | null>;
  onStartEdit?: () => void;
  onTitleDraftChange?: (value: string) => void;
  onTitleSave?: () => void;
  onTitleKeyDown?: (e: KeyboardEvent<HTMLInputElement>) => void;
}

/**
 * Renders the task title block for create mode (always-editable input) and
 * view/edit mode (click-to-edit inline heading and input).
 */
export function TaskTitleEditor({
  isCreateMode = false,
  draftTitle = "",
  onDraftTitleChange,
  title = "",
  editingTitle = false,
  titleDraft = "",
  titleInputRef,
  onStartEdit,
  onTitleDraftChange,
  onTitleSave,
  onTitleKeyDown,
}: TaskTitleEditorProps) {
  const { t } = useTranslation("task");

  if (isCreateMode) {
    return (
      <div className="group">
        <Input
          value={draftTitle}
          onChange={(e) => onDraftTitleChange?.(e.target.value)}
          placeholder={t("form.titlePlaceholder")}
          autoFocus
          className="h-auto border-none bg-transparent p-0 text-xl font-bold tracking-tight shadow-none focus-visible:ring-1"
        />
      </div>
    );
  }

  return (
    <div className="group">
      {editingTitle ? (
        <Input
          ref={titleInputRef}
          value={titleDraft}
          onChange={(e) => onTitleDraftChange?.(e.target.value)}
          onBlur={onTitleSave}
          onKeyDown={onTitleKeyDown}
          className="h-auto border-none bg-transparent p-0 text-xl font-bold tracking-tight shadow-none focus-visible:ring-1"
        />
      ) : (
        <div
          className="flex cursor-pointer items-start gap-2"
          onClick={onStartEdit}
        >
          <h2 className="flex-1 text-lg font-bold leading-tight tracking-tight sm:text-xl">
            {title}
          </h2>
          <Pencil className="mt-1 h-3.5 w-3.5 shrink-0 text-muted-foreground opacity-0 transition-opacity group-hover:opacity-100" />
        </div>
      )}
    </div>
  );
}
