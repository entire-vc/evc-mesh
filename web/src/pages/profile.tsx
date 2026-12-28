import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useLocation, useParams } from "react-router";
import { useTranslation } from "react-i18next";
import { AlertTriangle, Bell, Check, ChevronRight, ExternalLink, Save } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { LanguageSelect } from "@/components/language-select";
import { ApiTokensSection } from "@/pages/api-tokens";
import { AppAccessSection } from "@/pages/connected-apps";
import { apiErrorMessage } from "@/lib/api-error";
import { cn } from "@/lib/cn";
import { resolveLocalizedLabel, useRuntimeConfig } from "@/lib/runtime-config";
import { useAuthStore } from "@/stores/auth";
import { chooseMode, useModeStore, type ColorMode } from "@/core/themes/mode";
import { chooseDensity, readDensity, type Density } from "@/core/themes/density";

type UsernameStatus = "idle" | "checking" | "available" | "taken" | "invalid";

function AccountCard() {
  const { t } = useTranslation("settings");
  const { user, updateProfile, checkUsername } = useAuthStore();
  const [name, setName] = useState(user?.name ?? "");
  const [username, setUsername] = useState(user?.username ?? "");
  const [status, setStatus] = useState<UsernameStatus>("idle");
  const [saving, setSaving] = useState(false);
  const [feedback, setFeedback] = useState<{ type: "success" | "error"; message: string } | null>(null);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    setUsername(user?.username ?? "");
  }, [user?.username]);

  useEffect(() => () => {
    if (timerRef.current) clearTimeout(timerRef.current);
  }, []);

  const handleUsernameChange = useCallback(
    (value: string) => {
      setUsername(value);
      if (timerRef.current) clearTimeout(timerRef.current);
      if (value === "") {
        setStatus("idle");
        return;
      }
      if (!/^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$|^[a-z0-9]$/.test(value)) {
        setStatus("invalid");
        return;
      }
      setStatus("checking");
      timerRef.current = setTimeout(async () => {
        try {
          setStatus((await checkUsername(value)) ? "available" : "taken");
        } catch {
          setStatus("idle");
        }
      }, 400);
    },
    [checkUsername],
  );

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed) {
      setFeedback({ type: "error", message: t("workspace.profile.nameRequired") });
      return;
    }
    if ([...trimmed].length > 100) {
      setFeedback({ type: "error", message: t("workspace.profile.nameTooLong") });
      return;
    }
    setSaving(true);
    setFeedback(null);
    try {
      await updateProfile(trimmed, username.trim() || undefined);
      setFeedback({ type: "success", message: t("workspace.profile.saved") });
    } catch (err) {
      setFeedback({ type: "error", message: apiErrorMessage(err, t("workspace.profile.saveFailed")) });
    } finally {
      setSaving(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("workspace.tabs.profile")}</CardTitle>
        <CardDescription>{t("workspace.profile.description")}</CardDescription>
      </CardHeader>
      <CardContent>
        <form onSubmit={handleSave} className="space-y-4">
          <div className="space-y-1.5">
            <label htmlFor="profile-name" className="text-sm font-medium">
              {t("workspace.profile.displayName")} <span className="text-destructive">*</span>
            </label>
            <Input
              id="profile-name"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={t("workspace.profile.namePlaceholder")}
              maxLength={100}
            />
            <p className="text-xs text-muted-foreground">
              {t("workspace.profile.currentEmail", { email: user?.email })}
            </p>
          </div>
          <div className="space-y-1.5">
            <label htmlFor="profile-username" className="text-sm font-medium">
              {t("workspace.profile.username")}
            </label>
            <Input
              id="profile-username"
              value={username}
              onChange={(e) => handleUsernameChange(e.target.value.toLowerCase())}
              placeholder={t("workspace.profile.usernamePlaceholder")}
              maxLength={40}
              className={
                status === "taken" || status === "invalid"
                  ? "border-destructive"
                  : status === "available"
                    ? "border-tone-success-500"
                    : ""
              }
            />
            {status === "checking" && (
              <p className="text-xs text-muted-foreground">{t("workspace.profile.checking")}</p>
            )}
            {status === "available" && (
              <p className="text-xs text-tone-success-600">{t("workspace.profile.usernameAvailable")}</p>
            )}
            {status === "taken" && (
              <p className="text-xs text-destructive">{t("workspace.profile.usernameTaken")}</p>
            )}
            {status === "invalid" && (
              <p className="text-xs text-destructive">{t("workspace.profile.usernameInvalid")}</p>
            )}
          </div>
          {feedback && (
            <p
              role={feedback.type === "error" ? "alert" : "status"}
              className={cn(
                "flex items-center gap-1 text-sm",
                feedback.type === "success" ? "text-tone-success-600" : "text-destructive",
              )}
            >
              {feedback.type === "success" ? (
                <Check className="h-3.5 w-3.5 shrink-0" />
              ) : (
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
              )}
              {feedback.message}
            </p>
          )}
          <Button type="submit" size="sm" disabled={saving}>
            <Save className="h-3.5 w-3.5" />
            {saving ? t("workspace.assignment.saving") : t("workspace.profile.save")}
          </Button>
        </form>
      </CardContent>
    </Card>
  );
}

function AppearanceCard() {
  const { t } = useTranslation("settings");
  const chosen = useModeStore((s) => s.chosen);
  const forced = useModeStore((s) => s.forced);
  const density = useModeStore((s) => s.density ?? readDensity());

  const densities: { value: Density; label: string }[] = [
    { value: "comfortable", label: t("profilePage.appearance.comfortable") },
    { value: "compact", label: t("profilePage.appearance.compact") },
  ];

  const options: { mode: ColorMode; label: string }[] = [
    { mode: "light", label: t("profilePage.appearance.light") },
    { mode: "dark", label: t("profilePage.appearance.dark") },
    { mode: "system", label: t("profilePage.appearance.system") },
  ];

  return (
    <Card>
      <CardHeader>
        <CardTitle id="appearance-title">{t("profilePage.appearance.title")}</CardTitle>
        <CardDescription>{t("profilePage.appearance.description")}</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <div role="radiogroup" aria-labelledby="appearance-title" className="flex flex-wrap gap-2">
          {options.map(({ mode, label }) => (
            <Button
              key={mode}
              type="button"
              role="radio"
              aria-checked={chosen === mode}
              variant={chosen === mode ? "default" : "outline"}
              size="sm"
              onClick={() => chooseMode(mode)}
            >
              {label}
            </Button>
          ))}
        </div>
        <div className="space-y-1.5">
          <p id="density-title" className="text-sm font-medium">{t("profilePage.appearance.densityTitle")}</p>
          <div role="radiogroup" aria-labelledby="density-title" className="flex flex-wrap gap-2">
            {densities.map(({ value, label }) => (
              <Button
                key={value}
                type="button"
                role="radio"
                aria-checked={density === value}
                variant={density === value ? "default" : "outline"}
                size="sm"
                onClick={() => chooseDensity(value)}
              >
                {label}
              </Button>
            ))}
          </div>
        </div>
        {forced && (
          <p role="status" className="text-sm text-muted-foreground">
            {t(forced === "dark" ? "profilePage.appearance.forcedDark" : "profilePage.appearance.forcedLight")}
          </p>
        )}
      </CardContent>
    </Card>
  );
}

function NotificationsCard() {
  const { t } = useTranslation("settings");
  const { wsSlug } = useParams();
  // Outside a workspace route there is no settings page to link to.
  if (!wsSlug) return null;
  return (
    <Card>
      <CardContent className="p-0">
        <Link
          to={`/w/${wsSlug}/notifications`}
          className="flex items-center gap-3 rounded-lg p-4 transition-colors hover:bg-accent/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <Bell className="h-5 w-5 shrink-0 text-primary" aria-hidden="true" />
          <span className="min-w-0 flex-1">
            <span className="block font-medium">{t("profilePage.notifications.title")}</span>
            <span className="block text-sm text-muted-foreground">{t("profilePage.notifications.description")}</span>
          </span>
          <ChevronRight className="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        </Link>
      </CardContent>
    </Card>
  );
}

function LanguageCard() {
  const { t } = useTranslation("settings");
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("profilePage.language.title")}</CardTitle>
      </CardHeader>
      <CardContent>
        <LanguageSelect />
      </CardContent>
    </Card>
  );
}

// Placeholder: the list (agents the user created or supervises) is a separate
// card, since the API does not return it yet.
function MyAgentsCard() {
  const { t } = useTranslation("settings");
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("profilePage.myAgents.title")}</CardTitle>
        <CardDescription>{t("profilePage.myAgents.description")}</CardDescription>
      </CardHeader>
      <CardContent className="flex items-center gap-3 text-sm text-muted-foreground">
        {t("profilePage.myAgents.placeholder")}
      </CardContent>
    </Card>
  );
}

function ProfilePortalCard() {
  const { t, i18n } = useTranslation("settings");
  const { profilePortal } = useRuntimeConfig();
  const [failedIcon, setFailedIcon] = useState<string | null>(null);

  if (!profilePortal?.url) return null;

  const title = resolveLocalizedLabel(profilePortal.title, i18n.language) ?? t("profilePage.portal.defaultTitle");
  const description = resolveLocalizedLabel(profilePortal.description, i18n.language);
  const ctaLabel = resolveLocalizedLabel(profilePortal.ctaLabel, i18n.language) ?? t("profilePage.portal.defaultCta");
  const iconUrl = profilePortal.iconUrl && failedIcon !== profilePortal.iconUrl ? profilePortal.iconUrl : null;

  return (
    <Card data-testid="profile-portal-card">
      <CardContent className="flex flex-col gap-4 p-6 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex min-w-0 items-start gap-3">
          {iconUrl && (
            <div className="flex h-10 w-10 shrink-0 items-center justify-center overflow-hidden rounded-lg border border-border bg-muted/40">
              <img
                src={iconUrl}
                alt=""
                aria-hidden="true"
                className="h-full w-full object-contain"
                onError={() => setFailedIcon(iconUrl)}
              />
            </div>
          )}
          <div className="min-w-0 space-y-1">
            <CardTitle className="text-base">{title}</CardTitle>
            {description && <CardDescription>{description}</CardDescription>}
          </div>
        </div>
        <a
          href={profilePortal.url}
          target="_blank"
          rel="noopener noreferrer"
          data-testid="profile-portal-cta"
          className="inline-flex h-8 w-full shrink-0 items-center justify-center gap-2 rounded-lg border border-border bg-background px-3 text-xs font-medium transition-colors hover:bg-accent hover:text-accent-foreground sm:w-auto"
        >
          {ctaLabel}
          <ExternalLink className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
        </a>
      </CardContent>
    </Card>
  );
}

/** Personal screen of the signed-in user, opened from the user menu. */
export function ProfilePage() {
  const { t } = useTranslation("settings");
  const { hash } = useLocation();
  // Deep link to a section (/me#app-access): the router does not scroll to it.
  useEffect(() => {
    if (hash) document.getElementById(hash.slice(1))?.scrollIntoView();
  }, [hash]);
  return (
    <div className="mx-auto w-full max-w-3xl space-y-6 p-4 sm:p-6">
      <div className="space-y-1">
        <h1 className="text-xl font-semibold">{t("profilePage.title")}</h1>
        <p className="text-sm text-muted-foreground">{t("profilePage.description")}</p>
      </div>
      <AccountCard />
      <ProfilePortalCard />
      <NotificationsCard />
      <AppearanceCard />
      <LanguageCard />
      <MyAgentsCard />
      <ApiTokensSection />
      <AppAccessSection />
    </div>
  );
}
