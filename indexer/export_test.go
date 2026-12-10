package indexer

import (
	"context"
	"time"
)

// NewZMQHashBlockTriggerWithIdle is NewZMQHashBlockTrigger with a chosen idle timeout.
var NewZMQHashBlockTriggerWithIdle = newZMQHashBlockTrigger

// SetThrottle replaces how the syncer waits between trigger-started passes; call before Sync.
func SetThrottle(s *BlockSyncer, throttle func(ctx context.Context, d time.Duration) bool) {
	s.throttle = throttle
}

// RetryWait exposes retryWait.
func RetryWait(fails int) uint64 { return retryWait(fails) }
