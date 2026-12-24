import { ArrowLeft, Copy, ExternalLink, Link, X } from "lucide-react";
import { useTranslation } from "react-i18next";
import { SlotActionsMenu } from "@/components/extensions/slots/slot-host";
import { toast } from "@/components/ui/toast";
import { cn } from "@/lib/cn";
import type { Project, Task } from "@/types";

export interface TaskDetailHeaderProps {
  currentTask: Task | null;
  currentProject: Project | null;
  createProject?: Project;
  isCreateMode?: boolean;
  taskIdStackLength: number;
  backTaskTitle?: string;
  onPopTask: () => void;
  onBack?: () => void;
  backLabel?: string;
  onClose?: () => void;
  onDuplicate?: () => void;
  onOpenSlotPanel: (extensionId: string) => void;
  stickyOnMobile?: boolean;
}

/**
 * Shared top bar for TaskPanel (create and edit modes) and TaskSlideOver.
 * Handles subtask back navigation, task ID / project pill, copy/open actions,
 * extension slot actions menu, optional duplicate button, and close button.
 */
export function TaskDetailHeader({
  currentTask,
  currentProject,
  createProject,
  isCreateMode = false,
  taskIdStackLength,
  backTaskTitle,
  onPopTask,
  onBack,
  backLabel,
  onClose,
  onDuplicate,
  onOpenSlotPanel,
  stickyOnMobile = true,
}: TaskDetailHeaderProps) {
  const { t } = useTranslation("task");
  const backText = backLabel ?? t("panel.header.back");

  return (
    <div
      className={cn(
        "flex shrink-0 items-center justify-between border-b border-border px-4 py-2.5",
        stickyOnMobile && "sticky top-0 z-10 bg-background lg:static lg:top-auto",
      )}
    >
      <div
        className={cn(
          "flex min-w-0 items-center",
          stickyOnMobile ? "gap-2" : "gap-3",
        )}
      >
        {taskIdStackLength > 0 ? (
          <button
            type="button"
            onClick={onPopTask}
            className="flex shrink-0 items-center gap-1 rounded p-1 text-xs text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
            title={t("panel.header.backToParent")}
          >
            <ArrowLeft className="h-3.5 w-3.5" />
            <span className="max-w-[180px] truncate">
              {backTaskTitle ?? t("panel.header.back")}
            </span>
          </button>
        ) : (
          <>
            {onBack && (
              <button
                type="button"
                onClick={onBack}
                className="flex shrink-0 items-center gap-1 rounded p-1 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                aria-label={backText}
                title={backText}
              >
                <ArrowLeft className="h-4 w-4" />
              </button>
            )}
            {isCreateMode ? (
              <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 text-[11px] text-muted-foreground">
                {t("form.newTask")}
                {createProject ? ` · ${createProject.name}` : ""}
              </span>
            ) : (
              currentTask && (
                <>
                  <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                    {currentTask.id.slice(0, 8).toUpperCase()}
                  </span>
                  {currentProject && (
                    <span className="truncate text-xs text-muted-foreground">
                      {currentProject.name}
                    </span>
                  )}
                </>
              )
            )}
          </>
        )}
      </div>

      <div className="flex shrink-0 items-center gap-2">
        {!isCreateMode && currentTask && (
          <>
            {onDuplicate && (
              <button
                type="button"
                onClick={onDuplicate}
                className="flex items-center gap-1 rounded p-1.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                title={t("panel.header.duplicate")}
              >
                <Copy className="h-4 w-4" />
              </button>
            )}
            <a
              href={`/t/${currentTask.id}`}
              target="_blank"
              rel="noopener noreferrer"
              className="flex items-center gap-1 rounded p-1.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              title={t("panel.header.openInNewTab")}
            >
              <ExternalLink className="h-4 w-4" />
            </a>
            <button
              type="button"
              onClick={async () => {
                const url = `${window.location.origin}/t/${currentTask.id}`;
                await navigator.clipboard.writeText(url);
                toast.success(t("panel.header.linkCopied"));
              }}
              className="flex items-center gap-1 rounded p-1.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              title={t("panel.header.copyLink")}
            >
              <Link className="h-4 w-4" />
            </button>
            <SlotActionsMenu task={currentTask} openPanel={onOpenSlotPanel} />
          </>
        )}
        {onClose && (
          <button
            type="button"
            onClick={onClose}
            className="rounded p-1.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
            aria-label={t("panel.header.close")}
          >
            <X className="h-4 w-4" />
          </button>
        )}
      </div>
    </div>
  );
}
