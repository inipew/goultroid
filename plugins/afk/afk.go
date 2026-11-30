package afk

import (
	"container/list"
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/plugin"
	"github.com/inipew/goultroid/internal/services/savedresponse"
	"github.com/inipew/goultroid/internal/tasks"
)

var (
	_ plugin.MessageEventRegistrationsPlugin = (*Plugin)(nil)
	_ plugin.PluginContextInitializer        = (*Plugin)(nil)
	_ plugin.ContextInitializer              = (*Plugin)(nil)
	_ plugin.ScopeInitializer                = (*Plugin)(nil)
	_ execution.CapabilityProvider           = (*Plugin)(nil)
)

var (
	afkActivatedResponse   = savedresponse.NewHTML("🌙 <b>AFK Mode Activated!</b>\n<b>Reason:</b> <i>{reason}</i>")
	afkActivatedTemplate   = mustCompileAFKResponse(afkActivatedResponse, "reason")
	afkDeactivatedResponse = savedresponse.NewHTML("☀️ <b>AFK Mode Deactivated!</b>\n<b>Away for:</b> <code>{duration}</code>")
	afkDeactivatedTemplate = mustCompileAFKResponse(afkDeactivatedResponse, "duration")
	afkStatusResponse      = savedresponse.NewHTML("🌙 <b>AFK Status: Active</b>\n<b>Reason:</b> <i>{reason}</i>\n<b>Since:</b> <code>{duration} ago</code>")
	afkStatusTemplate      = mustCompileAFKResponse(afkStatusResponse, "reason", "duration")
	afkWelcomeResponse     = savedresponse.NewHTML("☀️ <b>Welcome back! AFK mode turned off.</b>\n<b>Away for:</b> <code>{duration}</code>")
	afkWelcomeTemplate     = mustCompileAFKResponse(afkWelcomeResponse, "duration")
	afkAutoReplyResponse   = savedresponse.NewHTML("🌙 <i>My owner is currently AFK!</i>\n<b>Reason:</b> {reason}\n<b>Since:</b> <code>{duration} ago</code>")
	afkAutoReplyTemplate   = mustCompileAFKResponse(afkAutoReplyResponse, "reason", "duration")
)

func mustCompileAFKResponse(response savedresponse.Response, variables ...string) *savedresponse.CompiledTemplate {
	compiled, err := savedresponse.CompileWithVariables(response, variables...)
	if err != nil {
		panic(fmt.Sprintf("afk: compile static response: %v", err))
	}
	return compiled
}

func afkTemplateVars(reason, duration string) savedresponse.TemplateVars {
	return savedresponse.TemplateVars{Extra: map[string]string{
		"reason": reason, "duration": duration,
	}}
}

const defaultWelcomeDeleteDelay = 0

type afkState struct {
	isAFK  bool
	reason string
	since  time.Time
}

type TelegramService interface {
	SendMessage(context.Context, tg.InputPeerClass, string) (*tg.Message, error)
	DeleteMessage(context.Context, tg.InputPeerClass, []int) error
	GetMessage(context.Context, tg.InputPeerClass, int) (*tg.Message, error)
	IsBotSent(int) bool
}

type Plugin struct {
	db                 Repository
	ownerID            int64
	ownerUsername      string
	svcFunc            func() TelegramService
	resolver           core.PeerResolver
	logger             logging.Logger
	welcomePrivateOnly bool
	welcomeDeleteDelay time.Duration
	stateMu            sync.RWMutex
	native             nativeAFKRuntimeState
	state              atomic.Pointer[afkState]
	autoReply          atomic.Bool
	transitionMu       sync.Mutex
	cooldownMu         sync.Mutex
	cooldownMap        map[[2]int64]*list.Element
	cooldownOrder      list.List
	cooldownDur        time.Duration
	scope              *plugin.Scope
	tasks              tasks.Client
	effectSeq          atomic.Uint64
	delivery           *savedresponse.ResponseDelivery
}

func New(db Repository, ownerID int64, svcFunc func() core.TelegramServicer) *Plugin {
	var service func() TelegramService
	if svcFunc != nil {
		service = func() TelegramService { return svcFunc() }
	}
	return NewWithService(db, ownerID, service)
}

func NewWithService(db Repository, ownerID int64, svcFunc func() TelegramService) *Plugin {
	p := &Plugin{
		db:                 db,
		ownerID:            ownerID,
		svcFunc:            svcFunc,
		cooldownMap:        make(map[[2]int64]*list.Element),
		cooldownDur:        60 * time.Second,
		welcomePrivateOnly: false,
		welcomeDeleteDelay: defaultWelcomeDeleteDelay,
	}
	p.state.Store(&afkState{isAFK: false})
	p.autoReply.Store(true)
	p.delivery = savedresponse.NewResponseDelivery(savedresponse.NewService(nil))
	return p
}

func (p *Plugin) deliverTemplate(
	ctx context.Context,
	response savedresponse.Response,
	compiled *savedresponse.CompiledTemplate,
	vars savedresponse.TemplateVars,
	send func(string) error,
) error {
	if p.delivery == nil {
		return savedresponse.ErrResponseDeliveryUnavailable
	}
	_, err := p.delivery.DeliverCompiled(ctx, response, compiled, vars, savedresponse.DeliverySink{SendText: send})
	return err
}

func (p *Plugin) replyTemplate(
	ctx *core.Context,
	response savedresponse.Response,
	compiled *savedresponse.CompiledTemplate,
	vars savedresponse.TemplateVars,
) error {
	if ctx == nil {
		return fmt.Errorf("afk: response context is nil")
	}
	return p.deliverTemplate(ctx.Ctx, response, compiled, vars, ctx.EditOrReply)
}

func (p *Plugin) sendTemplate(
	ctx context.Context,
	svc TelegramService,
	peer tg.InputPeerClass,
	response savedresponse.Response,
	compiled *savedresponse.CompiledTemplate,
	vars savedresponse.TemplateVars,
) (*tg.Message, error) {
	return p.sendTemplateContext(ctx, svc, peer, response, compiled, vars, core.MessageSendContext{})
}

// sendTemplateContext preserves the inbound message and its forum topic for AFK
// auto-replies. Standalone messages (such as welcome effects) keep the legacy
// transport path. Missing topic support must never send to the wrong topic.
func (p *Plugin) sendTemplateContext(
	ctx context.Context,
	svc TelegramService,
	peer tg.InputPeerClass,
	response savedresponse.Response,
	compiled *savedresponse.CompiledTemplate,
	vars savedresponse.TemplateVars,
	send core.MessageSendContext,
) (*tg.Message, error) {
	if svc == nil {
		return nil, fmt.Errorf("afk: telegram service is unavailable")
	}
	var sent *tg.Message
	err := p.deliverTemplate(ctx, response, compiled, vars, func(text string) error {
		var sendErr error
		if send.ReplyToID > 0 || send.TopicID > 0 {
			if contextual, ok := svc.(core.ContextualMessageServicer); ok {
				sent, sendErr = contextual.SendMessageContext(ctx, peer, text, nil, send)
				return sendErr
			}
			if send.TopicID > 0 {
				return fmt.Errorf("%w: AFK transport cannot preserve forum topic %d", core.ErrUnavailable, send.TopicID)
			}
		}
		// Compatibility for transports without contextual sending in ordinary
		// chats; never fall back after an attempted contextual RPC.
		sent, sendErr = svc.SendMessage(ctx, peer, text)
		return sendErr
	})
	return sent, err
}

func (p *Plugin) Name() string { return "afk" }
func (p *Plugin) Description() string {
	return "Away From Keyboard status manager and intelligent auto-reply system"
}
func (p *Plugin) SetOwnerUsername(username string) {
	p.stateMu.Lock()
	p.ownerUsername = strings.TrimPrefix(username, "@")
	p.stateMu.Unlock()
}
func (p *Plugin) getOwnerUsername() string {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.ownerUsername
}
func (p *Plugin) SetResolver(resolver core.PeerResolver) {
	p.stateMu.Lock()
	p.resolver = resolver
	p.stateMu.Unlock()
}
func (p *Plugin) getResolver() core.PeerResolver {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.resolver
}
func (p *Plugin) SetLogger(logger logging.Logger) {
	if logger == nil {
		logger = logging.Nop()
	}
	p.stateMu.Lock()
	p.logger = logger
	p.stateMu.Unlock()
}
func (p *Plugin) getLogger() logging.Logger {
	if p == nil {
		return logging.Nop()
	}
	p.stateMu.RLock()
	l := p.logger
	p.stateMu.RUnlock()
	if l == nil {
		return logging.Nop()
	}
	return l
}
func (p *Plugin) SetWelcomePrivateOnly(privateOnly bool) {
	p.stateMu.Lock()
	p.welcomePrivateOnly = privateOnly
	p.stateMu.Unlock()
}
func (p *Plugin) isWelcomePrivateOnly() bool {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.welcomePrivateOnly
}

// SetWelcomeDeleteDelay configures how long a welcome-back message remains visible.
// A non-positive delay disables automatic deletion.
func (p *Plugin) SetWelcomeDeleteDelay(delay time.Duration) {
	p.stateMu.Lock()
	p.welcomeDeleteDelay = delay
	p.stateMu.Unlock()
}
func (p *Plugin) getWelcomeDeleteDelay() time.Duration {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.welcomeDeleteDelay
}
func (p *Plugin) SetAutoReply(enabled bool) {
	p.autoReply.Store(enabled)
}

func (p *Plugin) AutoReplyEnabled() bool {
	return p.autoReply.Load()
}

func (p *Plugin) SetCooldown(duration time.Duration) {
	if duration < 0 {
		return
	}
	p.cooldownMu.Lock()
	p.cooldownDur = duration
	if duration == 0 {
		p.cooldownMap = make(map[[2]int64]*list.Element)
		p.cooldownOrder.Init()
	}
	p.cooldownMu.Unlock()
}
func (p *Plugin) InitContext(ctx context.Context) error { return p.loadState(ctx) }

func (p *Plugin) InitScope(ctx context.Context, scope *plugin.Scope) error {
	if scope == nil {
		return fmt.Errorf("afk plugin scope cannot be nil")
	}
	p.stateMu.Lock()
	p.scope = scope
	p.stateMu.Unlock()
	return p.loadState(scope.Context())
}

func (p *Plugin) Init() error {
	return p.validateDependencies()
}

func (p *Plugin) validateDependencies() error { return nil }

func (p *Plugin) loadState(ctx context.Context) error {
	if p.db == nil || p.ownerID == 0 {
		return nil
	}
	status, err := p.db.GetAFK(ctx, p.ownerID)
	if err != nil {
		p.getLogger().Error("failed to load initial AFK status from database",
			logging.Component("afk"),
			logging.Operation("init"),
			logging.Event("afk_load_failed"),
			logging.Correlation(logging.CorrelationID(ctx)),
			logging.Error(err),
		)
		return fmt.Errorf("load AFK state: %w", err)
	}
	if status != nil && status.IsAFK {
		p.state.Store(&afkState{isAFK: true, reason: status.Reason, since: status.Since})
	} else {
		p.state.Store(&afkState{isAFK: false})
	}
	return nil
}

func (p *Plugin) afkDecisionInterested(_ int64) bool {
	state := p.state.Load()
	return state != nil && state.isAFK
}

func (p *Plugin) afkEventInterested(chatID int64) bool {
	return p.afkDecisionInterested(chatID) && p.AutoReplyEnabled()
}

func (p *Plugin) MessageHookPriority() int { return 50 }
func (p *Plugin) MessageHookRegistrations() []core.MessageHookRegistration {
	return []core.MessageHookRegistration{
		{
			Priority: p.MessageHookPriority(),
			Routing: core.MessageHookRouting{
				Lane:      core.MessageHookDecision,
				Interests: []core.MessageHookInterest{{Directions: core.MessageDirectionOutgoing, Peers: core.MessagePeerStable}},
			},
			StateGate: p.afkDecisionInterested,
			Handler:   p.HandleMessageEvent,
		},
		{
			Priority: p.MessageHookPriority(),
			Routing: core.MessageHookRouting{
				Lane: core.MessageHookEvent,
				Interests: []core.MessageHookInterest{
					{Directions: core.MessageDirectionIncoming, Peers: core.MessagePeerPrivate},
					{Directions: core.MessageDirectionIncoming, Peers: core.MessagePeerGroup | core.MessagePeerChannel, RequireMention: true},
					{Directions: core.MessageDirectionIncoming, Peers: core.MessagePeerGroup | core.MessagePeerChannel, RequireReply: true},
				},
			},
			StateGate: p.afkEventInterested,
			Handler:   p.HandleMessageEvent,
		},
	}
}
func (p *Plugin) Capabilities() []execution.Capability {
	return []execution.Capability{{ID: "afk", Name: "AFK", Description: "Away From Keyboard status manager and intelligent auto-reply system", Category: "Utility", Surfaces: execution.SurfaceUserbot}}
}
func (p *Plugin) Commands() []core.Command {
	return []core.Command{{Name: "afk", Description: "Set AFK status with an optional reason, toggle, or off", Usage: ".afk [on|off|status|toggle|reason]", Category: "AFK", Permission: core.PermissionOwner, Surfaces: execution.SurfaceUserbot, Handler: p.handleAFKCommand}}
}

func (p *Plugin) handleAFKCommand(ctx *core.Context) error {
	if len(ctx.Args) == 0 {
		return p.handleToggleAFK(ctx)
	}
	sub := strings.ToLower(ctx.Args[0])
	switch sub {
	case "menu", "panel":
		opened, err := p.openNativeAFK(ctx)
		if opened {
			if err != nil {
				return ctx.Fail(err, "Failed to open AFK menu.")
			}
			return nil
		}
		return ctx.Status("AFK menu unavailable. Use <code>.afk status</code> or <code>.afk on|off</code>.")
	case "off", "disable", "stop":
		dur, changed, err := p.disableAFK(ctx.Ctx)
		if err != nil {
			return ctx.Fail(err, "Failed to deactivate AFK mode.")
		}
		if !changed {
			return ctx.Status("<b>AFK Mode is already inactive.</b>")
		}
		return p.replyTemplate(ctx, afkDeactivatedResponse, afkDeactivatedTemplate, afkTemplateVars("", dur))
	case "status":
		st := p.state.Load()
		if st != nil && st.isAFK {
			return p.replyTemplate(ctx, afkStatusResponse, afkStatusTemplate, afkTemplateVars(st.reason, formatDuration(time.Since(st.since))))
		}
		return ctx.Status("AFK mode is inactive.")
	case "on":
		reason := "Away from keyboard"
		if len(ctx.Args) > 1 {
			reason = strings.TrimSpace(strings.TrimPrefix(ctx.RawArgs, ctx.Args[0]))
		}
		if err := p.enableAFK(ctx.Ctx, reason); err != nil {
			return ctx.Fail(err, "Failed to activate AFK mode.")
		}
		return p.replyTemplate(ctx, afkActivatedResponse, afkActivatedTemplate, afkTemplateVars(reason, ""))
	case "toggle":
		return p.handleToggleAFK(ctx)
	default:
		reason := strings.TrimSpace(ctx.RawArgs)
		if err := p.enableAFK(ctx.Ctx, reason); err != nil {
			return ctx.Fail(err, "Failed to activate AFK mode.")
		}
		return p.replyTemplate(ctx, afkActivatedResponse, afkActivatedTemplate, afkTemplateVars(reason, ""))
	}
}

func (p *Plugin) handleToggleAFK(ctx *core.Context) error {
	const reason = "Away from keyboard"
	dur, enabled, err := p.toggleAFK(ctx.Ctx, reason)
	if err != nil {
		return ctx.Fail(err, "Failed to change AFK mode.")
	}
	if enabled {
		return p.replyTemplate(ctx, afkActivatedResponse, afkActivatedTemplate, afkTemplateVars(reason, ""))
	}
	return p.replyTemplate(ctx, afkDeactivatedResponse, afkDeactivatedTemplate, afkTemplateVars("", dur))
}

func (p *Plugin) toggleAFK(ctx context.Context, reason string) (string, bool, error) {
	p.transitionMu.Lock()
	defer p.transitionMu.Unlock()
	if st := p.state.Load(); st != nil && st.isAFK {
		dur, _, err := p.disableAFKLocked(ctx)
		return dur, false, err
	}
	err := p.enableAFKLocked(ctx, reason)
	return "", true, err
}

func (p *Plugin) enableAFK(ctx context.Context, reason string) error {
	p.transitionMu.Lock()
	defer p.transitionMu.Unlock()
	return p.enableAFKLocked(ctx, reason)
}

func (p *Plugin) enableAFKLocked(ctx context.Context, reason string) error {
	now := time.Now().UTC()
	ownerID := p.ownerID
	if p.db != nil && ownerID != 0 {
		if err := p.db.SetAFK(ctx, ownerID, true, reason); err != nil {
			p.getLogger().Warn("failed to persist AFK status to database",
				logging.Component("afk"),
				logging.Operation("enable"),
				logging.Event("afk_persist_failed"),
				logging.Correlation(logging.CorrelationID(ctx)),
				logging.Error(err),
			)
			return fmt.Errorf("persist AFK enable: %w", err)
		}
	}
	p.stateMu.Lock()
	p.state.Store(&afkState{isAFK: true, reason: reason, since: now})
	p.stateMu.Unlock()
	return nil
}

func (p *Plugin) disableAFK(ctx context.Context) (string, bool, error) {
	p.transitionMu.Lock()
	defer p.transitionMu.Unlock()
	return p.disableAFKLocked(ctx)
}

func (p *Plugin) disableAFKLocked(ctx context.Context) (string, bool, error) {
	st := p.state.Load()
	if st == nil || !st.isAFK {
		return "", false, nil
	}
	dur := formatDuration(time.Since(st.since))
	ownerID := p.ownerID
	if p.db != nil && ownerID != 0 {
		if err := p.db.SetAFK(ctx, ownerID, false, ""); err != nil {
			p.getLogger().Warn("failed to deactivate AFK status in database",
				logging.Component("afk"),
				logging.Operation("disable"),
				logging.Event("afk_deactivate_failed"),
				logging.Correlation(logging.CorrelationID(ctx)),
				logging.Error(err),
			)
			return "", false, fmt.Errorf("persist AFK disable: %w", err)
		}
	}
	p.stateMu.Lock()
	p.state.Store(&afkState{isAFK: false, reason: "", since: st.since})
	p.stateMu.Unlock()
	return dur, true, nil
}

func (p *Plugin) HandleMessageEvent(ctx context.Context, message *core.MessageEnvelope) error {
	if message == nil {
		return nil
	}
	if decision := core.GetMessageDecision(ctx); decision != nil && (decision.IsSuppressedAFK() || decision.IsSuppressedAutomation()) {
		return nil
	}
	ownerID := p.ownerID
	if ownerID == 0 || p.svcFunc == nil {
		return nil
	}
	svc := p.svcFunc()
	if svc == nil {
		return nil
	}

	if message.Outgoing {
		if core.IsAutomatedOutgoingMessage(ctx, message, svc, ownerID) {
			return nil
		}
		if message.IsCommand && strings.EqualFold(message.CommandName, "afk") {
			return nil
		}
		dur, changed, err := p.disableAFK(ctx)
		if err != nil {
			p.getLogger().Warn("failed to auto-deactivate AFK status",
				logging.Component("afk"),
				logging.Operation("message"),
				logging.Event("afk_auto_deactivate_failed"),
				logging.Correlation(logging.CorrelationID(ctx)),
				logging.Error(err),
			)
			return nil
		}
		if !changed {
			return nil
		}
		p.Cleanup(0)
		// Never post a welcome to broadcast channels or a channel of
		// unknown kind; only private dialogs and known groups are eligible.
		if message.IsPrivate() || (message.IsGroup() && !p.isWelcomePrivateOnly()) {
			if err := p.submitWelcomeEffect(ctx, message, dur); err != nil {
				p.getLogger().Warn("AFK welcome effect admission failed",
					logging.Component("afk"),
					logging.Operation("welcome"),
					logging.Event("afk_welcome_admission_failed"),
					logging.Correlation(logging.CorrelationID(ctx)),
					logging.Error(err),
					logging.Int64("chat_id", message.ChatID),
				)
			}
		}
		return nil
	}

	st := p.state.Load()
	if st == nil || !st.isAFK || !p.AutoReplyEnabled() {
		return nil
	}
	// A PeerChannel is not sufficient proof that this is a megagroup.
	// Broadcast posts and anonymous/channel identities must never trigger
	// personal AFK auto-replies, even with Mentioned=true.
	if (!message.IsPrivate() && !message.IsGroup()) ||
		(message.SenderPeer.ID != 0 && !message.SenderPeer.IsUser()) {
		return nil
	}
	if p.getOwnerUsername() == "" && message.Self.Username != "" {
		p.SetOwnerUsername(message.Self.Username)
	}
	senderID := message.Sender.ID
	if senderID == 0 {
		senderID = message.SenderPeer.ID
	}
	if senderID == 0 && message.IsPrivate() {
		senderID = message.ChatID
	}
	if senderID == 0 || senderID == ownerID || message.Sender.IsBot {
		return nil
	}
	chatID := message.ChatID
	if chatID == 0 {
		return nil
	}

	shouldReply := false
	if message.IsPrivate() {
		if message.ChatID == ownerID {
			return nil
		}
		shouldReply = true
	} else if message.IsGroup() {
		shouldReply = message.Mentioned ||
			message.MentionsUser(ownerID) ||
			message.MentionsUsername(p.getOwnerUsername())

		if !shouldReply && message.ReplyToID != 0 && !message.ReplyIsTopicRoot &&
			(message.ReplyPeer.ID == 0 || message.ReplyPeer.SameIdentity(message.Peer)) {
			if p.isCooldownActive(chatID, senderID) {
				return nil
			}
			peer := p.resolveEnvelopePeer(ctx, message)
			if peer != nil {
				repliedMsg, err := svc.GetMessage(ctx, peer, message.ReplyToID)
				if err == nil && repliedMsg != nil && (repliedMsg.Out || extractSenderID(repliedMsg) == ownerID) {
					shouldReply = true
				}
			}
		}
	}
	if !shouldReply {
		return nil
	}
	if !p.checkAndSetCooldown(chatID, senderID) {
		return nil
	}
	peer := p.resolveEnvelopePeer(ctx, message)
	if peer == nil {
		p.rollbackCooldown(chatID, senderID)
		return nil
	}
	sinceStr := formatDuration(time.Since(st.since))
	if _, err := p.sendTemplateContext(ctx, svc, peer, afkAutoReplyResponse, afkAutoReplyTemplate, afkTemplateVars(st.reason, sinceStr), core.MessageSendContext{ReplyToID: message.ID, TopicID: message.TopicID}); err != nil {
		p.rollbackCooldown(chatID, senderID)
		p.getLogger().Warn("failed to send AFK auto-reply",
			logging.Component("afk"),
			logging.Operation("autoreply"),
			logging.Event("afk_autoreply_failed"),
			logging.Correlation(logging.CorrelationID(ctx)),
			logging.Error(err),
			logging.Int64("chat_id", chatID),
			logging.Int64("sender_id", senderID),
		)
	}
	return nil
}
func (p *Plugin) sendWelcome(ctx context.Context, svc TelegramService, message *core.MessageEnvelope, dur string, scope *plugin.Scope) error {
	peer := p.resolveEnvelopePeer(ctx, message)
	if peer == nil {
		p.getLogger().Warn("failed to resolve welcome back peer; sending to Saved Messages",
			logging.Component("afk"),
			logging.Operation("welcome"),
			logging.Event("afk_welcome_peer_fallback"),
			logging.Correlation(logging.CorrelationID(ctx)),
			logging.Int64("chat_id", message.ChatID),
		)
		peer = &tg.InputPeerSelf{}
	}
	sent, err := p.sendTemplate(ctx, svc, peer, afkWelcomeResponse, afkWelcomeTemplate, afkTemplateVars("", dur))
	if err != nil {
		if ctx.Err() == nil {
			p.getLogger().Warn("failed to send welcome back message",
				logging.Component("afk"),
				logging.Operation("welcome"),
				logging.Event("afk_welcome_send_failed"),
				logging.Correlation(logging.CorrelationID(ctx)),
				logging.Error(err),
			)
		}
		return err
	}
	if sent != nil && sent.ID > 0 && ctx.Err() == nil {
		p.deleteWelcomeAfterInScope(scope, svc, peer, sent.ID)
	}
	return nil
}

func (p *Plugin) deleteWelcomeAfter(svc TelegramService, peer tg.InputPeerClass, messageID int) {
	p.stateMu.RLock()
	scope := p.scope
	p.stateMu.RUnlock()
	p.deleteWelcomeAfterInScope(scope, svc, peer, messageID)
}

func (p *Plugin) deleteWelcomeAfterInScope(scope *plugin.Scope, svc TelegramService, peer tg.InputPeerClass, messageID int) {
	delay := p.getWelcomeDeleteDelay()
	if delay <= 0 || svc == nil || peer == nil || messageID <= 0 || scope == nil {
		return
	}

	if err := scope.Go(func(scopeCtx context.Context) {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-scopeCtx.Done():
			return
		}

		deleteCtx, cancel := context.WithTimeout(scopeCtx, 15*time.Second)
		defer cancel()
		if err := svc.DeleteMessage(deleteCtx, peer, []int{messageID}); err != nil {
			if deleteCtx.Err() == nil {
				p.getLogger().Warn("failed to auto-delete welcome back message",
					logging.Component("afk"),
					logging.Operation("welcome_cleanup"),
					logging.Event("afk_welcome_delete_failed"),
					logging.Correlation(logging.CorrelationID(deleteCtx)),
					logging.Int("message_id", messageID),
					logging.Error(err),
				)
			}
		}
	}); err != nil {
		p.getLogger().Debug("welcome back deletion not scheduled",
			logging.Component("afk"),
			logging.Operation("welcome_cleanup"),
			logging.Event("afk_welcome_delete_unscheduled"),
			logging.Int("message_id", messageID),
			logging.Error(err),
		)
	}
}

func (p *Plugin) resolveEnvelopePeer(ctx context.Context, message *core.MessageEnvelope) tg.InputPeerClass {
	if message == nil {
		return nil
	}
	if peer, err := message.Peer.InputPeer(); err == nil && peer != nil {
		return peer
	}
	resolver := p.getResolver()
	if resolver == nil || message.Peer.ID == 0 {
		return nil
	}
	switch message.Peer.Kind {
	case core.PeerKindUser:
		if peer, _, err := resolver.ResolveUser(ctx, strconv.FormatInt(message.Peer.ID, 10)); err == nil {
			if userPeer, ok := peer.(*tg.InputPeerUser); ok && userPeer.AccessHash != 0 {
				return userPeer
			}
		}
	case core.PeerKindChat:
		return &tg.InputPeerChat{ChatID: message.Peer.ID}
	case core.PeerKindChannel:
		if peer, err := resolver.ResolveChat(ctx, fmt.Sprintf("-100%d", message.Peer.ID)); err == nil {
			if channelPeer, ok := peer.(*tg.InputPeerChannel); ok && channelPeer.AccessHash != 0 {
				return channelPeer
			}
		}
	}
	return nil
}

func extractSenderID(msg *tg.Message) int64 {
	if msg == nil {
		return 0
	}
	if msg.FromID != nil {
		switch p := msg.FromID.(type) {
		case *tg.PeerUser:
			return p.UserID
		case *tg.PeerChannel:
			return p.ChannelID
		case *tg.PeerChat:
			return p.ChatID
		}
	}
	if !msg.Out {
		if u, ok := msg.PeerID.(*tg.PeerUser); ok {
			return u.UserID
		}
	}
	return 0
}
func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	hours := d / time.Hour
	d -= hours * time.Hour
	mins := d / time.Minute
	d -= mins * time.Minute
	secs := d / time.Second
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if mins > 0 {
		parts = append(parts, fmt.Sprintf("%dm", mins))
	}
	if secs > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", secs))
	}
	return strings.Join(parts, " ")
}
