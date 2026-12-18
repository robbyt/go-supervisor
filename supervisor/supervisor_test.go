package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/robbyt/go-supervisor/internal/mocks"
	"github.com/robbyt/go-supervisor/supervisor/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Tests for supervisor options and initialization

// TestPIDZero_NewPIDZero tests creating a new PIDZero instance.
func TestPIDZero_NewPIDZero(t *testing.T) {
	// Create a mock runnable for testing
	mockRunnable := mocks.NewMockRunnable()
	stateChan := make(chan string)
	mockRunnable.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable.On("Stop").Maybe()
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx := context.Background()
	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	assert.NotNil(t, pid0)
	assert.Len(t, pid0.runnables, 1)

	assert.Equal(t, "Supervisor<runnables: 1>", pid0.String())
}

// TestPIDZero_WithLogHandler tests the WithLogHandler option.
func TestPIDZero_WithLogHandler(t *testing.T) {
	t.Parallel()

	// Create a custom log handler
	customHandler := slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})

	// Create a PIDZero with the custom log handler
	mockRunnable := mocks.NewMockRunnable()
	stateChan := make(chan string)
	mockRunnable.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable.On("Stop").Maybe()
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()
	pid0, err := New(WithRunnables(mockRunnable), WithLogHandler(customHandler))
	require.NoError(t, err)

	// Verify that the logger was set correctly
	// We can't directly compare the loggers, but we can verify it's not nil
	assert.NotNil(t, pid0.logger)

	// Test with nil handler (should use default)
	mockRunnable2 := mocks.NewMockRunnable()
	stateChan2 := make(chan string)
	mockRunnable2.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable2.On("Stop").Maybe()
	mockRunnable2.On("GetState").Return("running").Maybe()
	mockRunnable2.On("GetStateChan", mock.Anything).Return(stateChan2).Maybe()
	defaultPid0, err := New(WithRunnables(mockRunnable2), WithLogHandler(nil))
	require.NoError(t, err)
	assert.NotNil(t, defaultPid0.logger)
}

// TestPIDZero_WithSignals tests the WithSignals option.
func TestPIDZero_WithSignals(t *testing.T) {
	t.Parallel()

	// Create custom signals
	customSignals := []os.Signal{syscall.SIGUSR1, syscall.SIGUSR2}

	// Create a PIDZero with custom signals
	mockRunnable := mocks.NewMockRunnable()
	stateChan := make(chan string)
	mockRunnable.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable.On("Stop").Maybe()
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()
	pid0, err := New(WithRunnables(mockRunnable), WithSignals(customSignals...))
	require.NoError(t, err)

	// Verify that the signals were set correctly
	assert.Equal(t, customSignals, pid0.subscribeSignals)
	assert.Len(t, pid0.subscribeSignals, 2)
	assert.Contains(t, pid0.subscribeSignals, syscall.SIGUSR1)
	assert.Contains(t, pid0.subscribeSignals, syscall.SIGUSR2)

	// Verify the default signals are used when not specified
	mockRunnable2 := mocks.NewMockRunnable()
	stateChan2 := make(chan string)
	mockRunnable2.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable2.On("Stop").Maybe()
	mockRunnable2.On("GetState").Return("running").Maybe()
	mockRunnable2.On("GetStateChan", mock.Anything).Return(stateChan2).Maybe()
	defaultPid0, err := New(WithRunnables(mockRunnable2))
	require.NoError(t, err)
	assert.Len(t, defaultPid0.subscribeSignals, 3)
	assert.Contains(t, defaultPid0.subscribeSignals, syscall.SIGINT)
	assert.Contains(t, defaultPid0.subscribeSignals, syscall.SIGTERM)
	assert.Contains(t, defaultPid0.subscribeSignals, syscall.SIGHUP)
}

// TestPIDZero_OptionEdgeCases tests edge cases in option functions.
func TestPIDZero_OptionEdgeCases(t *testing.T) {
	t.Parallel()

	mockRunnable := mocks.NewMockRunnable()
	stateChan := make(chan string)
	mockRunnable.On("Run", mock.Anything).Return(nil).Maybe()
	mockRunnable.On("Stop").Maybe()
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	t.Run("zero timeout values", func(t *testing.T) {
		pid0, err := New(
			WithRunnables(mockRunnable),
			WithStartupTimeout(0),  // Ignored — startup needs a deadline
			WithStartupInitial(0),  // Ignored — initial wait must be > 0
			WithShutdownTimeout(0), // Accepted — disables the shutdown deadline
		)
		require.NoError(t, err)

		assert.Equal(t, DefaultStartupTimeout, pid0.startupTimeout)
		assert.Equal(t, DefaultStartupInitial, pid0.startupInitial)
		assert.Equal(t, time.Duration(0), pid0.shutdownTimeout,
			"WithShutdownTimeout(0) should disable the deadline (Shutdown waits indefinitely)")
	})

	t.Run("nil context is ignored", func(t *testing.T) {
		pid0, err := New(
			WithRunnables(mockRunnable),
		)
		require.NotNil(t, pid0)
		require.NoError(t, err)
		assert.NotNil(t, pid0.ctx)
	})

	t.Run("empty runnables slice returns an error", func(t *testing.T) {
		_, err := New(
			WithRunnables(), // Empty slice
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no runnables provided")
	})

	t.Run("no runnables slice returns an error", func(t *testing.T) {
		_, err := New()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no runnables provided")
	})
}

func TestBlockUntilRunnableReady(t *testing.T) {
	t.Parallel()

	t.Run("immediately ready", func(t *testing.T) {
		mockRunnable := mocks.NewMockRunnableWithStateable()
		mockRunnable.On("String").Return("ready-runnable").Maybe()
		mockRunnable.On("IsReady").Return(true).Once()

		sv, err := New(
			WithRunnables(mockRunnable),
			WithStartupTimeout(100*time.Millisecond),
		)
		require.NoError(t, err)

		result := assert.Eventually(t, func() bool {
			err := sv.blockUntilRunnableReady(mockRunnable)
			return err == nil
		}, 200*time.Millisecond, 10*time.Millisecond, "Should return quickly without error")

		assert.True(t, result, "blockUntilRunnableReady should complete successfully")
		mockRunnable.AssertExpectations(t)
	})

	t.Run("becomes ready after delay", func(t *testing.T) {
		mockRunnable := mocks.NewMockRunnableWithStateable()
		mockRunnable.On("String").Return("delayed-runnable").Maybe()
		mockRunnable.On("IsReady").Return(false).Once()
		mockRunnable.On("IsReady").Return(false).Once()
		mockRunnable.On("IsReady").Return(true).Once()

		sv, err := New(
			WithRunnables(mockRunnable),
			WithStartupTimeout(500*time.Millisecond),
			WithStartupInitial(10*time.Millisecond),
		)
		require.NoError(t, err)

		result := assert.Eventually(t, func() bool {
			err := sv.blockUntilRunnableReady(mockRunnable)
			return err == nil
		}, 300*time.Millisecond, 10*time.Millisecond, "Should succeed after delay")

		assert.True(t, result, "blockUntilRunnableReady should eventually succeed")
		mockRunnable.AssertExpectations(t)
	})

	t.Run("timeout", func(t *testing.T) {
		// Setup mock that never reports as running
		mockRunnable := mocks.NewMockRunnableWithStateable()
		mockRunnable.On("String").Return("stuck-runnable").Maybe()
		mockRunnable.On("IsReady").Return(false).Maybe() // Always returns false

		// Create supervisor with a very short timeout
		sv, err := New(
			WithRunnables(mockRunnable),
			WithStartupTimeout(50*time.Millisecond),
			WithStartupInitial(10*time.Millisecond),
		)
		require.NoError(t, err)

		// Call blockUntilRunnableReady - should timeout
		var resultErr error
		assert.Eventually(t, func() bool {
			resultErr = sv.blockUntilRunnableReady(mockRunnable)
			return resultErr != nil
		}, 200*time.Millisecond, 10*time.Millisecond, "Should return error when timeout occurs")

		require.Error(t, resultErr)
		assert.Contains(t, resultErr.Error(), "timeout waiting for runnable to start")
		mockRunnable.AssertExpectations(t)
	})

	t.Run("parent context canceled", func(t *testing.T) {
		// Setup mock that never reports as running
		mockRunnable := mocks.NewMockRunnableWithStateable()
		mockRunnable.On("String").Return("canceled-runnable").Maybe()
		mockRunnable.On("IsReady").Return(false).Maybe() // Always returns false

		// Create supervisor with a context
		ctx, cancel := context.WithCancel(context.Background())
		sv, err := New(
			WithContext(ctx),
			WithRunnables(mockRunnable),
			WithStartupTimeout(500*time.Millisecond),
			WithStartupInitial(10*time.Millisecond),
		)
		require.NoError(t, err)

		// Cancel the context right away. blockUntilRunnableReady must surface
		// this as ctx.Err() so the Run loop bails instead of advancing to
		// the next runnable.
		cancel()

		err = sv.blockUntilRunnableReady(mockRunnable)
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), "timeout",
			"ctx-cancel must not be wrapped as a timeout error")
		mockRunnable.AssertExpectations(t)
	})

	// startupCtx is derived from p.ctx, so when p.ctx is cancelled both
	// startupCtx.Done() and p.ctx.Done() are immediately ready and select
	// picks randomly. Repeat enough that without the precedence fix at
	// least one iteration takes the startupCtx branch and returns a
	// misleading "timeout" wrap.
	t.Run("cancel beats timeout when both fire", func(t *testing.T) {
		const iterations = 20
		for i := range iterations {
			mockRunnable := mocks.NewMockRunnableWithStateable()
			mockRunnable.On("String").Return("racy-runnable").Maybe()
			mockRunnable.On("IsReady").Return(false).Maybe()

			ctx, cancel := context.WithCancel(context.Background())
			sv, err := New(
				WithContext(ctx),
				WithRunnables(mockRunnable),
				WithStartupTimeout(time.Second),
				WithStartupInitial(time.Millisecond),
			)
			require.NoError(t, err)

			cancel()

			err = sv.blockUntilRunnableReady(mockRunnable)
			require.ErrorIsf(t, err, context.Canceled, "iteration %d", i)
			require.NotContainsf(t, err.Error(), "timeout",
				"iteration %d: cancellation must take precedence over the startupCtx timeout wrap", i)
		}
	})

	t.Run("error from runnable", func(t *testing.T) {
		// Setup mock that never reports as running
		mockRunnable := mocks.NewMockRunnableWithStateable()
		mockRunnable.On("String").Return("error-runnable").Maybe()
		mockRunnable.On("IsReady").Return(false).Maybe() // Always returns false

		sv, err := New(
			WithRunnables(mockRunnable),
			WithStartupTimeout(500*time.Millisecond),
			WithStartupInitial(10*time.Millisecond),
		)
		require.NoError(t, err)

		// Send an error through the error channel (simulating a runnable failure)
		expectedErr := errors.New("runnable startup error")
		go func() {
			assert.Eventually(t, func() bool {
				sv.errorChan <- expectedErr
				return true
			}, 50*time.Millisecond, 1*time.Millisecond, "Should send error to channel")
		}()

		// Call blockUntilRunnableReady - should return the error
		var resultErr error
		assert.Eventually(t, func() bool {
			resultErr = sv.blockUntilRunnableReady(mockRunnable)
			return resultErr != nil
		}, 200*time.Millisecond, 10*time.Millisecond, "Should return error from error channel")

		require.Error(t, resultErr)
		assert.Equal(t, expectedErr, resultErr, "Should return the exact error from error channel")

		// Verify the error channel doesn't have any remaining errors
		// since blockUntilRunnableReady should have consumed it
		select {
		case extra := <-sv.errorChan:
			t.Fatalf("unexpected additional error: %v", extra)
		default:
			// This is expected - error was consumed by blockUntilRunnableReady
		}

		mockRunnable.AssertExpectations(t)
	})
}

// TestBlockUntilRunnableReady_TimerRetry tests the timer retry logic with multiple checks.
func TestBlockUntilRunnableReady_TimerRetry(t *testing.T) {
	t.Parallel()

	// Create mock that becomes ready after multiple timer retries
	mockRunnable := mocks.NewMockRunnableWithStateable()
	mockRunnable.On("String").Return("delayed-ready-runnable").Maybe()

	// First few calls return false, then true
	mockRunnable.On("IsReady").Return(false).Times(4) // Initial check + 3 timer retries
	mockRunnable.On("IsReady").Return(true).Once()    // Finally becomes ready

	sv, err := New(
		WithRunnables(mockRunnable),
		WithStartupTimeout(500*time.Millisecond),
		WithStartupInitial(5*time.Millisecond), // Very short initial delay
	)
	require.NoError(t, err)

	// This should succeed after several timer retries
	var resultErr error
	result := assert.Eventually(t, func() bool {
		resultErr = sv.blockUntilRunnableReady(mockRunnable)
		return resultErr == nil
	}, 300*time.Millisecond, 1*time.Millisecond, "Should succeed after timer retries")

	assert.True(t, result, "blockUntilRunnableReady should eventually succeed")
	require.NoError(t, resultErr)
	mockRunnable.AssertExpectations(t)
}

// Tests for error handling and reaping processes

// TestPIDZero_Reap_ErrorFromRunnable tests that an error from a runnable initiates shutdown.
func TestPIDZero_Reap_ErrorFromRunnable(t *testing.T) {
	// Create a mock runnable
	mockRunnable := new(mocks.Runnable)
	mockRunnable.On("Run", mock.Anything).Return(errors.New("runnable error")).Once()
	mockRunnable.On("Stop").Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	// Create PIDZero with the mock runnable
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	// Ensure cleanup
	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait for Exec to finish due to runnable error
	select {
	case err := <-execDone:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runnable error",
			"Error should contain the original runnable error")
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after runnable error")
	}

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_StartRunnable_ContextCancellationError tests filtering of context cancellation errors.
func TestPIDZero_StartRunnable_ContextCancellationError(t *testing.T) {
	t.Parallel()

	// Create a runnable that returns context.Canceled
	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("Run", mock.Anything).Return(context.Canceled).Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("stopped").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	// startRunnable should filter out the context.Canceled error and return nil
	err = pid0.startRunnable(mockRunnable)
	require.NoError(t, err, "Context cancellation errors should be filtered out")

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_StartRunnable_DeadlineExceededError tests filtering of deadline exceeded errors.
func TestPIDZero_StartRunnable_DeadlineExceededError(t *testing.T) {
	t.Parallel()

	// Create a runnable that returns context.DeadlineExceeded
	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("Run", mock.Anything).Return(context.DeadlineExceeded).Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("stopped").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	// startRunnable should filter out the deadline exceeded error and return nil
	err = pid0.startRunnable(mockRunnable)
	require.NoError(t, err, "Deadline exceeded errors should be filtered out")

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Reap_HandleSIGINT tests that receiving SIGINT initiates shutdown.
func TestPIDZero_Reap_HandleSIGINT(t *testing.T) {
	t.Parallel()
	mockRunnable := new(mocks.Runnable)
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait for services to start and send SIGINT signal
	var signalSent bool
	assert.Eventually(t, func() bool {
		if !signalSent {
			pid0.signalChan <- syscall.SIGINT
			signalSent = true
		}
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send SIGINT signal")

	// Wait for Exec to finish due to SIGINT
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after SIGINT")
	}

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Reap_HandleSIGTERM tests that receiving SIGTERM initiates shutdown.
func TestPIDZero_Reap_HandleSIGTERM(t *testing.T) {
	mockRunnable := new(mocks.Runnable)
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx := t.Context()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait for services to start and send SIGTERM signal
	var signalSent bool
	assert.Eventually(t, func() bool {
		if !signalSent {
			pid0.signalChan <- syscall.SIGTERM
			signalSent = true
		}
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send SIGTERM signal")

	// Wait for Exec to finish due to SIGTERM
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after SIGTERM")
	}

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Reap_HandleSIGHUP tests that receiving SIGHUP triggers reload.
func TestPIDZero_Reap_HandleSIGHUP(t *testing.T) {
	t.Parallel()
	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Reload", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	pid0.signalChan <- syscall.SIGHUP

	// Wait for reload to complete before sending shutdown signal
	require.Eventually(t, func() bool {
		return !mockRunnable.IsMethodCallable(t, "Reload", mock.Anything)
	}, 1*time.Second, 10*time.Millisecond, "Reload was not called after SIGHUP")

	pid0.signalChan <- syscall.SIGINT

	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after SIGHUP and SIGINT")
	}

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Reap_MultipleSignals tests that SIGHUP triggers reload on multiple
// runnables, followed by SIGTERM triggering clean shutdown.
func TestPIDZero_Reap_MultipleSignals(t *testing.T) {
	t.Parallel()
	mockRunnable1 := mocks.NewMockRunnable()
	mockRunnable2 := mocks.NewMockRunnable()
	mockRunnable1.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable2.On("Run", mock.Anything).Return(nil).Once()

	mockRunnable1.On("Reload", mock.Anything).Return(nil).Once()
	mockRunnable2.On("Reload", mock.Anything).Return(nil).Once()

	mockRunnable1.On("Stop").Once()
	mockRunnable2.On("Stop").Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable1, mockRunnable2))
	require.NoError(t, err)

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	pid0.signalChan <- syscall.SIGHUP

	// Wait for reload to complete on both runnables before sending shutdown
	require.Eventually(t, func() bool {
		return !mockRunnable1.IsMethodCallable(t, "Reload", mock.Anything) &&
			!mockRunnable2.IsMethodCallable(t, "Reload", mock.Anything)
	}, 1*time.Second, 10*time.Millisecond, "Reload was not called on both runnables after SIGHUP")

	pid0.signalChan <- syscall.SIGTERM

	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after multiple signals")
	}

	mockRunnable1.AssertExpectations(t)
	mockRunnable2.AssertExpectations(t)
}

// TestPIDZero_Reap_NoRunnables tests behavior when there are no runnables.
func TestPIDZero_Reap_NoRunnables(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockService := mocks.NewMockRunnable()
	serviceStateChan := make(chan string)
	mockService.On("Run", mock.Anything).Return(nil).Maybe()
	mockService.On("Stop").Maybe()
	mockService.On("GetState").Return("running").Maybe()
	mockService.On("GetStateChan", mock.Anything).Return(serviceStateChan).Maybe()
	pid0, err := New(WithContext(ctx), WithRunnables(mockService))
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Send SIGINT signal to shutdown
	pid0.signalChan <- syscall.SIGINT

	// Wait for Exec to finish
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time with no runnables")
	}
}

// TestPIDZero_Reap_ShutdownCalledOnce tests that Shutdown is only called once.
func TestPIDZero_Reap_ShutdownCalledOnce(t *testing.T) {
	t.Parallel()
	mockRunnable := new(mocks.Runnable)
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait for services to start and send two SIGINT signals
	var signalsSent int
	assert.Eventually(t, func() bool {
		if signalsSent < 2 {
			pid0.signalChan <- syscall.SIGINT
			signalsSent++
		}
		return signalsSent >= 2
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send two SIGINT signals")

	// Wait for Exec to finish
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after multiple SIGINT")
	}

	// Ensure Shutdown was called only once
	mockRunnable.AssertNumberOfCalls(t, "Stop", 1)
}

// Tests for signal handling

// TestPIDZero_ShutdownIgnoresSIGHUP tests that SIGHUP signals are ignored during shutdown.
func TestPIDZero_ShutdownIgnoresSIGHUP(t *testing.T) {
	t.Parallel()
	// Create a mock runnable
	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	// Expect Reload not to be called
	// Stop should be called once during shutdown
	mockRunnable.On("Stop").Once().After(500 * time.Millisecond)
	mockRunnable.On("Reload", mock.Anything).Panic("Reload should not be called")

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	// Create PIDZero with the mock runnable
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)

	// Ensure cleanup
	t.Cleanup(func() {
		pid0.Shutdown()
	})

	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Synchronize the two goroutines
	var wg sync.WaitGroup
	wg.Add(2)
	trigger1 := make(chan struct{})
	trigger2 := make(chan struct{})
	go func() {
		defer wg.Done()
		<-trigger1
		pid0.signalChan <- syscall.SIGTERM
	}()

	go func() {
		defer wg.Done()
		<-trigger2
		pid0.signalChan <- syscall.SIGHUP
	}()

	// Wait for services to start and trigger both goroutines
	assert.Eventually(t, func() bool {
		close(trigger1)
		time.Sleep(1 * time.Millisecond) // Brief delay between triggers
		close(trigger2)
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should trigger signal goroutines")

	// Wait for both goroutines to finish
	wg.Wait()

	// Wait for Exec to finish due to SIGTERM
	select {
	case err := <-execDone:
		require.NoError(t, err)
		t.Log("Exec finished without errors")
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after SIGTERM and SIGHUP")
	}

	// Ensure Reload was not called
	mockRunnable.AssertNotCalled(t, "Reload")

	// Ensure Stop was called only once
	mockRunnable.AssertNumberOfCalls(t, "Stop", 1)
}

// TestPIDZero_CancelContextFromParent tests for a context cancel from parent.
func TestPIDZero_CancelContextFromParent(t *testing.T) {
	t.Parallel()
	// Create a mock runnable
	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	// Expect Reload not to be called
	// Stop should be called once during shutdown
	mockRunnable.On("Stop").Once().After(500 * time.Millisecond)

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Maybe()
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Maybe()

	// Create PIDZero with the mock runnable
	ctx, cancel := context.WithCancel(context.Background())
	pid0, err := New(WithContext(ctx), WithRunnables(mockRunnable))
	require.NoError(t, err)
	pid0.listenForSignals()

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Cancel the context from parent
	cancel()

	// Wait for Exec to finish due to SIGTERM
	select {
	case err := <-execDone:
		require.NoError(t, err)
		t.Log("Exec finished without errors")
	case <-time.After(3 * time.Second):
		t.Fatal("Exec did not finish in time after SIGTERM and SIGHUP")
	}

	// Ensure Reload was not called
	mockRunnable.AssertNotCalled(t, "Reload")

	// Ensure Stop was called only once
	mockRunnable.AssertNumberOfCalls(t, "Stop", 1)
}

// A lifecycle-backed service blocks in Stop until its Run has started.
type lifecycleService struct {
	*lifecycle.StartStop
	started atomic.Bool
}

func (s *lifecycleService) String() string { return "lifecycle" }

func (s *lifecycleService) Run(ctx context.Context) error {
	defer s.Started()()
	s.started.Store(true)
	<-ctx.Done()
	return nil
}

func TestPIDZero_Run_StartupCancelStopsLoop(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"parent", "shutdown", "timeout", "SIGTERM", "SIGINT"} {
		t.Run(trigger, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			a := mocks.NewMockRunnableWithReadiness()
			a.On("String").Return("booting").Maybe()
			a.On("Run", mock.Anything).Run(func(args mock.Arguments) {
				close(started)
				<-args.Get(0).(context.Context).Done()
			}).Return(nil).Once()
			a.On("IsReady").Return(false).Maybe()
			a.On("Stop").Once()

			b := &lifecycleService{StartStop: lifecycle.New()}
			timeout := time.Minute
			if trigger == "timeout" {
				timeout = 20 * time.Millisecond
			}
			p := newTestPIDZero(t, WithContext(ctx), WithRunnables(a, b),
				WithStartupInitial(10*time.Second), WithStartupTimeout(timeout), WithShutdownTimeout(0))
			done := startPIDZeroRun(t, p)
			eventuallyClosed(t, started, "first service did not start")
			switch trigger {
			case "parent":
				cancel()
			case "shutdown":
				go p.Shutdown()
			case "SIGTERM":
				p.SendSignal(syscall.SIGTERM)
			case "SIGINT":
				p.SendSignal(syscall.SIGINT)
			}

			select {
			case err := <-done:
				if trigger == "timeout" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, err)
				}
			case <-b.StopCh():
				if !b.started.Load() {
					b.Started()() // Release the blocked Stop on regression.
				}
				t.Fatal("stopped the second service during failed startup")
			case <-time.After(time.Second):
				t.Fatal("startup did not respond to shutdown")
			}
			require.False(t, b.started.Load())
			require.Error(t, p.ctx.Err())
			a.AssertExpectations(t)
		})
	}
}

func TestShutdownBeforeRunPreventsLaunch(t *testing.T) {
	service := &lifecycleService{StartStop: lifecycle.New()}
	p := newTestPIDZero(t, WithRunnables(service), WithShutdownTimeout(time.Second))
	p.Shutdown()
	require.NoError(t, p.Run())
	require.False(t, service.started.Load())
	select {
	case <-service.StopCh():
		t.Fatal("Shutdown stopped an unlaunched service")
	default:
	}
}

func TestRunReportsCleanupErrors(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"parent", "SIGTERM", "service failure"} {
		t.Run(trigger, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cleanup := errors.New("cleanup failed")
			failure := errors.New("service failed")
			drain := fmt.Errorf("drain failed: %w", context.DeadlineExceeded)
			started := make(chan struct{})
			services := make([]Runnable, 0, 4)
			for _, result := range []error{cleanup, drain, context.Canceled} {
				r := mocks.NewMockRunnable()
				r.On("String").Return("service").Maybe()
				r.On("Run", mock.Anything).Run(func(args mock.Arguments) {
					<-args.Get(0).(context.Context).Done()
				}).Return(result).Once()
				r.On("Stop").Once()
				services = append(services, r)
			}
			last := mocks.NewMockRunnable()
			last.On("String").Return("last").Maybe()
			last.On("Stop").Once()
			var runErr error
			if trigger == "service failure" {
				runErr = failure
			}
			last.On("Run", mock.Anything).Run(func(mock.Arguments) { close(started) }).Return(runErr).Once()
			p := newTestPIDZero(t, WithContext(ctx), WithRunnables(append(services, last)...))
			done := startPIDZeroRun(t, p)
			eventuallyClosed(t, started, "last service did not start")
			switch trigger {
			case "parent":
				cancel()
			case "SIGTERM":
				p.SendSignal(syscall.SIGTERM)
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, cleanup)
				require.ErrorIs(t, err, drain)
				require.NotErrorIs(t, err, context.Canceled)
				if runErr != nil {
					require.ErrorIs(t, err, failure)
				}
			case <-time.After(time.Second):
				t.Fatal("Run did not return after shutdown")
			}
		})
	}
}

// TestPIDZero_Run_PreCancelledCtxStopsAtFirst verifies the top-of-iteration
// ctx check (i > 0): when Run is invoked with an already-cancelled p.ctx,
// the first runnable still spawns (preserving the long-standing contract
// that Run gives every registered runnable at least an attempt) but no
// later runnable is spawned. Without the iter>0 check, the supervisor
// could keep spawning subsequent runnables against an already-cancelled
// ctx between iterations.
func TestPIDZero_Run_PreCancelledCtxStopsAtFirst(t *testing.T) {
	t.Parallel()

	var bRunCalled atomic.Bool
	var cRunCalled atomic.Bool

	a := mocks.NewMockRunnable()
	a.On("String").Return("a").Maybe()
	a.On("Run", mock.Anything).Return(nil).Maybe()
	a.On("Stop").Maybe()

	b := mocks.NewMockRunnable()
	b.On("String").Return("b").Maybe()
	b.On("Run", mock.Anything).Return(nil).Maybe().Run(func(args mock.Arguments) {
		bRunCalled.Store(true)
	})
	b.On("Stop").Maybe()

	c := mocks.NewMockRunnable()
	c.On("String").Return("c").Maybe()
	c.On("Run", mock.Anything).Return(nil).Maybe().Run(func(args mock.Arguments) {
		cRunCalled.Store(true)
	})
	c.On("Stop").Maybe()

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // cancel before Run is even called

	pidZero := newTestPIDZero(t,
		WithContext(ctx),
		WithRunnables(a, b, c),
		WithStartupTimeout(time.Second),
		WithShutdownTimeout(time.Second),
	)

	execDone := startPIDZeroRun(t, pidZero)
	requirePIDZeroRunDone(t, execDone, 2*time.Second)

	require.False(t, bRunCalled.Load(),
		"B's Run must not be called when parent ctx is pre-cancelled (iter > 0)")
	require.False(t, cRunCalled.Load(),
		"C's Run must not be called when parent ctx is pre-cancelled (iter > 0)")
}

// TestPIDZero_Reap_UnhandledSignal tests the default case in signal handling.
func TestPIDZero_Reap_UnhandledSignal(t *testing.T) {
	t.Parallel()

	mockRunnable := mocks.NewMockRunnable()
	mockRunnable.On("String").Return("unhandledSignalRunnable").Maybe()
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use a custom signal that's not handled specifically
	pid0, err := New(
		WithContext(ctx),
		WithRunnables(mockRunnable),
		WithSignals(syscall.SIGUSR1), // Custom signal not in switch statement
	)
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait for startup and send unhandled signal
	var signalSent bool
	assert.Eventually(t, func() bool {
		if !signalSent {
			pid0.signalChan <- syscall.SIGUSR1 // Should hit default case and continue
			signalSent = true
		}
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send unhandled signal")

	// Use context cancellation to trigger shutdown cleanly
	cancel()

	// Should complete
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not complete")
	}

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Run_ShutdownSenderInterface tests the ShutdownSender interface path.
func TestPIDZero_Run_ShutdownSenderInterface(t *testing.T) {
	t.Parallel()

	mockShutdownService := mocks.NewMockRunnableWithShutdownSender()
	mockShutdownService.On("String").Return("shutdownSender").Maybe()
	mockShutdownService.On("Run", mock.Anything).Return(nil).Once()
	mockShutdownService.On("Stop").Once()
	mockShutdownService.On("GetShutdownTrigger").Return(make(chan struct{})).Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(WithContext(ctx), WithRunnables(mockShutdownService))
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait and send shutdown signal
	var signalSent bool
	assert.Eventually(t, func() bool {
		if !signalSent {
			pid0.signalChan <- syscall.SIGINT
			signalSent = true
		}
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send shutdown signal")

	// Wait for completion
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not finish in time")
	}

	mockShutdownService.AssertExpectations(t)
}

// TestPIDZero_Run_RunnableStartupFailure tests error handling when a runnable fails to start.
func TestPIDZero_Run_RunnableStartupFailure(t *testing.T) {
	t.Parallel()

	// Create a failing stateable runnable
	mockRunnable := mocks.NewMockRunnableWithStateable()
	mockRunnable.On("String").Return("failing-runnable").Maybe()
	mockRunnable.On("IsReady").Return(false) // Never becomes ready, called multiple times during timeout
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("stopped").Times(3) // Called during startup + shutdown (pre+post)
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(
		WithContext(ctx),
		WithRunnables(mockRunnable),
		WithStartupTimeout(50*time.Millisecond), // Short timeout to trigger failure
		WithStartupInitial(10*time.Millisecond),
	)
	require.NoError(t, err)

	t.Cleanup(func() {
		pid0.Shutdown()
	})

	// Run should return an error due to startup timeout
	err = pid0.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout waiting for runnable to start")

	mockRunnable.AssertExpectations(t)
}

// TestPIDZero_Shutdown_NoTimeout tests the indefinite wait path when no shutdown timeout is set.
func TestPIDZero_Shutdown_NoTimeout(t *testing.T) {
	t.Parallel()

	mockRunnable := mocks.NewMockRunnableWithStateable()
	mockRunnable.On("String").Return("noTimeoutRunnable").Maybe()
	mockRunnable.On("Run", mock.Anything).Return(nil).Once()
	mockRunnable.On("Stop").Once().After(50 * time.Millisecond) // Small delay to test wait
	mockRunnable.On("IsReady").Return(true).Maybe()

	// Setup for Stateable interface
	stateChan := make(chan string)
	mockRunnable.On("GetState").Return("running").Times(3) // Called during startup and shutdown
	mockRunnable.On("GetStateChan", mock.Anything).Return(stateChan).Once()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pid0, err := New(
		WithContext(ctx),
		WithRunnables(mockRunnable),
	)
	require.NoError(t, err)
	// Manually set shutdown timeout to 0 to test infinite wait path
	pid0.shutdownTimeout = 0

	execDone := make(chan error, 1)
	go func() {
		execDone <- pid0.Run()
	}()

	// Wait and trigger shutdown
	var signalSent bool
	assert.Eventually(t, func() bool {
		if !signalSent {
			pid0.signalChan <- syscall.SIGINT
			signalSent = true
		}
		return true
	}, 200*time.Millisecond, 10*time.Millisecond, "Should send shutdown signal")

	// Should complete without timeout warnings
	select {
	case err := <-execDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not complete")
	}

	mockRunnable.AssertExpectations(t)
}
