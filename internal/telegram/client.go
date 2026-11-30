package telegram

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	updhook "github.com/gotd/td/telegram/updates/hook"
	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/config"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/logging"
	presentationselfinline "github.com/inipew/goultroid/internal/presentation/selfinline"
	presentationtelegram "github.com/inipew/goultroid/internal/presentation/telegram"
)

// Client wraps the gotd MTProto Telegram client and manages updates and authentication.
type Client struct {
	raw         *telegram.Client
	cfg         *config.Config
	dispatcher  *Dispatcher
	gaps        *updates.Manager
	peerManager *peers.Manager
	peerStorage *PeerStorage
	executor    *RPCExecutor
	logger      logging.Logger
	ready       chan struct{}
	readyOnce   sync.Once
}

type affectedUpdateHandler struct {
	delegate updhook.AffectedHandler
}

func (h *affectedUpdateHandler) HandleAffected(ctx context.Context, channelID int64, pts, ptsCount int) error {
	if h == nil || h.delegate == nil {
		return errors.New("telegram affected update handler is not initialized")
	}
	return h.delegate.HandleAffected(ctx, channelID, pts, ptsCount)
}

func (c *Client) Ready() <-chan struct{} {
	if c.ready == nil {
		return nil
	}
	return c.ready
}

func (c *Client) IsReady() bool {
	if c.ready == nil {
		return false
	}
	select {
	case <-c.ready:
		return true
	default:
		return false
	}
}

func (c *Client) signalReady() {
	c.readyOnce.Do(func() { close(c.ready) })
}

// NewClientForTesting creates a test-only Client instance with an immutable readiness state.
// It is strictly intended for unit tests and must not be used in production runtime wiring.
func NewClientForTesting(dispatcher *Dispatcher, ready bool) *Client {
	c := &Client{
		dispatcher: dispatcher,
		ready:      make(chan struct{}),
	}
	if ready {
		close(c.ready)
	}
	return c
}

// terminalAuth handles interactive CLI login with phone, SMS/app OTP code, and 2FA password.
type terminalAuth struct {
	phone string
}

func (t terminalAuth) Phone(ctx context.Context) (string, error) {
	return t.phone, nil
}

func (t terminalAuth) Password(ctx context.Context) (string, error) {
	fmt.Print("Enter 2FA Password: ")
	reader := bufio.NewReader(os.Stdin)
	pass, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(pass), nil
}

func (t terminalAuth) AcceptTermsOfService(ctx context.Context, tos tg.HelpTermsOfService) error {
	return nil
}

func (t terminalAuth) SignUp(ctx context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("signup not supported: please register on the official Telegram app")
}

func (t terminalAuth) Code(ctx context.Context, sentCode *tg.AuthSentCode) (string, error) {
	fmt.Print("Enter Telegram Login Code: ")
	reader := bufio.NewReader(os.Stdin)
	code, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(code), nil
}

// NewClient creates and configures a new Telegram client instance.
func NewClient(cfg *config.Config, dispatcher *Dispatcher, db *database.DB, logger logging.Logger) (*Client, error) {
	if logger == nil {
		logger = logging.Nop()
	}
	if cfg == nil {
		return nil, errors.New("config is nil")
	}

	// Ensure session directory exists
	sessionDir := filepath.Dir(cfg.SessionFile)
	if err := os.MkdirAll(sessionDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create session directory: %w", err)
	}

	// Setup update hooks
	tgDispatcher := tg.NewUpdateDispatcher()
	dispatcher.RegisterHooks(&tgDispatcher)

	var updateHook telegram.UpdateHandler
	affectedUpdates := &affectedUpdateHandler{}

	raw := telegram.NewClient(
		cfg.AppID,
		cfg.AppHash,
		telegram.Options{
			SessionStorage: &telegram.FileSessionStorage{
				Path: cfg.SessionFile,
			},
			Middlewares: []telegram.Middleware{
				updhook.AffectedHook(affectedUpdates),
			},
			UpdateHandler: telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
				if updateHook != nil {
					return updateHook.Handle(ctx, u)
				}
				return nil
			}),
		},
	)

	var peerStorage *PeerStorage
	if db != nil {
		peerStorage = NewPeerStorage(db)
	}
	peerManager := peers.Options{
		Storage: peerStorage,
	}.Build(raw.API())

	var updateStateStorage updates.StateStorage
	if db != nil {
		persistentUpdates := NewUpdateStateStorage(db)
		if err := persistentUpdates.InitSchema(context.Background()); err != nil {
			return nil, fmt.Errorf("initialize Telegram update state storage: %w", err)
		}
		updateStateStorage = persistentUpdates
	}
	gaps := updates.New(updates.Config{
		Handler:      tgDispatcher,
		Storage:      updateStateStorage,
		AccessHasher: peerManager,
	})
	affectedUpdates.delegate = gaps
	updateHook = peerManager.UpdateHook(gaps)

	limiter := NewHierarchicalRPCLimiter(DefaultHierarchicalLimiterConfig())
	executor, err := NewRPCExecutor(RPCExecutorConfig{
		Limiter:       limiter,
		DefaultPolicy: defaultExecutorPolicy(),
		Metrics:       NewInMemoryRPCMetrics(),
		Logger:        logger.Named("rpc"),
	})
	if err != nil {
		return nil, fmt.Errorf("initialize rpc executor: %w", err)
	}

	return &Client{
		raw:         raw,
		cfg:         cfg,
		dispatcher:  dispatcher,
		gaps:        gaps,
		peerManager: peerManager,
		peerStorage: peerStorage,
		executor:    executor,
		logger:      logger,
		ready:       make(chan struct{}),
	}, nil
}

// Executor returns the RPCExecutor for coordinating outbound Telegram calls.
func (c *Client) Executor() *RPCExecutor {
	if c != nil {
		return c.executor
	}
	return nil
}

// API returns the raw Telegram MTProto client.
func (c *Client) API() *tg.Client {
	return c.raw.API()
}

// Service returns the legacy aggregate configured through the compatibility
// dispatcher injection path.
//
// Deprecated: production composition must use capability-sized dispatcher or
// presentation accessors instead.
func (c *Client) Service() core.TelegramServicer {
	if c == nil || c.dispatcher == nil {
		return nil
	}
	svc, _ := c.dispatcher.Service().(core.TelegramServicer)
	return svc
}

// PresentationService returns only the Telegram surface required by the shared
// presentation bridge.
func (c *Client) PresentationService() presentationtelegram.BridgeService {
	if c == nil || c.dispatcher == nil {
		return nil
	}
	return c.dispatcher.PresentationService()
}

// SelfInlineTransport returns the production userbot transport required by
// self-inline rendering without depending on the legacy aggregate service.
func (c *Client) SelfInlineTransport() presentationselfinline.Transport {
	if c == nil || c.dispatcher == nil {
		return nil
	}
	return c.dispatcher.SelfInlineTransport()
}

// Dispatcher returns the underlying Dispatcher instance.
func (c *Client) Dispatcher() *Dispatcher {
	if c != nil {
		return c.dispatcher
	}
	return nil
}

// Resolver returns the configured PeerResolver instance.
func (c *Client) Resolver() core.PeerResolver {
	if c != nil && c.dispatcher != nil {
		return c.dispatcher.Resolver()
	}
	return nil
}

// PreloadDialogs preloads initial dialogs to populate access hashes in peer manager.
func (c *Client) PreloadDialogs(ctx context.Context) error {
	if c == nil || c.peerManager == nil || c.raw == nil {
		return nil
	}
	dialogs, err := ExecuteRPC(ctx, c.executor, RPCMeta{
		Method: "messages.getDialogs",
		Family: "messages",
		Kind:   RPCReadOnly,
	}, func(opCtx context.Context) (tg.MessagesDialogsClass, error) {
		return c.raw.API().MessagesGetDialogs(opCtx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      100,
		})
	})
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("failed to preload dialogs for channel access hashes", logging.Error(err))
		}
		return err
	}
	if d, ok := dialogs.AsModified(); ok {
		_ = c.peerManager.Apply(ctx, d.GetUsers(), d.GetChats())
	}
	return nil
}

// RPCMetrics returns a snapshot of RPC metrics collected so far.
func (c *Client) RPCMetrics() RPCMetricsSnapshot {
	if c != nil && c.executor != nil {
		if inMem, ok := c.executor.Metrics().(*InMemoryRPCMetrics); ok {
			return inMem.Snapshot()
		}
	}
	return RPCMetricsSnapshot{}
}

// PeerStorageCacheStats returns process-local peer/entity cache retention.
func (c *Client) PeerStorageCacheStats() PeerStorageCacheStats {
	if c == nil || c.peerStorage == nil {
		return PeerStorageCacheStats{EntityByteCap: maxPeerStorageEntityBytes}
	}
	return c.peerStorage.CacheStats()
}

// ResolverCacheLen returns the number of active entries in the resolver peer cache.
func (c *Client) ResolverCacheLen() int {
	if c != nil && c.dispatcher != nil {
		if r, ok := c.dispatcher.Resolver().(*Resolver); ok && r != nil {
			return r.Len()
		}
	}
	return 0
}

// Run connects to Telegram, performs authentication, and maintains the update loop.
func (c *Client) Run(ctx context.Context) error {
	return c.raw.Run(ctx, func(ctx context.Context) error {
		// Initialize service wrapper & peer resolver
		svc := NewServiceWithExecutor(c.raw.API(), c.executor)
		svc.SetPeerManager(c.peerManager)
		if c.peerStorage != nil {
			svc.SetStorage(c.peerStorage)
		}
		c.dispatcher.setRuntimeService(svc)
		resolver := NewResolverWithContextAndExecutor(ctx, c.raw.API(), c.peerManager, defaultResolverCacheConfig(), c.executor)
		defer func() {
			if err := resolver.Close(); err != nil && c.logger != nil {
				c.logger.Warn("close Telegram resolver", logging.Error(err))
			}
		}()
		if c.logger != nil {
			resolver.SetLogger(c.logger.Named("resolver"))
		}
		if c.peerStorage != nil {
			resolver.SetStorage(c.peerStorage)
		}
		svc.SetResolver(resolver)
		c.dispatcher.SetResolver(resolver)

		// Authenticate if needed
		status, err := c.raw.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("failed to check auth status: %w", err)
		}

		if !status.Authorized {
			flow := auth.NewFlow(
				terminalAuth{phone: c.cfg.Phone},
				auth.SendCodeOptions{},
			)
			if err := c.raw.Auth().IfNecessary(ctx, flow); err != nil {
				return fmt.Errorf("authentication failed: %w", err)
			}
		}

		// Fetch self user info
		me, err := c.raw.Self(ctx)
		if err != nil {
			return fmt.Errorf("failed to fetch self user: %w", err)
		}

		c.dispatcher.SetSelfID(me.ID)
		c.signalReady()

		if c.peerManager != nil {
			if err := c.peerManager.Init(ctx); err != nil && c.logger != nil {
				c.logger.Warn("failed to initialize peer manager", logging.Error(err))
			}
		}

		if c.logger != nil {
			c.logger.Info("connected to Telegram",
				logging.String("name", me.FirstName+" "+me.LastName),
				logging.String("username", me.Username),
				logging.Int64("id", me.ID),
			)
		}

		// Restart notification is owned by the application Supervisor. It waits
		// for Ready and uses this same lifecycle-bound service without spawning an
		// unjoined transport goroutine.

		// Run update recovery manager until context cancellation
		return c.gaps.Run(ctx, c.raw.API(), me.ID, updates.AuthOptions{IsBot: me.Bot})
	})
}

// NotifyRestartState checks data/restart.json and reports a prior restart using
// the currently active Telegram service. App owns execution through Supervisor.
func (c *Client) NotifyRestartState(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if c.dispatcher == nil {
		return nil
	}
	return notifyRestartState(ctx, c.dispatcher.MessageService(), c.logger)
}

type restartNotifierService interface {
	SendMessage(context.Context, tg.InputPeerClass, string) (*tg.Message, error)
	EditMessage(context.Context, tg.InputPeerClass, int, string) error
}

func notifyRestartState(ctx context.Context, svc restartNotifierService, logger logging.Logger) error {
	restartPath := "data/restart.json"
	data, err := os.ReadFile(restartPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read restart state: %w", err)
	}
	defer os.Remove(restartPath)

	type restartState struct {
		PeerType   string `json:"peer_type"`
		ChatID     int64  `json:"chat_id"`
		IsChannel  bool   `json:"is_channel"`
		AccessHash int64  `json:"access_hash"`
		MsgID      int    `json:"msg_id"`
		Time       int64  `json:"time"`
	}

	var state restartState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode restart state: %w", err)
	}

	if state.MsgID == 0 && state.ChatID == 0 && state.PeerType == "" {
		return nil
	}
	if svc == nil {
		return fmt.Errorf("%w: telegram service unavailable for restart notification", core.ErrUnavailable)
	}

	var peer tg.InputPeerClass
	switch state.PeerType {
	case "self":
		peer = &tg.InputPeerSelf{}
	case "user":
		peer = &tg.InputPeerUser{UserID: state.ChatID, AccessHash: state.AccessHash}
	case "channel":
		peer = &tg.InputPeerChannel{ChannelID: state.ChatID, AccessHash: state.AccessHash}
	case "chat":
		peer = &tg.InputPeerChat{ChatID: state.ChatID}
	default:
		// Backward compatibility for legacy restart.json
		if state.IsChannel {
			peer = &tg.InputPeerChannel{ChannelID: state.ChatID, AccessHash: state.AccessHash}
		} else if state.ChatID == 0 {
			peer = &tg.InputPeerSelf{}
		} else if state.AccessHash != 0 {
			peer = &tg.InputPeerUser{UserID: state.ChatID, AccessHash: state.AccessHash}
		} else {
			peer = &tg.InputPeerChat{ChatID: state.ChatID}
		}
	}

	elapsed := time.Since(time.Unix(state.Time, 0)).Round(time.Millisecond)
	msg := fmt.Sprintf("✅ <b>GoUltroid restarted successfully!</b> (took <i>%s</i>)", elapsed)

	var editErr error
	if state.MsgID != 0 {
		editErr = svc.EditMessage(ctx, peer, state.MsgID, msg)
	}

	// Fallback to sending a new message if editing fails or no msgID.
	if state.MsgID == 0 || editErr != nil {
		if _, sendErr := svc.SendMessage(ctx, peer, msg); sendErr != nil {
			if logger != nil {
				logger.Warn("failed to send/edit restart confirmation message",
					logging.NamedError("editErr", editErr),
					logging.NamedError("sendErr", sendErr),
				)
			}
			return errors.Join(editErr, sendErr)
		}
	}
	return nil
}
