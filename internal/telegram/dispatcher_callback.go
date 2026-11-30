package telegram

import (
	"context"
	"fmt"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	rootinteraction "github.com/inipew/goultroid/internal/interaction"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/tasks"
)

// RegisterHooks binds message, edit, delete, callback query, inline query, and reaction handlers to a tg.UpdateDispatcher.
func (d *Dispatcher) RegisterHooks(dispatcher *tg.UpdateDispatcher) {
	dispatcher.OnNewMessage(d.OnNewMessage)
	dispatcher.OnNewChannelMessage(d.OnNewChannelMessage)
	dispatcher.OnEditMessage(d.OnEditMessage)
	dispatcher.OnEditChannelMessage(d.OnEditChannelMessage)
	dispatcher.OnDeleteMessages(d.OnDeleteMessages)
	dispatcher.OnDeleteChannelMessages(d.OnDeleteChannelMessages)
	dispatcher.OnBotCallbackQuery(d.OnBotCallbackQuery)
	dispatcher.OnInlineBotCallbackQuery(d.OnInlineBotCallbackQuery)
	dispatcher.OnBotInlineQuery(d.OnBotInlineQuery)
	dispatcher.OnBotInlineSend(d.OnBotInlineSend)
	dispatcher.OnMessageReactions(d.OnMessageReactions)
}

func (d *Dispatcher) publishNormalizedUpdate(ctx context.Context, e tg.Entities, update tg.UpdateClass, eventType core.EventType) {
	bus := d.getEventBus()
	if bus == nil || !bus.HasSubscribersAtPriority(eventType, core.PriorityNormal) {
		return
	}
	normalizer := d.getNormalizer()
	if normalizer == nil {
		return
	}
	evt, err := normalizer.Normalize(ctx, e, update)
	if err != nil || evt == nil || evt.Type() != eventType {
		return
	}
	bus.Publish(evt)
}

// OnNewMessage handles private and standard group message updates.
func (d *Dispatcher) OnNewMessage(ctx context.Context, e tg.Entities, update *tg.UpdateNewMessage) error {
	msg, ok := update.Message.(*tg.Message)
	if !ok {
		return nil
	}
	return d.dispatch(ctx, e, msg)
}

// OnNewChannelMessage handles supergroup and channel message updates.
func (d *Dispatcher) OnNewChannelMessage(ctx context.Context, e tg.Entities, update *tg.UpdateNewChannelMessage) error {
	msg, ok := update.Message.(*tg.Message)
	if !ok {
		return nil
	}
	return d.dispatch(ctx, e, msg)
}

// OnEditMessage handles edits in private chats and standard groups.
func (d *Dispatcher) OnEditMessage(ctx context.Context, e tg.Entities, update *tg.UpdateEditMessage) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeMessageEdited)
	return nil
}

// OnEditChannelMessage handles edits in supergroups and channels.
func (d *Dispatcher) OnEditChannelMessage(ctx context.Context, e tg.Entities, update *tg.UpdateEditChannelMessage) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeMessageEdited)
	return nil
}

// OnDeleteMessages handles bulk message deletions in private chats and standard groups.
func (d *Dispatcher) OnDeleteMessages(ctx context.Context, e tg.Entities, update *tg.UpdateDeleteMessages) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeMessagesDeleted)
	return nil
}

// OnDeleteChannelMessages handles bulk message deletions in supergroups and channels.
func (d *Dispatcher) OnDeleteChannelMessages(ctx context.Context, e tg.Entities, update *tg.UpdateDeleteChannelMessages) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeMessagesDeleted)
	return nil
}

// callbackInputPeer converts a Telegram PeerClass to InputPeerClass using Entities + resolver fallback.
func (d *Dispatcher) callbackInputPeer(ctx context.Context, peer tg.PeerClass, e tg.Entities) tg.InputPeerClass {
	if peer == nil {
		return nil
	}
	switch p := peer.(type) {
	case *tg.PeerUser:
		var accessHash int64
		if u, ok := e.Users[p.UserID]; ok && u != nil {
			accessHash = u.AccessHash
		}
		if accessHash == 0 {
			if resolver := d.getResolver(); resolver != nil {
				if resolved, _, err := resolver.ResolveUser(ctx, fmt.Sprintf("%d", p.UserID)); err == nil {
					if ipu, ok := resolved.(*tg.InputPeerUser); ok {
						accessHash = ipu.AccessHash
					}
				}
			}
		}
		if accessHash == 0 {
			return nil
		}
		return &tg.InputPeerUser{UserID: p.UserID, AccessHash: accessHash}
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: p.ChatID}
	case *tg.PeerChannel:
		var accessHash int64
		if ch, ok := e.Channels[p.ChannelID]; ok && ch != nil {
			accessHash = ch.AccessHash
		}
		if accessHash == 0 {
			if resolver := d.getResolver(); resolver != nil {
				if resolved, err := resolver.ResolveChat(ctx, fmt.Sprintf("-100%d", p.ChannelID)); err == nil {
					if ipc, ok := resolved.(*tg.InputPeerChannel); ok {
						accessHash = ipc.AccessHash
					}
				}
			}
		}
		if accessHash == 0 {
			return nil
		}
		return &tg.InputPeerChannel{ChannelID: p.ChannelID, AccessHash: accessHash}
	default:
		return nil
	}
}

func (d *Dispatcher) dispatchNativeInteraction(ctx context.Context, event *core.CallbackQueryEvent) (bool, error) {
	if event == nil {
		return false, nil
	}
	native := d.getNativeInteractions()
	if native == nil {
		if !rootinteraction.OwnsCallbackData(event.Data) {
			return false, nil
		}
		if svc := d.getCallbackAnswerer(); svc != nil {
			_ = svc.AnswerCallbackQuery(ctx, event.QueryID, "Interaction service unavailable.", false)
		}
		return true, core.ErrUnavailable
	}
	handled, err := native.HandleCallback(ctx, event)
	if !handled {
		return false, nil
	}
	if err != nil {
		d.logger.Debug("native interaction callback rejected", logging.Int64("query_id", event.QueryID), logging.Error(err))
	}
	return true, err
}

const unknownCallbackExpiredText = "⌛ Interaction expired. Please reopen it."

func (d *Dispatcher) answerUnknownCallback(ctx context.Context, event *core.CallbackQueryEvent) {
	if event == nil {
		return
	}
	text := unknownCallbackExpiredText
	if string(event.Data) == "noop" {
		text = ""
	}
	if svc := d.getCallbackAnswerer(); svc != nil {
		_ = svc.AnswerCallbackQuery(ctx, event.QueryID, text, false)
	}
}

func (d *Dispatcher) answerDuplicateCallback(ctx context.Context, queryID int64) {
	if queryID == 0 {
		return
	}
	if svc := d.getCallbackAnswerer(); svc != nil {
		_ = svc.AnswerCallbackQuery(ctx, queryID, "", false)
	}
}

// OnBotCallbackQuery handles inline keyboard button callback queries.
func (d *Dispatcher) OnBotCallbackQuery(ctx context.Context, e tg.Entities, update *tg.UpdateBotCallbackQuery) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	var callbackClaim dispatcherCallbackClaim
	if d.idempotencyMgr != nil {
		key := fmt.Sprintf("cb:%d", update.QueryID)
		var isNew bool
		var claimErr error
		callbackClaim, isNew, claimErr = d.beginCallbackClaim(ctx, key)
		if claimErr != nil {
			d.logger.Error("callback idempotency claim failed",
				logging.Component("telegram"),
				logging.Operation("callback"),
				logging.Event("callback_idempotency_claim_failed"),
				logging.String("key", key),
				logging.Int64("query_id", update.QueryID),
				logging.Error(claimErr),
			)
			if svc := d.getCallbackAnswerer(); svc != nil {
				_ = svc.AnswerCallbackQuery(ctx, update.QueryID, "Interaction service temporarily unavailable.", true)
			}
			return nil
		}
		if !isNew {
			d.answerDuplicateCallback(ctx, update.QueryID)
			return nil
		}
	}
	if err := d.reserveCallbackClaim(ctx, callbackClaim); err != nil {
		d.logger.Error("callback reservation failed before task admission",
			logging.Component("telegram"),
			logging.Operation("callback"),
			logging.Event("callback_reservation_failed"),
			logging.String("key", callbackClaim.key),
			logging.Error(err),
		)
		if svc := d.getCallbackAnswerer(); svc != nil {
			_ = svc.AnswerCallbackQuery(ctx, update.QueryID, "Interaction service temporarily unavailable.", true)
		}
		return nil
	}
	inputPeer := d.callbackInputPeer(ctx, update.Peer, e)
	evt := canonicalCallbackQueryEvent(update, inputPeer, time.Now())

	bus := d.getEventBus()
	if bus != nil && bus.HasSubscribersAtPriority(core.EventTypeCallbackQuery, core.PriorityNormal) {
		bus.Publish(evt)
	}

	handled, dispatchErr := d.dispatchNativeInteraction(ctx, evt)
	if handled {
		if dispatchErr != nil {
			d.releaseCallbackClaim(ctx, callbackClaim)
			return nil
		}
		return nil
	}
	d.answerUnknownCallback(ctx, evt)
	return nil
}

// OnInlineBotCallbackQuery handles inline message button callback queries.
func (d *Dispatcher) OnInlineBotCallbackQuery(ctx context.Context, e tg.Entities, update *tg.UpdateInlineBotCallbackQuery) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	var callbackClaim dispatcherCallbackClaim
	if d.idempotencyMgr != nil {
		key := fmt.Sprintf("inline_cb:%d", update.QueryID)
		var isNew bool
		var claimErr error
		callbackClaim, isNew, claimErr = d.beginCallbackClaim(ctx, key)
		if claimErr != nil {
			d.logger.Error("inline callback idempotency claim failed",
				logging.Component("telegram"),
				logging.Operation("inline_callback"),
				logging.Event("inline_callback_idempotency_claim_failed"),
				logging.String("key", key),
				logging.Int64("query_id", update.QueryID),
				logging.Error(claimErr),
			)
			if svc := d.getCallbackAnswerer(); svc != nil {
				_ = svc.AnswerCallbackQuery(ctx, update.QueryID, "Interaction service temporarily unavailable.", true)
			}
			return nil
		}
		if !isNew {
			d.answerDuplicateCallback(ctx, update.QueryID)
			return nil
		}
	}
	if err := d.reserveCallbackClaim(ctx, callbackClaim); err != nil {
		d.logger.Error("inline callback reservation failed before task admission",
			logging.Component("telegram"),
			logging.Operation("inline_callback"),
			logging.Event("inline_callback_reservation_failed"),
			logging.String("key", callbackClaim.key),
			logging.Error(err),
		)
		if svc := d.getCallbackAnswerer(); svc != nil {
			_ = svc.AnswerCallbackQuery(ctx, update.QueryID, "Interaction service temporarily unavailable.", true)
		}
		return nil
	}
	evt := canonicalInlineCallbackQueryEvent(update, time.Now())

	bus := d.getEventBus()
	if bus != nil && bus.HasSubscribersAtPriority(core.EventTypeCallbackQuery, core.PriorityNormal) {
		bus.Publish(evt)
	}

	handled, dispatchErr := d.dispatchNativeInteraction(ctx, evt)
	if handled {
		if dispatchErr != nil {
			d.releaseCallbackClaim(ctx, callbackClaim)
			return nil
		}
		return nil
	}
	d.answerUnknownCallback(ctx, evt)
	return nil
}

// OnBotInlineQuery handles incoming inline search query requests.
func (d *Dispatcher) OnBotInlineQuery(ctx context.Context, e tg.Entities, update *tg.UpdateBotInlineQuery) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	engine := d.getInlineEngine()
	if engine == nil {
		return nil
	}
	client := d.taskClient()
	if client != nil {
		taskID := fmt.Sprintf("inline:%d", update.QueryID)
		owner := fmt.Sprintf("telegram:user:%d", update.UserID)
		d.inFlight.Add(1)
		_, err := client.Submit(ctx, tasks.WorkSpec{
			ID:               tasks.TaskID(taskID),
			QuotaOwner:       tasks.OwnerID(owner),
			Pool:             "interactive",
			Class:            tasks.PriorityInteractive,
			OrderingKey:      fmt.Sprintf("inline:%d", update.QueryID),
			ExecutionTimeout: 5 * time.Second,
			Handler: func(taskCtx context.Context) error {
				return engine.ExecuteWithPeerType(taskCtx, d.getInlineAnswerer(), update.QueryID, update.UserID, update.Query, update.Offset, update.PeerType)
			},
			OnComplete: func(tasks.TaskResult) { d.inFlight.Done() },
		})
		if err != nil {
			d.inFlight.Done()
			d.logger.Warn("inline query admission rejected", logging.Int64("query_id", update.QueryID), logging.Error(err))
			return err
		}
		return nil
	}
	return ErrTasksNotConfigured
}

// OnBotInlineSend handles inline result chosen feedback (observational only).
func (d *Dispatcher) OnBotInlineSend(ctx context.Context, e tg.Entities, update *tg.UpdateBotInlineSend) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeInlineChosen)
	return nil
}

// OnMessageReactions handles reaction updates on messages.
func (d *Dispatcher) OnMessageReactions(ctx context.Context, e tg.Entities, update *tg.UpdateMessageReactions) error {
	release, accepted := d.admitIngress()
	if !accepted {
		return nil
	}
	defer release()

	d.publishNormalizedUpdate(ctx, e, update, core.EventTypeReactionUpdated)
	return nil
}

// extractChatIDFromPeer returns a numeric chat ID for the given peer class.
func extractChatIDFromPeer(peer tg.PeerClass) int64 {
	if peer == nil {
		return 0
	}
	switch p := peer.(type) {
	case *tg.PeerUser:
		return p.UserID
	case *tg.PeerChat:
		return p.ChatID
	case *tg.PeerChannel:
		return p.ChannelID
	}
	return 0
}
