package group

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// attemptContext limits one attempt to its share of the remaining query time, so that
// a server that never answers leaves time for the attempts after it.
func attemptContext(ctx context.Context, attemptsLeft int) (context.Context, context.CancelFunc) {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline || attemptsLeft <= 1 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(attemptsLeft))
}

// admissionError is returned when an exchange ended while waiting for a concurrency slot.
type admissionError struct {
	cause error
}

func (e *admissionError) Error() string {
	return "wait for DNS group concurrency slot: " + e.cause.Error()
}
func (e *admissionError) Unwrap() error { return e.cause }

// isMemberFailure reports whether err should count against the health of the member.
func isMemberFailure(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var admissionErr *admissionError
	return !errors.As(err, &admissionErr)
}

type admittedAtKey struct{}

// markAdmitted records when the exchange was actually sent to the member.
func markAdmitted(ctx context.Context) {
	if admittedAt, loaded := ctx.Value(admittedAtKey{}).(*atomic.Pointer[time.Time]); loaded {
		now := time.Now()
		admittedAt.Store(&now)
	}
}

// outstandingAttempts holds the attempts without a result, by member tag.
// It is owned by the dispatching goroutine.
type outstandingAttempts map[string]*atomic.Pointer[time.Time]

func (o outstandingAttempts) track(ctx context.Context, tag string) context.Context {
	admittedAt := new(atomic.Pointer[time.Time])
	o[tag] = admittedAt
	return context.WithValue(ctx, admittedAtKey{}, admittedAt)
}

// recordFailures records a failure for each member that has not answered for at least minElapsed.
func (o outstandingAttempts) recordFailures(rtt RTTEstimator, minElapsed time.Duration) {
	for tag, attempt := range o {
		admittedAt := attempt.Load()
		if admittedAt != nil && time.Since(*admittedAt) >= minElapsed {
			rtt.RecordFailure(tag)
		}
	}
}
