import type { ReactNode } from "react";
import { ListTree, Package } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Select } from "@/components/ui/select";
import type { TaskTemplate } from "@/types";

export interface TaskCreateViewProps {
  header: ReactNode;
  templates: TaskTemplate[];
  onApplyTemplate: (tmpl: TaskTemplate) => void;
  titleBlock: ReactNode;
  propertiesGrid: ReactNode;
  descriptionPanel: ReactNode;
  draftError: string | null;
  draftSubmitting: boolean;
  onClose?: () => void;
  onSubmit: () => void;
}

/**
 * Create-mode layout for TaskPanel: mirrors the two-column edit layout geometry
 * (template picker, title, properties, description, action footer on the left;
 * inert tab placeholder on the right for lg+).
 */
export function TaskCreateView({
  header,
  templates,
  onApplyTemplate,
  titleBlock,
  propertiesGrid,
  descriptionPanel,
  draftError,
  draftSubmitting,
  onClose,
  onSubmit,
}: TaskCreateViewProps) {
  const { t } = useTranslation("task");

  return (
    <>
      {header}
      <div className="flex min-h-0 flex-1 overflow-hidden lg:flex-row">
        <div className="flex min-w-0 flex-1 flex-col overflow-y-auto lg:border-r lg:border-border">
          <div className="flex-1 space-y-5 px-5 py-4">
            {templates.length > 0 && (
              <Select
                defaultValue=""
                onChange={(e) => {
                  const tmpl = templates.find((item) => item.id === e.target.value);
                  if (tmpl) onApplyTemplate(tmpl);
                }}
                className="h-7 text-xs"
              >
                <option value="">{t("form.fromTemplate")}</option>
                {templates.map((tmpl) => (
                  <option key={tmpl.id} value={tmpl.id}>
                    {tmpl.name}
                  </option>
                ))}
              </Select>
            )}
            {titleBlock}
            {propertiesGrid}
            {descriptionPanel}
            {draftError && (
              <p className="text-sm text-destructive">{draftError}</p>
            )}
            <div className="sticky bottom-0 -mx-5 flex items-center justify-end gap-2 border-t border-border bg-background px-5 py-3 lg:static lg:mx-0 lg:border-0 lg:bg-transparent lg:px-0 lg:py-0 lg:pt-2">
              {onClose && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={onClose}
                  disabled={draftSubmitting}
                >
                  {t("actions.cancel")}
                </Button>
              )}
              <Button
                type="button"
                size="sm"
                onClick={onSubmit}
                disabled={draftSubmitting}
              >
                {draftSubmitting ? t("form.creating") : t("form.submit")}
              </Button>
            </div>
          </div>
        </div>

        <div className="hidden w-2/5 shrink-0 flex-col overflow-hidden lg:flex">
          <div className="flex shrink-0 overflow-x-auto border-b border-border">
            {(["comments", "subtasks", "artifacts", "activity"] as const).map(
              (id) => (
                <span
                  key={id}
                  className="flex shrink-0 items-center gap-1.5 border-b-2 border-transparent px-3 py-2.5 text-xs font-medium text-muted-foreground/50"
                >
                  {id === "subtasks" && <ListTree className="h-3.5 w-3.5" />}
                  {id === "artifacts" && <Package className="h-3.5 w-3.5" />}
                  {t(`panel.tabs.${id}`)}
                </span>
              ),
            )}
          </div>
          <div className="flex flex-1 items-center justify-center p-6">
            <p className="max-w-[16rem] text-center text-xs text-muted-foreground">
              {t("form.rightPanelHint")}
            </p>
          </div>
        </div>
      </div>
    </>
  );
}
