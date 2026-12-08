package common

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewMutexRPCClientValidation(t *testing.T) {
	t.Parallel()

	_, err := NewMutexRPCClient(RPCMethodLimitsConfig{})
	require.ErrorContains(t, err, "no methods configured")

	_, err = NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 0}})
	require.ErrorContains(t, err, "getblock: limit must be positive")

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 1}})
	require.NoError(t, err)
	require.NotNil(t, c)
}

func TestWithRPCLimitsUnknownMethod(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 10}})
	require.NoError(t, err)

	called := false
	_, err = WithRPCLimits(context.Background(), c, "getblockhash", func() (int, error) {
		called = true

		return 0, nil
	})

	require.ErrorContains(t, err, "rpc method getblockhash has no configured limit")
	require.False(t, called)
}

func TestWithRPCLimitsPassesResultAndError(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 100}})
	require.NoError(t, err)

	got, err := WithRPCLimits(context.Background(), c, "getblock", func() (string, error) {
		return "block", nil
	})
	require.NoError(t, err)
	require.Equal(t, "block", got)

	errNode := errors.New("node error")
	_, err = WithRPCLimits(context.Background(), c, "getblock", func() (string, error) {
		return "", errNode
	})
	require.ErrorIs(t, err, errNode)
}

func TestWithRPCLimitsRetriesAfterRateLimit(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 100}})
	require.NoError(t, err)

	const retryAfter = 50 * time.Millisecond

	calls := 0
	start := time.Now().UTC()

	got, err := WithRPCLimits(context.Background(), c, "getblock", func() (int, error) {
		calls++
		if calls == 1 {
			return 0, &RateLimitError{RetryAfter: retryAfter}
		}

		return 7, nil
	})

	require.NoError(t, err)
	require.Equal(t, 7, got)
	require.Equal(t, 2, calls)
	require.GreaterOrEqual(t, time.Since(start), retryAfter)
}

func TestWithRPCLimitsCooldownIsPerMethod(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{
		Methods: map[string]int{"getblock": 100, "getblockhash": 100},
	})
	require.NoError(t, err)

	limited := make(chan struct{})

	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer wg.Done()

		first := true
		_, _ = WithRPCLimits(context.Background(), c, "getblock", func() (int, error) {
			if first {
				first = false

				close(limited)

				return 0, &RateLimitError{RetryAfter: 5 * time.Second}
			}

			return 0, nil
		})
	}()

	<-limited

	// getblock is cooling down for 5s; getblockhash must not wait for it.
	start := time.Now().UTC()
	_, err = WithRPCLimits(context.Background(), c, "getblockhash", func() (int, error) { return 1, nil })
	require.NoError(t, err)
	require.Less(t, time.Since(start), 2*time.Second)

	wg.Wait()
}

func TestWithRPCLimitsContextCancelledDuringCooldown(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 100}})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	var calls atomic.Int32

	_, err = WithRPCLimits(ctx, c, "getblock", func() (int, error) {
		calls.Add(1)

		return 0, &RateLimitError{RetryAfter: time.Minute}
	})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), calls.Load())
}

func TestWithRPCLimitsEnforcesRate(t *testing.T) {
	t.Parallel()

	// 10 calls per 200ms: burst 1, then one call every ~22ms.
	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{
		Window:  200 * time.Millisecond,
		Methods: map[string]int{"getblock": 10},
	})
	require.NoError(t, err)

	start := time.Now().UTC()

	for range 6 {
		_, err := WithRPCLimits(context.Background(), c, "getblock", func() (int, error) { return 0, nil })
		require.NoError(t, err)
	}

	// The first call uses the burst; the next five wait ~22ms each.
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
}

func TestRateLimitErrorFromResponse(t *testing.T) {
	t.Parallel()

	require.NoError(t, RateLimitErrorFromResponse(nil))
	require.NoError(t, RateLimitErrorFromResponse(&http.Response{StatusCode: http.StatusOK}))

	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	resp.Header.Set("Retry-After", "3")

	err := RateLimitErrorFromResponse(resp)

	var rateLimitErr *RateLimitError
	require.ErrorAs(t, err, &rateLimitErr)
	assert.Equal(t, 3*time.Second, rateLimitErr.RetryAfter)
	assert.Contains(t, err.Error(), "retry after 3s")
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	assert.Equal(t, defaultRetryAfter, ParseRetryAfter(""))
	assert.Equal(t, defaultRetryAfter, ParseRetryAfter("0"))
	assert.Equal(t, defaultRetryAfter, ParseRetryAfter("-5"))
	assert.Equal(t, defaultRetryAfter, ParseRetryAfter("soon"))
	assert.Equal(t, 7*time.Second, ParseRetryAfter("7"))

	past := time.Now().UTC().Add(-time.Minute).Format(http.TimeFormat)
	assert.Equal(t, defaultRetryAfter, ParseRetryAfter(past))

	future := time.Now().UTC().Add(time.Minute).Format(http.TimeFormat)
	got := ParseRetryAfter(future)
	assert.Greater(t, got, 50*time.Second)
	assert.LessOrEqual(t, got, time.Minute)
}

func TestWithRPCLimitsQueuedCallerHonoursContext(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 100}})
	require.NoError(t, err)

	inCall := make(chan struct{})
	release := make(chan struct{})

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = WithRPCLimits(context.Background(), c, "getblock", func() (int, error) {
			close(inCall)
			<-release

			return 0, nil
		})
	}()

	<-inCall

	// The first caller holds getblock; a queued caller must give up when its ctx ends.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err = WithRPCLimits(ctx, c, "getblock", func() (int, error) { return 1, nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)
	<-done
}

func TestWithRPCLimitsReleasesSlotsOnPanic(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{Methods: map[string]int{"getblock": 100}})
	require.NoError(t, err)

	require.Panics(t, func() {
		_, _ = WithRPCLimits(context.Background(), c, "getblock", func() (int, error) {
			panic("decoder bug") //nolint:gocritic // the panic is what is tested
		})
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	got, err := WithRPCLimits(ctx, c, "getblock", func() (int, error) { return 5, nil })
	require.NoError(t, err, "a panicking call must not leave the client locked")
	require.Equal(t, 5, got)
}

func TestWithRPCLimitsCapsRetryAfter(t *testing.T) {
	t.Parallel()

	c, err := NewMutexRPCClient(RPCMethodLimitsConfig{
		MaxRetryAfter: 10 * time.Millisecond,
		Methods:       map[string]int{"getblock": 100},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	calls := 0
	got, err := WithRPCLimits(ctx, c, "getblock", func() (int, error) {
		calls++
		if calls == 1 {
			return 0, &RateLimitError{RetryAfter: time.Hour}
		}

		return 9, nil
	})

	require.NoError(t, err, "an hour-long Retry-After is capped at MaxRetryAfter")
	require.Equal(t, 9, got)
	require.Equal(t, 2, calls)
}
