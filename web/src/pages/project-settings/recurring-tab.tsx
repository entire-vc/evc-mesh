import { useState } from "react";
import * as i18nFmt from "@/i18n/format";
import {
  Bot,
  History,
  Link as LinkIcon,
  Pause,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  Trash2,
  Users,
  Zap,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import { useRecurringStore } from "@/stores/recurring";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CreateRecurringDialog } from "@/components/create-recurring-dialog";
import { RecurringHistoryPanel } from "@/components/recurring-history-panel";
import { EntityAnchor } from "@/components/entity-anchor";
import { scheduleHref } from "@/lib/entity-deep-links";
import { cn } from "@/lib/cn";
import type { RecurringSchedule } from "@/types";

export interface ProjectRecurringTabProps {
  projectId: string;
  wsSlug?: string;
  projectSlug?: string;
  focusScheduleId: string | null;
}

export function ProjectRecurringTab({
  projectId,
  wsSlug,
  projectSlug,
  focusScheduleId,
}: ProjectRecurringTabProps) {
  const { t } = useTranslation("settings");
  const {
    schedules: recurringSchedules,
    fetchSchedules: fetchRecurringSchedules,
    updateSchedule: updateRecurringSchedule,
    deleteSchedule: deleteRecurringSchedule,
    triggerNow: triggerRecurringNow,
    schedulesLoading,
    schedulesError,
    schedulesProjectId,
  } = useRecurringStore();

  const [recurringDialogOpen, setRecurringDialogOpen] = useState(false);
  const [editingSchedule, setEditingSchedule] =
    useState<RecurringSchedule | null>(null);
  const [historySchedule, setHistorySchedule] =
    useState<RecurringSchedule | null>(null);
  const [recurringActionLoading, setRecurringActionLoading] = useState<
    string | null
  >(null);

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div className="space-y-1.5">
              <CardTitle>{t("project.recurring.title")}</CardTitle>
              <CardDescription>{t("project.recurring.desc")}</CardDescription>
            </div>
            <Button
              size="sm"
              onClick={() => {
                setEditingSchedule(null);
                setRecurringDialogOpen(true);
              }}
            >
              <Plus className="h-4 w-4" />
              {t("project.recurring.newSchedule")}
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {schedulesLoading || schedulesProjectId !== projectId ? (
            <div role="status" className="py-8 text-sm text-muted-foreground">
              {t("project.recurring.loading")}
            </div>
          ) : schedulesError ? (
            <div role="alert" className="py-4 text-sm">
              {t("project.recurring.loadFailed")}
              <Button
                variant="ghost"
                onClick={() =>
                  void fetchRecurringSchedules(projectId, focusScheduleId)
                }
              >
                {t("project.recurring.retry")}
              </Button>
            </div>
          ) : (
            <>
              {focusScheduleId &&
                !recurringSchedules.some(
                  (schedule) => schedule.id === focusScheduleId,
                ) && (
                  <p role="alert" className="mb-4 text-sm text-muted-foreground">
                    {t("project.recurring.notFound")}
                  </p>
                )}
              {recurringSchedules.length === 0 ? (
                <div className="py-10 text-center">
                  <RefreshCw className="mx-auto mb-3 h-8 w-8 text-muted-foreground opacity-50" />
                  <p className="text-sm text-muted-foreground">
                    {t("project.recurring.empty")}
                  </p>
                  <Button
                    size="sm"
                    variant="outline"
                    className="mt-4"
                    onClick={() => {
                      setEditingSchedule(null);
                      setRecurringDialogOpen(true);
                    }}
                  >
                    <Plus className="h-4 w-4" />
                    {t("project.recurring.newSchedule")}
                  </Button>
                </div>
              ) : (
                <div className="divide-y divide-border">
                  {recurringSchedules.map((schedule) => (
                    <EntityAnchor
                      key={schedule.id}
                      id={schedule.id}
                      kind="schedule"
                      focused={focusScheduleId === schedule.id}
                      className="py-4 first:pt-0 last:pb-0"
                    >
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex items-start gap-2 min-w-0">
                          <RefreshCw
                            className={cn(
                              "mt-0.5 h-4 w-4 shrink-0",
                              schedule.is_active
                                ? "text-primary"
                                : "text-muted-foreground",
                            )}
                          />
                          <div className="min-w-0">
                            <div className="flex items-center gap-2 flex-wrap">
                              <span className="text-sm font-medium truncate">
                                {schedule.title_template}
                              </span>
                              <Badge
                                variant={
                                  schedule.is_active ? "default" : "secondary"
                                }
                                className="text-[10px] shrink-0"
                              >
                                {schedule.is_active
                                  ? t("project.recurring.active")
                                  : t("project.recurring.paused")}
                              </Badge>
                              <Badge
                                variant="outline"
                                className="text-[10px] capitalize shrink-0"
                              >
                                {schedule.frequency === "custom"
                                  ? t("project.recurring.customFreq", {
                                      cron: schedule.cron_expr,
                                    })
                                  : t(
                                      `project.recurring.frequency.${schedule.frequency}`,
                                      { defaultValue: schedule.frequency },
                                    )}
                              </Badge>
                            </div>
                            <div className="mt-1 flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
                              {schedule.assignee_type !== "unassigned" &&
                                schedule.assignee_id && (
                                  <span className="flex items-center gap-1">
                                    {schedule.assignee_type === "agent" ? (
                                      <Bot className="h-3 w-3" />
                                    ) : (
                                      <Users className="h-3 w-3" />
                                    )}
                                    {schedule.assignee_id.slice(0, 8)}...
                                  </span>
                                )}
                              <span className="capitalize">
                                {t("project.recurring.priority", {
                                  priority: t(
                                    `project.priorityLc.${schedule.priority}`,
                                    { defaultValue: schedule.priority },
                                  ),
                                })}
                              </span>
                              <span>
                                {t("project.recurring.instances", {
                                  count: schedule.instance_count,
                                })}
                              </span>
                              {schedule.next_run_at && schedule.is_active && (
                                <span>
                                  {t("project.recurring.next")}{" "}
                                  {i18nFmt.formatDate(schedule.next_run_at, {
                                    dateStyle: "short",
                                    timeStyle: "short",
                                  })}
                                </span>
                              )}
                            </div>
                          </div>
                        </div>

                        <div className="flex shrink-0 items-center gap-1">
                          <a
                            href={scheduleHref(
                              wsSlug ?? "",
                              projectSlug ?? "",
                              schedule.id,
                            )}
                            title={t("project.recurring.link")}
                            aria-label={t("project.recurring.link")}
                            className="inline-flex h-8 w-8 items-center justify-center rounded-md text-muted-foreground hover:bg-muted"
                          >
                            <LinkIcon className="h-4 w-4" />
                          </a>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8 text-muted-foreground"
                            title={t("project.recurring.history")}
                            onClick={() => setHistorySchedule(schedule)}
                          >
                            <History className="h-4 w-4" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8 text-muted-foreground"
                            title={t("project.recurring.edit")}
                            onClick={() => {
                              setEditingSchedule(schedule);
                              setRecurringDialogOpen(true);
                            }}
                          >
                            <Pencil className="h-4 w-4" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8 text-muted-foreground"
                            title={
                              schedule.is_active
                                ? t("project.recurring.pause")
                                : t("project.recurring.resume")
                            }
                            disabled={
                              recurringActionLoading === `toggle-${schedule.id}`
                            }
                            onClick={async () => {
                              setRecurringActionLoading(`toggle-${schedule.id}`);
                              try {
                                await updateRecurringSchedule(schedule.id, {
                                  is_active: !schedule.is_active,
                                });
                              } finally {
                                setRecurringActionLoading(null);
                              }
                            }}
                          >
                            {schedule.is_active ? (
                              <Pause className="h-4 w-4" />
                            ) : (
                              <Play className="h-4 w-4" />
                            )}
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8 text-muted-foreground"
                            title={t("project.recurring.trigger")}
                            disabled={
                              recurringActionLoading === `trigger-${schedule.id}`
                            }
                            onClick={async () => {
                              setRecurringActionLoading(
                                `trigger-${schedule.id}`,
                              );
                              try {
                                await triggerRecurringNow(schedule.id);
                              } finally {
                                setRecurringActionLoading(null);
                              }
                            }}
                          >
                            <Zap className="h-4 w-4" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="h-8 w-8 text-muted-foreground hover:text-destructive"
                            title={t("project.recurring.delete")}
                            disabled={
                              recurringActionLoading === `delete-${schedule.id}`
                            }
                            onClick={async () => {
                              if (
                                !confirm(
                                  t("project.recurring.deleteConfirm", {
                                    title: schedule.title_template,
                                  }),
                                )
                              ) {
                                return;
                              }
                              setRecurringActionLoading(`delete-${schedule.id}`);
                              try {
                                await deleteRecurringSchedule(schedule.id);
                              } finally {
                                setRecurringActionLoading(null);
                              }
                            }}
                          >
                            <Trash2 className="h-4 w-4" />
                          </Button>
                        </div>
                      </div>
                    </EntityAnchor>
                  ))}
                </div>
              )}
            </>
          )}
        </CardContent>
      </Card>

      <CreateRecurringDialog
        open={recurringDialogOpen}
        onOpenChange={setRecurringDialogOpen}
        projectId={projectId}
        editSchedule={editingSchedule ?? undefined}
      />

      {historySchedule && (
        <RecurringHistoryPanel
          open={Boolean(historySchedule)}
          onOpenChange={(open) => {
            if (!open) setHistorySchedule(null);
          }}
          schedule={historySchedule}
        />
      )}
    </>
  );
}
