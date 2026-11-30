package command

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/assistant/interaction"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/savedresponse"
	"github.com/inipew/goultroid/internal/tasks"
)

const (
	assistantSavedResponseTimeout    = 2 * time.Minute
	assistantGroupQueueTimeout       = 10 * time.Second
	assistantGroupExecutionTimeout   = 30 * time.Second
	assistantSavedResponseMetricName = "savedresponse"
)

var (
	// ErrUnknownCommand indicates no registered handler matched the requested command.
	ErrUnknownCommand = errors.New("assistant/command: unknown command")
	// ErrTasksNotConfigured indicates a resource-bearing Assistant command cannot
	// be admitted through the shared TaskEngine execution authority.
	ErrTasksNotConfigured = errors.New("assistant/command: task client is required for command execution")
)

// Context provides the command arguments, sender coordinates, and interaction primitives.
type Context struct {
	Ctx         context.Context
	SenderID    int64
	Peer        tg.InputPeerClass
	Command     string
	Args        []string
	Interaction interaction.MessageInteraction
}

// MessageContext carries transport-derived message and chat identity into the
// canonical core.Context. Production Assistant ingress should populate Chat
// from Telegram entities so PeerChannel can be distinguished as supergroup or
// broadcast channel instead of guessing from the input-peer class alone.
type MessageContext struct {
	Chat             core.Chat
	MessageID        int
	ReplyToMessageID int
	ReplyPeer        core.PeerRef
	ReplyIsTopicRoot bool
	TopicID          int
	Media            *core.MediaInfo
	GroupedID        int64
	Entities         []tg.MessageEntityClass
	Self             core.User
	MentionedSelf    bool
	Mentions         []core.MessageMention
}

// Reply sends a formatted response to the command originator.
func (c *Context) Reply(text string, markup tg.ReplyMarkupClass) (*tg.Message, error) {
	if c.Interaction == nil || c.Peer == nil {
		return nil, interaction.ErrInvalidTarget
	}
	return c.Interaction.SendMessage(c.Ctx, c.Peer, text, markup)
}

// Handler defines the function signature for an assistant bot command handler.
type Handler func(c *Context) error

// Router is the Assistant transport dispatcher. The canonical command registry
// remains core.Router; handlers here are restricted to Assistant presentation
// commands such as /start and are not an alternate plugin command registry.
type Router struct {
	presentationHandlers map[string]Handler
	coreRouter           *core.Router
	executor             *core.CommandExecutor
	tasks                tasks.Client
	delayedActions       core.DelayedActionScheduler
	groupRoles           core.GroupRoleResolver
	groupQuery           GroupQueryReader
	groupMutation        GroupMutationExecutor
	peerResolver         core.PeerResolver
	groupState           core.GroupStateStore
	botUsername          atomic.Value // string
	ownerID              int64
	sudoGetter           func() []int64
	metrics              core.MetricsCollector
	savedBindings        *savedresponse.BindingService
	savedDelivery        *savedresponse.ResponseDelivery
	logger               logging.Logger
	taskSeq              atomic.Uint64
}

// NewRouter creates an initialized command Router.
func NewRouter(logger logging.Logger) *Router {
	if logger == nil {
		logger = logging.Nop()
	}
	return &Router{
		presentationHandlers: make(map[string]Handler),
		logger:               logger,
	}
}

// SetTasks attaches the shared TaskEngine client used by canonical Assistant
// commands. Resource-bearing commands fail closed when this dependency is absent.
func (r *Router) SetTasks(client tasks.Client) { r.tasks = client }

// SetCommandExecutor installs the application-owned canonical command executor.
// Production Assistant wiring shares the exact executor used by the userbot.
func (r *Router) SetCommandExecutor(executor *core.CommandExecutor) {
	r.executor = executor
}

func (r *Router) SetDelayedActions(scheduler core.DelayedActionScheduler) {
	r.delayedActions = scheduler
}

// SetGroupRoleResolver installs the lazy chat-scoped Telegram role resolver.
// P7-C decides which commands require admission-time/fresh authorization.
func (r *Router) SetGroupRoleResolver(resolver core.GroupRoleResolver) {
	r.groupRoles = resolver
}

// SetGroupQueryReader installs the managed read-only Telegram query surface used
// by manager canaries such as /chatinfo.
func (r *Router) SetGroupQueryReader(reader GroupQueryReader) {
	r.groupQuery = reader
}

// SetGroupMutationExecutor installs the managed P7-G Telegram mutation boundary.
func (r *Router) SetGroupMutationExecutor(executor GroupMutationExecutor) {
	r.groupMutation = executor
}

// SetPeerResolver installs the canonical feature-facing peer resolver.
func (r *Router) SetPeerResolver(resolver core.PeerResolver) {
	r.peerResolver = resolver
}

// SetGroupStateStore installs the durable chat-scoped manager state boundary.
func (r *Router) SetGroupStateStore(store core.GroupStateStore) {
	r.groupState = store
}

// SetBotUsername sets the authenticated Assistant bot username used to validate
// /command@botusername targeting. Empty usernames fail closed for suffixed commands.
func (r *Router) SetBotUsername(username string) {
	username = strings.TrimSpace(strings.TrimPrefix(username, "@"))
	r.botUsername.Store(strings.ToLower(username))
}

func (r *Router) botUsernameValue() string {
	value := r.botUsername.Load()
	if value == nil {
		return ""
	}
	username, _ := value.(string)
	return username
}

// BotUsername returns the normalized authenticated Assistant username used by
// transport context extraction and targeted-command validation.
func (r *Router) BotUsername() string { return r.botUsernameValue() }

// NormalizeCommandToken validates an optional @botusername suffix and returns
// the canonical lower-case slash command. Suffixed commands fail closed until
// the authenticated bot username is known.
func (r *Router) NormalizeCommandToken(token string) (string, bool) {
	cmd := strings.ToLower(strings.TrimSpace(token))
	if !strings.HasPrefix(cmd, "/") {
		return "", false
	}
	if atIdx := strings.Index(cmd, "@"); atIdx != -1 {
		target := strings.TrimSpace(strings.TrimPrefix(cmd[atIdx+1:], "@"))
		botUsername := r.botUsernameValue()
		if target == "" || botUsername == "" || !strings.EqualFold(target, botUsername) {
			return "", false
		}
		cmd = cmd[:atIdx]
	}
	return cmd, true
}

// SetOwner configures the owner identity and optional sudo getter for permission enforcement.
func (r *Router) SetOwner(ownerID int64, sudoGetter func() []int64) {
	r.ownerID = ownerID
	r.sudoGetter = sudoGetter
}

// SetMetricsCollector configures optional runtime metrics collection.
func (r *Router) SetMetricsCollector(m core.MetricsCollector) {
	r.metrics = m
}

// SetSavedResponseBindings installs the canonical persistent SavedResponse
// surface-binding service and shared bounded delivery lifecycle.
func (r *Router) SetSavedResponseBindings(bindings *savedresponse.BindingService, delivery *savedresponse.ResponseDelivery) {
	r.savedBindings = bindings
	r.savedDelivery = delivery
}

// OwnerID returns the configured owner ID.
func (r *Router) OwnerID() int64 {
	return r.ownerID
}

// SetCoreRouter attaches the canonical core.Router as the authoritative command source.
func (r *Router) SetCoreRouter(router *core.Router) {
	r.coreRouter = router
}

// CoreRouter returns the attached canonical core.Router.
func (r *Router) CoreRouter() *core.Router {
	return r.coreRouter
}

// Register attaches an Assistant presentation handler. It is intentionally
// separate from plugin/core command registration and should only be used for
// transport-specific UI entry points such as /start.
func (r *Router) Register(cmd string, handler Handler) {
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	if !strings.HasPrefix(cmd, "/") {
		cmd = "/" + cmd
	}
	r.presentationHandlers[cmd] = handler
}

func (r *Router) findCommand(name string) (core.Command, bool) {
	if r.coreRouter != nil {
		return r.coreRouter.Find(name)
	}
	return core.Command{}, false
}

func taskResultError(res tasks.TaskResult) error {
	if res.IsSuccess() {
		return nil
	}
	if res.Failure.Message != "" {
		return errors.New(res.Failure.Message)
	}
	return fmt.Errorf("assistant/command: task %s finished with outcome %s (%s)", res.TaskID, res.Outcome, res.Cause)
}

func authorizeContextualGroup(
	coreCtx *core.Context,
	requirement core.GroupAuthorizationRequirement,
	fresh bool,
) error {
	if !requirement.Required() {
		return nil
	}
	snapshot, err := coreCtx.ResolveGroupActor(fresh)
	if err != nil {
		return err
	}
	return requirement.Authorize(snapshot.Principal)
}

func sendContextualGroupFeedback(
	ctx context.Context,
	inter interaction.MessageInteraction,
	peer tg.InputPeerClass,
	err error,
) {
	if err == nil || inter == nil || peer == nil {
		return
	}
	if core.UserErrorWasPresented(err) {
		return
	}
	switch {
	case errors.Is(err, core.ErrGroupAuthorizationDenied),
		errors.Is(err, core.ErrGroupOnly),
		errors.Is(err, core.ErrUnsupported),
		errors.Is(err, core.ErrUnavailable),
		errors.Is(err, core.ErrResourceLimit):
		_, _ = inter.SendMessage(ctx, peer, core.UserMessage(err), nil)
	}
}

func (r *Router) executeCanonicalDirect(cmd core.Command, coreCtx *core.Context, cmdName string) error {
	if r.executor != nil {
		return r.executor.Execute(coreCtx, cmd)
	}
	handler := core.FilterMiddlewareForSource(cmd, core.ExecutionAssistant)(cmd.Handler)
	start := time.Now()
	err := handler(coreCtx)
	if r.metrics != nil {
		r.metrics.RecordCommand(cmdName, time.Since(start), err)
	}
	return err
}

func (r *Router) executeCanonicalTask(ctx context.Context, senderID int64, cmd core.Command, coreCtx *core.Context, cmdName string) error {
	requiresGroupAuthorization := cmd.GroupAuthorization.Required()
	if r.tasks == nil {
		// Lightweight callers without TaskEngine may execute only commands that
		// carry neither resources nor contextual authorization. Production
		// Assistant wiring always supplies TaskEngine.
		if len(cmd.Resources) > 0 || requiresGroupAuthorization {
			return ErrTasksNotConfigured
		}
		return r.executeCanonicalDirect(cmd, coreCtx, cmdName)
	}

	sequence := r.taskSeq.Add(1)
	taskID := tasks.TaskID(fmt.Sprintf("assistant:%d:%d", senderID, sequence))
	correlationID := coreCtx.CorrelationID
	if correlationID == "" {
		correlationID = logging.NewCorrelationID()
	}
	taskCtx := logging.WithCorrelationID(ctx, correlationID)
	orderingKey := correlationID
	quotaOwner := tasks.OwnerID(fmt.Sprintf("assistant:user:%d", senderID))
	var queueDeadline time.Time
	executionTimeout := cmd.Timeout
	if coreCtx.IsManagerGroup() && coreCtx.Chat != nil && coreCtx.Chat.ID > 0 {
		orderingKey = core.GroupOrderingKey(coreCtx.Chat.ID, coreCtx.TopicID())
		quotaOwner = tasks.OwnerID(fmt.Sprintf("telegram:chat:%d", coreCtx.Chat.ID))
		queueDeadline = time.Now().Add(assistantGroupQueueTimeout)
		if executionTimeout <= 0 {
			executionTimeout = assistantGroupExecutionTimeout
		}
	}
	var freshAuthorizationError chan error
	if requiresGroupAuthorization {
		freshAuthorizationError = make(chan error, 1)
	}

	ticket, err := r.tasks.Submit(taskCtx, tasks.WorkSpec{
		ID:               taskID,
		Scope:            cmd.Scope,
		QuotaOwner:       quotaOwner,
		Pool:             "interactive",
		Class:            tasks.PriorityInteractive,
		OrderingKey:      orderingKey,
		QueueDeadline:    queueDeadline,
		ExecutionTimeout: executionTimeout,
		Resources:        append([]tasks.ResourceRequirement(nil), cmd.Resources...),
		Handler: func(taskCtx context.Context) error {
			runCtx, cancel := context.WithCancel(taskCtx)
			defer cancel()
			stopWatching := context.AfterFunc(ctx, cancel)
			defer stopWatching()

			execCtx := *coreCtx
			execCtx.Ctx = logging.WithCorrelationID(runCtx, correlationID)
			execCtx.CorrelationID = correlationID
			admitGroupMutationExecution(&execCtx)
			if requiresGroupAuthorization {
				start := time.Now()
				if authErr := authorizeContextualGroup(&execCtx, cmd.GroupAuthorization, true); authErr != nil {
					freshAuthorizationError <- authErr
					if r.metrics != nil {
						r.metrics.RecordCommand(cmdName, time.Since(start), authErr)
					}
					return authErr
				}
			}
			return r.executeCanonicalDirect(cmd, &execCtx, cmdName)
		},
	})
	if err != nil {
		return err
	}

	res, waitErr := ticket.Wait(ctx)
	if waitErr != nil {
		_, _ = r.tasks.Cancel(ticket.TaskID(), tasks.CauseTimeout)
		return waitErr
	}
	if !res.IsSuccess() && freshAuthorizationError != nil {
		select {
		case authErr := <-freshAuthorizationError:
			return authErr
		default:
		}
	}
	return taskResultError(res)
}

func (r *Router) executeSavedResponseBinding(
	ctx context.Context,
	senderID int64,
	peer tg.InputPeerClass,
	inter interaction.MessageInteraction,
	commandName string,
	messageContext MessageContext,
) (bool, error) {
	if r.savedBindings == nil {
		return false, nil
	}

	prepared, err := r.savedBindings.Prepare(ctx, savedresponse.SurfaceAssistantCommand, commandName)
	switch {
	case err == nil:
	case errors.Is(err, savedresponse.ErrBindingNotFound),
		errors.Is(err, savedresponse.ErrBindingDisabled),
		errors.Is(err, savedresponse.ErrInvalidBinding):
		return false, nil
	default:
		return true, err
	}
	if r.savedDelivery == nil {
		return true, savedresponse.ErrResponseDeliveryUnavailable
	}
	if r.tasks == nil {
		return true, ErrTasksNotConfigured
	}

	chatID := extractChatIDFromInputPeer(peer)
	if chatID == 0 {
		chatID = senderID
	}
	pool := tasks.PoolID("interactive")
	resources := make([]tasks.ResourceRequirement, 0, 1)
	if prepared.HasMedia() {
		// Media materialization/upload can occupy a worker for much longer than
		// a text response. Keep interactive priority while using the general
		// worker pool plus the shared media resource budget.
		pool = tasks.PoolID("general")
		resources = append(resources, tasks.ResourceRequirement{Name: "media", Amount: 1})
	}

	orderingKey := fmt.Sprintf("assistant:savedresponse:%d", chatID)
	quotaOwner := tasks.OwnerID(fmt.Sprintf("assistant:user:%d", senderID))
	var queueDeadline time.Time
	if (&messageContext.Chat).IsManagerGroup() {
		orderingKey = core.GroupOrderingKey(chatID, messageContext.TopicID)
		quotaOwner = tasks.OwnerID(fmt.Sprintf("telegram:chat:%d", chatID))
		queueDeadline = time.Now().Add(assistantGroupQueueTimeout)
	}
	sendContext := core.MessageSendContext{ReplyToID: messageContext.MessageID, TopicID: messageContext.TopicID}

	sequence := r.taskSeq.Add(1)
	taskID := tasks.TaskID(fmt.Sprintf("assistant:savedresponse:%d:%d", senderID, sequence))
	taskCtx := ctx
	if logging.CorrelationID(taskCtx) == "" {
		taskCtx = logging.WithCorrelationID(taskCtx, logging.NewCorrelationID())
	}
	ticket, err := r.tasks.Submit(taskCtx, tasks.WorkSpec{
		ID:               taskID,
		Scope:            prepared.Scope(),
		QuotaOwner:       quotaOwner,
		Pool:             pool,
		Class:            tasks.PriorityInteractive,
		OrderingKey:      orderingKey,
		QueueDeadline:    queueDeadline,
		ExecutionTimeout: assistantSavedResponseTimeout,
		Resources:        resources,
		Handler: func(taskCtx context.Context) (runErr error) {
			runCtx, cancel := context.WithCancel(taskCtx)
			defer cancel()
			stopWatching := context.AfterFunc(ctx, cancel)
			defer stopWatching()

			start := time.Now()
			defer func() {
				if r.metrics != nil {
					r.metrics.RecordCommand(assistantSavedResponseMetricName, time.Since(start), runErr)
				}
			}()

			resolved, resolveErr := r.savedBindings.ResolvePrepared(runCtx, prepared)
			if resolveErr != nil {
				return resolveErr
			}
			vars := savedresponse.TemplateVars{
				UserID: senderID,
				ChatID: chatID,
				Now:    time.Now(),
			}
			stage, deliveryErr := r.savedDelivery.Deliver(
				runCtx,
				resolved.Resolved.Response,
				vars,
				savedresponse.DeliverySink{
					SendMedia: func(mediaType, path, caption string) error {
						if inter == nil || peer == nil {
							return interaction.ErrInvalidTarget
						}
						if contextual, ok := inter.(interface {
							SendMediaContext(context.Context, tg.InputPeerClass, string, string, string, core.MessageSendContext) (*tg.Message, error)
						}); ok {
							_, sendErr := contextual.SendMediaContext(runCtx, peer, mediaType, path, caption, sendContext)
							return sendErr
						}
						if sendContext.TopicID > 0 {
							return fmt.Errorf("%w: saved response transport cannot preserve forum topic %d", core.ErrUnavailable, sendContext.TopicID)
						}
						_, sendErr := inter.SendMedia(runCtx, peer, mediaType, path, caption)
						return sendErr
					},
					SendText: func(text string) error {
						if inter == nil || peer == nil {
							return interaction.ErrInvalidTarget
						}
						if contextual, ok := inter.(interface {
							SendMessageContext(context.Context, tg.InputPeerClass, string, tg.ReplyMarkupClass, core.MessageSendContext) (*tg.Message, error)
						}); ok {
							_, sendErr := contextual.SendMessageContext(runCtx, peer, text, nil, sendContext)
							return sendErr
						}
						if sendContext.TopicID > 0 {
							return fmt.Errorf("%w: saved response transport cannot preserve forum topic %d", core.ErrUnavailable, sendContext.TopicID)
						}
						_, sendErr := inter.SendMessage(runCtx, peer, text, nil)
						return sendErr
					},
				},
			)
			if deliveryErr != nil {
				return fmt.Errorf("assistant/command: saved response delivery stage %d: %w", stage, deliveryErr)
			}
			return nil
		},
	})
	if err != nil {
		return true, err
	}

	res, waitErr := ticket.Wait(ctx)
	if waitErr != nil {
		_, _ = r.tasks.Cancel(ticket.TaskID(), tasks.CauseTimeout)
		return true, waitErr
	}
	return true, taskResultError(res)
}

// DispatchMessageContext preserves authoritative chat kind and topic metadata
// from the Assistant update boundary.
func (r *Router) DispatchMessageContext(
	ctx context.Context,
	senderID int64,
	peer tg.InputPeerClass,
	messageText string,
	messageContext MessageContext,
	inter interaction.MessageInteraction,
) error {
	if messageContext.Chat.ID == 0 {
		return fmt.Errorf("%w: Assistant message context requires chat identity", core.ErrInvalidArguments)
	}
	return r.dispatch(ctx, senderID, peer, messageText, messageContext, inter)
}

func (r *Router) dispatch(
	ctx context.Context,
	senderID int64,
	peer tg.InputPeerClass,
	messageText string,
	messageContext MessageContext,
	inter interaction.MessageInteraction,
) error {
	fields := strings.Fields(strings.TrimSpace(messageText))
	if len(fields) == 0 {
		return nil
	}

	cmdRaw, targeted := r.NormalizeCommandToken(fields[0])
	if !targeted {
		return nil
	}

	cmdCtx := &Context{
		Ctx:         ctx,
		SenderID:    senderID,
		Peer:        peer,
		Command:     cmdRaw,
		Args:        fields[1:],
		Interaction: inter,
	}

	cmdNameClean := strings.TrimPrefix(cmdRaw, "/")

	// Explicit presentation cutovers may shadow canonical execution while the
	// canonical command remains authoritative for discovery and Telegram menus.
	// An override is valid only while that canonical Assistant command exists.
	if handler, ok := r.presentationOverride(cmdRaw); ok {
		cmd, exists := r.findCommand(cmdNameClean)
		if !exists || cmd.Handler == nil || !cmd.IsAvailableOn(execution.SourceAssistant) {
			return fmt.Errorf("%w: %s", ErrUnknownCommand, cmdRaw)
		}
		r.logger.Debug("assistant: executing canonical presentation override",
			logging.Component("assistant"),
			logging.Operation("command"),
			logging.Event("presentation_override"),
			logging.String("command", cmdRaw),
			logging.Int64("sender_id", senderID),
		)
		start := time.Now()
		err := handler(cmdCtx)
		if r.metrics != nil {
			r.metrics.RecordCommand(cmdNameClean, time.Since(start), err)
		}
		return err
	}

	// Primary path: canonical command lookup from core.Router.
	if cmd, ok := r.findCommand(cmdNameClean); ok && cmd.Handler != nil {
		if !cmd.IsAvailableOn(execution.SourceAssistant) {
			return fmt.Errorf("%w: %s", ErrUnknownCommand, cmdRaw)
		}

		var sudoList []int64
		if r.sudoGetter != nil {
			sudoList = r.sudoGetter()
		}
		perms := core.NewPermissions(r.ownerID, sudoList)
		isOwner := perms.IsOwner(senderID)
		isSudo := perms.IsSudo(senderID)
		effectivePermission := cmd.EffectivePermission(core.ExecutionAssistant)

		chat := messageContext.Chat
		if chat.Type == "" && chat.ID == senderID {
			chat.Type = string(core.ChatKindPrivate)
		}

		principal := &core.Principal{
			UserID:  senderID,
			IsOwner: isOwner,
			IsSudo:  isSudo,
			Level:   perms.Level(senderID),
		}

		assistantSvc := &assistantServicerAdapter{
			inter:         inter,
			groupQuery:    r.groupQuery,
			groupMutation: r.groupMutation,
			mutationContext: GroupMutationContext{
				ActorID: senderID,
				ChatID:  chat.ID,
				Kind:    chat.Kind(),
			},
		}

		correlationID := logging.NewCorrelationID()
		ctx = logging.WithCorrelationID(ctx, correlationID)
		coreCtx := &core.Context{
			Ctx:           ctx,
			CorrelationID: correlationID,
			Source:        core.ExecutionAssistant,
			Command:       cmdNameClean,
			Args:          fields[1:],
			RawArgs:       strings.Join(fields[1:], " "),
			PeerID:        peer,
			Message: &core.Message{
				ID:               messageContext.MessageID,
				SenderID:         senderID,
				TopicID:          messageContext.TopicID,
				Text:             strings.TrimSpace(messageText),
				ReplyToID:        messageContext.ReplyToMessageID,
				ReplyPeer:        messageContext.ReplyPeer,
				ReplyIsTopicRoot: messageContext.ReplyIsTopicRoot,
				MentionedSelf:    messageContext.MentionedSelf,
				Media:            messageContext.Media,
				GroupedID:        messageContext.GroupedID,
				Entities:         append([]tg.MessageEntityClass(nil), messageContext.Entities...),
			},
			Sender:         &core.User{ID: senderID},
			Self:           &core.User{ID: messageContext.Self.ID, Username: messageContext.Self.Username, IsBot: messageContext.Self.IsBot},
			Chat:           &chat,
			Perms:          perms,
			Principal:      principal,
			GroupRoles:     r.groupRoles,
			Resolver:       r.peerResolver,
			Telegram:       assistantTelegramCapabilities(assistantSvc),
			DelayedActions: r.delayedActions,
		}
		core.AttachGroupStateStore(coreCtx, r.groupState)

		if admissionErr := core.PreflightCommand(coreCtx, cmd, core.ExecutionAssistant); admissionErr != nil {
			switch {
			case errors.Is(admissionErr, core.ErrInvocationDenied):
				r.logger.Debug("assistant: command invocation denied",
					logging.Component("assistant"),
					logging.Operation("command"),
					logging.Event("command_invocation_denied"),
					logging.String("command", cmdNameClean),
					logging.Int64("sender_id", senderID),
					logging.String("policy", cmd.EffectiveInvocation(core.ExecutionAssistant).String()),
				)
				if inter != nil && peer != nil {
					_, _ = inter.SendMessage(ctx, peer, "⛔ <i>This command cannot be invoked by this account.</i>", nil)
				}
				return nil
			case errors.Is(admissionErr, core.ErrGroupOnly):
				sendContextualGroupFeedback(ctx, inter, peer, admissionErr)
				return admissionErr
			case errors.Is(admissionErr, core.ErrPermissionDenied):
				if (effectivePermission == core.PermissionOwner || effectivePermission == core.PermissionSudo) && r.ownerID == 0 {
					r.logger.Warn("assistant: owner_id not configured, rejecting privileged command",
						logging.Component("assistant"),
						logging.Operation("command"),
						logging.Event("owner_not_configured"),
						logging.String("command", cmdNameClean),
						logging.Int64("sender_id", senderID),
					)
					if inter != nil && peer != nil {
						_, _ = inter.SendMessage(ctx, peer, "⛔ <i>Privileged commands are disabled: bot owner is not configured.</i>", nil)
					}
					return nil
				}
				switch effectivePermission {
				case core.PermissionOwner:
					r.logger.Warn("assistant: permission denied for command",
						logging.Component("assistant"),
						logging.Operation("command"),
						logging.Event("permission_denied"),
						logging.String("command", cmdNameClean),
						logging.Int64("sender_id", senderID),
					)
					if inter != nil && peer != nil {
						_, _ = inter.SendMessage(ctx, peer, "⛔ <i>This command is restricted to the bot owner.</i>", nil)
					}
				case core.PermissionSudo:
					r.logger.Warn("assistant: sudo permission required for command",
						logging.Component("assistant"),
						logging.Operation("command"),
						logging.Event("sudo_required"),
						logging.String("command", cmdNameClean),
						logging.Int64("sender_id", senderID),
					)
					if inter != nil && peer != nil {
						_, _ = inter.SendMessage(ctx, peer, "⛔ <i>This command requires sudo privileges.</i>", nil)
					}
				}
				return nil
			default:
				return admissionErr
			}
		}

		if cmd.GroupAuthorization.Required() {
			if r.tasks == nil {
				return ErrTasksNotConfigured
			}
			if authErr := authorizeContextualGroup(coreCtx, cmd.GroupAuthorization, false); authErr != nil {
				r.logger.Debug("assistant: contextual group authorization preflight denied",
					logging.Component("assistant"),
					logging.Operation("command"),
					logging.Event("group_auth_denied"),
					logging.String("command", cmdNameClean),
					logging.Int64("sender_id", senderID),
					logging.String("required_role", cmd.GroupAuthorization.Level.String()),
					logging.Error(authErr),
				)
				sendContextualGroupFeedback(ctx, inter, peer, authErr)
				return authErr
			}
		}

		execErr := r.executeCanonicalTask(ctx, senderID, cmd, coreCtx, cmdNameClean)
		if cmd.GroupAuthorization.Required() && execErr != nil {
			sendContextualGroupFeedback(ctx, inter, peer, execErr)
		}
		return execErr
	}

	// Presentation-only fallbacks such as /start stay reserved ahead of
	// persistent dynamic aliases; this keeps shell entry points authoritative.
	if handler, ok := r.presentationHandlers[cmdRaw]; ok {
		r.logger.Debug("assistant: executing presentation command",
			logging.Component("assistant"),
			logging.Operation("command"),
			logging.Event("presentation_command"),
			logging.String("command", cmdRaw),
			logging.Int64("sender_id", senderID),
		)
		start := time.Now()
		err := handler(cmdCtx)
		if r.metrics != nil {
			r.metrics.RecordCommand(cmdNameClean, time.Since(start), err)
		}
		return err
	}

	if handled, err := r.executeSavedResponseBinding(ctx, senderID, peer, inter, cmdNameClean, messageContext); handled {
		return err
	}

	return fmt.Errorf("%w: %s", ErrUnknownCommand, cmdRaw)
}
