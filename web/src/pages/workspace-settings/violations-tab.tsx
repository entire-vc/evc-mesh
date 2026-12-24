import { AlertTriangle } from "lucide-react";
import { useTranslation } from "react-i18next";
import { useRulesStore } from "@/stores/rules";
import { Badge } from "@/components/ui/badge";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import type { RuleViolation } from "@/types";
import { formatWorkspaceDate } from "./shared";

function ViolationRow({ v }: { v: RuleViolation }) {
  const { t } = useTranslation("settings");
  return (
    <div className="flex items-start gap-3 py-2.5 border-b border-border last:border-0">
      <AlertTriangle className="h-4 w-4 text-tone-warning-500 shrink-0 mt-0.5" />
      <div className="flex-1 min-w-0">
        <div className="flex items-center gap-2 flex-wrap">
          <span className="text-sm font-medium capitalize">
            {v.rule_type.replace(/_/g, " ")}
          </span>
          <Badge variant="outline" className="text-xs">
            {v.actor_type}: {v.actor_id.slice(0, 8)}
          </Badge>
          <Badge variant="secondary" className="text-xs">
            {v.action_taken}
          </Badge>
        </div>
        <p className="text-xs text-muted-foreground mt-0.5">
          {formatWorkspaceDate(v.created_at)}
          {v.project_id && (
            <span className="ml-2">
              {t("workspace.violations.project", { id: v.project_id.slice(0, 8) })}
            </span>
          )}
        </p>
        {v.violation_detail != null && (
          <p className="text-xs text-muted-foreground mt-0.5 font-mono">
            {typeof v.violation_detail === "string"
              ? v.violation_detail
              : JSON.stringify(v.violation_detail)}
          </p>
        )}
      </div>
    </div>
  );
}

export function WorkspaceViolationsTab() {
  const { t } = useTranslation("settings");
  const { violations, isViolationsLoading } = useRulesStore();

  return (
    <Card>
      <CardHeader>
        <div className="flex items-center gap-2">
          <AlertTriangle className="h-4 w-4 text-tone-warning-500" />
          <div className="space-y-1.5">
            <CardTitle>{t("workspace.violations.title")}</CardTitle>
            <CardDescription>
              {t("workspace.violations.description")}
            </CardDescription>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {isViolationsLoading ? (
          <div className="space-y-2">
            {[1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-12 w-full" />
            ))}
          </div>
        ) : violations.length === 0 ? (
          <p className="py-8 text-center text-sm text-muted-foreground">
            {t("workspace.violations.empty")}
          </p>
        ) : (
          <div>
            {violations.slice(0, 20).map((v) => (
              <ViolationRow key={v.id} v={v} />
            ))}
          </div>
        )}
      </CardContent>
    </Card>
  );
}
