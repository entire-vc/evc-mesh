import { Link } from "react-router";
import { useTranslation } from "react-i18next";
import { WorkspaceThemeLink } from "@/components/themes/workspace-theme-link";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { useIsInstanceAdmin } from "@/lib/extension-admin";
import type { Workspace } from "@/types";
import { WorkspaceIconCard } from "./workspace-icon-card";

export interface WorkspaceThemeTabProps {
  currentWorkspace: Workspace;
}

export function WorkspaceThemeTab({
  currentWorkspace,
}: WorkspaceThemeTabProps) {
  const { t } = useTranslation("settings");
  const isInstanceAdmin = useIsInstanceAdmin();

  return (
    <>
      <WorkspaceIconCard currentWorkspace={currentWorkspace} />

      <Card className="mt-4">
        <CardHeader>
          <CardTitle>{t("themes.workspace.title")}</CardTitle>
          <CardDescription>{t("themes.workspace.description")}</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <WorkspaceThemeLink wsSlug={currentWorkspace.slug} />
          {isInstanceAdmin && (
            <Link
              to={`/w/${currentWorkspace.slug}/instance?tab=themes`}
              className="inline-block text-sm text-primary hover:underline"
            >
              {t("themes.workspace.instanceLink")}
            </Link>
          )}
        </CardContent>
      </Card>
    </>
  );
}
