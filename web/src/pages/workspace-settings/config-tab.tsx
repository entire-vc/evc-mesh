import { useRef, useState } from "react";
import {
  AlertTriangle,
  Check,
  Download,
  FileDown,
  FileUp,
  Upload,
  Users,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import { useRulesStore } from "@/stores/rules";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Separator } from "@/components/ui/separator";
import { apiErrorMessage } from "@/lib/api-error";
import type { ImportResult, TeamImportResult, Workspace } from "@/types";

export interface WorkspaceConfigTabProps {
  currentWorkspace: Workspace;
  canManageRules: boolean;
}

export function WorkspaceConfigTab({
  currentWorkspace,
  canManageRules,
}: WorkspaceConfigTabProps) {
  const { t } = useTranslation("settings");
  const { importConfig, exportConfig, importTeam } = useRulesStore();

  const [isExporting, setIsExporting] = useState(false);
  const [exportError, setExportError] = useState<string | null>(null);
  const [importConfigResult, setImportConfigResult] =
    useState<ImportResult | null>(null);
  const [importConfigError, setImportConfigError] = useState<string | null>(
    null,
  );
  const [isImportingConfig, setIsImportingConfig] = useState(false);
  const [configYamlText, setConfigYamlText] = useState("");

  const [importTeamResult, setImportTeamResult] =
    useState<TeamImportResult | null>(null);
  const [importTeamError, setImportTeamError] = useState<string | null>(null);
  const [isImportingTeam, setIsImportingTeam] = useState(false);
  const [teamYamlText, setTeamYamlText] = useState("");

  const configFileInputRef = useRef<HTMLInputElement>(null);
  const teamFileInputRef = useRef<HTMLInputElement>(null);

  const handleExportConfig = async () => {
    setIsExporting(true);
    setExportError(null);
    try {
      const yaml = await exportConfig(currentWorkspace.id);
      const blob = new Blob([yaml], { type: "text/yaml" });
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = `mesh-config-${currentWorkspace.slug}.yaml`;
      a.click();
      URL.revokeObjectURL(url);
    } catch (err) {
      setExportError(apiErrorMessage(err, t("workspace.config.exportFailed")));
    } finally {
      setIsExporting(false);
    }
  };

  const handleImportConfigFile = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    const reader = new FileReader();
    reader.onload = (ev) => {
      setConfigYamlText((ev.target?.result as string) ?? "");
    };
    reader.readAsText(file);
    e.target.value = "";
  };

  const handleImportConfig = async () => {
    if (!configYamlText.trim()) return;
    setIsImportingConfig(true);
    setImportConfigResult(null);
    setImportConfigError(null);
    try {
      const result = await importConfig(currentWorkspace.id, configYamlText);
      setImportConfigResult(result);
      setConfigYamlText("");
    } catch (err) {
      setImportConfigError(
        apiErrorMessage(err, t("workspace.config.importFailed")),
      );
    } finally {
      setIsImportingConfig(false);
    }
  };

  const handleImportTeamFile = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    const reader = new FileReader();
    reader.onload = (ev) => {
      setTeamYamlText((ev.target?.result as string) ?? "");
    };
    reader.readAsText(file);
    e.target.value = "";
  };

  const handleImportTeam = async () => {
    if (!teamYamlText.trim()) return;
    setIsImportingTeam(true);
    setImportTeamResult(null);
    setImportTeamError(null);
    try {
      const result = await importTeam(currentWorkspace.id, teamYamlText);
      setImportTeamResult(result);
      setTeamYamlText("");
    } catch (err) {
      setImportTeamError(
        apiErrorMessage(err, t("workspace.config.teamImportFailed")),
      );
    } finally {
      setIsImportingTeam(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <div className="flex items-center gap-2">
          <FileDown className="h-4 w-4 text-muted-foreground" />
          <div className="space-y-1.5">
            <CardTitle>{t("workspace.config.title")}</CardTitle>
            <CardDescription>
              {t("workspace.config.description")}
            </CardDescription>
          </div>
        </div>
      </CardHeader>
      <CardContent className="space-y-6">
        <div className="space-y-2">
          <h3 className="text-sm font-medium flex items-center gap-1.5">
            <Download className="h-3.5 w-3.5 text-muted-foreground" />
            {t("workspace.config.exportTitle")}
          </h3>
          <p className="text-xs text-muted-foreground">
            {t("workspace.config.exportDescription")}
          </p>
          {exportError && (
            <p className="text-xs text-destructive flex items-center gap-1">
              <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
              {exportError}
            </p>
          )}
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={handleExportConfig}
            disabled={isExporting}
          >
            <FileDown className="h-3.5 w-3.5" />
            {isExporting
              ? t("workspace.config.exporting")
              : t("workspace.config.download")}
          </Button>
        </div>

        <Separator />

        {canManageRules && (
          <div className="space-y-3">
            <h3 className="text-sm font-medium flex items-center gap-1.5">
              <Upload className="h-3.5 w-3.5 text-muted-foreground" />
              {t("workspace.config.import")}
            </h3>
            <p className="text-xs text-muted-foreground">
              {t("workspace.config.importDescription")}
            </p>

            <div className="flex items-center gap-2">
              <input
                ref={configFileInputRef}
                type="file"
                accept=".yaml,.yml"
                className="hidden"
                onChange={handleImportConfigFile}
              />
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => configFileInputRef.current?.click()}
              >
                <FileUp className="h-3.5 w-3.5" />
                {t("workspace.config.chooseFile")}
              </Button>
              {configYamlText && (
                <span className="text-xs text-muted-foreground">
                  {t("workspace.config.fileLoaded", { n: configYamlText.length })}
                </span>
              )}
            </div>

            <textarea
              value={configYamlText}
              onChange={(e) => {
                setConfigYamlText(e.target.value);
                setImportConfigResult(null);
                setImportConfigError(null);
              }}
              placeholder={t("workspace.config.pasteConfig")}
              rows={6}
              className="w-full rounded-md border border-input bg-muted/30 px-3 py-2 text-xs font-mono resize-y focus:outline-none focus:ring-2 focus:ring-ring"
              spellCheck={false}
            />

            {importConfigError && (
              <p className="text-xs text-destructive flex items-center gap-1">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                {importConfigError}
              </p>
            )}

            {importConfigResult && (
              <div className="rounded-lg border border-border bg-muted/30 p-3 space-y-1.5 text-xs">
                <p className="font-medium text-tone-success-700 dark:text-tone-success-400 flex items-center gap-1">
                  <Check className="h-3.5 w-3.5" />
                  {t("workspace.config.importSuccess")}
                </p>
                {importConfigResult.team && (
                  <p className="text-muted-foreground">
                    {t("workspace.config.teamUpdated", {
                      agents: importConfigResult.team.agents_updated,
                      humans: importConfigResult.team.humans_updated,
                    })}
                    {importConfigResult.team.errors &&
                      importConfigResult.team.errors.length > 0 && (
                        <span className="text-tone-warning-600">
                          {" "}
                          {t("workspace.config.errorsCount", {
                            n: importConfigResult.team.errors.length,
                          })}
                        </span>
                      )}
                  </p>
                )}
                {importConfigResult.assignment_rules && (
                  <p className="text-muted-foreground">
                    {t("workspace.config.assignmentRulesResult", {
                      result: importConfigResult.assignment_rules.updated
                        ? t("workspace.config.updated")
                        : t("workspace.config.noChanges"),
                    })}
                  </p>
                )}
                {importConfigResult.workflow_templates && (
                  <p className="text-muted-foreground">
                    {t("workspace.config.templatesResult", {
                      created: importConfigResult.workflow_templates.created,
                      updated: importConfigResult.workflow_templates.updated,
                    })}
                  </p>
                )}
                {importConfigResult.warnings.length > 0 && (
                  <div className="space-y-0.5">
                    <p className="text-tone-warning-600 flex items-center gap-1">
                      <AlertTriangle className="h-3 w-3 shrink-0" />
                      {t("workspace.config.warnings", {
                        n: importConfigResult.warnings.length,
                      })}
                    </p>
                    {importConfigResult.warnings.map((w, i) => (
                      <p key={i} className="pl-4 text-muted-foreground">
                        {w}
                      </p>
                    ))}
                  </div>
                )}
              </div>
            )}

            <div className="flex justify-end">
              <Button
                type="button"
                size="sm"
                onClick={handleImportConfig}
                disabled={isImportingConfig || !configYamlText.trim()}
              >
                <Upload className="h-3.5 w-3.5" />
                {isImportingConfig
                  ? t("workspace.config.importing")
                  : t("workspace.config.import")}
              </Button>
            </div>
          </div>
        )}

        <Separator />

        {canManageRules && (
          <div className="space-y-3">
            <h3 className="text-sm font-medium flex items-center gap-1.5">
              <Users className="h-3.5 w-3.5 text-muted-foreground" />
              {t("workspace.config.importTeam")}
            </h3>
            <p className="text-xs text-muted-foreground">
              {t("workspace.config.importTeamDescription")}
            </p>

            <div className="flex items-center gap-2">
              <input
                ref={teamFileInputRef}
                type="file"
                accept=".yaml,.yml"
                className="hidden"
                onChange={handleImportTeamFile}
              />
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => teamFileInputRef.current?.click()}
              >
                <FileUp className="h-3.5 w-3.5" />
                {t("workspace.config.chooseFile")}
              </Button>
              {teamYamlText && (
                <span className="text-xs text-muted-foreground">
                  {t("workspace.config.fileLoaded", { n: teamYamlText.length })}
                </span>
              )}
            </div>

            <textarea
              value={teamYamlText}
              onChange={(e) => {
                setTeamYamlText(e.target.value);
                setImportTeamResult(null);
                setImportTeamError(null);
              }}
              placeholder={t("workspace.config.pasteTeam")}
              rows={5}
              className="w-full rounded-md border border-input bg-muted/30 px-3 py-2 text-xs font-mono resize-y focus:outline-none focus:ring-2 focus:ring-ring"
              spellCheck={false}
            />

            {importTeamError && (
              <p className="text-xs text-destructive flex items-center gap-1">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                {importTeamError}
              </p>
            )}

            {importTeamResult && (
              <div className="rounded-lg border border-border bg-muted/30 p-3 space-y-1 text-xs">
                <p className="font-medium text-tone-success-700 dark:text-tone-success-400 flex items-center gap-1">
                  <Check className="h-3.5 w-3.5" />
                  {t("workspace.config.teamImportSuccess")}
                </p>
                <p className="text-muted-foreground">
                  {t("workspace.config.agentsHumansUpdated", {
                    agents: importTeamResult.agents_updated,
                    humans: importTeamResult.humans_updated,
                  })}
                </p>
                {importTeamResult.errors &&
                  importTeamResult.errors.length > 0 && (
                    <div className="space-y-0.5">
                      <p className="text-tone-warning-600">
                        {t("workspace.config.errors")}
                      </p>
                      {importTeamResult.errors.map((e, i) => (
                        <p key={i} className="pl-4 text-muted-foreground">
                          {e}
                        </p>
                      ))}
                    </div>
                  )}
              </div>
            )}

            <div className="flex justify-end">
              <Button
                type="button"
                size="sm"
                onClick={handleImportTeam}
                disabled={isImportingTeam || !teamYamlText.trim()}
              >
                <Users className="h-3.5 w-3.5" />
                {isImportingTeam
                  ? t("workspace.config.importing")
                  : t("workspace.config.importTeam")}
              </Button>
            </div>
          </div>
        )}
      </CardContent>
    </Card>
  );
}
