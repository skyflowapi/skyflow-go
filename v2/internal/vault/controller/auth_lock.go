package controller

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	ce "github.com/skyflowapi/skyflow-go/common/errors"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
	logs "github.com/skyflowapi/skyflow-go/v2/utils/messages"
)

// authLock guards a controller's token, credentials and config. Unlike a mutex, a call can
// stop waiting for it, or for the token request made while holding it, when its context ends.
// The zero value is ready to use.
type authLock struct {
	once sync.Once
	ch   chan struct{}
	// finished counts the work runLocked has finished, so a waiting call can tell whether
	// another call prepared while it waited.
	finished atomic.Uint64
	// lastErr is the error of the work finished last, nil if it succeeded or the credentials
	// changed since. Guarded by the lock.
	lastErr *skyflowError.SkyflowError
}

func (l *authLock) channel() chan struct{} {
	l.once.Do(func() { l.ch = make(chan struct{}, 1) })
	return l.ch
}

// lock waits for the lock without a deadline: for short config changes.
func (l *authLock) lock() { l.channel() <- struct{}{} }

func (l *authLock) unlock() { <-l.channel() }

// forgetFailure stops calls waiting for the lock from taking the last failure as their own,
// for credentials that changed since. It must be called while holding the lock.
func (l *authLock) forgetFailure() { l.lastErr = nil }

// runLocked calls work while holding the lock and returns its result, or an error once ctx ends.
// work keeps running after ctx ends and releases the lock when it returns, so a token it
// generates is still cached for later calls. work runs on its own goroutine, so it must not
// use anything the caller may change after it returns. A panic in work is returned as an error.
//
// A call that waited while another one's work failed returns that error without running work:
// with a failing token endpoint, waiting calls fail together instead of each making the same
// request in turn.
func runLocked[T any](ctx context.Context, l *authLock, work func() (T, *skyflowError.SkyflowError)) (T, *skyflowError.SkyflowError) {
	var zero T
	if ctx == nil {
		// A nil context fails later, in the request itself, as it did before this lock.
		ctx = context.Background() //nolint:staticcheck // keeps a nil context an error, not a panic
	}
	// Checked first: select picks at random when the lock is also free, so a call whose
	// context already ended could otherwise start a token request.
	if ctx.Err() != nil {
		return zero, cancelledError(ctx)
	}
	seen := l.finished.Load()
	select {
	case l.channel() <- struct{}{}:
	case <-ctx.Done():
		return zero, cancelledError(ctx)
	}
	type result struct {
		value T
		err   *skyflowError.SkyflowError
	}
	done := make(chan result, 1)
	go func() {
		var r result
		// The lock is released before the result is sent, so a call that gets its result
		// has nothing of this goroutine still running.
		func() {
			defer l.unlock()
			ran := false
			// Runs after the recover below, so a panic is recorded like any other failure.
			defer func() {
				if ran {
					l.lastErr = r.err
					l.finished.Add(1)
				}
			}()
			// Nothing above this goroutine could recover the panic, so it would end the process.
			defer func() {
				if recovered := recover(); recovered != nil {
					r = result{err: panicError(recovered)}
				}
			}()
			if l.finished.Load() != seen && l.lastErr != nil {
				r.err = l.lastErr
				return
			}
			ran = true
			r.value, r.err = work()
		}()
		done <- r
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		return zero, cancelledError(ctx)
	}
}

// cancelledError logs and returns the error of a call whose context ended before it had a
// bearer token. Its code is INVALID_INPUT_CODE, the code a call whose context ended has
// always returned, and it keeps the context's error as its cause.
func cancelledError(ctx context.Context) *skyflowError.SkyflowError {
	logger.Error(logs.BEARER_TOKEN_CANCELLED)
	return ce.NewSkyflowErrorWithCause(skyflowError.INVALID_INPUT_CODE, skyflowError.BEARER_TOKEN_CANCELLED, ctx.Err())
}

// panicError logs and returns the error for a panic while preparing a call.
func panicError(recovered interface{}) *skyflowError.SkyflowError {
	logger.Error(logs.PREPARE_REQUEST_PANICKED)
	return skyflowError.NewSkyflowError(skyflowError.SERVER, fmt.Sprintf(skyflowError.UNKNOWN_ERROR, fmt.Sprint(recovered)))
}
