package app

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/inipew/goultroid/internal/config"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/idempotency"
	"github.com/inipew/goultroid/internal/jobs"
	jobsqlite "github.com/inipew/goultroid/internal/jobs/sqlite"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/platform/audit"
	"github.com/inipew/goultroid/internal/platform/filesystem"
	"github.com/inipew/goultroid/internal/platform/network"
	"github.com/inipew/goultroid/internal/platform/process"
	"github.com/inipew/goultroid/internal/platform/secret"
	platformStorage "github.com/inipew/goultroid/internal/platform/storage"
	"github.com/inipew/goultroid/internal/plugin"
	"github.com/inipew/goultroid/internal/resource"
	"github.com/inipew/goultroid/internal/runtime"
	"github.com/inipew/goultroid/internal/services/inline"
	"github.com/inipew/goultroid/internal/services/localization"
	"github.com/inipew/goultroid/internal/services/ratelimit"
	"github.com/inipew/goultroid/internal/taskengine"
	"github.com/inipew/goultroid/plugins/sudo"
	"go.uber.org/zap"
)

func buildCore(cfg *config.Config, logger *zap.Logger) (*coreDependencies, error) {
	opLogger := zaplog.Wrap(logger)
	dbPath := cfg.DatabasePath
	if dbPath == "" {
		dbPath = "data/goultroid.db"
	}
	db, err := database.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	db.SetMetrics(database.NewInMemoryDBMetrics())

	perms := core.NewPermissions(cfg.OwnerID, cfg.SudoUsers)
	sudoCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	sudoRepo := sudo.NewSQLiteRepository(db)
	dbSudos, err := sudoRepo.GetSudoUsers(sudoCtx)
	cancel()
	if err != nil {
		opLogger.Warn("failed to load sudo users from db", logging.Error(err))
	} else {
		for _, u := range dbSudos {
			perms.AddSudo(u.UserID)
		}
		logger.Info("loaded dynamic sudo users", zap.Int("count", len(dbSudos)))
	}

	router := core.NewRouter(cfg.Prefix)
	eventBus := core.NewEventBus()
	metrics := core.NewDefaultMetricsTracker()
	localizer := localization.New(localization.DefaultLocale)

	cmdLimiter := ratelimit.New(ratelimit.Policy{Limit: 60, Window: time.Minute, Burst: 30}, 5*time.Minute)
	interLimiter := ratelimit.New(ratelimit.Policy{Limit: 30, Window: time.Minute, Burst: 10}, 5*time.Minute)

	// Inline handlers are registered transactionally from FeatureSpec providers
	// by plugin.Manager. The engine owns execution/caching only; it is no longer
	// a second application-level feature registry.
	inlineRegistry := inline.NewRegistry()
	inlineEngine := inline.NewEngine(inlineRegistry, zaplog.Wrap(logger))
	inlineEngine.SetMetrics(metrics)
	inlineEngine.SetLimiter(interLimiter)
	inlineEngine.SetTimeout(4 * time.Second)
	inlineEngine.SetPermissions(perms)

	taskCfg := cfg.TaskEngine
	taskCfg.Logger = zaplog.Wrap(logger).Named("taskengine")
	taskEngine := taskengine.NewEngine(taskCfg)
	durabilityConcurrency := cfg.TaskEngineDurabilityConcurrency
	if durabilityConcurrency == 0 {
		durabilityConcurrency = 4
	}
	if err := taskEngine.SetDurabilityConcurrency(durabilityConcurrency); err != nil {
		cleanupCore(&coreDependencies{db: db, eventBus: eventBus, cmdLimiter: cmdLimiter, interLimiter: interLimiter}, logger)
		return nil, fmt.Errorf("configure taskengine durability concurrency: %w", err)
	}
	cleanupExecutor := runtime.NewCallbackExecutor(runtime.DefaultLifecycleCallbackConcurrency)
	resourceManager := resource.NewManager()
	resourceManager.SetCleanupExecutor(cleanupExecutor)
	idempRepo := idempotency.NewSQLiteRepository(db.DB)
	if err := idempRepo.InitSchema(context.Background()); err != nil {
		cleanupCore(&coreDependencies{db: db, eventBus: eventBus, cmdLimiter: cmdLimiter, interLimiter: interLimiter}, logger)
		return nil, fmt.Errorf("initialize idempotency repository: %w", err)
	}
	idempManager := idempotency.NewManager(1*time.Minute, idempRepo)

	if err := jobsqlite.InitSchema(context.Background(), db.DB); err != nil {
		cleanupCore(&coreDependencies{db: db, eventBus: eventBus, cmdLimiter: cmdLimiter, interLimiter: interLimiter}, logger)
		return nil, fmt.Errorf("initialize job schema: %w", err)
	}
	persistencePump := jobs.NewPersistencePump(2, 256)
	persistencePump.SetPanicReporter(safeCorePanicReporter{logger: zaplog.Wrap(logger).Named("persistence-pump")})
	// Durable commit transport (Phase C): the engine holds CommitPending
	// result credits until the pump acknowledges each attempt commit.
	taskEngine.SetCommitPump(persistencePump)
	jobStore := jobsqlite.NewResourceStore(db.DB)
	jobsManager := jobs.NewManagerWithPorts(taskEngine, jobsqlite.ResourcePorts(jobStore), persistencePump)
	jobsManager.SetLogger(zaplog.Wrap(logger).Named("jobs"))
	jobsManager.SetOutboxSink(func(ctx context.Context, event jobs.OutboxEvent) error {
		return eventBus.PublishDurable(ctx, &core.JobLifecycleEvent{
			MetaData: core.EventMeta{ID: event.ID}, At: event.CommittedAt,
			OccurrenceID: event.OccurrenceID, Kind: event.Kind,
			Payload: append([]byte(nil), event.Payload...),
		})
	})

	dataDir := "data"
	if cfg.DatabasePath != "" {
		dataDir = filepath.Dir(cfg.DatabasePath)
	}
	fsManager, err := filesystem.NewManager(dataDir, "", "", resourceManager)
	if err != nil {
		opLogger.Warn("failed to create filesystem manager, using fallback", logging.Error(err))
		fsManager, _ = filesystem.NewManager("data", "", "", resourceManager)
	}
	procManager := process.NewManager([]string{"ffmpeg", "ffprobe", "yt-dlp", "tesseract", "git", "sh", "bash"}, 10*1024*1024, resourceManager)
	netService := network.NewService(nil, resourceManager)
	auditService := audit.NewService(opLogger.Named("audit"), 1000)
	procManager.SetAuditor(auditService)
	secretManager := secret.NewManager(map[string]string{
		"APP_ID":    fmt.Sprintf("%d", cfg.AppID),
		"APP_HASH":  cfg.AppHash,
		"BOT_TOKEN": cfg.BotToken,
	})
	secretManager.SetAuditor(auditService)
	storageManager := platformStorage.NewManager(db.DB)
	if err := storageManager.InitSchema(context.Background()); err != nil {
		opLogger.Warn("failed to initialize plugin storage schema", logging.Error(err))
	}
	storageManager.SetAuditor(auditService)
	capGate := plugin.NewCapabilityGate()
	capGate.SetAuditor(auditService)
	capGate.SetFailClosed(true)
	capGate.AllowPrivileged("system", plugin.CapProcessExecute)
	capGate.AllowPrivileged("media", plugin.CapProcessExecute)
	capGate.AllowPrivileged("downloader", plugin.CapProcessExecute)
	capGate.AllowPrivileged("voice", plugin.CapProcessExecute)
	capGate.AllowPrivileged("sticker", plugin.CapProcessExecute)
	capGate.AllowPrivileged("addon", plugin.CapProcessExecute)
	capGate.AllowPrivileged("ocr", plugin.CapSecretRead)
	capGate.AllowPrivileged("myxl", plugin.CapSecretRead)

	return &coreDependencies{
		db:              db,
		perms:           perms,
		router:          router,
		eventBus:        eventBus,
		metrics:         metrics,
		localizer:       localizer,
		inlineEngine:    inlineEngine,
		cmdLimiter:      cmdLimiter,
		interLimiter:    interLimiter,
		jobsManager:     jobsManager,
		taskEngine:      taskEngine,
		persistencePump: persistencePump,
		resourceManager: resourceManager,
		cleanupExecutor: cleanupExecutor,
		idempManager:    idempManager,
		fsManager:       fsManager,
		procManager:     procManager,
		netService:      netService,
		secretManager:   secretManager,
		storageManager:  storageManager,
		auditService:    auditService,
		capGate:         capGate,
	}, nil
}
