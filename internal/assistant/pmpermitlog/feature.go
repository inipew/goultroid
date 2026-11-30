package pmpermitlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	assistantinteraction "github.com/inipew/goultroid/internal/assistant/interaction"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/feature"
	rootinteraction "github.com/inipew/goultroid/internal/interaction"
	"github.com/inipew/goultroid/internal/interaction/orchestration"
	"github.com/inipew/goultroid/internal/presentation"
	presentationtelegram "github.com/inipew/goultroid/internal/presentation/telegram"
	"github.com/inipew/goultroid/internal/services/pmpermit"
	"github.com/inipew/goultroid/internal/services/userlog"
)

const (
	FeatureID        = "pmpermit_log"
	ActionWarn       = "warn"
	ActionApprove    = "approve"
	ActionDisapprove = "disapprove"
	ActionBlock      = "block"
	ActionUnblock    = "unblock"

	DefaultTTL    = 24 * time.Hour
	maxTrackedLog = 512
)

var (
	ErrUnavailable  = errors.New("pmpermit_log: runtime unavailable")
	ErrUnauthorized = errors.New("pmpermit_log: owner authorization required")
)

type sessionState struct {
	UserID    int64 `json:"u"`
	DestID    int64 `json:"d"`
	MaxWarns  int   `json:"m,omitempty"`
	WarnCount int   `json:"w,omitempty"`
}

type trackedSession struct {
	destID int64
	ctx    *orchestration.Context
}

type sessionTracker struct {
	mu      sync.Mutex
	cap     int
	entries map[int64]trackedSession
	order   []int64
}

func newSessionTracker(capacity int) *sessionTracker {
	if capacity <= 0 {
		capacity = maxTrackedLog
	}
	return &sessionTracker{
		cap:     capacity,
		entries: make(map[int64]trackedSession, capacity),
		order:   make([]int64, 0, capacity),
	}
}

func (t *sessionTracker) get(userID, destID int64) (*orchestration.Context, bool) {
	if t == nil || userID == 0 || destID == 0 {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[userID]
	if !ok || entry.destID != destID || entry.ctx == nil {
		return nil, false
	}
	return entry.ctx, true
}

func (t *sessionTracker) set(userID, destID int64, ctx *orchestration.Context) {
	if t == nil || userID == 0 || destID == 0 || ctx == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.entries[userID]; !exists {
		if len(t.order) >= t.cap {
			evict := t.order[0]
			t.order = t.order[1:]
			delete(t.entries, evict)
		}
		t.order = append(t.order, userID)
	}
	t.entries[userID] = trackedSession{destID: destID, ctx: ctx}
}

func (t *sessionTracker) clear(userID int64) {
	if t == nil || userID == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, userID)
	for i, id := range t.order {
		if id == userID {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
}

// Feature bridges PMPermit moderation actions to UserLog group messages via the
// existing a2 interaction runtime. Callback payloads contain only opaque a2 tokens.
type Feature struct {
	pm                *pmpermit.Service
	userlog           *userlog.Service
	ownerID           int64
	resolver          core.PeerResolver
	assistantResolver func() core.PeerResolver

	tracker *sessionTracker

	mu sync.RWMutex
	rt assistantinteraction.DriverRuntime
}

// SetAssistantResolver configures the Assistant-owned PeerResolver used to
// resolve UserLog channel targets with the Assistant bot's own access hash.
func (f *Feature) SetAssistantResolver(fn func() core.PeerResolver) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.assistantResolver = fn
	f.mu.Unlock()
}

// New constructs a PMPermit group-log action feature.
func New(pm *pmpermit.Service, ul *userlog.Service, ownerID int64, resolver core.PeerResolver) *Feature {
	return &Feature{
		pm:       pm,
		userlog:  ul,
		ownerID:  ownerID,
		resolver: resolver,
		tracker:  newSessionTracker(maxTrackedLog),
	}
}

func (*Feature) Name() string               { return FeatureID }
func (*Feature) Commands() []core.Command   { return nil }
func (*Feature) Init() error                { return nil }
func (*Feature) AssistantFeatureID() string { return FeatureID }
func (*Feature) HandleAssistantInput(*orchestration.Context, string) error {
	return ErrUnavailable
}

func (*Feature) FeatureSpec() feature.Spec {
	surface := execution.SurfaceAssistant
	policy := feature.OwnerPolicy(surface)
	return feature.Spec{
		ID:          FeatureID,
		Name:        "PMPermit Group Log Actions",
		Description: "Owner-only inline moderation controls for PMPermit UserLog entries.",
		Category:    "Assistant",
		Interactions: []feature.Interaction{
			{ID: ActionWarn, Kind: feature.InteractionAction, Description: "Issue an additional PMPermit warning", Surfaces: surface, Policy: policy},
			{ID: ActionApprove, Kind: feature.InteractionAction, Description: "Approve user for private messages", Surfaces: surface, Policy: policy},
			{ID: ActionDisapprove, Kind: feature.InteractionAction, Description: "Revoke PMPermit approval", Surfaces: surface, Policy: policy},
			{ID: ActionBlock, Kind: feature.InteractionAction, Description: "Block user from private messages", Surfaces: surface, Policy: policy},
			{ID: ActionUnblock, Kind: feature.InteractionAction, Description: "Unblock user back to pending", Surfaces: surface, Policy: policy},
		},
	}
}

func (f *Feature) BindAssistant(rt assistantinteraction.DriverRuntime) (func(), error) {
	if f == nil || f.pm == nil || f.userlog == nil || rt.Engine == nil || rt.Catalog == nil || rt.Admit == nil {
		return nil, ErrUnavailable
	}
	scope, ok := rt.Catalog.FeatureScope(FeatureID)
	if !ok || scope.IsZero() {
		return nil, ErrUnavailable
	}

	actions := []string{ActionWarn, ActionApprove, ActionDisapprove, ActionBlock, ActionUnblock}
	regs := make([]*rootinteraction.HandlerRegistration, 0, len(actions))
	for _, act := range actions {
		actionID := act
		reg, err := rt.Engine.RegisterAction(scope, FeatureID, actionID, func(ctx *orchestration.Context) error {
			return f.handleAction(rt, ctx, actionID)
		})
		if err != nil {
			for _, r := range regs {
				r.Close()
			}
			return nil, err
		}
		regs = append(regs, reg)
	}

	f.mu.Lock()
	f.rt = rt
	f.mu.Unlock()
	return func() {
		for _, r := range regs {
			r.Close()
		}
		f.mu.Lock()
		if f.rt.Engine == rt.Engine {
			f.rt = assistantinteraction.DriverRuntime{}
		}
		f.mu.Unlock()
	}, nil
}

// ActionRowsForState returns the inline button layout for a normalized PMPermit state.
func ActionRowsForState(state string) []presentation.Row {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "APPROVED":
		return []presentation.Row{{
			{Text: "Disapprove", ActionID: ActionDisapprove},
			{Text: "Block", ActionID: ActionBlock},
		}}
	case "BLOCKED":
		return []presentation.Row{{
			{Text: "Unblock", ActionID: ActionUnblock},
		}}
	default:
		return []presentation.Row{{
			{Text: "Warn", ActionID: ActionWarn},
			{Text: "Approve", ActionID: ActionApprove},
			{Text: "Block", ActionID: ActionBlock},
		}}
	}
}

// BuildView renders a PMPermitEvent into a presentation.View with state-appropriate buttons.
func BuildView(evt *core.PMPermitEvent) presentation.View {
	state := userlog.ResolvePMPermitState(evt)
	return presentation.View{
		Text: userlog.FormatPMPermitActivity(evt),
		Rows: ActionRowsForState(state),
	}
}

// DeliverActivity sends or updates an interactive PMPermit log entry via a2.
// Returns (false, nil) when Assistant a2 runtime is not bound so UserLog can fall back cleanly.
func (f *Feature) DeliverActivity(ctx context.Context, dest userlog.LogDestination, evt *core.PMPermitEvent) (bool, error) {
	if f == nil || evt == nil || evt.UserID == 0 || dest.ID == 0 || f.ownerID == 0 {
		return false, nil
	}
	f.mu.RLock()
	rt := f.rt
	assistResolverFn := f.assistantResolver
	f.mu.RUnlock()
	if rt.Engine == nil || rt.Admit == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	targetPeer := dest.InputPeer()
	if dest.Type == userlog.LogDestinationChannel {
		if assistResolverFn == nil {
			return false, nil
		}
		assistResolver := assistResolverFn()
		if assistResolver == nil {
			return false, nil
		}
		resolved, resErr := assistResolver.ResolveChat(ctx, fmt.Sprintf("-100%d", dest.ID))
		if resErr != nil || resolved == nil {
			return false, nil
		}
		targetPeer = resolved
	}

	stateBytes, err := encodeSessionState(sessionState{
		UserID:    evt.UserID,
		DestID:    dest.ID,
		MaxWarns:  evt.MaxWarns,
		WarnCount: evt.WarnCount,
	})
	if err != nil {
		return true, err
	}
	view := BuildView(evt)

	if existing, ok := f.tracker.get(evt.UserID, dest.ID); ok {
		if updateErr := existing.UpdateState(stateBytes, DefaultTTL); updateErr == nil {
			if editErr := existing.Edit(view); editErr == nil {
				return true, nil
			}
		}
		f.tracker.clear(evt.UserID)
	}

	target := presentationtelegram.MessageTarget{
		Peer:   targetPeer,
		ChatID: dest.ID,
	}
	if err := rt.Admit(FeatureID, feature.InteractionAction, ActionApprove, f.ownerID, target); err != nil {
		return true, err
	}

	created, err := rt.Engine.Begin(ctx, orchestration.BeginRequest{
		FeatureID: FeatureID,
		ActorID:   f.ownerID,
		State:     stateBytes,
		TTL:       DefaultTTL,
		Target:    target,
		View:      view,
	})
	if err != nil {
		return false, nil
	}
	f.tracker.set(evt.UserID, dest.ID, created)
	return true, nil
}

func (f *Feature) handleAction(rt assistantinteraction.DriverRuntime, ctx *orchestration.Context, action string) error {
	if f == nil || ctx == nil || f.pm == nil || f.userlog == nil {
		return ErrUnavailable
	}
	session := ctx.Session()
	if err := rt.Admit(FeatureID, feature.InteractionAction, action, session.Binding.ActorID, ctx.Target()); err != nil {
		_ = ctx.Answer("Unauthorized", true)
		return err
	}
	if f.ownerID == 0 || session.Binding.ActorID != f.ownerID {
		_ = ctx.Answer("Owner authorization required", true)
		return ErrUnauthorized
	}

	target, ok := ctx.Target().(presentationtelegram.MessageTarget)
	if !ok || target.ChatID == 0 || target.MessageID <= 0 {
		_ = ctx.Answer("Invalid message target", true)
		return presentationtelegram.ErrInvalidTarget
	}

	dest, err := f.userlog.GetDestination(ctx.Context())
	if err != nil || dest == nil || dest.ID == 0 || dest.ID != target.ChatID {
		_ = ctx.Answer("Callback is not from the configured UserLog group", true)
		return nil
	}

	state, err := decodeSessionState(session.State)
	if err != nil || state.DestID != target.ChatID {
		_ = ctx.Answer("Malformed or mismatched action state", true)
		return nil
	}

	rec, err := f.pm.GetRecord(ctx.Context(), state.UserID)
	if err != nil {
		_ = ctx.Answer("Unable to read current PMPermit state", true)
		return nil
	}

	currentState := durableDisplayState(rec)
	currentWarns := 0
	if rec != nil {
		currentWarns = rec.WarnCount
	}
	maxWarns := f.pm.MaxWarns()
	if maxWarns <= 0 {
		maxWarns = state.MaxWarns
	}

	if !isActionAllowedForState(action, currentState) {
		f.refreshAfterStale(ctx, state.UserID, dest.ID, currentState, currentWarns, maxWarns)
		_ = ctx.Answer(fmt.Sprintf("Stale action: user is already %s", currentState), true)
		return nil
	}
	if action == ActionWarn && currentWarns != state.WarnCount {
		f.refreshAfterStale(ctx, state.UserID, dest.ID, currentState, currentWarns, maxWarns)
		_ = ctx.Answer("Duplicate or stale warning action; log refreshed", true)
		return nil
	}

	var peer tg.InputPeerClass
	if action == ActionWarn || action == ActionApprove || action == ActionBlock {
		peer, err = f.resolveUserPeer(ctx.Context(), state.UserID)
		if err != nil {
			_ = ctx.Answer("Unable to resolve Telegram user peer", true)
			return nil
		}
	} else {
		peer, _ = f.resolveUserPeer(ctx.Context(), state.UserID)
	}

	evt, opErr := f.executeModeration(ctx.Context(), action, peer, state.UserID, maxWarns)
	if opErr != nil {
		_ = ctx.Answer("Action failed", true)
		return nil
	}

	nextBytes, encErr := encodeSessionState(sessionState{
		UserID:    state.UserID,
		DestID:    dest.ID,
		MaxWarns:  evt.MaxWarns,
		WarnCount: evt.WarnCount,
	})
	if encErr == nil {
		_ = ctx.UpdateState(nextBytes, DefaultTTL)
	}
	f.tracker.set(state.UserID, dest.ID, ctx)

	if editErr := ctx.Edit(BuildView(evt)); editErr != nil {
		_ = ctx.Answer("Action succeeded, but failed to refresh log message", false)
		return nil
	}
	_ = ctx.Answer(fmt.Sprintf("Updated: %s", userlog.ResolvePMPermitState(evt)), false)
	return nil
}

func (f *Feature) executeModeration(ctx context.Context, action string, peer tg.InputPeerClass, userID int64, maxWarns int) (*core.PMPermitEvent, error) {
	now := time.Now().UTC()
	switch action {
	case ActionWarn:
		res, err := f.pm.ManualWarn(ctx, peer, userID)
		if err != nil {
			return nil, err
		}
		if res.Blocked {
			return &core.PMPermitEvent{
				At:        now,
				Action:    "block",
				State:     "blocked",
				UserID:    userID,
				WarnCount: res.WarnCount,
				MaxWarns:  res.MaxWarns,
				Reason:    "warning_threshold",
				Success:   true,
			}, nil
		}
		return &core.PMPermitEvent{
			At:        now,
			Action:    "warn",
			State:     "pending",
			UserID:    userID,
			WarnCount: res.WarnCount,
			MaxWarns:  res.MaxWarns,
			Reason:    "warning",
			Success:   true,
		}, nil
	case ActionApprove:
		if err := f.pm.ApproveWithPeer(ctx, peer, userID, "approved via group log", 0); err != nil {
			return nil, err
		}
		return &core.PMPermitEvent{
			At: now, Action: "approve", State: "approved", UserID: userID, MaxWarns: maxWarns, Reason: "approved", Success: true,
		}, nil
	case ActionDisapprove:
		if err := f.pm.Disapprove(ctx, userID); err != nil {
			return nil, err
		}
		return &core.PMPermitEvent{
			At: now, Action: "disapprove", State: "pending", UserID: userID, MaxWarns: maxWarns, Reason: "approval_revoked", Success: true,
		}, nil
	case ActionBlock:
		if err := f.pm.BlockWithPeer(ctx, peer, userID, "blocked via group log"); err != nil {
			return nil, err
		}
		return &core.PMPermitEvent{
			At: now, Action: "block", State: "blocked", UserID: userID, MaxWarns: maxWarns, Reason: "blocked", Success: true,
		}, nil
	case ActionUnblock:
		if err := f.pm.Unblock(ctx, peer, userID); err != nil {
			return nil, err
		}
		return &core.PMPermitEvent{
			At: now, Action: "unblock", State: "pending", UserID: userID, MaxWarns: maxWarns, Reason: "unblocked", Success: true,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported pmpermit action %q", action)
	}
}

func (f *Feature) refreshAfterStale(ctx *orchestration.Context, userID, destID int64, currentState string, warns, maxWarns int) {
	if nextBytes, err := encodeSessionState(sessionState{
		UserID: userID, DestID: destID, MaxWarns: maxWarns, WarnCount: warns,
	}); err == nil {
		_ = ctx.UpdateState(nextBytes, DefaultTTL)
	}
	f.tracker.set(userID, destID, ctx)
	_ = ctx.Edit(BuildView(&core.PMPermitEvent{
		At:        time.Now().UTC(),
		State:     strings.ToLower(currentState),
		UserID:    userID,
		WarnCount: warns,
		MaxWarns:  maxWarns,
		Reason:    "state_synced",
		Success:   true,
	}))
}

func (f *Feature) resolveUserPeer(ctx context.Context, userID int64) (tg.InputPeerClass, error) {
	if f.resolver == nil || userID == 0 {
		return nil, fmt.Errorf("peer resolver unavailable")
	}
	peer, resolvedID, err := f.resolver.ResolveUser(ctx, strconv.FormatInt(userID, 10))
	if err != nil {
		return nil, err
	}
	if resolvedID != 0 && resolvedID != userID {
		return nil, fmt.Errorf("resolved peer mismatch: got %d want %d", resolvedID, userID)
	}
	u, ok := peer.(*tg.InputPeerUser)
	if !ok || u == nil || u.UserID == 0 || u.AccessHash == 0 {
		return nil, fmt.Errorf("incomplete user peer for %d", userID)
	}
	return u, nil
}

func durableDisplayState(rec *pmpermit.PMPermitRecord) string {
	if rec == nil {
		return "PENDING"
	}
	switch rec.Status {
	case pmpermit.StatusApproved:
		return "APPROVED"
	case pmpermit.StatusBlocked:
		return "BLOCKED"
	default:
		return "PENDING"
	}
}

func isActionAllowedForState(action, state string) bool {
	switch state {
	case "APPROVED":
		return action == ActionDisapprove || action == ActionBlock
	case "BLOCKED":
		return action == ActionUnblock
	default:
		return action == ActionWarn || action == ActionApprove || action == ActionBlock
	}
}

func encodeSessionState(s sessionState) ([]byte, error) {
	return json.Marshal(s)
}

func decodeSessionState(raw []byte) (sessionState, error) {
	var s sessionState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return sessionState{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return sessionState{}, errors.New("trailing state bytes")
	}
	if s.UserID <= 0 || s.DestID == 0 {
		return sessionState{}, errors.New("invalid session state")
	}
	return s, nil
}

var _ assistantinteraction.FeatureDriver = (*Feature)(nil)
var _ interface{ FeatureSpec() feature.Spec } = (*Feature)(nil)
