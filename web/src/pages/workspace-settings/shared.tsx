import * as i18nFmt from "@/i18n/format";
import { Crown, Shield } from "lucide-react";
import type { WorkspaceRole } from "@/types";

export const roleOptions: { value: WorkspaceRole; labelKey: string }[] = [
  { value: "admin", labelKey: "workspace.roles.admin" },
  { value: "member", labelKey: "workspace.roles.member" },
  { value: "viewer", labelKey: "workspace.roles.viewer" },
];

export function roleBadgeVariant(
  role: WorkspaceRole,
): "default" | "secondary" | "outline" {
  if (role === "owner") return "default";
  if (role === "admin") return "secondary";
  return "outline";
}

export function RoleIcon({ role }: { role: WorkspaceRole }) {
  if (role === "owner") {
    return <Crown className="h-3.5 w-3.5 text-tone-warning-500" />;
  }
  if (role === "admin") {
    return <Shield className="h-3.5 w-3.5 text-tone-info-500" />;
  }
  return null;
}

export function formatWorkspaceDate(iso: string): string {
  try {
    return i18nFmt.formatDate(iso, {
      year: "numeric",
      month: "short",
      day: "numeric",
    });
  } catch {
    return iso;
  }
}
