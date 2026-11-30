package core

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/inipew/goultroid/internal/logging"
)

// Middleware wraps a CommandHandler, providing pre/post processing hooks.
type Middleware func(next CommandHandler) CommandHandler

// Chain compiles a slice of Middlewares into a single wrapper.
type Chain struct {
	middlewares []Middleware
}

// NewChain initializes a new Middleware Chain.
func NewChain(middlewares ...Middleware) *Chain {
	return &Chain{middlewares: middlewares}
}

// Then applies the middleware chain to the given handler.
// Middlewares are executed in the order they were provided (outermost first).
func (c *Chain) Then(handler CommandHandler) CommandHandler {
	if handler == nil {
		handler = func(ctx *Context) error { return nil }
	}
	for i := len(c.middlewares) - 1; i >= 0; i-- {
		handler = c.middlewares[i](handler)
	}
	return handler
}

// RecoveryMiddleware catches panics during command execution and prevents bot crashes.
func RecoveryMiddleware(logger logging.Logger) Middleware {
	if logger == nil {
		logger = logging.Nop()
	}
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) (err error) {
			defer func() {
				if r := recover(); r != nil {
					pType, _, _ := logging.RedactPanic(r, nil)
					logger.Error("panic recovered in command handler",
						logging.Component("core"),
						logging.Operation("command"),
						logging.Event("command_panic_recovered"),
						logging.Correlation(ctx.CorrelationID),
						logging.String("command", ctx.Command),
						logging.Panic(r, debug.Stack()),
					)
					err = fmt.Errorf("%w: panic in command %s (%s)", ErrInternal, ctx.Command, pType)
				}
			}()
			return next(ctx)
		}
	}
}

// CorrelationMiddleware ensures every command execution context has a unique correlation ID.
// It also synchronizes the validated correlation ID onto ctx.Ctx.
func CorrelationMiddleware(_ logging.Logger) Middleware {
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			if !logging.IsValidCorrelationID(ctx.CorrelationID) {
				if cid := logging.CorrelationID(ctx.Ctx); cid != "" {
					ctx.CorrelationID = cid
				} else {
					ctx.CorrelationID = logging.NewCorrelationID()
				}
			}
			ctx.Ctx = logging.WithCorrelationID(ctx.Ctx, ctx.CorrelationID)
			return next(ctx)
		}
	}
}

// LoggingMiddleware logs the execution, duration, and status of every command.
func LoggingMiddleware(logger logging.Logger) Middleware {
	if logger == nil {
		logger = logging.Nop()
	}
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			start := time.Now()
			var userID int64
			if ctx.Sender != nil {
				userID = ctx.Sender.ID
			}
			var chatID int64
			if ctx.Chat != nil {
				chatID = ctx.Chat.ID
			}

			logger.Debug("executing command",
				logging.Component("core"),
				logging.Operation("command"),
				logging.Event("command_started"),
				logging.Correlation(ctx.CorrelationID),
				logging.String("command", ctx.Command),
				logging.Int64("user_id", userID),
				logging.Int64("chat_id", chatID),
				logging.Int("arg_count", len(ctx.Args)),
			)

			err := next(ctx)
			duration := time.Since(start)

			if err != nil {
				var rle *RateLimitError
				if errors.As(err, &rle) {
					logger.Warn("command hit telegram rate limit",
						logging.Component("core"),
						logging.Operation("command"),
						logging.Event("command_rate_limited"),
						logging.Correlation(ctx.CorrelationID),
						logging.String("command", ctx.Command),
						logging.Duration("flood_wait", rle.Wait),
						logging.Duration("duration", duration),
						logging.ErrorCategoryField(logging.CategoryTelegramRPC),
						logging.Retryable(true),
						logging.Error(err),
					)
				} else if errors.Is(err, ErrInvalidArgs) || CategoryOf(err) == CategoryInvalidInput || errors.Is(err, ErrInvocationDenied) || errors.Is(err, ErrPermissionDenied) || errors.Is(err, ErrCooldownActive) {
					logger.Debug("command rejected due to client or usage constraint",
						logging.Component("core"),
						logging.Operation("command"),
						logging.Event("command_rejected"),
						logging.Correlation(ctx.CorrelationID),
						logging.String("command", ctx.Command),
						logging.Duration("duration", duration),
						logging.Error(err),
					)
				}
				// Unexpected command errors are logged once by CommandExecutor.Execute.
			} else {
				logger.Debug("command executed successfully",
					logging.Component("core"),
					logging.Operation("command"),
					logging.Event("command_completed"),
					logging.Correlation(ctx.CorrelationID),
					logging.String("command", ctx.Command),
					logging.Duration("duration", duration),
				)
			}
			return err
		}
	}
}

// TimeoutMiddleware enforces a deadline on the command execution context.
// If cmd.Timeout > 0, it is used; otherwise, defaultTimeout is used.
func TimeoutMiddleware(cmd Command, defaultTimeout time.Duration) Middleware {
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			timeout := defaultTimeout
			if cmd.Timeout > 0 {
				timeout = cmd.Timeout
			}
			if timeout <= 0 {
				return next(ctx)
			}
			timeoutCtx, cancel := context.WithTimeout(ctx.Ctx, timeout)
			defer cancel()

			ctx.Ctx = timeoutCtx
			return next(ctx)
		}
	}
}

// InvocationMiddleware enforces who may initiate a human-triggered command.
// It is deliberately separate from PermissionMiddleware.
//
// Identity-less direct executor calls are retained as a narrow compatibility
// path for internal/tests using the legacy Context entry point. Telegram and
// Assistant transports always supply a trigger identity before reaching here.
func InvocationMiddleware(cmd Command, source ExecutionSource) Middleware {
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			if source != ExecutionInteractive && source != ExecutionAssistant {
				return next(ctx)
			}
			if ctx != nil && ctx.Sender == nil && ctx.Message == nil {
				return next(ctx)
			}
			var senderID int64
			var outgoing bool
			var perms *Permissions
			if ctx != nil {
				senderID = ctx.SenderID()
				perms = ctx.Perms
				outgoing = ctx.Message != nil && ctx.Message.IsOutgoing
			}
			if !cmd.CanInvoke(source, senderID, outgoing, perms) {
				return ErrInvocationDenied
			}
			return next(ctx)
		}
	}
}

// PermissionMiddleware preserves the historical interactive/userbot permission
// contract for direct callers. Source-aware execution should use
// PermissionMiddlewareForSource.
func PermissionMiddleware(cmd Command) Middleware {
	return PermissionMiddlewareForSource(cmd, ExecutionInteractive)
}

// PermissionMiddlewareForSource enforces the effective authorization tier for
// the concrete execution source, including AssistantPermission overrides.
func PermissionMiddlewareForSource(cmd Command, source ExecutionSource) Middleware {
	required := cmd.EffectivePermission(source)
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			if required == PermissionEveryone {
				return next(ctx)
			}
			var userID int64
			if ctx != nil && ctx.Sender != nil {
				userID = ctx.Sender.ID
			}
			if ctx == nil || ctx.Perms == nil || ctx.Perms.Level(userID) < required {
				return ErrPermissionDenied
			}
			return next(ctx)
		}
	}
}

// FilterMiddleware validates contextual requirements (GroupOnly, PrivateOnly, ReplyOnly).
// For outgoing messages (userbot owner commands), GroupOnly and PrivateOnly are bypassed
// because Telegram update delivery for outgoing messages may represent PeerID as PeerUser
// or the owner may be testing commands in direct chats/Saved Messages.
// The Telegram API RPC calls enforce actual contextual constraints and return descriptive errors if invalid.
func FilterMiddleware(cmd Command) Middleware {
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			isOutgoing := ctx.Message != nil && ctx.Message.IsOutgoing

			if !isOutgoing {
				if cmd.GroupOnly && !ctx.IsGroup() {
					return ErrGroupOnly
				}
				if cmd.PrivateOnly && !ctx.IsPrivate() {
					return ErrPrivateOnly
				}
			}

			if cmd.ReplyOnly && (ctx.Message == nil || ctx.Message.ReplyToID == 0) {
				return ErrReplyRequired
			}
			return next(ctx)
		}
	}
}

// CooldownMiddleware prevents command spamming by enforcing rate limits per user.
func CooldownMiddleware(cmd Command, tracker *CooldownTracker) Middleware {
	return func(next CommandHandler) CommandHandler {
		return func(ctx *Context) error {
			if cmd.Cooldown <= 0 || tracker == nil {
				return next(ctx)
			}
			if ctx.IsOwner() {
				return next(ctx)
			}

			var userID int64
			if ctx.Sender != nil {
				userID = ctx.Sender.ID
			}
			if remaining, ok := tracker.CheckAndRecord(userID, cmd.Name, cmd.Cooldown); !ok {
				return fmt.Errorf("%w: wait %s", ErrCooldownActive, remaining.Round(time.Millisecond))
			}
			return next(ctx)
		}
	}
}
