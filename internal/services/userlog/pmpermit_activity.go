package userlog

import (
	"context"
	"fmt"
	"html"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
)

const defaultPMLogTrackerCap = 512

// MessageEditor is an optional extension of Sender for editing existing log messages.
type MessageEditor interface {
	EditMessage(context.Context, tg.InputPeerClass, int, string) error
}

type pmLogEntry struct {
	destID int64
	msgID  int
}

type pmLogTracker struct {
	mu      sync.Mutex
	cap     int
	entries map[int64]pmLogEntry
	order   []int64
}

func newPMLogTracker(capacity int) *pmLogTracker {
	if capacity <= 0 {
		capacity = defaultPMLogTrackerCap
	}
	return &pmLogTracker{
		cap:     capacity,
		entries: make(map[int64]pmLogEntry, capacity),
		order:   make([]int64, 0, capacity),
	}
}

func (t *pmLogTracker) get(userID, destID int64) (int, bool) {
	if t == nil || userID == 0 || destID == 0 {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[userID]
	if !ok || entry.destID != destID || entry.msgID <= 0 {
		return 0, false
	}
	return entry.msgID, true
}

func (t *pmLogTracker) set(userID, destID int64, msgID int) {
	if t == nil || userID == 0 || destID == 0 || msgID <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.entries[userID]; !exists {
		if len(t.order) >= t.cap {
			evictID := t.order[0]
			t.order = t.order[1:]
			delete(t.entries, evictID)
		}
		t.order = append(t.order, userID)
	}
	t.entries[userID] = pmLogEntry{destID: destID, msgID: msgID}
}

func (t *pmLogTracker) clear(userID int64) {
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

// ResolvePMPermitState normalizes a PMPermitEvent into a canonical display state.
func ResolvePMPermitState(evt *core.PMPermitEvent) string {
	if evt == nil {
		return "PENDING"
	}
	switch strings.ToLower(strings.TrimSpace(evt.State)) {
	case "approved":
		return "APPROVED"
	case "blocked":
		return "BLOCKED"
	case "pending":
		return "PENDING"
	}
	switch strings.ToLower(strings.TrimSpace(evt.Action)) {
	case "approve", "auto_approve":
		if evt.Success {
			return "APPROVED"
		}
		return "PENDING"
	case "block":
		if evt.Success {
			return "BLOCKED"
		}
		return "PENDING"
	case "unblock":
		if evt.Success {
			return "PENDING"
		}
		return "BLOCKED"
	default:
		return "PENDING"
	}
}

// FormatPMPermitActivity renders a safe, HTML-escaped Telegram UserLog entry for a PMPermitEvent.
func FormatPMPermitActivity(evt *core.PMPermitEvent) string {
	if evt == nil {
		return "<b>PMPermit</b>\n<b>State:</b> <code>PENDING</code>"
	}
	state := ResolvePMPermitState(evt)
	var b strings.Builder
	fmt.Fprintf(&b, "<b>PMPermit</b> — <b>%s</b>\n", html.EscapeString(state))

	// Identity (UserID is always the stable fallback; escape any display/username).
	var idParts []string
	if name := strings.TrimSpace(evt.TargetName); name != "" {
		idParts = append(idParts, html.EscapeString(name))
	}
	if uname := strings.TrimPrefix(strings.TrimSpace(evt.Username), "@"); uname != "" {
		idParts = append(idParts, "@"+html.EscapeString(uname))
	}
	if len(idParts) > 0 {
		fmt.Fprintf(&b, "<b>User:</b> %s (<code>%d</code>)\n", strings.Join(idParts, " "), evt.UserID)
	} else {
		fmt.Fprintf(&b, "<b>User ID:</b> <code>%d</code>\n", evt.UserID)
	}

	if evt.MaxWarns > 0 {
		remaining := evt.MaxWarns - evt.WarnCount
		if remaining < 0 {
			remaining = 0
		}
		fmt.Fprintf(&b, "<b>Warnings:</b> <code>%d / %d</code> (%d remaining)\n", evt.WarnCount, evt.MaxWarns, remaining)
	} else if evt.WarnCount > 0 {
		fmt.Fprintf(&b, "<b>Warnings:</b> <code>%d</code>\n", evt.WarnCount)
	}

	if eventLabel := formatPMPermitEventLabel(evt); eventLabel != "" {
		fmt.Fprintf(&b, "<b>Event:</b> %s\n", html.EscapeString(eventLabel))
	}

	outcome := "OK"
	if !evt.Success {
		outcome = "Failed"
	}
	if errCode := strings.TrimSpace(evt.Error); !evt.Success && errCode != "" {
		fmt.Fprintf(&b, "<b>Outcome:</b> %s (<code>%s</code>)\n", outcome, html.EscapeString(errCode))
	} else {
		fmt.Fprintf(&b, "<b>Outcome:</b> %s\n", outcome)
	}

	ts := evt.At
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	fmt.Fprintf(&b, "<b>Time:</b> <code>%s</code>", ts.Format(time.RFC3339))
	return b.String()
}

func formatPMPermitEventLabel(evt *core.PMPermitEvent) string {
	reason := strings.TrimSpace(evt.Reason)
	action := strings.ToLower(strings.TrimSpace(evt.Action))
	switch {
	case reason == "warning_threshold":
		return "warning threshold reached"
	case action == "warn":
		return "warning issued"
	case action == "auto_approve":
		return "auto-approved (outgoing PM)"
	case action == "approve":
		return "approved by owner"
	case action == "disapprove":
		return "approval revoked"
	case action == "block":
		return "blocked by owner"
	case action == "unblock":
		return "unblocked by owner"
	case reason != "":
		return reason
	default:
		return action
	}
}

// SetPMPermitInteractiveDeliverer registers an optional interactive (a2) delivery
// handler for PMPermit activity entries. Returning (false, nil) falls back to plain delivery.
func (s *Service) SetPMPermitInteractiveDeliverer(fn func(context.Context, LogDestination, *core.PMPermitEvent) (bool, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.pmInteractive = fn
	s.mu.Unlock()
}

func (s *Service) getPMInteractiveDeliverer() func(context.Context, LogDestination, *core.PMPermitEvent) (bool, error) {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	fn := s.pmInteractive
	s.mu.RUnlock()
	return fn
}

// LogPMPermitActivity renders and delivers (or edits) a PMPermit activity log entry.
func (s *Service) LogPMPermitActivity(ctx context.Context, evt *core.PMPermitEvent) error {
	if evt == nil {
		return nil
	}
	enabled, err := s.IsFeatureEnabled(ctx, SettingActionsEnable)
	if err != nil {
		s.logEvent(ctx, true, "action", "setting_lookup_failed", "failed to check actions setting",
			logging.String("error_code", "setting_lookup_failed"),
		)
		return err
	}
	if !enabled {
		return nil
	}
	dest, err := s.GetDestination(ctx)
	if err != nil {
		s.logEvent(ctx, true, "delivery", "destination_lookup_failed", "failed to retrieve userlog destination",
			logging.String("error_code", "destination_lookup_failed"),
		)
		s.recordFailure(err)
		return err
	}
	if dest == nil || dest.ID == 0 {
		return nil
	}

	if interactive := s.getPMInteractiveDeliverer(); interactive != nil {
		handled, intErr := interactive(ctx, *dest, evt)
		if handled {
			if intErr != nil {
				s.logEvent(ctx, false, "delivery", "delivery_failed", "interactive pmpermit activity userlog delivery failed",
					logging.String("destination_type", string(dest.Type)),
					logging.Int64("destination_id", dest.ID),
					logging.Error(intErr),
				)
				s.recordFailure(intErr)
				return intErr
			}
			s.recordSuccess()
			return nil
		}
	}

	svc := s.getService()
	if svc == nil {
		err := fmt.Errorf("%w: telegram service is nil", core.ErrInternal)
		s.recordFailure(err)
		return err
	}

	text := FormatPMPermitActivity(evt)
	peer := dest.InputPeer()

	if msgID, ok := s.pmTracker.get(evt.UserID, dest.ID); ok {
		if editor, canEdit := svc.(MessageEditor); canEdit {
			editErr := editor.EditMessage(ctx, peer, msgID, text)
			if editErr == nil {
				s.recordSuccess()
				return nil
			}
			// Message may have been deleted or become uneditable; clear stale association
			// and fall through to send a fresh non-duplicative status entry.
			s.pmTracker.clear(evt.UserID)
		}
	}

	msg, err := svc.SendMessage(ctx, peer, text)
	if err != nil {
		s.logEvent(ctx, false, "delivery", "delivery_failed", "pmpermit activity userlog delivery failed",
			logging.String("destination_type", string(dest.Type)),
			logging.Int64("destination_id", dest.ID),
			logging.Error(err),
		)
		s.recordFailure(err)
		return err
	}
	if msg != nil && msg.ID > 0 {
		s.pmTracker.set(evt.UserID, dest.ID, msg.ID)
	}
	s.recordSuccess()
	return nil
}
