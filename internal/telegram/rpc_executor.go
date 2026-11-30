package telegram

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/logging"
)

// RPCOperationKind specifies the safety and idempotency of an RPC method.
type RPCOperationKind uint8

const (
	RPCReadOnly RPCOperationKind = iota + 1
	RPCIdempotentMutation
	RPCNonIdempotentMutation
)

func (k RPCOperationKind) String() string {
	switch k {
	case RPCReadOnly:
		return "read_only"
	case RPCIdempotentMutation:
		return "idempotent_mutation"
	case RPCNonIdempotentMutation:
		return "non_idempotent_mutation"
	default:
		return "unknown"
	}
}

// LimitKey identifies a rate-limiting dimension (e.g. global, method family, or peer).
// ID is optional and lets hot peer paths use a typed numeric identity without
// formatting it into a transient string. Key remains for bounded static labels
// and backwards-compatible callers.
type LimitKey struct {
	Scope string
	Key   string
	ID    int64
}

// Reservation indicates whether an RPC invocation is permitted or delayed.
type Reservation struct {
	Allowed    bool
	RetryAfter time.Duration
}

// RPCRequestLimiter coordinates rate-limiting across multiple dimensions.
type RPCRequestLimiter interface {
	Reserve(now time.Time, dimensions []LimitKey, cost int) Reservation
	Penalize(now time.Time, dimensions []LimitKey, retryAfter time.Duration)
}

// NoopRPCLimiter allows all requests immediately.
type NoopRPCLimiter struct{}

func (NoopRPCLimiter) Reserve(time.Time, []LimitKey, int) Reservation {
	return Reservation{Allowed: true}
}
func (NoopRPCLimiter) Penalize(time.Time, []LimitKey, time.Duration) {}

// RetryPolicy defines backoff, attempt limits, and FloodWait thresholds.
type RetryPolicy struct {
	MaxAttempts        int
	BaseDelay          time.Duration
	MaxDelay           time.Duration
	MaxElapsed         time.Duration
	InlineFloodWaitMax time.Duration
	JitterFraction     float64
}

// Validate ensures the retry policy conforms to invariants.
func (p RetryPolicy) Validate() error {
	if p.MaxAttempts < 1 {
		return errors.New("max attempts must be at least 1")
	}
	if p.BaseDelay < 0 || p.MaxDelay < 0 || p.MaxElapsed < 0 || p.InlineFloodWaitMax < 0 {
		return errors.New("delays and thresholds cannot be negative")
	}
	if p.MaxDelay > 0 && p.BaseDelay > p.MaxDelay {
		return errors.New("base delay cannot exceed max delay")
	}
	if p.JitterFraction < 0 || p.JitterFraction > 1 {
		return errors.New("jitter fraction must be between 0.0 and 1.0")
	}
	return nil
}

// RPCPeerRefresher refreshes one concrete Telegram peer without requiring a
// per-call closure in the common single-peer service path.
type RPCPeerRefresher interface {
	RefreshPeer(context.Context, tg.InputPeerClass) error
}

// RPCMeta provides operational metadata for an RPC execution.
type RPCMeta struct {
	Method            string
	Family            string
	PeerKey           string
	PeerLimitKey      LimitKey
	Kind              RPCOperationKind
	Timeout           time.Duration
	RetryPolicy       RetryPolicy
	RefreshPeer       func(context.Context) error
	PeerRefresher     RPCPeerRefresher
	RefreshPeerTarget tg.InputPeerClass
}

// RPCFailure holds detailed diagnostic information about a failed RPC call.
type RPCFailure struct {
	Method     string
	Class      RPCErrorClass
	Attempts   int
	RetryAfter time.Duration
	Ambiguous  bool
	Err        error
}

func (f *RPCFailure) Error() string {
	if f == nil {
		return "<nil>"
	}
	amb := ""
	if f.Ambiguous {
		amb = " [ambiguous]"
	}
	if f.RetryAfter > 0 {
		return fmt.Sprintf("rpc %s failed after %d attempt(s) (class=%d%s, retry_after=%v): %v",
			f.Method, f.Attempts, f.Class, amb, f.RetryAfter, f.Err)
	}
	return fmt.Sprintf("rpc %s failed after %d attempt(s) (class=%d%s): %v",
		f.Method, f.Attempts, f.Class, amb, f.Err)
}

func (f *RPCFailure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Err
}

func (f *RPCFailure) ExecutionSemantics() execution.Semantics {
	if f == nil {
		return execution.Semantics{Disposition: execution.DispositionInternal, Code: "nil_rpc_failure"}
	}
	if f.Ambiguous {
		// Retrying an ambiguous non-idempotent mutation can duplicate the side
		// effect. Treat it as terminal for automatic retry policy.
		return execution.Semantics{Disposition: execution.DispositionPermanent, Code: "rpc_ambiguous"}
	}
	if errors.Is(f.Err, context.Canceled) {
		return execution.Semantics{Disposition: execution.DispositionCancelled, Code: "context_cancelled"}
	}
	switch f.Class {
	case RPCFloodWait:
		wait := f.RetryAfter
		if wait <= 0 {
			if semantics, ok := execution.ExplicitSemantics(f.Err); ok {
				wait = semantics.RetryAfter
			}
		}
		return execution.Semantics{Disposition: execution.DispositionRetryable, Code: "rpc_flood_wait", RetryAfter: wait}
	case RPCTransient, RPCStalePeer:
		return execution.Semantics{Disposition: execution.DispositionRetryable, Code: "rpc_" + f.Class.String()}
	case RPCPermission, RPCAuth, RPCInvalidRequest:
		return execution.Semantics{Disposition: execution.DispositionPermanent, Code: "rpc_" + f.Class.String()}
	case RPCSuccess:
		return execution.Semantics{Disposition: execution.DispositionSuccess}
	default:
		if semantics, ok := execution.ExplicitSemantics(f.Err); ok {
			return semantics
		}
		return execution.Semantics{Disposition: execution.DispositionInternal, Code: "rpc_unknown"}
	}
}

func defaultExecutorPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:        3,
		BaseDelay:          250 * time.Millisecond,
		MaxDelay:           30 * time.Second,
		MaxElapsed:         45 * time.Second,
		InlineFloodWaitMax: 5 * time.Second,
		JitterFraction:     0.5,
	}
}

// DefaultExecutorPolicy is retained for compatibility. Internal runtime
// construction uses defaultExecutorPolicy so mutations cannot alter later
// production executors.
var DefaultExecutorPolicy = defaultExecutorPolicy()

// RPCExecutor coordinates timeout, rate limiting, error classification, retry, and FloodWait.
const defaultDurableLimiterInlineWaitMax = 25 * time.Millisecond

type RPCExecutor struct {
	limiter                     RPCRequestLimiter
	clock                       Clock
	sleeper                     Sleeper
	metrics                     RPCMetrics
	logger                      logging.Logger
	defaultPolicy               RetryPolicy
	durableLimiterInlineWaitMax time.Duration
	randMu                      sync.Mutex
	randSource                  *rand.Rand
}

// RPCExecutorConfig options for constructing an RPCExecutor.
type RPCExecutorConfig struct {
	Limiter       RPCRequestLimiter
	Clock         Clock
	Sleeper       Sleeper
	Metrics       RPCMetrics
	Logger        logging.Logger
	DefaultPolicy RetryPolicy
	RandSource    *rand.Rand

	// DurableLimiterInlineWaitMax bounds the cumulative time durable work may
	// wait inline for local limiter reservations during one Do call before
	// yielding to its durable owner.
	// Zero uses the conservative production default. This threshold does not
	// apply to explicit Telegram FloodWait responses, which still always yield
	// when the caller supports durable continuation.
	DurableLimiterInlineWaitMax time.Duration
}

// NewRPCExecutor initializes a verified RPCExecutor instance.
func NewRPCExecutor(cfg RPCExecutorConfig) (*RPCExecutor, error) {
	policy := cfg.DefaultPolicy
	if policy.MaxAttempts == 0 {
		policy = defaultExecutorPolicy()
	}
	if err := policy.Validate(); err != nil {
		return nil, fmt.Errorf("invalid default policy: %w", err)
	}

	clock := cfg.Clock
	if clock == nil {
		clock = DefaultClock
	}
	sleeper := cfg.Sleeper
	if sleeper == nil {
		sleeper = DefaultSleeper
	}
	limiter := cfg.Limiter
	if limiter == nil {
		limiter = NoopRPCLimiter{}
	}
	metrics := cfg.Metrics
	if metrics == nil {
		metrics = NoopRPCMetrics{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = logging.Nop()
	}
	rSource := cfg.RandSource
	if rSource == nil {
		rSource = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	durableInlineWaitMax := cfg.DurableLimiterInlineWaitMax
	if durableInlineWaitMax < 0 {
		return nil, errors.New("durable limiter inline wait max cannot be negative")
	}
	if durableInlineWaitMax == 0 {
		durableInlineWaitMax = defaultDurableLimiterInlineWaitMax
	}

	return &RPCExecutor{
		limiter:                     limiter,
		clock:                       clock,
		sleeper:                     sleeper,
		metrics:                     metrics,
		logger:                      logger,
		defaultPolicy:               policy,
		durableLimiterInlineWaitMax: durableInlineWaitMax,
		randSource:                  rSource,
	}, nil
}

// Do executes operation under the executor's policies.
func (e *RPCExecutor) Do(ctx context.Context, meta RPCMeta, operation func(context.Context) error) error {
	if meta.Kind == 0 {
		return errors.New("rpc operation kind is required")
	}
	if operation == nil {
		return errors.New("rpc operation cannot be nil")
	}

	policy := meta.RetryPolicy
	if policy.MaxAttempts == 0 {
		policy = e.defaultPolicy
	} else if err := policy.Validate(); err != nil {
		return fmt.Errorf("invalid rpc retry policy: %w", err)
	}

	// Determine operation timeout bounded by MaxElapsed
	timeout := meta.Timeout
	if timeout <= 0 {
		switch meta.Kind {
		case RPCReadOnly:
			timeout = 10 * time.Second
		default:
			timeout = 15 * time.Second
		}
	}
	if policy.MaxElapsed > 0 && policy.MaxElapsed < timeout {
		timeout = policy.MaxElapsed
	}

	opCtx, cancel := core.WithDefaultTimeout(ctx, timeout)
	defer cancel()

	var dimensionBuf [4]LimitKey
	dimensionCount := 0
	dimensionBuf[dimensionCount] = LimitKey{Scope: "global", Key: "account"}
	dimensionCount++
	if meta.Family != "" {
		dimensionBuf[dimensionCount] = LimitKey{Scope: "family", Key: meta.Family}
		dimensionCount++
	}
	if meta.Method != "" {
		dimensionBuf[dimensionCount] = LimitKey{Scope: "method", Key: meta.Method}
		dimensionCount++
	}
	if meta.PeerLimitKey.Scope != "" {
		dimensionBuf[dimensionCount] = meta.PeerLimitKey
		dimensionCount++
	} else if meta.PeerKey != "" {
		dimensionBuf[dimensionCount] = LimitKey{Scope: "peer", Key: meta.PeerKey}
		dimensionCount++
	}
	dimensions := dimensionBuf[:dimensionCount]

	startTime := e.clock.Now()
	cid := logging.CorrelationID(ctx)
	var refreshedPeer bool
	var durableLimiterInlineWait time.Duration

	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if policy.MaxElapsed > 0 && e.clock.Now().Sub(startTime) >= policy.MaxElapsed {
			elapsedErr := fmt.Errorf("rpc max elapsed budget %v exceeded: %w", policy.MaxElapsed, context.DeadlineExceeded)
			e.logTerminalFailure(meta, RPCUnknown, attempt-1, startTime, cid, elapsedErr)
			return &RPCFailure{
				Method:   meta.Method,
				Class:    RPCUnknown,
				Attempts: attempt - 1,
				Err:      elapsedErr,
			}
		}
		if err := opCtx.Err(); err != nil {
			e.logCancelledOrFailure(meta, RPCUnknown, attempt-1, startTime, cid, err)
			return &RPCFailure{
				Method:   meta.Method,
				Class:    RPCUnknown,
				Attempts: attempt - 1,
				Err:      err,
			}
		}

		// Acquire limiter capacity before every physical RPC attempt. A denied
		// reservation does not consume tokens, so a successful wait must be
		// followed by a fresh reservation instead of falling through to the RPC.
		for {
			reservation := e.limiter.Reserve(e.clock.Now(), dimensions, 1)
			if reservation.Allowed {
				break
			}
			if reservation.RetryAfter <= 0 {
				e.metrics.ObserveFloodWait(meta.Method, 0, true)
				rlErr := core.NewRateLimitError(0, errors.New("rate limit reservation denied"))
				e.logTerminalFailure(meta, RPCFloodWait, attempt-1, startTime, cid, rlErr)
				return &RPCFailure{
					Method:   meta.Method,
					Class:    RPCFloodWait,
					Attempts: attempt - 1,
					Err:      rlErr,
				}
			}
			// Durable work should not turn tiny local limiter waits into a full
			// SQLite deferred-attempt/recovery cycle. Keep only a small cumulative
			// wait budget inline; once exhausted, yield so repeated micro-denials
			// cannot occupy a TaskEngine worker indefinitely. Explicit server
			// FloodWait handling below is intentionally stricter and still always
			// yields for durable callers.
			durableYield := false
			if execution.CanDurablyYield(opCtx) {
				remaining := e.durableLimiterInlineWaitMax - durableLimiterInlineWait
				durableYield = remaining <= 0 || reservation.RetryAfter > remaining
			}
			if durableYield {
				e.metrics.ObserveFloodWait(meta.Method, reservation.RetryAfter, true)
				e.logger.Debug("rpc rate limit yield",
					logging.Component("rpc"),
					logging.Operation("do"),
					logging.Event("rpc_rate_limit_yield"),
					logging.String("rpc_method", meta.Method),
					logging.Duration("retry_after", reservation.RetryAfter),
					logging.Correlation(cid),
				)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      RPCFloodWait,
					Attempts:   attempt - 1,
					RetryAfter: reservation.RetryAfter,
					Err:        core.NewRateLimitError(reservation.RetryAfter, errors.New("rate limiter reservation deferred")),
				}
			}
			if policy.MaxElapsed > 0 && e.clock.Now().Add(reservation.RetryAfter).Sub(startTime) > policy.MaxElapsed {
				e.metrics.ObserveFloodWait(meta.Method, reservation.RetryAfter, true)
				rlErr := core.NewRateLimitError(reservation.RetryAfter, fmt.Errorf("rate limiter wait %v exceeds max elapsed %v: %w", reservation.RetryAfter, policy.MaxElapsed, context.DeadlineExceeded))
				e.logTerminalFailure(meta, RPCFloodWait, attempt-1, startTime, cid, rlErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      RPCFloodWait,
					Attempts:   attempt - 1,
					RetryAfter: reservation.RetryAfter,
					Err:        rlErr,
				}
			}
			if deadline, ok := opCtx.Deadline(); ok && e.clock.Now().Add(reservation.RetryAfter).After(deadline) {
				e.metrics.ObserveFloodWait(meta.Method, reservation.RetryAfter, true)
				rlErr := core.NewRateLimitError(reservation.RetryAfter, errors.New("rate limit reservation exceeded context deadline"))
				e.logTerminalFailure(meta, RPCFloodWait, attempt-1, startTime, cid, rlErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      RPCFloodWait,
					Attempts:   attempt - 1,
					RetryAfter: reservation.RetryAfter,
					Err:        rlErr,
				}
			}
			e.metrics.ObserveWait("limiter", reservation.RetryAfter)
			if err := e.sleeper.Sleep(opCtx, reservation.RetryAfter); err != nil {
				e.logCancelledOrFailure(meta, RPCUnknown, attempt-1, startTime, cid, err)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      RPCUnknown,
					Attempts:   attempt - 1,
					RetryAfter: reservation.RetryAfter,
					Err:        err,
				}
			}
			if execution.CanDurablyYield(opCtx) {
				durableLimiterInlineWait += reservation.RetryAfter
			}
			if err := opCtx.Err(); err != nil {
				e.logCancelledOrFailure(meta, RPCUnknown, attempt-1, startTime, cid, err)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      RPCUnknown,
					Attempts:   attempt - 1,
					RetryAfter: reservation.RetryAfter,
					Err:        err,
				}
			}
		}

		callStart := e.clock.Now()
		err := operation(opCtx)
		callElapsed := e.clock.Now().Sub(callStart)

		if err == nil {
			e.metrics.ObserveRequest(meta.Method, RPCSuccess, attempt, callElapsed)
			return nil
		}

		class := ClassifyRPCError(err)
		e.metrics.ObserveRequest(meta.Method, class, attempt, callElapsed)

		// Cancellation / deadline check
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || opCtx.Err() != nil {
			e.logger.Debug("rpc cancelled",
				logging.Component("rpc"),
				logging.Operation("do"),
				logging.Event("rpc_cancelled"),
				logging.String("rpc_method", meta.Method),
				logging.Int("attempt", attempt),
				logging.ErrorCategoryField(logging.CategoryCancellation),
				logging.Correlation(cid),
			)
			return &RPCFailure{
				Method:   meta.Method,
				Class:    class,
				Attempts: attempt,
				Err:      err,
			}
		}

		// Stale peer handling
		if class == RPCStalePeer {
			if !refreshedPeer {
				var refreshErr error
				var attemptedRefresh bool
				switch {
				case meta.RefreshPeer != nil:
					attemptedRefresh = true
					refreshErr = meta.RefreshPeer(opCtx)
				case meta.PeerRefresher != nil && meta.RefreshPeerTarget != nil:
					attemptedRefresh = true
					refreshErr = meta.PeerRefresher.RefreshPeer(opCtx, meta.RefreshPeerTarget)
				}
				if attemptedRefresh {
					refreshedPeer = true
					if refreshErr == nil {
						if meta.Kind == RPCReadOnly || meta.Kind == RPCIdempotentMutation {
							continue
						}
						e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
						return &RPCFailure{
							Method:    meta.Method,
							Class:     class,
							Attempts:  attempt,
							Ambiguous: true,
							Err:       err,
						}
					}
				}
			}
			e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
			return &RPCFailure{
				Method:   meta.Method,
				Class:    class,
				Attempts: attempt,
				Err:      err,
			}
		}

		// FloodWait handling
		if class == RPCFloodWait {
			wait, _ := tgerr.AsFloodWait(err)
			if wait <= 0 {
				wait = time.Second
			}
			e.limiter.Penalize(e.clock.Now(), dimensions, wait)
			// Explicit server FloodWait is a safe yield point when the caller has
			// a durable continuation owner. Interactive work retains the existing
			// bounded inline-wait behavior for short waits.
			deferred := execution.CanDurablyYield(opCtx) || wait > policy.InlineFloodWaitMax
			e.metrics.ObserveFloodWait(meta.Method, wait, deferred)
			e.logger.Warn("rpc flood wait",
				logging.Component("rpc"),
				logging.Operation("do"),
				logging.Event("rpc_flood_wait"),
				logging.String("rpc_method", meta.Method),
				logging.Duration("flood_wait", wait),
				logging.Bool("will_yield", deferred),
				logging.Int("attempt", attempt),
				logging.ErrorCategoryField(logging.CategoryTelegramRPC),
				logging.Retryable(true),
				logging.Correlation(cid),
			)

			if deferred {
				return &RPCFailure{
					Method:     meta.Method,
					Class:      class,
					Attempts:   attempt,
					RetryAfter: wait,
					Err:        core.NewRateLimitError(wait, err),
				}
			}

			if policy.MaxElapsed > 0 && e.clock.Now().Add(wait).Sub(startTime) > policy.MaxElapsed {
				rlErr := fmt.Errorf("flood wait %v exceeds max elapsed budget %v: %w", wait, policy.MaxElapsed, core.NewRateLimitError(wait, err))
				e.logTerminalFailure(meta, class, attempt, startTime, cid, rlErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      class,
					Attempts:   attempt,
					RetryAfter: wait,
					Err:        rlErr,
				}
			}
			if deadline, ok := opCtx.Deadline(); ok && e.clock.Now().Add(wait).After(deadline) {
				rlErr := core.NewRateLimitError(wait, err)
				e.logTerminalFailure(meta, class, attempt, startTime, cid, rlErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      class,
					Attempts:   attempt,
					RetryAfter: wait,
					Err:        rlErr,
				}
			}

			if attempt >= policy.MaxAttempts {
				rlErr := core.NewRateLimitError(wait, err)
				e.logTerminalFailure(meta, class, attempt, startTime, cid, rlErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      class,
					Attempts:   attempt,
					RetryAfter: wait,
					Err:        rlErr,
				}
			}

			e.metrics.ObserveWait("floodwait", wait)
			if sleepErr := e.sleeper.Sleep(opCtx, wait); sleepErr != nil {
				e.logCancelledOrFailure(meta, class, attempt, startTime, cid, sleepErr)
				return &RPCFailure{
					Method:     meta.Method,
					Class:      class,
					Attempts:   attempt,
					RetryAfter: wait,
					Err:        sleepErr,
				}
			}
			continue
		}

		// Transient error handling
		if class == RPCTransient {
			if meta.Kind == RPCNonIdempotentMutation {
				ambigErr := fmt.Errorf("%w (non-idempotent mutation outcome ambiguous)", err)
				e.logTerminalFailure(meta, class, attempt, startTime, cid, ambigErr)
				return &RPCFailure{
					Method:    meta.Method,
					Class:     class,
					Attempts:  attempt,
					Ambiguous: true,
					Err:       ambigErr,
				}
			}

			if attempt >= policy.MaxAttempts {
				e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
				return &RPCFailure{
					Method:   meta.Method,
					Class:    class,
					Attempts: attempt,
					Err:      err,
				}
			}

			delay := e.calculateBackoff(policy, attempt)
			if policy.MaxElapsed > 0 && e.clock.Now().Add(delay).Sub(startTime) > policy.MaxElapsed {
				e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
				return &RPCFailure{
					Method:   meta.Method,
					Class:    class,
					Attempts: attempt,
					Err:      err,
				}
			}
			if deadline, ok := opCtx.Deadline(); ok && e.clock.Now().Add(delay).After(deadline) {
				e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
				return &RPCFailure{
					Method:   meta.Method,
					Class:    class,
					Attempts: attempt,
					Err:      err,
				}
			}

			e.metrics.ObserveWait("transient", delay)
			e.logger.Warn("rpc retry scheduled",
				logging.Component("rpc"),
				logging.Operation("do"),
				logging.Event("rpc_retry_scheduled"),
				logging.String("rpc_method", meta.Method),
				logging.Int("attempt", attempt),
				logging.Duration("backoff", delay),
				logging.ErrorCategoryField(logging.CategoryNetwork),
				logging.Retryable(true),
				logging.Correlation(cid),
			)
			if sleepErr := e.sleeper.Sleep(opCtx, delay); sleepErr != nil {
				e.logCancelledOrFailure(meta, class, attempt, startTime, cid, sleepErr)
				return &RPCFailure{
					Method:   meta.Method,
					Class:    class,
					Attempts: attempt,
					Err:      sleepErr,
				}
			}
			continue
		}

		// Permanent failure: no retry
		e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
		return &RPCFailure{
			Method:   meta.Method,
			Class:    class,
			Attempts: attempt,
			Err:      err,
		}
	}

	return &RPCFailure{
		Method:   meta.Method,
		Class:    RPCUnknown,
		Attempts: policy.MaxAttempts,
		Err:      errors.New("retry attempts exhausted"),
	}
}

func (e *RPCExecutor) calculateBackoff(policy RetryPolicy, attempt int) time.Duration {
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	} else if shift > 30 {
		shift = 30
	}

	base := policy.BaseDelay
	if base <= 0 {
		base = 100 * time.Millisecond
	}

	capDelay := policy.MaxDelay
	if capDelay <= 0 {
		capDelay = 30 * time.Second
	}

	// Calculate exponential backoff safely
	multiplier := time.Duration(1 << shift)
	exponential := base * multiplier
	if exponential > capDelay || exponential <= 0 {
		exponential = capDelay
	}

	if policy.JitterFraction <= 0 {
		return exponential
	}

	e.randMu.Lock()
	delay := time.Duration(e.randSource.Float64() * float64(exponential))
	e.randMu.Unlock()
	return delay
}

// ExecuteRPC bridges non-generic RPCExecutor to generic caller functions.
func ExecuteRPC[T any](ctx context.Context, executor *RPCExecutor, meta RPCMeta, operation func(context.Context) (T, error)) (T, error) {
	var result T
	if executor == nil {
		var zero T
		return zero, errors.New("rpc executor cannot be nil")
	}
	err := executor.Do(ctx, meta, func(opCtx context.Context) error {
		var opErr error
		result, opErr = operation(opCtx)
		return opErr
	})
	return result, err
}

// Metrics returns the metrics collector attached to the executor.
func (e *RPCExecutor) Metrics() RPCMetrics {
	if e != nil && e.metrics != nil {
		return e.metrics
	}
	return NoopRPCMetrics{}
}

func (e *RPCExecutor) logCancelledOrFailure(meta RPCMeta, class RPCErrorClass, attempt int, startTime time.Time, cid string, err error) {
	if errors.Is(err, context.Canceled) {
		e.logger.Debug("rpc cancelled",
			logging.Component("rpc"),
			logging.Operation("do"),
			logging.Event("rpc_cancelled"),
			logging.String("rpc_method", meta.Method),
			logging.Int("attempt", attempt),
			logging.ErrorCategoryField(logging.CategoryCancellation),
			logging.Correlation(cid),
		)
		return
	}
	e.logTerminalFailure(meta, class, attempt, startTime, cid, err)
}

func (e *RPCExecutor) logTerminalFailure(meta RPCMeta, class RPCErrorClass, attempt int, startTime time.Time, cid string, err error) {
	cat, _ := logging.ClassifyError(err)
	if cat == logging.CategoryInternal {
		switch class {
		case RPCFloodWait, RPCStalePeer:
			cat = logging.CategoryTelegramRPC
		case RPCPermission, RPCAuth:
			cat = logging.CategoryAuthorization
		case RPCInvalidRequest:
			cat = logging.CategoryValidation
		case RPCTransient:
			cat = logging.CategoryNetwork
		}
	}
	e.logger.Error("rpc failed",
		logging.Component("rpc"),
		logging.Operation("do"),
		logging.Event("rpc_failed"),
		logging.String("rpc_method", meta.Method),
		logging.String("rpc_class", class.String()),
		logging.Int("attempt", attempt),
		logging.Float64("duration_ms", float64(e.clock.Now().Sub(startTime).Milliseconds())),
		logging.ErrorCategoryField(cat),
		logging.Retryable(false),
		logging.Correlation(cid),
		logging.Error(err),
	)
}
