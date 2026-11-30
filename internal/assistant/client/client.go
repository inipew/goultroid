package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/inipew/goultroid/internal/assistant/command"
	assistantdeeplink "github.com/inipew/goultroid/internal/assistant/deeplink"
	assistantgroupauth "github.com/inipew/goultroid/internal/assistant/groupauth"
	"github.com/inipew/goultroid/internal/assistant/groupevents"
	"github.com/inipew/goultroid/internal/assistant/grouprules"
	"github.com/inipew/goultroid/internal/assistant/interaction"
	"github.com/inipew/goultroid/internal/assistant/peer"
	assistentrpc "github.com/inipew/goultroid/internal/assistant/rpc"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/feature"
	rootinteraction "github.com/inipew/goultroid/internal/interaction"
	"github.com/inipew/goultroid/internal/interaction/orchestration"
	"github.com/inipew/goultroid/internal/logging"
	presentationtelegram "github.com/inipew/goultroid/internal/presentation/telegram"
	broadcastsvc "github.com/inipew/goultroid/internal/services/broadcast"
	inlineService "github.com/inipew/goultroid/internal/services/inline"
	"github.com/inipew/goultroid/internal/services/pmrelay"
	"github.com/inipew/goultroid/internal/services/savedresponse"
	"github.com/inipew/goultroid/internal/settings"
	"github.com/inipew/goultroid/internal/tasks"
)

var (
	ErrBotTokenRequired = errors.New("assistant/client: BOT_TOKEN is required")
	ErrAlreadyRunning   = errors.New("assistant/client: client already running")
)

type Client interface {
	Start(context.Context) error
	Stop(context.Context) error
	IsRunning() bool
	Username() string
	StartTime() time.Time
}

type AssistantClient struct {
	appID                 int
	appHash               string
	botToken              string
	dc                    int
	logger                logging.Logger
	startTime             time.Time
	self                  *tg.User
	mu                    sync.RWMutex
	lifecycleOpMu         sync.Mutex
	cancel                context.CancelFunc
	runDone               chan struct{}
	ready                 chan struct{}
	lastError             error
	shuttingDown          atomic.Bool
	lifecycle             *Lifecycle
	rateLimiter           RateLimiter
	cache                 *peer.MemoryCache
	resolver              *peer.DefaultResolver
	interaction           *interaction.ClientInteraction
	cmdRouter             *command.Router
	callbackDeduper       *callbackQueryDeduper
	metrics               core.MetricsCollector
	ownerID               int64
	sudoGetter            func() []int64
	settingsSvc           *settings.Service
	tasks                 tasks.Client
	delayedActions        core.DelayedActionScheduler
	inlineEngine          *inlineService.Engine
	deepLinks             *assistantdeeplink.Router
	pmRelay               pmrelay.Ingress
	audience              pmrelay.AudienceRegistry
	broadcast             *broadcastsvc.Service
	groupEvents           *groupevents.Service
	groupRules            *grouprules.Service
	groupRoles            core.GroupRoleResolver
	corePeerResolver      core.PeerResolver
	deepLinkSeq           atomic.Uint64
	rpcExecutor           assistentrpc.Executor
	featureCatalog        feature.Catalog
	interactionSessions   *rootinteraction.Runtime
	actionDispatcher      *rootinteraction.Dispatcher
	interactionIngress    *interactionIngress
	featureDrivers        map[string]interaction.FeatureDriver
	featureDriverMu       sync.Mutex
	featureDriverBindings map[string]featureDriverBinding
	shellMu               sync.Mutex
	shellScope            tasks.ScopeIdentity
	shellRegistrations    []*rootinteraction.HandlerRegistration
}

var _ Client = (*AssistantClient)(nil)

func NewAssistantClient(appID int, appHash string, botToken string, logger logging.Logger) *AssistantClient {
	if logger == nil {
		logger = logging.Nop()
	}
	cache := peer.NewMemoryCache()
	res := peer.NewResolver(cache)
	rl := NewUserRateLimiter(5, 2*time.Second)
	rl.SetCategoryLimit("interaction", 12, 250*time.Millisecond)
	cmdR := command.NewRouter(logger)
	c := &AssistantClient{
		appID: appID, appHash: appHash, botToken: strings.TrimSpace(botToken), logger: logger,
		startTime: time.Now(), lifecycle: NewLifecycle(), rateLimiter: rl,
		cache: cache, resolver: res, cmdRouter: cmdR,
		callbackDeduper: newCallbackQueryDeduper(),
		rpcExecutor:     assistentrpc.DirectExecutor{},
	}
	cmdR.Register("/start", c.dispatchStart)
	cmdR.RegisterPresentationOverride("/help", c.dispatchShellHelpCommand)
	cmdR.RegisterPresentationOverride("/h", c.dispatchShellHelpCommand)
	cmdR.RegisterPresentationOverride("/commands", c.dispatchShellHelpCommand)
	cmdR.RegisterPresentationOverride("/settings", c.dispatchShellSettingsCommand)
	return c
}

// SetRPCExecutor installs the application-owned Telegram executor before Start.
// GroupRoleResolver exposes the existing Assistant-managed verifier to
// native a2 group controls only while this bot is running. Never return
// resolver authority while starting, stopping, or after shutdown.
func (c *AssistantClient) GroupRoleResolver() core.GroupRoleResolver {
	if c == nil || !c.IsRunning() {
		return nil
	}
	c.mu.RLock()
	resolver := c.groupRoles
	c.mu.RUnlock()
	return resolver
}

// PeerResolver exposes the Assistant-managed peer resolver only while running.
func (c *AssistantClient) PeerResolver() core.PeerResolver {
	if c == nil || !c.IsRunning() {
		return nil
	}
	c.mu.RLock()
	resolver := c.corePeerResolver
	c.mu.RUnlock()
	return resolver
}

func (c *AssistantClient) SetRPCExecutor(executor assistentrpc.Executor) {
	if executor == nil {
		return
	}
	c.mu.Lock()
	c.rpcExecutor = executor
	c.mu.Unlock()
}

func (c *AssistantClient) Start(ctx context.Context) error {
	c.lifecycleOpMu.Lock()
	defer c.lifecycleOpMu.Unlock()

	if c.botToken == "" {
		return ErrBotTokenRequired
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state := c.lifecycle.State()
	if state == StateStarting || state == StateRunning || state == StateStopping {
		return ErrAlreadyRunning
	}
	if state == StateStopped || state == StateFailed {
		c.mu.RLock()
		previousDone := c.runDone
		c.mu.RUnlock()
		if previousDone != nil {
			select {
			case <-previousDone:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if !c.lifecycle.TryStart() {
		return ErrAlreadyRunning
	}

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	ready := make(chan struct{})
	c.mu.Lock()
	c.self = nil
	c.cancel = cancel
	c.runDone = runDone
	c.ready = ready
	c.lastError = nil
	c.startTime = time.Now()
	c.mu.Unlock()

	c.mu.RLock()
	dc := c.dc
	c.mu.RUnlock()

	dispatcher := tg.NewUpdateDispatcher()
	updateMgr := updates.New(updates.Config{Handler: dispatcher})
	opts := telegram.Options{UpdateHandler: updateMgr}
	if dc > 0 {
		opts.DC = dc
	}
	tdClient := telegram.NewClient(c.appID, c.appHash, opts)
	managedAPI := &managedAPI{raw: tdClient.API(), executor: c.rpcExecutor}
	c.resolver.SetEntityFetcher(peer.NewTelegramEntityFetcher(managedAPI))
	groupRoles := assistantgroupauth.NewTelegramRoleResolver(managedAPI, c.resolver)
	corePeerResolver := newAssistantCorePeerResolver(managedAPI, c.resolver)
	c.mu.Lock()
	c.groupRoles = groupRoles
	c.corePeerResolver = corePeerResolver
	c.mu.Unlock()
	c.cmdRouter.SetGroupRoleResolver(groupRoles)
	c.cmdRouter.SetGroupQueryReader(newManagedGroupQuery(managedAPI, c.resolver))
	c.cmdRouter.SetGroupMutationExecutor(newManagedGroupMutation(managedAPI, c.resolver, groupRoles, c.selfID))
	c.cmdRouter.SetPeerResolver(corePeerResolver)
	c.interaction = interaction.NewClientInteraction(managedAPI, c.logger)
	c.interaction.SetRPCExecutor(c.rpcExecutor)
	c.mu.RLock()
	groupEvents := c.groupEvents
	groupRules := c.groupRules
	c.mu.RUnlock()
	if groupEvents != nil {
		groupEvents.SetTransport(c.interaction)
	}
	if groupRules != nil {
		groupRules.SetRoleResolver(groupRoles)
		groupRules.SetPrivilegedChecker(c.isGlobalPrivileged)
		groupRules.SetTransport(c.interaction)
	}
	c.interaction.SetManagedMediaSender(message.NewSender(tdClient.API()), tdClient.API())
	if c.metrics != nil {
		c.interaction.SetMetricsCollector(c.metrics)
	}
	c.interaction.SetPeerReResolver(c.resolver)
	inlineQueryService := newAssistantInlineQueryServicer(managedAPI, c.interaction)
	c.mu.RLock()
	featureCatalog := c.featureCatalog
	interactionSessions := c.interactionSessions
	actionDispatcher := c.actionDispatcher
	callbackDeduper := c.callbackDeduper
	taskClient := c.tasks
	pmRelay := c.pmRelay
	audience := c.audience
	c.mu.RUnlock()
	var ingress *interactionIngress
	if featureCatalog != nil && interactionSessions != nil && actionDispatcher != nil {
		presentationService := newInteractionPresentationServicer(c.interaction)
		interactionEngine, interactionErr := orchestration.New(interactionSessions, actionDispatcher, presentationtelegram.NewBridge(presentationService))
		if interactionErr != nil {
			startErr := fmt.Errorf("configure interaction ingress: %w", interactionErr)
			cancel()
			c.lifecycle.SetState(StateFailed)
			c.mu.Lock()
			c.lastError = startErr
			c.interactionIngress = nil
			c.mu.Unlock()
			close(runDone)
			return startErr
		}
		if bindErr := c.syncShellActions(interactionEngine, featureCatalog); bindErr != nil {
			startErr := fmt.Errorf("bind Assistant shell actions: %w", bindErr)
			cancel()
			c.lifecycle.SetState(StateFailed)
			c.mu.Lock()
			c.lastError = startErr
			c.interactionIngress = nil
			c.mu.Unlock()
			close(runDone)
			return startErr
		}
		if bindErr := c.bindFeatureDrivers(interactionEngine, featureCatalog, presentationService); bindErr != nil {
			c.clearShellActions()
			startErr := fmt.Errorf("bind feature drivers: %w", bindErr)
			cancel()
			c.lifecycle.SetState(StateFailed)
			c.mu.Lock()
			c.lastError = startErr
			c.interactionIngress = nil
			c.mu.Unlock()
			close(runDone)
			return startErr
		}
		ingress = &interactionIngress{
			engine:  interactionEngine,
			ack:     presentationService,
			tasks:   taskClient,
			limiter: c.rateLimiter,
			input:   c.handleInteractionTextInput,
		}
	}
	c.mu.Lock()
	c.interactionIngress = ingress
	c.mu.Unlock()
	c.shuttingDown.Store(false)

	relayTransport := newTelegramRelayVisitorTransport(c.resolver, c.interaction)
	relayIngress := NewRelayIngress(pmRelay, taskClient, relayTransport)
	if relayIngress != nil {
		if forceSubPolicy, ok := pmRelay.(pmrelay.ForceSubPolicy); ok {
			relayIngress.setForceSubGate(newTelegramForceSubGate(
				forceSubPolicy,
				managedAPI,
				c.resolver,
				c.logger,
			))
		}
	}

	deps := UpdateHandlerDeps{
		Logger: c.logger, RateLimiter: c.rateLimiter, Resolver: c.resolver,
		CmdRouter: c.cmdRouter, CallbackDeduper: callbackDeduper,
		Interaction: c.interaction, CacheEntities: c.CacheEntities, IsShuttingDown: c.shuttingDown.Load,
		InlineEngine: c.inlineEngine, InlineService: inlineQueryService, Tasks: taskClient,
		InteractionIngress: ingress,
		RelayIngress:       relayIngress,
		AudienceRegistry:   audience,
		GroupEvents:        groupEvents,
		GroupRules:         groupRules,
		GroupRuleChats:     newManagedGroupRuleChatClassifier(managedAPI),
		GlobalPrivileged:   c.isGlobalPrivileged,
		SelfID:             c.selfID,
	}
	RegisterUpdateHandlers(&dispatcher, deps)

	go func() {
		defer func() {
			if groupEvents != nil {
				groupEvents.SetTransport(nil)
			}
			if groupRules != nil {
				groupRules.SetTransport(nil)
				groupRules.SetRoleResolver(nil)
			}
			c.clearShellActions()
			c.unbindFeatureDrivers()
			c.mu.Lock()
			c.interactionIngress = nil
			c.groupRoles = nil
			c.mu.Unlock()
			close(runDone)
		}()
		err := tdClient.Run(runCtx, func(ctx context.Context) error {
			var authResult *tg.AuthAuthorization
			var loginErr error
			for attempt := 0; attempt < 5; attempt++ {
				authResult, loginErr = tdClient.Auth().Bot(ctx, c.botToken)
				if loginErr == nil {
					break
				}
				if tgerr.Is(loginErr, "ACCESS_TOKEN_EXPIRED") {
					c.logger.Error("assistant: bot token has expired! Please generate a new bot token via @BotFather and update BOT_TOKEN in .env",
						logging.Component("assistant"),
						logging.Operation("login"),
						logging.Event("bot_token_expired"),
						logging.Error(loginErr),
					)
					return fmt.Errorf("assistant bot token expired: %w", loginErr)
				}
				if tgerr.Is(loginErr, "ACCESS_TOKEN_INVALID") || tgerr.Is(loginErr, "BOT_TOKEN_INVALID") || tgerr.Is(loginErr, "BOT_ACCESS_TOKEN_INVALID") {
					c.logger.Error("assistant: bot token is invalid! Please verify BOT_TOKEN in .env",
						logging.Component("assistant"),
						logging.Operation("login"),
						logging.Event("bot_token_invalid"),
						logging.Error(loginErr),
					)
					return fmt.Errorf("assistant bot token invalid: %w", loginErr)
				}
				if d, ok := tgerr.AsFloodWait(loginErr); ok {
					c.logger.Warn("assistant: flood wait during bot login",
						logging.Component("assistant"),
						logging.Operation("login"),
						logging.Event("bot_login_flood_wait"),
						logging.Duration("wait", d),
					)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(d):
						continue
					}
				}
				if tgerr.Is(loginErr, "RPC_CALL_FAIL") || tgerr.IsCode(loginErr, 500) {
					c.logger.Warn("assistant: transient error during bot login, retrying",
						logging.Component("assistant"),
						logging.Operation("login"),
						logging.Event("bot_login_retry"),
						logging.Error(loginErr),
						logging.Int("attempt", attempt+1),
					)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Duration(1<<attempt) * 500 * time.Millisecond):
						continue
					}
				}
				return fmt.Errorf("assistant bot authorization: %w", loginErr)
			}
			if loginErr != nil {
				if tgerr.Is(loginErr, "RPC_CALL_FAIL") || tgerr.IsCode(loginErr, 500) {
					c.logger.Error("assistant: Telegram returned RPC_CALL_FAIL (500). If your bot token is expired, revoked, or registered on another datacenter, please verify BOT_TOKEN in .env or regenerate it via @BotFather",
						logging.Component("assistant"),
						logging.Operation("login"),
						logging.Event("bot_login_rpc_fail"),
						logging.Error(loginErr),
						logging.Int("dc", dc),
					)
				}
				return fmt.Errorf("assistant bot authorization after retries: %w", loginErr)
			}

			var user *tg.User
			if authResult != nil && authResult.User != nil {
				if u, ok := authResult.User.AsNotEmpty(); ok {
					user = u
				}
			}
			if user == nil {
				var selfErr error
				user, selfErr = tdClient.Self(ctx)
				if selfErr != nil {
					return fmt.Errorf("fetch bot self: %w", selfErr)
				}
			}
			if inlineErr := inlineCapability(user); inlineErr != nil {
				c.logger.Warn(
					"assistant: inline capability unavailable",
					logging.Component("assistant"),
					logging.Operation("startup"),
					logging.Event("inline_capability_unavailable"),
					logging.Error(inlineErr),
					logging.String("remediation", "enable inline mode with @BotFather /setinline, then restart Goultroid"),
				)
			}
			c.mu.Lock()
			c.self = user
			c.mu.Unlock()
			c.cmdRouter.SetBotUsername(user.Username)

			// Telegram's native command menu is generated from the canonical
			// Assistant command surface. Registration is best-effort so a
			// presentation API failure never prevents the bot from starting.
			if c.cmdRouter != nil {
				if err := command.RegisterTelegramCommandMenu(ctx, managedAPI, c.cmdRouter.CoreRouter()); err != nil {
					c.logger.Warn("assistant: failed to register Telegram command menu",
						logging.Component("assistant"),
						logging.Operation("startup"),
						logging.Event("command_menu_register_failed"),
						logging.Error(err),
					)
				}
			}

			c.lifecycle.SetState(StateRunning)
			c.logger.Info("assistant client running",
				logging.Component("assistant"),
				logging.Operation("startup"),
				logging.Event("assistant_running"),
				logging.String("username", user.Username),
			)
			close(ready)
			return updateMgr.Run(ctx, tdClient.API(), user.ID, updates.AuthOptions{IsBot: true})
		})
		c.mu.Lock()
		c.self = nil
		c.mu.Unlock()
		if err != nil && !errors.Is(err, context.Canceled) {
			c.mu.Lock()
			c.lastError = err
			c.mu.Unlock()
			c.lifecycle.SetState(StateFailed)
			c.logger.Error("assistant client stopped with an error",
				logging.Component("assistant"),
				logging.Operation("run"),
				logging.Event("assistant_stopped_error"),
				logging.Error(err),
			)
		} else {
			c.lifecycle.SetState(StateStopped)
		}
	}()

	// The assistant is optional. Launching it must not delay the primary Telegram
	// client; callers that require confirmed readiness can use WaitReady.
	return nil
}

// Quiesce closes Assistant update admission without cancelling the bot
// transport. Runtime drain may still need that MTProto connection for PM Relay
// and other already-admitted Assistant work.
func (c *AssistantClient) Quiesce(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.shuttingDown.Store(true)
	return nil
}

func (c *AssistantClient) Stop(ctx context.Context) error {
	c.lifecycleOpMu.Lock()
	defer c.lifecycleOpMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	state := c.lifecycle.State()
	if state == StateNew || state == StateStopped {
		return nil
	}
	if state == StateStarting || state == StateRunning {
		_ = c.lifecycle.TryStop()
	}
	c.shuttingDown.Store(true)
	c.mu.Lock()
	cancel := c.cancel
	done := c.runDone
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		c.mu.Lock()
		c.interactionIngress = nil
		c.mu.Unlock()
		c.lifecycle.SetState(StateStopped)
		return nil
	}
	select {
	case <-done:
		c.mu.Lock()
		c.interactionIngress = nil
		c.mu.Unlock()
		c.lifecycle.SetState(StateStopped)
		return nil
	case <-ctx.Done():
		c.logger.Warn("assistant: shutdown timed out waiting for client loop",
			logging.Component("assistant"),
			logging.Operation("shutdown"),
			logging.Event("assistant_shutdown_timeout"),
		)
		return ctx.Err()
	}
}

func (c *AssistantClient) IsShuttingDown() bool { return c.shuttingDown.Load() }
func (c *AssistantClient) IsRunning() bool      { return c.lifecycle.State() == StateRunning }
func (c *AssistantClient) State() ClientState   { return c.lifecycle.State() }
func (c *AssistantClient) LastError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastError
}
func (c *AssistantClient) selfID() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.self == nil {
		return 0
	}
	return c.self.ID
}

func (c *AssistantClient) isGlobalPrivileged(userID int64) bool {
	if userID <= 0 {
		return false
	}
	c.mu.RLock()
	ownerID := c.ownerID
	sudoGetter := c.sudoGetter
	c.mu.RUnlock()
	if userID == ownerID {
		return true
	}
	if sudoGetter == nil {
		return false
	}
	for _, sudoID := range sudoGetter() {
		if userID == sudoID {
			return true
		}
	}
	return false
}
func (c *AssistantClient) StartTime() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.startTime
}
func (c *AssistantClient) SetDC(dc int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dc = dc
}

func (c *AssistantClient) SetOwner(ownerID int64, sudoGetter func() []int64) {
	c.mu.Lock()
	c.ownerID = ownerID
	c.sudoGetter = sudoGetter
	c.mu.Unlock()
	if c.cmdRouter != nil {
		c.cmdRouter.SetOwner(ownerID, sudoGetter)
	}
}
func (c *AssistantClient) SetCoreRouter(router *core.Router) {
	if c.cmdRouter != nil {
		c.cmdRouter.SetCoreRouter(router)
	}
}
func (c *AssistantClient) SetCommandExecutor(executor *core.CommandExecutor) {
	if c.cmdRouter != nil {
		c.cmdRouter.SetCommandExecutor(executor)
	}
}
func (c *AssistantClient) SetTasks(client tasks.Client) {
	c.mu.Lock()
	c.tasks = client
	c.mu.Unlock()
	if c.cmdRouter != nil {
		c.cmdRouter.SetTasks(client)
	}
}
func (c *AssistantClient) SetDelayedActions(scheduler core.DelayedActionScheduler) {
	c.mu.Lock()
	c.delayedActions = scheduler
	c.mu.Unlock()
	if c.cmdRouter != nil {
		c.cmdRouter.SetDelayedActions(scheduler)
	}
}
func (c *AssistantClient) SetInteractionFoundation(catalog feature.Catalog, sessions *rootinteraction.Runtime, actions *rootinteraction.Dispatcher) {
	c.mu.Lock()
	c.featureCatalog = catalog
	c.interactionSessions = sessions
	c.actionDispatcher = actions
	c.mu.Unlock()
}
func (c *AssistantClient) SetInlineEngine(engine *inlineService.Engine) {
	c.mu.Lock()
	c.inlineEngine = engine
	c.mu.Unlock()
}
func (c *AssistantClient) SetDeepLinkRouter(router *assistantdeeplink.Router) {
	c.mu.Lock()
	c.deepLinks = router
	c.mu.Unlock()
}
func (c *AssistantClient) SetRelayIngress(relay pmrelay.Ingress) {
	c.mu.Lock()
	c.pmRelay = relay
	c.mu.Unlock()
}
func (c *AssistantClient) SetAudienceRegistry(registry pmrelay.AudienceRegistry) {
	c.mu.Lock()
	c.audience = registry
	c.mu.Unlock()
}
func (c *AssistantClient) SetBroadcastService(service *broadcastsvc.Service) {
	c.mu.Lock()
	c.broadcast = service
	c.mu.Unlock()
}

func (c *AssistantClient) SetGroupEventService(service *groupevents.Service) {
	c.mu.Lock()
	c.groupEvents = service
	c.mu.Unlock()
}

func (c *AssistantClient) SetGroupRuleService(service *grouprules.Service) {
	c.mu.Lock()
	c.groupRules = service
	c.mu.Unlock()
}
func (c *AssistantClient) SetSettingsService(svc *settings.Service) {
	c.mu.Lock()
	c.settingsSvc = svc
	c.mu.Unlock()
}

func (c *AssistantClient) SetGroupStateStore(store core.GroupStateStore) {
	if c.cmdRouter != nil {
		c.cmdRouter.SetGroupStateStore(store)
	}
}

func (c *AssistantClient) SetSavedResponseBindings(bindings *savedresponse.BindingService, delivery *savedresponse.ResponseDelivery) {
	if c.cmdRouter != nil {
		c.cmdRouter.SetSavedResponseBindings(bindings, delivery)
	}
}
func (c *AssistantClient) SetMetricsCollector(m core.MetricsCollector) {
	c.metrics = m
	if c.cmdRouter != nil {
		c.cmdRouter.SetMetricsCollector(m)
	}
	if c.interaction != nil {
		c.interaction.SetMetricsCollector(m)
	}
}
func (c *AssistantClient) CacheEntities(e tg.Entities) {
	if c.cache != nil {
		c.cache.CacheEntities(e)
	}
}
