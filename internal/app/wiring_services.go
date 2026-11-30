package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/inipew/goultroid/internal/addon"
	"github.com/inipew/goultroid/internal/assistant/groupevents"
	"github.com/inipew/goultroid/internal/config"
	corepkg "github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/scheduler"
	broadcastSvc "github.com/inipew/goultroid/internal/services/broadcast"
	"github.com/inipew/goultroid/internal/services/download"
	"github.com/inipew/goultroid/internal/services/groupstate"
	"github.com/inipew/goultroid/internal/services/localization"
	mediaSvc "github.com/inipew/goultroid/internal/services/media"
	"github.com/inipew/goultroid/internal/services/mediaregistry"
	pmpermitSvc "github.com/inipew/goultroid/internal/services/pmpermit"
	pmrelaySvc "github.com/inipew/goultroid/internal/services/pmrelay"
	"github.com/inipew/goultroid/internal/services/process"
	"github.com/inipew/goultroid/internal/services/storage"
	userlogSvc "github.com/inipew/goultroid/internal/services/userlog"
	"github.com/inipew/goultroid/internal/settings"
	pmpermitPlugin "github.com/inipew/goultroid/plugins/pmpermit"
	"go.uber.org/zap"
)

func buildDomainServices(cfg *config.Config, core *coreDependencies, tg *telegramRuntime, logger *zap.Logger) (*domainServices, error) {
	opLogger := zaplog.Wrap(logger)
	startTime := time.Now()

	settingsRegistry := settings.NewRegistry()
	if err := settings.RegisterDefaultDefinitions(settingsRegistry); err != nil {
		return nil, fmt.Errorf("register default settings definitions: %w", err)
	}
	prefixDefault := cfg.Prefix
	if prefixDefault == "" {
		prefixDefault = "."
	}
	if err := settingsRegistry.SetDefault("core", "prefix", prefixDefault); err != nil {
		return nil, fmt.Errorf("apply bootstrap prefix default: %w", err)
	}
	logLevelDefault := strings.ToLower(strings.TrimSpace(cfg.LogLevel))
	switch logLevelDefault {
	case "debug", "info", "warn", "error":
	default:
		logLevelDefault = "info"
	}
	if err := settingsRegistry.SetDefault("debug", "log_level", logLevelDefault); err != nil {
		return nil, fmt.Errorf("apply bootstrap log level default: %w", err)
	}
	settingsRepo := settings.NewSQLiteRepository(core.db.DB)
	settingsService := settings.NewService(settingsRepo, settingsRegistry, core.eventBus)
	if tg != nil && tg.dispatcher != nil {
		tg.dispatcher.SetLocalizerResolver(func(ctx context.Context, userID, chatID int64) corepkg.Localizer {
			locale := localization.ResolveLocale(ctx, settingsService, userID, chatID)
			return localization.Bind(core.localizer, locale)
		})
	}
	groupState := groupstate.NewSQLiteStore(core.db)
	if groupState == nil {
		return nil, fmt.Errorf("initialize group state store")
	}
	groupEvents := groupevents.New(groupState, core.eventBus)

	schedRepo := scheduler.NewSQLiteRepository(core.db.DB)
	schedEngine := scheduler.NewEngine(schedRepo, zaplog.Wrap(logger).Named("scheduler"))
	schedEngine.SetPrivilegedChecker(core.perms)
	if core.jobsManager != nil {
		actionHandler := scheduledActionHandler{
			repo: schedRepo, service: func() corepkg.TelegramCapabilities {
				if tg == nil || tg.dispatcher == nil {
					return corepkg.TelegramCapabilities{}
				}
				return tg.dispatcher.CommandCapabilities()
			}, router: core.router,
			perms: core.perms, executor: tg.dispatcher.Executor(), jobs: core.jobsManager,
			tasks: core.taskEngine,
		}
		if err := core.jobsManager.RegisterHandler("scheduler.action", actionHandler.run); err != nil {
			return nil, fmt.Errorf("register scheduled action handler: %w", err)
		}
	}
	if core.taskEngine != nil {
		schedEngine.SetTasks(core.taskEngine)
	}
	if core.jobsManager != nil {
		schedEngine.SetJobsManager(core.jobsManager)
	}

	storageDir := filepath.Join("data", "storage")
	fileStorage, err := storage.NewFileStorage(storageDir, 10*1024*1024*1024)
	var appStorage storage.Storage = fileStorage
	if err != nil {
		opLogger.Warn("failed to initialize persistent file storage, falling back to memory", logging.Error(err))
		appStorage = storage.NewMemoryStorage()
	}

	processRunner := process.NewOSRunner(3, 5*time.Minute, 4*1024*1024)
	extractorProvider := download.NewExtractorProvider(processRunner, 500*1024*1024)
	if core.taskEngine != nil {
		extractorProvider.SetTasks(core.taskEngine)
	}
	downloadRegistry := download.NewRegistry(
		extractorProvider,
		download.NewDirectHTTPProvider(5*time.Minute, 500*1024*1024),
	)
	mediaGuard := mediaSvc.NewResourceGuard(2, 100*1024*1024)
	mediaService := mediaSvc.NewService(processRunner, appStorage, mediaGuard, mediaregistry.New(core.db))

	pmpermitRepo := pmpermitPlugin.NewSQLiteRepository(core.db)
	pmpermitService := pmpermitSvc.NewService(pmpermitRepo, func() pmpermitSvc.TelegramService {
		if tg == nil || tg.dispatcher == nil {
			return nil
		}
		return newPMPermitTelegramAdapter(
			tg.dispatcher.MessageService(),
			tg.dispatcher.PeerService(),
			tg.dispatcher.OriginTracker(),
		)
	}, cfg.OwnerID, core.perms, zaplog.Wrap(logger))
	pmpermitService.SetEventBus(core.eventBus)

	// P6-C activates relay only when an Assistant bot exists. The service itself
	// remains transport-neutral; Assistant wires the admitted Telegram forward
	// adapter during client startup.
	pmrelayService := pmrelaySvc.NewService(pmrelaySvc.NewSQLiteRepository(core.db), cfg.OwnerID)
	if tg != nil && tg.assistant != nil {
		pmrelayService.SetEnabled(true)
	}

	broadcastService := broadcastSvc.NewService(func() broadcastSvc.Sender {
		if tg == nil || tg.dispatcher == nil {
			return nil
		}
		return newBroadcastTelegramAdapter(
			tg.dispatcher.MessageService(),
			tg.dispatcher.MediaService(),
		)
	}, zaplog.Wrap(logger))
	if core.taskEngine != nil {
		broadcastService.SetTasks(core.taskEngine)
	}
	userlogRepo := userlogSvc.NewSQLiteRepository(core.db)
	userlogService := userlogSvc.NewService(userlogRepo, func() userlogSvc.Sender {
		if tg == nil || tg.dispatcher == nil {
			return nil
		}
		return tg.dispatcher.MessageService()
	}, zaplog.Wrap(logger))

	addonGate := addon.NewCapabilityGate()
	addonRepo := addon.NewSQLiteRepository(core.db)
	addonManager := addon.NewManager(addonRepo, addonGate, "1.0.0", zaplog.Wrap(logger))
	addonCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = addonManager.LoadInstalled(addonCtx)
	cancel()
	if err != nil {
		opLogger.Warn("failed to load installed addons", logging.Error(err))
	}

	return &domainServices{
		settingsService:  settingsService,
		settingsRegistry: settingsRegistry,
		groupState:       groupState,
		groupEvents:      groupEvents,
		schedEngine:      schedEngine,
		storage:          appStorage,
		mediaService:     mediaService,
		processRunner:    processRunner,
		downloadRegistry: downloadRegistry,
		pmpermitService:  pmpermitService,
		pmrelayService:   pmrelayService,
		broadcastService: broadcastService,
		userlogService:   userlogService,
		addonManager:     addonManager,
		startTime:        startTime,
		logger:           logger,
	}, nil
}
