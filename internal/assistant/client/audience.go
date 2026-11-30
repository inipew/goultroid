package client

import (
	"context"
	"time"

	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/pmrelay"
)

func touchAssistantAudience(
	ctx context.Context,
	registry pmrelay.AudienceRegistry,
	userID int64,
	source pmrelay.AudienceSource,
	logger logging.Logger,
) {
	if registry == nil || userID <= 0 {
		return
	}
	if _, err := registry.TouchAudience(ctx, pmrelay.AudienceTouch{
		UserID: userID,
		Source: source,
		SeenAt: time.Now().UTC(),
	}); err != nil && logger != nil {
		logger.Warn("assistant: audience registry touch failed",
			logging.Component("assistant"),
			logging.Operation("audience"),
			logging.Event("audience_touch_failed"),
			logging.Int64("user_id", userID),
			logging.Int("source", int(source)),
			logging.Error(err),
		)
	}
}

func (c *AssistantClient) touchAudience(ctx context.Context, userID int64, source pmrelay.AudienceSource) {
	if c == nil {
		return
	}
	c.mu.RLock()
	registry := c.audience
	logger := c.logger
	c.mu.RUnlock()
	touchAssistantAudience(ctx, registry, userID, source, logger)
}
