package supervisor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/robbyt/go-supervisor/internal/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a tiny mutex-guarded bytes.Buffer for slog handler output
// that's written from the supervisor's goroutine and read from the test
// goroutine — avoids the data race a bare bytes.Buffer would trigger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestSIGHUPWaitsForStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := mocks.NewMockRunnableWithReadiness()
		service.On("IsReady").Return(true).Once()
		service.On("Reload", mock.Anything).Return(nil).Once()
		p := newTestPIDZero(t, WithRunnables(service))
		defer p.cancel()
		p.wg.Go(p.startReloadManager)

		p.SendSignal(syscall.SIGHUP)
		require.NoError(t, p.blockUntilRunnableReady(service))
		synctest.Wait()
		service.AssertNumberOfCalls(t, "Reload", 0)

		done := make(chan error, 1)
		go func() { done <- p.reap() }()
		synctest.Wait()
		service.AssertExpectations(t)
		p.SendSignal(syscall.SIGTERM)
		require.NoError(t, <-done)
		p.wg.Wait()
	})
}

func TestReloadAllWithoutTargets(t *testing.T) {
	// Expose just Runnable, hiding the mock's Reload method.
	service := mocks.NewMockRunnable()
	started := make(chan struct{})
	service.On("Run", mock.Anything).Run(func(args mock.Arguments) {
		close(started)
		<-args.Get(0).(context.Context).Done()
	}).Return(nil).Once()
	service.On("Stop").Once()
	p := newTestPIDZero(t, WithRunnables(struct{ Runnable }{service}))
	defer p.Shutdown()
	done := startPIDZeroRun(t, p)
	eventuallyClosed(t, started, "service did not start")
	returned := make(chan struct{})
	go func() {
		for range 5 {
			p.ReloadAll()
		}
		close(returned)
	}()
	eventuallyClosed(t, returned, "ReloadAll blocked without reloadable services")
	require.NoError(t, p.ctx.Err())
	p.Shutdown()
	requirePIDZeroRunDone(t, done, time.Second)
	service.AssertExpectations(t)
}

func TestClosedReloadTriggerRetiresOnlyItsSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := mocks.NewMockRunnableWithReloadSender(), mocks.NewMockRunnableWithReloadSender()
		first, second := make(chan struct{}), make(chan struct{})
		a.On("GetReloadTrigger").Return(first).Once()
		b.On("GetReloadTrigger").Return(second).Once()
		for _, sender := range []*mocks.MockRunnableWithReloadSender{a, b} {
			sender.On("Reload", mock.Anything).Return(nil).Once()
		}
		p := newTestPIDZero(t, WithRunnables(a, b))
		defer p.cancel()
		p.wg.Go(p.startReloadManager)
		synctest.Wait()
		close(first)
		synctest.Wait()
		a.AssertNumberOfCalls(t, "Reload", 0)
		b.AssertNumberOfCalls(t, "Reload", 0)
		second <- struct{}{}
		synctest.Wait()
		p.cancel()
		p.wg.Wait()
		a.AssertExpectations(t)
		b.AssertExpectations(t)
	})
}

func TestPIDZero_ReloadManager(t *testing.T) {
	t.Run("handles reload notifications", func(t *testing.T) {
		// Setup mock
		sender := mocks.NewMockRunnableWithReloadSender()
		reloadTrigger := make(chan struct{})

		sender.On("GetReloadTrigger").Return(reloadTrigger)
		sender.On("Run", mock.Anything).Return(nil)
		sender.On("Reload", mock.Anything).Return(nil).Once()
		sender.On("Stop").Return()

		p, err := New(WithContext(context.Background()), WithRunnables(sender))
		require.NoError(t, err)

		done := make(chan struct{})
		go func() {
			err := p.Run()
			assert.NoError(t, err)
			close(done)
		}()

		// Trigger reload
		reloadTrigger <- struct{}{}

		require.Eventually(t, func() bool {
			return !sender.IsMethodCallable(t, "Reload", mock.Anything)
		}, 1*time.Second, 10*time.Millisecond)

		p.Shutdown()
		<-done

		sender.AssertExpectations(t)
	})

	t.Run("handles multiple reloads", func(t *testing.T) {
		sender1 := mocks.NewMockRunnableWithReloadSender()
		sender2 := mocks.NewMockRunnableWithReloadSender()

		reloadTrigger1 := make(chan struct{})
		reloadTrigger2 := make(chan struct{})

		sender1.On("GetReloadTrigger").Return(reloadTrigger1)
		sender2.On("GetReloadTrigger").Return(reloadTrigger2)

		sender1.On("Run", mock.Anything).Return(nil)
		sender2.On("Run", mock.Anything).Return(nil)

		sender1.On("Reload", mock.Anything).Return(nil).Times(2)
		sender2.On("Reload", mock.Anything).Return(nil).Times(2)

		sender1.On("Stop").Return()
		sender2.On("Stop").Return()

		p, err := New(WithContext(context.Background()), WithRunnables(sender1, sender2))
		require.NoError(t, err)

		done := make(chan struct{})
		go func() {
			err := p.Run()
			assert.NoError(t, err)
			close(done)
		}()

		// Two triggers => each service should reload twice
		reloadTrigger1 <- struct{}{}
		reloadTrigger2 <- struct{}{}

		require.Eventually(t, func() bool {
			return !sender1.IsMethodCallable(t, "Reload", mock.Anything) && !sender2.IsMethodCallable(t, "Reload", mock.Anything)
		}, 1*time.Second, 10*time.Millisecond)

		p.Shutdown()
		<-done

		sender1.AssertExpectations(t)
		sender2.AssertExpectations(t)
	})

	t.Run("graceful shutdown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())

		sender := mocks.NewMockRunnableWithReloadSender()
		reloadTrigger := make(chan struct{})

		sender.On("GetReloadTrigger").Return(reloadTrigger)
		sender.On("Run", mock.Anything).Return(nil)
		sender.On("Stop").Return()

		p, err := New(WithContext(ctx), WithRunnables(sender))
		require.NoError(t, err)

		done := make(chan struct{})
		go func() {
			err := p.Run()
			assert.NoError(t, err)
			close(done)
		}()

		// Cancel context to trigger shutdown
		cancel()

		select {
		case <-done:
			sender.AssertCalled(t, "Stop")
		case <-time.After(time.Second):
			t.Fatal("shutdown timed out")
		}

		sender.AssertExpectations(t)
	})

	// The test for state monitoring is covered in getState_test.go

	t.Run("manual ReloadAll call", func(t *testing.T) {
		// Setup multiple reloadable services that aren't reload senders
		mockService1 := mocks.NewMockRunnable()
		mockService2 := mocks.NewMockRunnable()

		mockService1.On("Reload", mock.Anything).Return(nil).Once()
		mockService2.On("Reload", mock.Anything).Return(nil).Once()

		mockService1.On("Run", mock.Anything).Return(nil).Once()
		mockService2.On("Run", mock.Anything).Return(nil).Once()

		mockService1.On("Stop").Once()
		mockService2.On("Stop").Once()

		// Create supervisor with both services
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pid0, err := New(WithContext(ctx), WithRunnables(mockService1, mockService2))
		require.NoError(t, err)

		// Start supervisor
		execDone := make(chan error, 1)
		go func() {
			execDone <- pid0.Run()
		}()

		require.Eventually(t, func() bool {
			return pid0.ctx.Err() == nil
		}, time.Second, 5*time.Millisecond)

		pid0.ReloadAll()

		require.Eventually(t, func() bool {
			return !mockService1.IsMethodCallable(t, "Reload", mock.Anything) &&
				!mockService2.IsMethodCallable(t, "Reload", mock.Anything)
		}, 1*time.Second, 10*time.Millisecond)

		// Shutdown and wait for completion
		pid0.Shutdown()
		select {
		case err := <-execDone:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("shutdown timed out")
		}

		// Verify expectations
		mockService1.AssertExpectations(t)
		mockService2.AssertExpectations(t)
	})

	t.Run("ReloadSender goroutines do not leak after shutdown", func(t *testing.T) {
		sender1 := mocks.NewMockRunnableWithReloadSender()
		sender2 := mocks.NewMockRunnableWithReloadSender()

		reloadTrigger1 := make(chan struct{})
		reloadTrigger2 := make(chan struct{})

		var reloadCount atomic.Int32
		sender1.On("GetReloadTrigger").Return(reloadTrigger1)
		sender2.On("GetReloadTrigger").Return(reloadTrigger2)
		sender1.On("Run", mock.Anything).Return(nil)
		sender2.On("Run", mock.Anything).Return(nil)
		sender1.On("Reload", mock.Anything).Run(func(_ mock.Arguments) { reloadCount.Add(1) }).Return(nil)
		sender2.On("Reload", mock.Anything).Run(func(_ mock.Arguments) { reloadCount.Add(1) }).Return(nil)
		sender1.On("Stop").Return()
		sender2.On("Stop").Return()

		p, err := New(WithContext(context.Background()), WithRunnables(sender1, sender2))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			done <- p.Run()
		}()

		require.Eventually(t, func() bool {
			return p.ctx.Err() == nil
		}, time.Second, 5*time.Millisecond)

		// Trigger a reload so we know the sender goroutines are active
		reloadTrigger1 <- struct{}{}

		require.Eventually(t, func() bool {
			return reloadCount.Load() > 0
		}, time.Second, 10*time.Millisecond)

		goroutinesBefore := runtime.NumGoroutine()

		p.Shutdown()
		require.Eventually(t, func() bool {
			select {
			case err := <-done:
				assert.NoError(t, err)
				return true
			default:
				return false
			}
		}, 2*time.Second, 10*time.Millisecond, "shutdown timed out")

		// After shutdown, goroutine count should drop (sender goroutines cleaned up)
		require.Eventually(t, func() bool {
			return runtime.NumGoroutine() < goroutinesBefore
		}, 2*time.Second, 10*time.Millisecond, "goroutine count did not decrease after shutdown, possible leak")
	})

	t.Run("SIGTERM handled while reload is in progress", func(t *testing.T) {
		mockService := mocks.NewMockRunnable()
		mockService.On("Run", mock.Anything).Return(nil)
		mockService.On("Stop").Return()
		mockService.On("Reload", mock.Anything).Return(nil).After(500 * time.Millisecond)

		pid0, err := New(WithContext(context.Background()), WithRunnables(mockService))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			done <- pid0.Run()
		}()

		require.Eventually(t, func() bool {
			return pid0.ctx.Err() == nil
		}, time.Second, 5*time.Millisecond)

		pid0.ReloadAll()

		// Send SIGTERM while reload is in progress - the reap loop must stay responsive
		pid0.signalChan <- syscall.SIGTERM

		require.Eventually(t, func() bool {
			select {
			case err := <-done:
				assert.NoError(t, err)
				return true
			default:
				return false
			}
		}, 2*time.Second, 10*time.Millisecond, "SIGTERM was not handled while reload was in progress")

		mockService.AssertCalled(t, "Stop")
	})

	t.Run("concurrent ReloadAll is safe under race detector", func(t *testing.T) {
		mockService := mocks.NewMockRunnable()
		mockService.On("Run", mock.Anything).Return(nil)
		mockService.On("Stop").Return()
		mockService.On("Reload", mock.Anything).Return(nil)

		pid0, err := New(WithContext(context.Background()), WithRunnables(mockService))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			done <- pid0.Run()
		}()

		require.Eventually(t, func() bool {
			return pid0.ctx.Err() == nil
		}, time.Second, 5*time.Millisecond)

		var wg sync.WaitGroup
		var callCount atomic.Int32
		for range 10 {
			wg.Go(func() {
				pid0.ReloadAll()
				callCount.Add(1)
			})
		}
		wg.Wait()
		assert.Equal(t, int32(10), callCount.Load(), "all ReloadAll calls should return")

		pid0.Shutdown()
		require.Eventually(t, func() bool {
			select {
			case err := <-done:
				assert.NoError(t, err)
				return true
			default:
				return false
			}
		}, 2*time.Second, 10*time.Millisecond, "shutdown timed out")
	})

	// Once the supervisor's ctx is cancelled, startReloadManager exits and stops
	// draining reloadListener. Without the ctx-aware select in ReloadAll, an
	// unbuffered send into the dead channel wedges forever — SIGHUP-bombing
	// during shutdown (`go p.ReloadAll()` on each SIGHUP) leaks goroutines.
	// Drives startReloadManager directly inside synctest because Run() uses
	// signal.Notify, which isn't synctest-compatible.
	t.Run("ReloadAll returns after ctx cancel without wedging", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			mockService := mocks.NewMockRunnable()

			pidZero := newTestPIDZero(t, WithContext(ctx), WithRunnables(mockService))
			pidZero.wg.Go(pidZero.startReloadManager)

			cancel()
			synctest.Wait()

			reloadDone := make(chan struct{})
			go func() {
				pidZero.ReloadAll()
				close(reloadDone)
			}()
			synctest.Wait()

			select {
			case <-reloadDone:
			default:
				t.Fatal("ReloadAll wedged after ctx cancel — unbuffered send with no drainer")
			}
		})
	})
}

// TestSupervisor_ReloadAll_LogsPerRunnableError covers the T3.1 supervisor
// caller contract: a child Reload error doesn't stop the iteration, gets
// logged with the runnable's identity, but is otherwise non-propagating.
// (context.Canceled is filtered to keep shutdown logs clean.)
func TestSupervisor_ReloadAll_LogsPerRunnableError(t *testing.T) {
	t.Parallel()

	mockService := mocks.NewMockRunnable()
	mockService.On("String").Return("failingService").Maybe()
	mockService.On("Run", mock.Anything).Return(nil)
	mockService.On("Stop").Return()
	reloadErr := errors.New("explicit reload failure")
	mockService.On("Reload", mock.Anything).Return(reloadErr).Once()

	logBuf := &syncBuffer{}
	handler := slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})

	pid0, err := New(
		WithContext(context.Background()),
		WithRunnables(mockService),
		WithLogHandler(handler),
	)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- pid0.Run() }()

	require.Eventually(t, func() bool {
		return pid0.ctx.Err() == nil
	}, time.Second, 5*time.Millisecond)

	pid0.ReloadAll()

	require.Eventually(t, func() bool {
		return strings.Contains(logBuf.String(), "Reload failed") &&
			strings.Contains(logBuf.String(), "explicit reload failure")
	}, 2*time.Second, 10*time.Millisecond, "supervisor must log per-runnable Reload error")

	pid0.Shutdown()
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			return assert.NoError(t, err)
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond, "shutdown timed out")

	mockService.AssertExpectations(t)
}
