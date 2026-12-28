package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/builtin"
	"github.com/entire-vc/evc-mesh/internal/extensions/secretstore"
	"github.com/entire-vc/evc-mesh/internal/handler"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/encryption"
	"github.com/entire-vc/evc-mesh/pkg/metrics"
)

type dbPoolOpener func(dsn string, tracingEnabled bool) (*sqlx.DB, error)

// openDualDBPools opens the primary system pool (cfg.Database.DSN()) and,
// when cfg.Database.AppDSN() is non-empty, opens a separate tenant app-role
// pool. When AppDSN is empty, tenantDB shares systemDB so single-role/OSS
// deployments behave identically. Cleanup hooks are registered via registerExit
// in order so tenantDB closes before systemDB (LIFO).
func openDualDBPools(cfg *config.Config, open dbPoolOpener, registerExit func(func())) (systemDB, tenantDB *sqlx.DB, err error) {
	if open == nil {
		open = postgres.NewDBWithTracing
	}
	systemDB, err = open(cfg.Database.DSN(), cfg.OTel.Enabled())
	if err != nil {
		return nil, nil, fmt.Errorf("connect system db: %w", err)
	}

	tenantDB = systemDB
	if appDSN := cfg.Database.AppDSN(); appDSN != "" {
		var appErr error
		tenantDB, appErr = open(appDSN, cfg.OTel.Enabled())
		if appErr != nil {
			_ = systemDB.Close()
			return nil, nil, fmt.Errorf("connect tenant db: %w", appErr)
		}
	}

	if registerExit != nil {
		registerExit(func() { _ = systemDB.Close() })
		if tenantDB != systemDB {
			registerExit(func() { _ = tenantDB.Close() })
		}
	}
	return systemDB, tenantDB, nil
}

type tenantPoolRole struct {
	Role      string `db:"current_user"`
	Super     bool   `db:"rolsuper"`
	BypassRLS bool   `db:"rolbypassrls"`
}

// verifyTenantPoolRole verifies tenantDB connectivity and inspects the
// PostgreSQL role privileges via pg_roles so an accidentally privileged
// (superuser / BYPASSRLS) tenant DSN is surfaced loudly at startup.
func verifyTenantPoolRole(ctx context.Context, systemDB, tenantDB *sqlx.DB) error {
	if tenantDB == nil || tenantDB == systemDB {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := tenantDB.PingContext(ctx); err != nil {
		return fmt.Errorf("ping tenant db: %w", err)
	}
	const q = `SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`
	var row tenantPoolRole
	if err := tenantDB.GetContext(ctx, &row, q); err != nil {
		return fmt.Errorf("query tenant db role: %w", err)
	}
	slog.Info("PostgreSQL tenant pool role verified",
		"role", row.Role,
		"super", row.Super,
		"bypass_rls", row.BypassRLS,
	)
	if row.Super || row.BypassRLS {
		slog.Warn("PostgreSQL tenant pool role bypasses RLS; expected NOSUPERUSER NOBYPASSRLS",
			"role", row.Role,
			"super", row.Super,
			"bypass_rls", row.BypassRLS,
		)
	}
	return nil
}

// wireStorage loads the configuration, opens PostgreSQL, runs the migrations,
// creates the repositories and the extension registry.
func wireStorage(deps *apiDeps) {
	// 1. Load configuration from environment.
	cfg := deps.cfg
	if cfg == nil {
		cfg = config.Load()
	}
	if err := cfg.Validate(); err != nil {
		slog.Error("Refusing to start", "error", err)
		os.Exit(1)
	}

	// Say out loud, once, whether integration credentials are actually being
	// encrypted at rest. Previously the only signal was a log line emitted
	// lazily on the first Encrypt/Decrypt call — on a quiet instance that can
	// be days after boot, buried in request logs, and it read identically
	// whether the key was missing or merely mistyped. Publishing it as a gauge
	// makes "the control is off" alertable instead of something discovered by
	// reading rows. Checked before anything is opened: it needs no
	// dependencies, and a deployment that demanded encryption should not get
	// as far as a half-initialised process.
	if err := encryption.Validate(); err != nil {
		slog.Error("Refusing to start", "error", err)
		os.Exit(1)
	}
	encState, encRequired := encryption.Status()
	metrics.SetIntegrationEncryptionState(encState.String(), encRequired)

	// 2. Connect to PostgreSQL (systemDB + optional non-owner tenantDB).
	db, tenantDB, err := openDualDBPools(cfg, postgres.NewDBWithTracing, deps.atExit)
	if err != nil {
		slog.Error("Failed to connect to database", "error", err)
		os.Exit(1)
	}
	slog.Info("Connected to PostgreSQL")
	if tenantDB != db {
		slog.Info("Connected to PostgreSQL tenant pool")
		verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
		verifyErr := verifyTenantPoolRole(verifyCtx, db, tenantDB)
		verifyCancel()
		if verifyErr != nil {
			_ = tenantDB.Close()
			_ = db.Close()
			slog.Error("Failed to verify PostgreSQL tenant pool role", "error", verifyErr)
			os.Exit(1) //nolint:gocritic // startup: fail fast if dedicated tenant pool cannot verify its role
		}
	}

	// 3. Run database migrations on systemDB.
	// WithAllowMissing lets the binary survive out-of-order migrations (e.g. a
	// hotfix branch with an older timestamp that lands after a newer one was
	// already applied on prod).  The CI gate in migration-check.yml still
	// enforces monotonic numbering at merge time — this is the prod-side safety net.
	if migErr := goose.Up(db.DB, "migrations", goose.WithAllowMissing()); migErr != nil {
		if tenantDB != db {
			_ = tenantDB.Close()
		}
		_ = db.Close()
		slog.Error("Failed to run migrations", "error", migErr)
		os.Exit(1)
	}
	slog.Info("Database migrations applied")

	// Register task distribution gauge collector (emits mesh_tasks on each scrape).
	prometheus.MustRegister(metrics.NewTaskDistributionCollector(db.DB))

	deps.cfg = cfg
	deps.db = db
	deps.tenantDB = tenantDB

	// 4. Create all repository instances.
	workspaceRepo := postgres.NewWorkspaceRepo(db)
	projectRepo := postgres.NewProjectRepo(db).WithTenantDB(deps.TenantDB())
	taskRepo := postgres.NewTaskRepo(db).WithTenantDB(deps.TenantDB())
	// HUMAN_GATE_DEFAULT_TIMEOUT_H (policy decision 2026-09-06: 24h
	// default) — wired here rather than a NewTaskRepo parameter to avoid touching
	// its 60+ existing call sites for one optional knob.
	taskRepo.SetDefaultGateTimeoutHours(cfg.HumanGate.DefaultTimeoutHours)
	taskRepo.SetBacklogPromotionConfig(cfg.BacklogPromotion)
	taskStatusRepo := postgres.NewTaskStatusRepo(db).WithTenantDB(deps.TenantDB())
	taskDependencyRepo := postgres.NewTaskDependencyRepo(db)
	commentRepo := postgres.NewCommentRepo(db)
	closedFollowUpRootRepo := postgres.NewClosedFollowUpRootRepo(db)
	closedFollowUpPendingRepo := postgres.NewClosedFollowUpPendingRepo(db)
	humanGateDecisionRepo := postgres.NewHumanGateDecisionRepo(db)
	taskExternalRefRepo := postgres.NewTaskExternalRefRepo(db)
	artifactRepo := postgres.NewArtifactRepo(db)
	documentRepo := postgres.NewDocumentRepo(db).WithTenantDB(deps.TenantDB())
	documentAttachmentRepo := postgres.NewDocumentAttachmentRepo(db)
	documentCommentRepo := postgres.NewDocumentCommentRepo(db)
	documentWatchRepo := postgres.NewDocumentWatchRepo(db)
	agentRepo := postgres.NewAgentRepo(db).WithTenantDB(deps.TenantDB())
	eventBusRepo := postgres.NewEventBusMessageRepo(db)
	activityLogRepo := postgres.NewActivityLogRepo(db)
	userRepo := postgres.NewUserRepo(db)
	userIdentityRepo := postgres.NewUserIdentityRepo(db)
	refreshTokenRepo := postgres.NewRefreshTokenRepo(db)
	workspaceMemberRepo := postgres.NewWorkspaceMemberRepo(db)
	projectMemberRepo := postgres.NewProjectMemberRepo(db).WithTenantDB(deps.TenantDB())
	webhookRepo := postgres.NewWebhookRepo(db)
	savedViewRepo := postgres.NewSavedViewRepo(db)
	vcsLinkRepo := postgres.NewVCSLinkRepo(db)
	integrationRepo := postgres.NewIntegrationRepo(db)

	// Extension registry. Builtin providers (internal/extensions/builtin)
	// register here; providers not yet moved keep the old per-provider path.
	extensionRegistry := extensions.NewRegistry()
	// Instance-level extension settings: MESH_* env is copied into the table
	// once (source=env, idempotent); for one release env stays a fallback
	// (DBInstanceStore warns when it is used).
	instanceSettingRepo := postgres.NewInstanceExtensionSettingRepo(db).
		WithInstanceAdminWorkspaceID(cfg.InstanceAdminWorkspaceID)

	// Secret store. Keep is reachable only when MESH_KEEP_URL/ORG_ID/WORKSPACE_ID/EVENTS_SECRET
	// are set; without it a keep: reference is answered as degraded, never as
	// an empty value. New values go to the provider named by the keep
	// extension's secret_provider instance setting (default builtin); keep
	// selected without a client fails the save instead of falling back.
	var keepErr error
	deps.secretRouter, keepErr = secretstore.NewKeepRouterFromEnv(os.Getenv)
	if keepErr != nil {
		slog.Error("[secrets] keep router init failed", "error", keepErr)
		os.Exit(1) //nolint:gocritic // startup: a half-set Keep config must not start silently on builtin
	}
	if deps.secretRouter != nil {
		slog.Info("[secrets] Keep secret store enabled for keep: references")
	} else {
		deps.secretRouter = &secretstore.Router{Builtin: secretstore.Builtin{}}
	}
	deps.secretRouter.Selected = (&secretstore.ProviderSetting{Read: instanceSettingRepo.SecretProvider, TTL: 30 * time.Second}).Selected
	secretstore.SetDefault(deps.secretRouter)
	extensionEnvSources := extensions.BuiltinEnvSources()
	if bootErr := extensions.BootstrapInstanceSettings(context.Background(), instanceSettingRepo, cfg, extensionEnvSources); bootErr != nil {
		slog.Warn("[extensions] instance settings bootstrap failed (env fallback stays in force)", "error", bootErr)
	}
	// Builtin providers resolve instance-level settings through this store
	// (table first, env fallback with a warning).
	extensionInstanceStore := &extensions.DBInstanceStore{
		Repo: instanceSettingRepo, Cfg: cfg, Sources: extensionEnvSources, GetStored: instanceSettingRepo.GetStored,
	}
	// The instance allow-list governs every resolution, not only connecting.
	extensionPolicyRepo := postgres.NewInstanceExtensionPolicyRepo(db)
	deps.extensionDeps = extensions.Deps{
		Conns: extensions.IntegrationConnections{Repo: integrationRepo},
		Inst:  extensionInstanceStore,
		Allow: extensionPolicyRepo,
	}
	extensionProviders := builtin.Providers(deps.extensionDeps)
	for _, p := range extensionProviders {
		if regErr := extensionRegistry.Register(p); regErr != nil {
			slog.Error("[extensions] register builtin failed", "extension", p.Manifest().ID, "error", regErr)
			os.Exit(1) //nolint:gocritic // startup: fail fast on a duplicate builtin provider
		}
	}
	// Sync only after registration: SyncBuiltin walks the registry, so run before
	// Register it wrote nothing and GET /extensions answered an empty list.
	if syncErr := extensionRegistry.SyncBuiltin(context.Background(), postgres.NewInstalledExtensionRepo(db)); syncErr != nil {
		slog.Warn("[extensions] sync builtin extensions failed (registry stays usable)", "error", syncErr)
	}
	if cfg.ExtensionRetention.PurgeEnabled && (cfg.ExtensionRetention.Interval <= 0 || cfg.ExtensionRetention.Retention <= 0) {
		slog.Warn("[extensions] retention purge NOT started: interval and retention must be positive", "interval", cfg.ExtensionRetention.Interval, "retention", cfg.ExtensionRetention.Retention)
	} else if cfg.ExtensionRetention.PurgeEnabled {
		purgeCtx, purgeCancel := context.WithCancel(context.Background())
		deps.atExit(purgeCancel)
		go func() {
			ticker := time.NewTicker(cfg.ExtensionRetention.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					res, purgeErr := postgres.PurgeExpiredExtensionData(purgeCtx, db, time.Now(), cfg.ExtensionRetention.Retention)
					if purgeErr != nil {
						slog.Error("[extensions] retention purge failed", "error", purgeErr)
					}
					for _, r := range res {
						slog.Info("[extensions] purged data of removed extension", "extension", r.ExtensionID, "tables", len(r.Tables))
					}
				case <-purgeCtx.Done():
					return
				}
			}
		}()
	}
	extensionInstanceSettingsHandler := handler.NewExtensionInstanceSettingsHandler(instanceSettingRepo, instanceSettingRepo, extensionRegistry, extensionEnvSources).WithJournal(extensionPolicyRepo)
	extensionInstanceAdminHandler := handler.NewExtensionInstanceAdminHandler(extensionPolicyRepo, instanceSettingRepo, postgres.NewInstalledExtensionRepo(db), instanceSettingRepo).WithUsage(postgres.NewInstalledExtensionRepo(db))
	runtimeRepo := postgres.NewRuntimeRepo(db).WithAllowList(extensionPolicyRepo).
		WithStrictWorkspaceIsolation(cfg.Runtime.StrictWorkspaceIsolation).
		WithGoogleStageReporters(cfg.Runtime.GoogleStageNativeGrantID, cfg.Runtime.GoogleStageSpendGrantID).
		WithOpsPrechangeCompletionWriter(cfg.Runtime.OpsPrechangeCompletionWriterGrantID)
	projectUpdateRepo := postgres.NewProjectUpdateRepo(db)
	initiativeRepo := postgres.NewInitiativeRepo(db)
	ruleRepo := postgres.NewRuleRepo(db)
	wsRuleRepo := postgres.NewWorkspaceRuleRepo(db)
	projRuleRepo := postgres.NewProjectRuleRepo(db)
	ruleViolationLogRepo := postgres.NewRuleViolationLogRepo(db)
	recurringRepo := postgres.NewRecurringRepo(db)
	taskTemplateRepo := postgres.NewTaskTemplateRepo(db)
	notificationRepo := postgres.NewNotificationRepo(db)
	autoTransRuleRepo := postgres.NewAutoTransitionRuleRepo(db).WithTenantDB(deps.TenantDB())
	memoryRepo := postgres.NewMemoryRepo(db)
	schedulerStateRepo := postgres.NewSchedulerStateRepo(db)
	memoryEdgesRepo := postgres.NewMemoryEdgesRepo(db)
	memoryChunkRepo := postgres.NewMemoryChunkRepo(db)
	documentChunkRepo := postgres.NewDocumentChunkRepo(db)
	commentMentionRepo := postgres.NewCommentMentionRepo(db)
	commentDeliveryRepo := postgres.NewCommentDeliveryOutcomeRepo(db)
	documentCommentMentionRepo := postgres.NewDocumentCommentMentionRepo(db)

	deps.workspaceRepo = workspaceRepo
	deps.projectRepo = projectRepo
	deps.taskRepo = taskRepo
	deps.taskStatusRepo = taskStatusRepo
	deps.taskDependencyRepo = taskDependencyRepo
	deps.commentRepo = commentRepo
	deps.closedFollowUpRootRepo = closedFollowUpRootRepo
	deps.closedFollowUpPendingRepo = closedFollowUpPendingRepo
	deps.humanGateDecisionRepo = humanGateDecisionRepo
	deps.taskExternalRefRepo = taskExternalRefRepo
	deps.artifactRepo = artifactRepo
	deps.documentRepo = documentRepo
	deps.documentAttachmentRepo = documentAttachmentRepo
	deps.documentCommentRepo = documentCommentRepo
	deps.documentWatchRepo = documentWatchRepo
	deps.agentRepo = agentRepo
	deps.eventBusRepo = eventBusRepo
	deps.activityLogRepo = activityLogRepo
	deps.userRepo = userRepo
	deps.userIdentityRepo = userIdentityRepo
	deps.refreshTokenRepo = refreshTokenRepo
	deps.workspaceMemberRepo = workspaceMemberRepo
	deps.projectMemberRepo = projectMemberRepo
	deps.webhookRepo = webhookRepo
	deps.savedViewRepo = savedViewRepo
	deps.vcsLinkRepo = vcsLinkRepo
	deps.integrationRepo = integrationRepo
	deps.extensionRegistry = extensionRegistry
	deps.instanceSettingRepo = instanceSettingRepo
	deps.extensionInstanceStore = extensionInstanceStore
	deps.extensionPolicyRepo = extensionPolicyRepo
	deps.extensionInstanceSettingsHandler = extensionInstanceSettingsHandler
	deps.extensionInstanceAdminHandler = extensionInstanceAdminHandler
	deps.runtimeRepo = runtimeRepo
	deps.projectUpdateRepo = projectUpdateRepo
	deps.initiativeRepo = initiativeRepo
	deps.ruleRepo = ruleRepo
	deps.wsRuleRepo = wsRuleRepo
	deps.projRuleRepo = projRuleRepo
	deps.ruleViolationLogRepo = ruleViolationLogRepo
	deps.recurringRepo = recurringRepo
	deps.taskTemplateRepo = taskTemplateRepo
	deps.notificationRepo = notificationRepo
	deps.autoTransRuleRepo = autoTransRuleRepo
	deps.memoryRepo = memoryRepo
	deps.schedulerStateRepo = schedulerStateRepo
	deps.memoryEdgesRepo = memoryEdgesRepo
	deps.memoryChunkRepo = memoryChunkRepo
	deps.documentChunkRepo = documentChunkRepo
	deps.commentMentionRepo = commentMentionRepo
	deps.commentDeliveryRepo = commentDeliveryRepo
	deps.documentCommentMentionRepo = documentCommentMentionRepo
}
