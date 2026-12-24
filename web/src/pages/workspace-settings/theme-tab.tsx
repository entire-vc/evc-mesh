import { useRef, useState } from "react";
import { Upload } from "lucide-react";
import { Link } from "react-router";
import { useTranslation } from "react-i18next";
import { useWorkspaceStore } from "@/stores/workspace";
import { WorkspaceThemeLink } from "@/components/themes/workspace-theme-link";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { apiErrorMessage } from "@/lib/api-error";
import type { Workspace } from "@/types";

export interface WorkspaceThemeTabProps {
  currentWorkspace: Workspace;
}

export function WorkspaceThemeTab({
  currentWorkspace,
}: WorkspaceThemeTabProps) {
  const { t } = useTranslation("settings");
  const { uploadIcon } = useWorkspaceStore();

  const [isUploadingIcon, setIsUploadingIcon] = useState(false);
  const [iconFeedback, setIconFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);
  const iconFileInputRef = useRef<HTMLInputElement>(null);

  const handleIconUpload = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;

    if (file.type !== "image/png") {
      setIconFeedback({
        type: "error",
        message: t("workspace.general.iconPngOnly"),
      });
      return;
    }
    if (file.size > 500 * 1024) {
      setIconFeedback({
        type: "error",
        message: t("workspace.general.iconTooLarge"),
      });
      return;
    }

    setIsUploadingIcon(true);
    setIconFeedback(null);
    try {
      await uploadIcon(currentWorkspace.id, file);
      setIconFeedback({
        type: "success",
        message: t("workspace.general.iconUpdated"),
      });
    } catch (err) {
      setIconFeedback({
        type: "error",
        message: apiErrorMessage(err, t("workspace.general.uploadFailed")),
      });
    } finally {
      setIsUploadingIcon(false);
      if (iconFileInputRef.current) iconFileInputRef.current.value = "";
    }
  };

  return (
    <>
      <Card className="mt-4">
        <CardHeader>
          <CardTitle>{t("workspace.branding.title")}</CardTitle>
          <CardDescription>
            {t("workspace.branding.description")}
          </CardDescription>
        </CardHeader>
        <CardContent>
          <div className="flex items-center gap-4">
            <div className="flex h-16 w-16 shrink-0 items-center justify-center overflow-hidden rounded-lg border bg-muted text-2xl font-bold text-muted-foreground">
              {currentWorkspace.icon_url ? (
                <img
                  src={currentWorkspace.icon_url}
                  alt={currentWorkspace.name}
                  className="h-full w-full object-cover"
                />
              ) : (
                currentWorkspace.name.charAt(0).toUpperCase()
              )}
            </div>
            <div className="space-y-2">
              <input
                ref={iconFileInputRef}
                type="file"
                accept="image/png"
                className="hidden"
                onChange={handleIconUpload}
              />
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={isUploadingIcon}
                onClick={() => iconFileInputRef.current?.click()}
              >
                <Upload className="mr-2 h-4 w-4" />
                {isUploadingIcon
                  ? t("workspace.branding.uploading")
                  : t("workspace.branding.upload")}
              </Button>
              <p className="text-xs text-muted-foreground">
                {t("workspace.branding.hint")}
              </p>
              {iconFeedback && (
                <p
                  className={
                    iconFeedback.type === "success"
                      ? "text-sm text-tone-success-600"
                      : "text-sm text-destructive"
                  }
                >
                  {iconFeedback.message}
                </p>
              )}
            </div>
          </div>
        </CardContent>
      </Card>

      <Card className="mt-4">
        <CardHeader>
          <CardTitle>{t("themes.workspace.title")}</CardTitle>
          <CardDescription>{t("themes.workspace.description")}</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <WorkspaceThemeLink wsSlug={currentWorkspace.slug} />
          <Link
            to={`/w/${currentWorkspace.slug}/instance?tab=themes`}
            className="inline-block text-sm text-primary hover:underline"
          >
            {t("themes.workspace.instanceLink")}
          </Link>
        </CardContent>
      </Card>
    </>
  );
}
