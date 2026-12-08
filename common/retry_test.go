package common

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExecuteWithRetry(t *testing.T) {
	t.Parallel()

	t.Run("retries a retryable error until success", func(t *testing.T) {
		t.Parallel()

		calls := 0
		got, err := ExecuteWithRetry(context.Background(), func(context.Context) (int, error) {
			calls++
			if calls < 3 {
				return 0, ErrRetryTryAgain
			}

			return 42, nil
		}, WithRetryCount(5), WithRetryWaitTime(time.Millisecond))

		require.NoError(t, err)
		require.Equal(t, 42, got)
		require.Equal(t, 3, calls)
	})

	t.Run("stops on a non-retryable error", func(t *testing.T) {
		t.Parallel()

		errFatal := errors.New("fatal")
		calls := 0
		_, err := ExecuteWithRetry(context.Background(), func(context.Context) (int, error) {
			calls++

			return 0, errFatal
		}, WithRetryCount(5), WithRetryWaitTime(time.Millisecond))

		require.ErrorIs(t, err, errFatal)
		require.Equal(t, 1, calls)
	})

	t.Run("gives up after the retry count", func(t *testing.T) {
		t.Parallel()

		calls := 0
		_, err := ExecuteWithRetry(context.Background(), func(context.Context) (int, error) {
			calls++

			return 0, ErrRetryTryAgain
		}, WithRetryCount(3), WithRetryWaitTime(time.Millisecond),
			WithIsRetryableError(func(err error) bool { return errors.Is(err, ErrRetryTryAgain) }))

		require.ErrorIs(t, err, ErrRetryTimeout)
		require.Equal(t, 3, calls)
	})
}
