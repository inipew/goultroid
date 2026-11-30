package app

import (
	"time"

	"github.com/inipew/goultroid/internal/addon"
	"github.com/inipew/goultroid/internal/assistant"
	"github.com/inipew/goultroid/internal/assistant/groupevents"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/idempotency"
	"github.com/inipew/goultroid/internal/jobs"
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
	"github.com/inipew/goultroid/internal/scheduler"
	broadcastSvc "github.com/inipew/goultroid/internal/services/broadcast"
	"github.com/inipew/goultroid/internal/services/download"
	"github.com/inipew/goultroid/internal/services/groupstate"
	"github.com/inipew/goultroid/internal/services/inline"
	"github.com/inipew/goultroid/internal/services/localization"
	mediaSvc "github.com/inipew/goultroid/internal/services/media"
	pmpermitSvc "github.com/inipew/goultroid/internal/services/pmpermit"
	pmrelaySvc "github.com/inipew/goultroid/internal/services/pmrelay"
	processSvc "github.com/inipew/goultroid/internal/services/process"
	"github.com/inipew/goultroid/internal/services/ratelimit"
	"github.com/inipew/goultroid/internal/services/storage"
	userlogSvc "github.com/inipew/goultroid/internal/services/userlog"
	"github.com/inipew/goultroid/internal/settings"
	"github.com/inipew/goultroid/internal/taskengine"
	"github.com/inipew/goultroid/internal/telegram"
	"go.uber.org/zap"
)

// coreDependencies holds primary storage, routing, permission, and messaging bus components.
type coreDependencies struct {
	db              *database.DB
	perms           *core.Permissions
	router          *core.Router
	eventBus        *core.EventBus
	metrics         core.MetricsCollector
	localizer       localization.Localizer
	inlineEngine    *inline.Engine
	cmdLimiter      *ratelimit.Limiter
	interLimiter    *ratelimit.Limiter
	jobsManager     *jobs.Manager
	taskEngine      *taskengine.Engine
	persistencePump *jobs.PersistencePump
	resourceManager *resource.Manager
	cleanupExecutor *runtime.CallbackExecutor
	idempManager    *idempotency.Manager
	fsManager       *filesystem.Manager
	procManager     *process.Manager
	netService      *network.Service
	secretManager   *secret.Manager
	storageManager  *platformStorage.Manager
	auditService    *audit.Service
	capGate         *plugin.CapabilityGate
}

// telegramRuntime holds network client, message dispatcher, and optional assistant bot.
type telegramRuntime struct {
	client     *telegram.Client
	dispatcher *telegram.Dispatcher
	assistant  assistant.Client
}

// domainServices holds modular domain-level business capabilities.
type domainServices struct {
	settingsService  *settings.Service
	settingsRegistry *settings.Registry
	groupState       *groupstate.SQLiteStore
	groupEvents      *groupevents.Service
	schedEngine      *scheduler.Engine
	storage          storage.Storage
	mediaService     *mediaSvc.Service
	processRunner    *processSvc.OSRunner
	downloadRegistry *download.Registry
	pmpermitService  *pmpermitSvc.Service
	pmrelayService   *pmrelaySvc.Service
	broadcastService *broadcastSvc.Service
	userlogService   *userlogSvc.Service
	addonManager     *addon.Manager
	startTime        time.Time
	logger           *zap.Logger
}

// Dependencies is the unified composition root for cross-cutting infrastructure.
// Used as explicit constructor argument to avoid touching bootstrap for new services.
type Dependencies struct {
	DB              *database.DB
	EventBus        *core.EventBus
	Permissions     *core.Permissions
	Settings        *settings.Service
	Dispatcher      *telegram.Dispatcher
	Inline          *inline.Engine
	JobsManager     *jobs.Manager
	TaskEngine      *taskengine.Engine
	PersistencePump *jobs.PersistencePump
	ResourceManager *resource.Manager
}

// cleanupCore closes core resources on wiring failure. Logs close errors instead of silent ignore.
func cleanupCore(core *coreDependencies, logger *zap.Logger) {
	if core == nil {
		return
	}
	var opLogger logging.Logger
	if logger != nil {
		opLogger = zaplog.Wrap(logger)
	}
	if core.idempManager != nil {
		core.idempManager.Close()
	}
	if core.cmdLimiter != nil {
		if err := core.cmdLimiter.Close(); err != nil && opLogger != nil {
			opLogger.Warn("cleanup: failed to close command rate limiter", logging.Error(err))
		}
	}
	if core.interLimiter != nil {
		if err := core.interLimiter.Close(); err != nil && opLogger != nil {
			opLogger.Warn("cleanup: failed to close interaction rate limiter", logging.Error(err))
		}
	}
	if core.eventBus != nil {
		if err := core.eventBus.Close(); err != nil && opLogger != nil {
			opLogger.Warn("cleanup: failed to close event bus", logging.Error(err))
		}
	}
	if core.db != nil {
		if err := core.db.Close(); err != nil && opLogger != nil {
			opLogger.Warn("cleanup: failed to close db", logging.Error(err))
		}
	}
}
