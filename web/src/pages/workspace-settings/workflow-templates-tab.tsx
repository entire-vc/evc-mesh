import { useEffect, useState } from "react";
import { AlertTriangle, ArrowRight, Check, Save, Zap } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useRulesStore } from "@/stores/rules";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { apiErrorMessage } from "@/lib/api-error";
import type { WorkflowRulesConfig } from "@/types";

export interface WorkspaceWorkflowTemplatesTabProps {
  workspaceId: string;
  canManageRules: boolean;
}

export function WorkspaceWorkflowTemplatesTab({
  workspaceId,
  canManageRules,
}: WorkspaceWorkflowTemplatesTabProps) {
  const { t } = useTranslation("settings");
  const { workflowTemplates, isTemplatesLoading, saveWorkflowTemplates } =
    useRulesStore();

  const [templatesEditorValue, setTemplatesEditorValue] = useState(() =>
    Object.keys(workflowTemplates).length > 0
      ? JSON.stringify(workflowTemplates, null, 2)
      : "",
  );
  const [templatesEditorError, setTemplatesEditorError] = useState<
    string | null
  >(null);
  const [isSavingTemplates, setIsSavingTemplates] = useState(false);
  const [templatesSaved, setTemplatesSaved] = useState(false);
  const [expandedTemplate, setExpandedTemplate] = useState<string | null>(null);

  useEffect(() => {
    if (Object.keys(workflowTemplates).length > 0 && !templatesEditorValue) {
      setTemplatesEditorValue(JSON.stringify(workflowTemplates, null, 2));
    }
  }, [workflowTemplates, templatesEditorValue]);

  const handleSaveTemplates = async () => {
    setTemplatesEditorError(null);
    let parsed: Record<string, WorkflowRulesConfig>;
    try {
      parsed = JSON.parse(templatesEditorValue) as Record<
        string,
        WorkflowRulesConfig
      >;
    } catch {
      setTemplatesEditorError(t("workspace.templates.invalidJson"));
      return;
    }
    setIsSavingTemplates(true);
    setTemplatesSaved(false);
    try {
      await saveWorkflowTemplates(workspaceId, parsed);
      setTemplatesSaved(true);
      setTimeout(() => setTemplatesSaved(false), 3000);
    } catch (err) {
      setTemplatesEditorError(
        apiErrorMessage(err, t("workspace.templates.saveFailed")),
      );
    } finally {
      setIsSavingTemplates(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <div className="flex items-center gap-2">
          <Zap className="h-4 w-4 text-muted-foreground" />
          <div className="space-y-1.5">
            <CardTitle>{t("workspace.tabs.workflowTemplates")}</CardTitle>
            <CardDescription>
              {t("workspace.templates.description")}
            </CardDescription>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {isTemplatesLoading ? (
          <div className="space-y-3">
            <Skeleton className="h-10 w-full" />
            <Skeleton className="h-10 w-full" />
          </div>
        ) : (
          <div className="space-y-4">
            {Object.keys(workflowTemplates).length > 0 && (
              <div className="space-y-2">
                {Object.entries(workflowTemplates).map(([name, tpl]) => (
                  <div key={name} className="rounded-lg border border-border">
                    <button
                      type="button"
                      className="flex w-full items-center gap-3 px-3 py-2.5 text-left hover:bg-muted/50 transition-colors"
                      onClick={() =>
                        setExpandedTemplate((prev) =>
                          prev === name ? null : name,
                        )
                      }
                    >
                      <span className="flex-1 text-sm font-medium truncate">
                        {name}
                      </span>
                      {tpl.enforcement_mode && (
                        <Badge
                          variant="secondary"
                          className="text-xs capitalize shrink-0"
                        >
                          {tpl.enforcement_mode}
                        </Badge>
                      )}
                      {tpl.statuses && (
                        <span className="text-xs text-muted-foreground shrink-0">
                          {t("workspace.templates.statusesCount", {
                            n: tpl.statuses.length,
                          })}
                        </span>
                      )}
                      {tpl.transitions && (
                        <span className="text-xs text-muted-foreground shrink-0">
                          {t("workspace.templates.transitionsCount", {
                            n: Object.keys(tpl.transitions).length,
                          })}
                        </span>
                      )}
                    </button>
                    {expandedTemplate === name && (
                      <div className="border-t border-border px-4 py-3 bg-muted/30 space-y-2 text-sm">
                        {tpl.statuses && tpl.statuses.length > 0 && (
                          <div className="flex gap-2 flex-wrap">
                            <span className="text-muted-foreground w-28 shrink-0 text-xs">
                              {t("workspace.templates.statuses")}
                            </span>
                            <div className="flex flex-wrap gap-1">
                              {tpl.statuses.map((s) => (
                                <Badge
                                  key={s}
                                  variant="outline"
                                  className="text-xs"
                                >
                                  {s}
                                </Badge>
                              ))}
                            </div>
                          </div>
                        )}
                        {tpl.transitions &&
                          Object.keys(tpl.transitions).length > 0 && (
                            <div className="space-y-1">
                              <span className="text-muted-foreground text-xs">
                                {t("workspace.templates.transitions")}
                              </span>
                              {Object.entries(tpl.transitions).map(
                                ([from, rule]) => (
                                  <div
                                    key={from}
                                    className="flex items-center gap-2 text-xs pl-1"
                                  >
                                    <span className="font-mono bg-muted px-1.5 py-0.5 rounded text-xs">
                                      {from}
                                    </span>
                                    <ArrowRight className="h-3 w-3 text-muted-foreground shrink-0" />
                                    <span className="text-muted-foreground">
                                      {rule.allowed.join(", ")}
                                    </span>
                                  </div>
                                ),
                              )}
                            </div>
                          )}
                        {tpl.policies &&
                          Object.keys(tpl.policies).length > 0 && (
                            <div className="space-y-1">
                              <span className="text-muted-foreground text-xs">
                                {t("workspace.templates.policies")}
                              </span>
                              {Object.entries(tpl.policies).map(
                                ([role, pol]) => (
                                  <div
                                    key={role}
                                    className="flex items-center gap-2 text-xs pl-1"
                                  >
                                    <span className="font-mono bg-muted px-1.5 py-0.5 rounded text-xs">
                                      {role}
                                    </span>
                                    <ArrowRight className="h-3 w-3 text-muted-foreground shrink-0" />
                                    <span className="text-muted-foreground">
                                      {pol.allowed.join(", ")}
                                    </span>
                                  </div>
                                ),
                              )}
                            </div>
                          )}
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}

            {canManageRules && (
              <div className="space-y-2">
                <div className="flex items-center justify-between">
                  <label className="text-sm font-medium">
                    {t("workspace.templates.editJson")}
                  </label>
                  <span className="text-xs text-muted-foreground">
                    {t("workspace.templates.editHint")}
                  </span>
                </div>
                <textarea
                  value={templatesEditorValue}
                  onChange={(e) => {
                    setTemplatesEditorValue(e.target.value);
                    setTemplatesEditorError(null);
                    setTemplatesSaved(false);
                  }}
                  placeholder={`{\n  "software-dev": {\n    "statuses": ["backlog","todo","in_progress","review","done"],\n    "enforcement_mode": "strict"\n  }\n}`}
                  rows={10}
                  className="w-full rounded-md border border-input bg-muted/30 px-3 py-2 text-xs font-mono resize-y focus:outline-none focus:ring-2 focus:ring-ring"
                  spellCheck={false}
                />
                {templatesEditorError && (
                  <p className="text-xs text-destructive flex items-center gap-1">
                    <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                    {templatesEditorError}
                  </p>
                )}
                <div className="flex items-center justify-between">
                  {templatesSaved && (
                    <span className="text-xs text-tone-success-600 flex items-center gap-1">
                      <Check className="h-3.5 w-3.5" />
                      {t("workspace.templates.saved")}
                    </span>
                  )}
                  <div className="ml-auto">
                    <Button
                      type="button"
                      onClick={handleSaveTemplates}
                      disabled={isSavingTemplates || !templatesEditorValue.trim()}
                      size="sm"
                    >
                      <Save className="h-3.5 w-3.5" />
                      {isSavingTemplates
                        ? t("workspace.assignment.saving")
                        : t("workspace.templates.save")}
                    </Button>
                  </div>
                </div>
              </div>
            )}

            {Object.keys(workflowTemplates).length === 0 && !canManageRules && (
              <p className="py-4 text-center text-sm text-muted-foreground">
                {t("workspace.templates.empty")}
              </p>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  );
}
