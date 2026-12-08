package common

import (
	"context"

	infracommon "github.com/Ethernal-Tech/cardano-infrastructure/common"
)

// The retry helpers come from cardano-infrastructure, as in solana-infrastructure, so every
// chain integration retries with the same semantics and options.
type RetryConfigOption = infracommon.RetryConfigOption

var (
	ErrRetryTimeout  = infracommon.ErrRetryTimeout
	ErrRetryTryAgain = infracommon.ErrRetryTryAgain

	WithRetryCount       = infracommon.WithRetryCount
	WithRetryWaitTime    = infracommon.WithRetryWaitTime
	WithIsRetryableError = infracommon.WithIsRetryableError
	WithLogger           = infracommon.WithLogger
)

// ExecuteWithRetry runs handler until it succeeds, returns an error that is not retryable, the
// retry count is used up (ErrRetryTimeout) or ctx is done. It is
// cardano-infrastructure's common.ExecuteWithRetry.
func ExecuteWithRetry[T any](
	ctx context.Context, handler func(context.Context) (T, error), options ...RetryConfigOption,
) (T, error) {
	return infracommon.ExecuteWithRetry(ctx, handler, options...)
}
