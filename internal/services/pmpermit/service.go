package pmpermit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/savedresponse"
)

var (
	pmWarningResponse = savedresponse.NewHTML("👋 <b>Hello!</b>\n\nI haven't approved you for private messaging yet. Please wait patiently until I review your message.\n\n⚠️ <b>Warning {count}/{limit}</b> ({remaining} remaining before block)")
	pmWarningTemplate = mustCompilePMPermitResponse(pmWarningResponse, "count", "limit", "remaining")
	pmLimitResponse   = savedresponse.NewHTML("⛔ <b>PM Permit Limit Reached</b>\n\nYou sent too many unapproved messages without waiting. You have been blocked from private messaging.")
	pmLimitTemplate   = mustCompilePMPermitResponse(pmLimitResponse)
)

func mustCompilePMPermitResponse(response savedresponse.Response, variables ...string) *savedresponse.CompiledTemplate {
	compiled, err := savedresponse.CompileWithVariables(response, variables...)
	if err != nil {
		panic(fmt.Sprintf("pmpermit: compile static response: %v", err))
	}
	return compiled
}

const (
	StatusUnknown  = "unknown"
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusBlocked  = "blocked"

	DefaultMaxWarns     = 4
	DefaultWarnCooldown = 2500 * time.Millisecond
)

// PMActor represents metadata of the sender in a private chat.
type PMActor struct {
	UserID   int64
	IsBot    bool
	IsSelf   bool
	Verified bool
}

type TelegramService interface {
	SendMessage(context.Context, tg.InputPeerClass, string) (*tg.Message, error)
	DeleteMessage(context.Context, tg.InputPeerClass, []int) error
	BlockUser(context.Context, tg.InputPeerClass) error
	UnblockUser(context.Context, tg.InputPeerClass) error
	IsBotSent(int) bool
}

type Service struct {
	repo          Repository
	svc           TelegramService
	svcFunc       func() TelegramService
	ownerID       int64
	perms         *core.Permissions
	logger        logging.Logger
	enabled       bool
	maxWarns      int
	warnCooldown  time.Duration
	mu            sync.RWMutex
	approvedCache boundedApprovalCache
	warnIDs       map[int64][]int
	warnMu        sync.Mutex

	lastWarnTime   map[int64]time.Time
	warnTimeMu     sync.Mutex
	statusMu       sync.Mutex
	statusUsers    map[int64]*pmUserStatusLock
	statusOverflow int
	statusFallback [128]sync.Mutex

	eventBus *core.EventBus
	delivery *savedresponse.ResponseDelivery
}

type approvalCacheEntry struct {
	expiresAt time.Time
}

func NewService(repo Repository, svc any, ownerID int64, perms *core.Permissions, logger logging.Logger) *Service {
	if logger == nil {
		logger = logging.Nop()
	}
	s := &Service{
		repo:         repo,
		ownerID:      ownerID,
		perms:        perms,
		logger:       logger,
		enabled:      true,
		maxWarns:     DefaultMaxWarns,
		warnCooldown: DefaultWarnCooldown,
		warnIDs:      make(map[int64][]int),
		lastWarnTime: make(map[int64]time.Time),
		delivery:     savedresponse.NewResponseDelivery(savedresponse.NewService(nil)),
	}
	switch v := svc.(type) {
	case TelegramService:
		s.svc = v
	case func() TelegramService:
		s.svcFunc = v
	case func() core.TelegramServicer:
		s.svcFunc = func() TelegramService { return v() }
	}
	return s
}

func (s *Service) sendTemplate(
	ctx context.Context,
	svc TelegramService,
	peer tg.InputPeerClass,
	response savedresponse.Response,
	compiled *savedresponse.CompiledTemplate,
	vars savedresponse.TemplateVars,
) (*tg.Message, error) {
	if svc == nil {
		return nil, fmt.Errorf("pm permit telegram service is unavailable")
	}
	if s.delivery == nil {
		return nil, savedresponse.ErrResponseDeliveryUnavailable
	}
	var sent *tg.Message
	_, err := s.delivery.DeliverCompiled(ctx, response, compiled, vars, savedresponse.DeliverySink{
		SendText: func(text string) error {
			var sendErr error
			sent, sendErr = svc.SendMessage(ctx, peer, text)
			return sendErr
		},
	})
	return sent, err
}

func (s *Service) SetEventBus(eb *core.EventBus) {
	s.mu.Lock()
	s.eventBus = eb
	s.mu.Unlock()
}

func (s *Service) publishEvent(action string, userID int64, _ string, warnCount int, reason string, success bool, errStr string) {
	s.mu.RLock()
	eb := s.eventBus
	maxWarns := s.maxWarns
	s.mu.RUnlock()
	if eb == nil || !eb.HasSubscribersAtPriority(core.EventTypePMPermit, core.PriorityNormal) {
		return
	}
	// Reasons may be owner-supplied prose and MTProto errors may contain
	// private message content or credentials. Emit only categorical labels;
	// detailed failures remain in the returned error, not the EventBus.
	safeReason, state := categorizePMPermitOutcome(action, reason, success)
	if errStr != "" {
		errStr = "operation_failed"
	}
	eb.Publish(&core.PMPermitEvent{
		At:         time.Now(),
		Action:     action,
		State:      state,
		UserID:     userID,
		TargetName: "",
		WarnCount:  warnCount,
		MaxWarns:   maxWarns,
		Reason:     safeReason,
		Success:    success,
		Error:      errStr,
	})
}

func categorizePMPermitOutcome(action, reason string, success bool) (safeReason, state string) {
	switch action {
	case "warn":
		return "warning", "pending"
	case "approve":
		if success {
			return "approved", "approved"
		}
		return "approved", "pending"
	case "auto_approve":
		return "auto_approved", "approved"
	case "disapprove":
		return "approval_revoked", "pending"
	case "block":
		r := "blocked"
		if reason == "exceeded pm warning threshold" {
			r = "warning_threshold"
		}
		return r, "blocked"
	case "unblock":
		if success {
			return "unblocked", "pending"
		}
		return "unblocked", "blocked"
	default:
		return "state_changed", "pending"
	}
}

func (s *Service) SetWarnCooldown(d time.Duration) {
	s.mu.Lock()
	s.warnCooldown = d
	s.mu.Unlock()
}

func (s *Service) WarnCooldown() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.warnCooldown
}

func (s *Service) MaxWarns() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maxWarns
}

func (s *Service) IsBotSent(msgID int) bool {
	if svc := s.getService(); svc != nil {
		return svc.IsBotSent(msgID)
	}
	return false
}

// IsBotSentForPeer forwards peer-aware origin classification without falling
// back to globally ambiguous message IDs. Older Telegram transports remain
// supported, but cannot claim an origin without the peer-aware capability.
func (s *Service) IsBotSentForPeer(peer tg.PeerClass, msgID int, selfID int64) bool {
	if svc := s.getService(); svc != nil {
		if tracker, ok := svc.(interface {
			IsBotSentForPeer(tg.PeerClass, int, int64) bool
		}); ok {
			return tracker.IsBotSentForPeer(peer, msgID, selfID)
		}
	}
	return false
}

func (s *Service) OwnerID() int64 { return s.ownerID }
func (s *Service) IsSudoID(userID int64) bool {
	if s.perms != nil && s.perms.IsSudo(userID) {
		return true
	}
	return false
}
func (s *Service) getService() TelegramService {
	if s.svc != nil {
		return s.svc
	}
	if s.svcFunc != nil {
		return s.svcFunc()
	}
	return nil
}
func (s *Service) IsEnabled() bool         { s.mu.RLock(); defer s.mu.RUnlock(); return s.enabled }
func (s *Service) SetEnabled(enabled bool) { s.mu.Lock(); s.enabled = enabled; s.mu.Unlock() }
func (s *Service) SetMaxWarns(max int) {
	s.mu.Lock()
	if max > 0 {
		s.maxWarns = max
	}
	s.mu.Unlock()
}

func (s *Service) IsApproved(ctx context.Context, userID int64) (bool, error) {
	if s.perms != nil && s.perms.IsSudo(userID) {
		return true, nil
	}
	if userID == s.ownerID {
		return true, nil
	}
	unlock := s.lockUserStatus(userID)
	defer unlock()
	return s.isApprovedLocked(ctx, userID)
}

// Called only while the user status lock is held, including from PM ingress.
func (s *Service) isApprovedLocked(ctx context.Context, userID int64) (bool, error) {
	if value, ok := s.approvedCache.Load(userID); ok {
		entry := value.(approvalCacheEntry)
		if entry.expiresAt.IsZero() || time.Now().UTC().Before(entry.expiresAt) {
			return true, nil
		}
		s.approvedCache.Delete(userID)
	}
	if s.repo == nil {
		return false, fmt.Errorf("pm permit database is unavailable")
	}
	rec, err := s.repo.GetPMRecord(ctx, userID)
	if err != nil {
		return false, err
	}
	if rec == nil || rec.Status != StatusApproved {
		return false, nil
	}
	if rec.ExpiresAt != nil && time.Now().UTC().After(*rec.ExpiresAt) {
		if err := s.repo.SetPMStatus(ctx, userID, StatusPending, "approval expired", nil); err != nil {
			return false, fmt.Errorf("persist expired PM approval: %w", err)
		}
		return false, nil
	}
	entry := approvalCacheEntry{}
	if rec.ExpiresAt != nil {
		entry.expiresAt = *rec.ExpiresAt
	}
	s.approvedCache.Store(userID, entry)
	return true, nil
}

// addWarnID persists the bot-origin marker using the ingress context. If
// persistence fails, keep the bounded in-memory marker until a later retry.
func (s *Service) addWarnID(ctx context.Context, userID int64, msgID int) error {
	if msgID == 0 {
		return nil
	}
	var persistErr error
	if s.repo != nil {
		persistErr = s.repo.AddWarnMsgID(ctx, userID, msgID)
	}
	s.warnMu.Lock()
	if _, tracked := s.warnIDs[userID]; !tracked && len(s.warnIDs) >= maxPMPermitWarnUsers {
		// The DB is authoritative after eviction; never grow beyond capacity.
		remaining := maxPMPermitWarnUsers * 3 / 4
		for oldUser := range s.warnIDs {
			delete(s.warnIDs, oldUser)
			if len(s.warnIDs) <= remaining {
				break
			}
		}
	}
	s.warnIDs[userID] = append(s.warnIDs[userID], msgID)
	if len(s.warnIDs[userID]) > 20 {
		s.warnIDs[userID] = s.warnIDs[userID][len(s.warnIDs[userID])-20:]
	}
	s.warnMu.Unlock()
	if persistErr != nil {
		return fmt.Errorf("persist PM warning message ID: %w", persistErr)
	}
	return nil
}

// getWarnIDs uses the caller's deadline for the DB fallback and never
// silently treats a failed read as an empty durable warning list.
func (s *Service) getWarnIDs(ctx context.Context, userID int64) ([]int, error) {
	s.warnMu.Lock()
	ids := append([]int(nil), s.warnIDs[userID]...)
	s.warnMu.Unlock()
	if len(ids) == 0 && s.repo != nil {
		var err error
		ids, err = s.repo.GetWarnMsgIDs(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("read PM warning message IDs: %w", err)
		}
	}
	seen := make(map[int]struct{}, len(ids))
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// clearWarnIDs commits durable cleanup before evicting the in-memory copy.
// On SQLite failure callers may retry; no unbounded goroutine is spawned.
func (s *Service) clearWarnIDs(ctx context.Context, userID int64) error {
	if s.repo != nil {
		if err := s.repo.ClearWarnMsgIDs(ctx, userID); err != nil {
			return fmt.Errorf("clear PM warning message IDs: %w", err)
		}
	}
	s.warnMu.Lock()
	delete(s.warnIDs, userID)
	s.warnMu.Unlock()
	return nil
}

// IsWarnID only returns a definitive miss after successful storage lookup.
// This prevents an outgoing PMPermit warning from being auto-approved if
// SQLite is unavailable and its in-memory marker was evicted.
func (s *Service) IsWarnID(ctx context.Context, userID int64, msgID int) (bool, error) {
	if msgID == 0 {
		return false, nil
	}
	s.warnMu.Lock()
	for _, id := range s.warnIDs[userID] {
		if id == msgID {
			s.warnMu.Unlock()
			return true, nil
		}
	}
	s.warnMu.Unlock()
	if s.repo != nil {
		ids, err := s.repo.GetWarnMsgIDs(ctx, userID)
		if err != nil {
			return false, fmt.Errorf("check PM warning message ID: %w", err)
		}
		for _, id := range ids {
			if id == msgID {
				return true, nil
			}
		}
	}
	return false, nil
}

// IsPMPermitMessage checks if text matches any bot-generated PM permit warning or response.
func (s *Service) IsPMPermitMessage(text string) bool {
	if text == "" {
		return false
	}
	signatures := []string{
		"haven't approved you for private messaging",
		"PM Permit Limit Reached",
		"You are blocked from private messaging",
		"PM Permit Status",
		"PM Permit is now",
		"Approved user",
		"Revoked approval",
		"Blocked user",
	}
	for _, sig := range signatures {
		if strings.Contains(text, sig) {
			return true
		}
	}
	return false
}

// IsBlocked checks whether userID is currently marked as blocked in the database.
func (s *Service) IsBlocked(ctx context.Context, userID int64) bool {
	if s.repo == nil {
		return false
	}
	rec, err := s.repo.GetPMRecord(ctx, userID)
	return err == nil && rec != nil && rec.Status == StatusBlocked
}

func (s *Service) resolvePeer(userID int64) tg.InputPeerClass {
	return &tg.InputPeerUser{UserID: userID}
}

// GetRecord returns the authoritative durable PMPermit record for userID.
func (s *Service) GetRecord(ctx context.Context, userID int64) (*PMPermitRecord, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("pm permit database is unavailable")
	}
	return s.repo.GetPMRecord(ctx, userID)
}

// ManualWarnResult describes the outcome of an owner-triggered manual warning.
type ManualWarnResult struct {
	WarnCount int
	MaxWarns  int
	Blocked   bool
}

// ManualWarn issues one additional warning using the same durable warning counter
// and template as automatic PM ingress, bypassing only automatic burst cooldown.
func (s *Service) ManualWarn(ctx context.Context, peer tg.InputPeerClass, userID int64) (*ManualWarnResult, error) {
	if userID == 0 {
		return nil, fmt.Errorf("invalid user id")
	}
	if s.repo == nil {
		return nil, fmt.Errorf("pm permit database is unavailable")
	}
	if !usablePeer(peer) {
		return nil, fmt.Errorf("pm permit: unresolved or incomplete peer for user %d", userID)
	}
	svc := s.getService()
	if svc == nil {
		return nil, fmt.Errorf("pm permit: telegram service is unavailable")
	}

	unlock := s.lockUserStatus(userID)
	defer unlock()

	warnCount, err := s.repo.IncrementPMWarn(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("increment pm warn: %w", err)
	}
	s.mu.RLock()
	maxWarns := s.maxWarns
	s.mu.RUnlock()

	if warnCount >= maxWarns {
		if err := s.blockWithPeerAndWarnLocked(ctx, peer, userID, "exceeded pm warning threshold", warnCount); err != nil {
			return nil, err
		}
		msg, sendErr := s.sendTemplate(ctx, svc, peer, pmLimitResponse, pmLimitTemplate, savedresponse.TemplateVars{})
		if sendErr != nil {
			s.logger.Warn("failed to send pm limit reached message", logging.Int64("user_id", userID), logging.Error(sendErr))
		} else if msg != nil {
			if addErr := s.addWarnID(ctx, userID, msg.ID); addErr != nil {
				s.logger.Warn("PM limit warning ID not persisted", logging.Int64("user_id", userID), logging.Error(addErr))
			}
		}
		return &ManualWarnResult{WarnCount: warnCount, MaxWarns: maxWarns, Blocked: true}, nil
	}

	remaining := maxWarns - warnCount
	msg, err := s.sendTemplate(ctx, svc, peer, pmWarningResponse, pmWarningTemplate, savedresponse.TemplateVars{
		Extra: map[string]string{
			"count": strconv.Itoa(warnCount), "limit": strconv.Itoa(maxWarns), "remaining": strconv.Itoa(remaining),
		},
	})
	if err != nil {
		s.logger.Warn("failed to send manual pm warning message", logging.Int64("user_id", userID), logging.Error(err))
		s.publishEvent("warn", userID, "", warnCount, fmt.Sprintf("warning %d/%d", warnCount, maxWarns), false, err.Error())
		return nil, fmt.Errorf("send pm warning: %w", err)
	}
	if msg != nil {
		if addErr := s.addWarnID(ctx, userID, msg.ID); addErr != nil {
			s.logger.Warn("PM warning ID not persisted", logging.Int64("user_id", userID), logging.Error(addErr))
		}
	}
	s.publishEvent("warn", userID, "", warnCount, fmt.Sprintf("warning %d/%d", warnCount, maxWarns), true, "")
	return &ManualWarnResult{WarnCount: warnCount, MaxWarns: maxWarns, Blocked: false}, nil
}

func (s *Service) AutoApproveOutgoing(ctx context.Context, peer tg.InputPeerClass, userID int64) error {
	if userID == 0 || userID == s.ownerID || s.IsSudoID(userID) {
		return nil
	}
	unlock := s.lockUserStatus(userID)
	defer unlock()
	approved, err := s.isApprovedLocked(ctx, userID)
	if err != nil {
		return err
	}
	if approved {
		return nil
	}
	if s.repo == nil {
		return fmt.Errorf("pm permit database is unavailable")
	}
	// Telegram must unblock first; DB/cache never claim an unusable approval.
	if svc := s.getService(); svc != nil {
		if !usablePeer(peer) {
			return fmt.Errorf("pm permit: unresolved outgoing peer for user %d", userID)
		}
		if err := svc.UnblockUser(ctx, peer); err != nil {
			return fmt.Errorf("auto-approve unblock user: %w", err)
		}
	}
	if err := s.repo.SetPMStatus(ctx, userID, StatusApproved, "outgoing auto-approved", nil); err != nil {
		return err
	}
	s.approvedCache.Store(userID, approvalCacheEntry{})
	ids, idsErr := s.getWarnIDs(ctx, userID)
	if idsErr != nil {
		s.logger.Warn("failed to load PM warning IDs for cleanup", logging.Int64("user_id", userID), logging.Error(idsErr))
	}
	if len(ids) > 0 {
		if svc := s.getService(); svc != nil {
			if err := svc.DeleteMessage(ctx, peer, ids); err != nil {
				s.logger.Warn("failed to delete warning messages on auto-approve", logging.Int64("user_id", userID), logging.Error(err))
			}
		}
	}
	if err := s.clearWarnIDs(ctx, userID); err != nil {
		s.logger.Warn("failed to clear PM warning IDs", logging.Int64("user_id", userID), logging.Error(err))
	}
	if err := s.repo.ResetPMWarn(ctx, userID); err != nil {
		s.logger.Warn("failed to reset PM warn count after auto-approval", logging.Int64("user_id", userID), logging.Error(err))
	}
	s.publishEvent("auto_approve", userID, "", 0, "outgoing auto-approved", true, "")
	return nil
}

// Approve is for deliberately storage-only installations. Managed Telegram
// callers must use ApproveWithPeer so an actual access hash is supplied before
// durable approval can be published.
func (s *Service) Approve(ctx context.Context, userID int64, reason string, duration time.Duration) error {
	if s.svc != nil || s.svcFunc != nil {
		return fmt.Errorf("%w: use ApproveWithPeer", ErrResolvedApprovalPeer)
	}
	unlock := s.lockUserStatus(userID)
	defer unlock()
	if s.repo == nil {
		return fmt.Errorf("pm permit database is unavailable")
	}
	var exp *time.Time
	if duration != 0 {
		t := time.Now().UTC().Add(duration)
		exp = &t
	}
	if reason == "" {
		reason = "approved by user"
	}
	if err := s.repo.SetPMStatus(ctx, userID, StatusApproved, reason, exp); err != nil {
		return fmt.Errorf("persist storage-only PM approval: %w", err)
	}
	if err := s.repo.ResetPMWarn(ctx, userID); err != nil {
		s.logger.Warn("failed to reset PM warn count", logging.Int64("user_id", userID), logging.Error(err))
	}
	entry := approvalCacheEntry{}
	if exp != nil {
		entry.expiresAt = *exp
	}
	s.approvedCache.Store(userID, entry)
	if err := s.clearWarnIDs(ctx, userID); err != nil {
		s.logger.Warn("failed to clear PM warning IDs", logging.Int64("user_id", userID), logging.Error(err))
	}
	s.publishEvent("approve", userID, "", 0, reason, true, "")
	return nil
}

func (s *Service) Disapprove(ctx context.Context, userID int64) error {
	unlock := s.lockUserStatus(userID)
	defer unlock()
	if s.repo == nil {
		return fmt.Errorf("pm permit database is unavailable")
	}
	rec, err := s.repo.GetPMRecord(ctx, userID)
	if err != nil {
		return err
	}
	if rec != nil && rec.Status == StatusBlocked {
		return fmt.Errorf("user %d is blocked; use unblock instead of disapprove", userID)
	}
	if err := s.repo.ResetPMWarn(ctx, userID); err != nil {
		s.logger.Warn("failed to reset PM warnings after disapproval", logging.Int64("user_id", userID), logging.Error(err))
		return fmt.Errorf("reset PM warnings after disapproval: %w", err)
	}
	if err := s.repo.SetPMStatus(ctx, userID, StatusPending, "approval revoked", nil); err != nil {
		return err
	}
	s.approvedCache.Delete(userID)
	s.clearWarnCooldown(userID)
	if err := s.clearWarnIDs(ctx, userID); err != nil {
		s.logger.Warn("failed to clear PM warning IDs", logging.Int64("user_id", userID), logging.Error(err))
	}
	s.publishEvent("disapprove", userID, "", 0, "approval revoked", true, "")
	return nil
}

func (s *Service) Unblock(ctx context.Context, peer tg.InputPeerClass, userID int64) error {
	if userID == 0 {
		return fmt.Errorf("invalid user id")
	}
	unlock := s.lockUserStatus(userID)
	defer unlock()
	if s.repo == nil {
		return fmt.Errorf("pm permit database is unavailable")
	}
	// Do not publish a pending state while Telegram still blocks the peer.
	if svc := s.getService(); svc != nil {
		userPeer, ok := peer.(*tg.InputPeerUser)
		if !ok || !usablePeer(userPeer) || userPeer.UserID != userID {
			return fmt.Errorf("pm permit: unresolved or mismatched peer for user %d", userID)
		}
		if err := svc.UnblockUser(ctx, userPeer); err != nil {
			s.publishEvent("unblock", userID, "", 0, "unblocked by user", false, err.Error())
			return fmt.Errorf("unblock user via Telegram: %w", err)
		}
	}
	if err := s.repo.SetPMStatus(ctx, userID, StatusPending, "unblocked by user", nil); err != nil {
		return fmt.Errorf("persist PM unblock: %w", err)
	}
	s.approvedCache.Delete(userID)
	s.clearWarnCooldown(userID)
	if err := s.clearWarnIDs(ctx, userID); err != nil {
		s.logger.Warn("failed to clear PM warning IDs", logging.Int64("user_id", userID), logging.Error(err))
	}
	if err := s.repo.ResetPMWarn(ctx, userID); err != nil {
		s.logger.Warn("failed to reset PM warnings after unblock", logging.Int64("user_id", userID), logging.Error(err))
	}
	s.publishEvent("unblock", userID, "", 0, "unblocked by user", true, "")
	return nil
}

func (s *Service) Block(ctx context.Context, userID int64, reason string) error {
	return s.BlockWithPeer(ctx, nil, userID, reason)
}

func (s *Service) BlockWithPeer(ctx context.Context, peer tg.InputPeerClass, userID int64, reason string) error {
	unlock := s.lockUserStatus(userID)
	defer unlock()
	return s.blockWithPeerLocked(ctx, peer, userID, reason)
}

func (s *Service) blockWithPeerLocked(ctx context.Context, peer tg.InputPeerClass, userID int64, reason string) error {
	return s.blockWithPeerAndWarnLocked(ctx, peer, userID, reason, 0)
}

func (s *Service) blockWithPeerAndWarnLocked(ctx context.Context, peer tg.InputPeerClass, userID int64, reason string, warnCount int) error {
	if reason == "" {
		reason = "blocked by user"
	}
	if s.repo == nil {
		return fmt.Errorf("pm permit database is unavailable")
	}
	if err := s.repo.SetPMStatus(ctx, userID, StatusBlocked, reason, nil); err != nil {
		return err
	}
	s.approvedCache.Delete(userID)
	if svc := s.getService(); svc != nil {
		if peer == nil {
			peer = s.resolvePeer(userID)
		}
		if err := svc.BlockUser(ctx, peer); err != nil {
			s.publishEvent("block", userID, "", warnCount, reason, false, err.Error())
			return fmt.Errorf("block user via Telegram: %w", err)
		}
	}
	s.publishEvent("block", userID, "", warnCount, reason, true, "")
	return nil
}

// IngressOutcome classifies the authorization and delivery outcome of HandleIncomingPMOutcome.
type IngressOutcome string

const (
	OutcomeDisabled                IngressOutcome = "disabled"
	OutcomeExempt                  IngressOutcome = "exempt"
	OutcomeAllowed                 IngressOutcome = "allowed"
	OutcomeWarningDelivered        IngressOutcome = "warning_delivered"
	OutcomeWarningThresholdBlocked IngressOutcome = "warning_threshold_blocked"
	OutcomeWarningDeliveryFailed   IngressOutcome = "warning_delivery_failed"
	OutcomeCooldownSuppressed      IngressOutcome = "cooldown_suppressed"
	OutcomePeerUnavailable         IngressOutcome = "peer_unavailable"
	OutcomeBlockedIntercepted      IngressOutcome = "blocked_intercepted"
	OutcomeStateFailure            IngressOutcome = "state_failure"
)

// DeliveryStatus reports the warning/notice delivery dimension independently of state outcome.
type DeliveryStatus string

const (
	DeliveryNone       DeliveryStatus = "none"
	DeliveryDelivered  DeliveryStatus = "delivered"
	DeliveryFailed     DeliveryStatus = "failed"
	DeliverySuppressed DeliveryStatus = "suppressed"
)

// IngressResult separates message interception (Handled) from authorization/state outcome and delivery status.
type IngressResult struct {
	Handled  bool
	Outcome  IngressOutcome
	Delivery DeliveryStatus
}

func (s *Service) HandleIncomingPM(ctx context.Context, peer tg.InputPeerClass, senderID int64, actorOpts ...PMActor) (bool, error) {
	res, err := s.HandleIncomingPMOutcome(ctx, peer, senderID, actorOpts...)
	return res.Handled, err
}

func (s *Service) HandleIncomingPMOutcome(ctx context.Context, peer tg.InputPeerClass, senderID int64, actorOpts ...PMActor) (IngressResult, error) {
	if !s.IsEnabled() {
		return IngressResult{Handled: false, Outcome: OutcomeDisabled, Delivery: DeliveryNone}, nil
	}

	// 1. Actor-level bypass: bots, verified users, self
	if len(actorOpts) > 0 {
		actor := actorOpts[0]
		if actor.IsBot || actor.IsSelf || actor.Verified {
			return IngressResult{Handled: false, Outcome: OutcomeExempt, Delivery: DeliveryNone}, nil
		}
	}

	// 2. Privilege bypass: owner & sudo
	if senderID <= 0 {
		return IngressResult{Handled: true, Outcome: OutcomePeerUnavailable, Delivery: DeliveryNone}, nil
	}
	if senderID == s.ownerID || s.IsSudoID(senderID) {
		return IngressResult{Handled: false, Outcome: OutcomeExempt, Delivery: DeliveryNone}, nil
	}

	// Serialize decisions and status transitions for this user only.
	unlock := s.lockUserStatus(senderID)
	defer unlock()

	// 3. Approval check
	approved, err := s.isApprovedLocked(ctx, senderID)
	if err != nil {
		s.logger.Warn("pm permit approval check failed", logging.Error(err), logging.Int64("sender_id", senderID))
		return IngressResult{Handled: true, Outcome: OutcomeStateFailure, Delivery: DeliveryNone}, nil
	}
	if approved {
		return IngressResult{Handled: false, Outcome: OutcomeAllowed, Delivery: DeliveryNone}, nil
	}
	if s.repo == nil {
		return IngressResult{Handled: true, Outcome: OutcomeStateFailure, Delivery: DeliveryNone}, nil
	}

	// 4. Blocked state handling: SILENT DROP (no reply loop!)
	rec, readErr := s.repo.GetPMRecord(ctx, senderID)
	if readErr != nil {
		s.logger.Warn("PM state check failed closed", logging.Int64("sender_id", senderID), logging.Error(readErr))
		return IngressResult{Handled: true, Outcome: OutcomeStateFailure, Delivery: DeliveryNone}, nil
	}
	if rec != nil && rec.Status == StatusBlocked {
		return IngressResult{Handled: true, Outcome: OutcomeBlockedIntercepted, Delivery: DeliveryNone}, nil
	}

	// Authorization must not depend on a Telegram access hash. Approved
	// senders returned above; unapproved senders without a usable, matching
	// InputPeerUser must be intercepted without warning or consuming cooldown.
	userPeer, ok := peer.(*tg.InputPeerUser)
	if !ok || !usablePeer(userPeer) || userPeer.UserID != senderID {
		s.logger.Warn("pmpermit ingress peer unavailable", logging.Int64("sender_id", senderID))
		return IngressResult{Handled: true, Outcome: OutcomePeerUnavailable, Delivery: DeliveryNone}, nil
	}

	// 5. Atomically check cooldown/global capacity and reserve a slot.
	prevCooldown, hadPrevCooldown, allowed := s.tryRecordWarnCooldown(senderID)
	if !allowed {
		return IngressResult{Handled: true, Outcome: OutcomeCooldownSuppressed, Delivery: DeliverySuppressed}, nil
	}

	// 6. Warning counter increment; roll back cooldown reservation if DB fails.
	warnCount, err := s.repo.IncrementPMWarn(ctx, senderID)
	if err != nil {
		s.rollbackWarnCooldown(senderID, prevCooldown, hadPrevCooldown)
		s.logger.Warn("failed to increment pm warn", logging.Error(err))
		return IngressResult{Handled: true, Outcome: OutcomeStateFailure, Delivery: DeliveryNone}, nil
	}

	s.mu.RLock()
	maxWarns := s.maxWarns
	s.mu.RUnlock()

	svc := s.getService()
	if svc == nil {
		return IngressResult{Handled: true, Outcome: OutcomeWarningDeliveryFailed, Delivery: DeliveryFailed}, nil
	}

	if warnCount >= maxWarns {
		if err := s.blockWithPeerAndWarnLocked(ctx, userPeer, senderID, "exceeded pm warning threshold", warnCount); err != nil {
			s.logger.Warn("failed to apply PM block", logging.Int64("sender_id", senderID), logging.Error(err))
			return IngressResult{Handled: true, Outcome: OutcomeStateFailure, Delivery: DeliveryNone}, nil
		}
		delivery := DeliveryDelivered
		msg, err := s.sendTemplate(ctx, svc, userPeer, pmLimitResponse, pmLimitTemplate, savedresponse.TemplateVars{})
		if err != nil {
			delivery = DeliveryFailed
			s.logger.Warn("failed to send pm limit reached message", logging.Int64("user_id", senderID), logging.Error(err))
		} else if msg != nil {
			if err := s.addWarnID(ctx, senderID, msg.ID); err != nil {
				s.logger.Warn("PM limit warning ID not persisted", logging.Int64("sender_id", senderID), logging.Error(err))
			}
		}
		return IngressResult{Handled: true, Outcome: OutcomeWarningThresholdBlocked, Delivery: delivery}, nil
	}

	remaining := maxWarns - warnCount
	msg, err := s.sendTemplate(ctx, svc, userPeer, pmWarningResponse, pmWarningTemplate, savedresponse.TemplateVars{
		Extra: map[string]string{
			"count": strconv.Itoa(warnCount), "limit": strconv.Itoa(maxWarns), "remaining": strconv.Itoa(remaining),
		},
	})
	if err != nil {
		s.logger.Warn("failed to send pm warning message", logging.Int64("user_id", senderID), logging.Error(err))
		s.publishEvent("warn", senderID, "", warnCount, fmt.Sprintf("warning %d/%d", warnCount, maxWarns), false, err.Error())
		return IngressResult{Handled: true, Outcome: OutcomeWarningDeliveryFailed, Delivery: DeliveryFailed}, nil
	}
	if msg != nil {
		if err := s.addWarnID(ctx, senderID, msg.ID); err != nil {
			s.logger.Warn("PM warning ID not persisted", logging.Int64("sender_id", senderID), logging.Error(err))
		}
	}
	s.publishEvent("warn", senderID, "", warnCount, fmt.Sprintf("warning %d/%d", warnCount, maxWarns), true, "")
	return IngressResult{Handled: true, Outcome: OutcomeWarningDelivered, Delivery: DeliveryDelivered}, nil
}

func (s *Service) ListApproved(ctx context.Context, limit, offset int) ([]*PMPermitRecord, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("pm permit database is unavailable")
	}
	return s.repo.ListPMRecords(ctx, StatusApproved, limit, offset)
}

func (s *Service) ListBlocked(ctx context.Context, limit, offset int) ([]*PMPermitRecord, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("pm permit database is unavailable")
	}
	return s.repo.ListPMRecords(ctx, StatusBlocked, limit, offset)
}

func (s *Service) ListPending(ctx context.Context, limit, offset int) ([]*PMPermitRecord, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("pm permit database is unavailable")
	}
	return s.repo.ListPMRecords(ctx, StatusPending, limit, offset)
}

func (s *Service) GetStats(ctx context.Context) (pending, approved, blocked int, err error) {
	if s.repo == nil {
		return 0, 0, 0, fmt.Errorf("pm permit database is unavailable")
	}
	return s.repo.CountPMRecords(ctx)
}
