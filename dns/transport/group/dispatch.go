package group

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"

	mDNS "github.com/miekg/dns"
)

// SequentialDispatcher tries each selected server in order until one succeeds.
type SequentialDispatcher struct {
	Tag         string
	Logger      log.ContextLogger
	MaxRetries  int
	RetryRCodes map[int]bool
}

func (d *SequentialDispatcher) Dispatch(ctx context.Context, message *mDNS.Msg, selected []string, byTag map[string]adapter.DNSTransport, rtt RTTEstimator, checker adapter.DNSResponseChecker) (*mDNS.Msg, error) {
	limit := len(selected)
	if d.MaxRetries > 0 && d.MaxRetries < limit {
		limit = d.MaxRetries
	}
	var lastErr error
	attemptErrors := make(map[string]error, limit)
	var retryableResponse *mDNS.Msg
	for i := 0; i < limit; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tag := selected[i]
		transport, ok := byTag[tag]
		if !ok {
			continue
		}
		attemptCtx, cancelAttempt := attemptContext(ctx, limit-i)
		rtt.Begin(tag)
		start := time.Now()
		resp, err := transport.Exchange(attemptCtx, message.Copy())
		rtt.End(tag)
		cancelAttempt()
		if err == nil {
			err = responseRejection(message, resp, checker, d.RetryRCodes)
			if err == nil {
				rtt.Record(tag, time.Since(start))
				return resp, nil
			}
			if checker == nil && retryableResponse == nil && isRetryableResponse(message, resp, d.RetryRCodes) {
				retryableResponse = resp
			}
		}
		if isMemberFailure(err) {
			rtt.RecordFailure(tag)
		}
		d.Logger.DebugContext(ctx, "dns group[", d.Tag, "] sequential: server ", tag, " failed: ", err)
		lastErr = err
		attemptErrors[tag] = err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if retryableResponse != nil {
		return retryableResponse, nil
	}
	return nil, aggregateDispatchError(d.Tag, "all servers failed", selected[:limit], attemptErrors, lastErr)
}

// ConcurrentDispatcher races all selected servers and returns the first
// successful response, cancelling the remaining goroutines.
type ConcurrentDispatcher struct {
	Tag         string
	Logger      log.ContextLogger
	MaxRetries  int
	MaxInflight int
	RetryRCodes map[int]bool
	workers     *sync.WaitGroup
}

func (d *ConcurrentDispatcher) Dispatch(ctx context.Context, message *mDNS.Msg, selected []string, byTag map[string]adapter.DNSTransport, rtt RTTEstimator, checker adapter.DNSResponseChecker) (*mDNS.Msg, error) {
	limit := len(selected)
	if d.MaxRetries > 0 && d.MaxRetries < limit {
		limit = d.MaxRetries
	}
	selected = selected[:limit]

	type result struct {
		tag  string
		resp *mDNS.Msg
		rtt  time.Duration
		err  error
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	maxInflight := d.MaxInflight
	if maxInflight <= 0 || maxInflight > len(selected) {
		maxInflight = len(selected)
	}
	launched := 0
	received := 0
	outstanding := make(outstandingAttempts, len(selected))
	ch := make(chan result, len(selected))
	launch := func(index int) bool {
		tag := selected[index]
		transport, ok := byTag[tag]
		if !ok {
			return false
		}
		launched++
		queued := len(selected) - max(index+1, maxInflight)
		attemptCtx, cancelAttempt := attemptContext(ctx, 1+(max(queued, 0)+maxInflight-1)/maxInflight)
		attemptCtx = outstanding.track(attemptCtx, tag)
		if d.workers != nil {
			d.workers.Add(1)
		}
		go func(tag string, transport adapter.DNSTransport) {
			if d.workers != nil {
				defer d.workers.Done()
			}
			defer cancelAttempt()
			rtt.Begin(tag)
			defer rtt.End(tag)
			start := time.Now()
			resp, err := transport.Exchange(attemptCtx, message.Copy())
			ch <- result{tag: tag, resp: resp, rtt: time.Since(start), err: err}
		}(tag, transport)
		return true
	}
	nextCandidate := 0
	for nextCandidate < len(selected) && launched-received < maxInflight {
		launch(nextCandidate)
		nextCandidate++
	}

	if launched == 0 {
		return nil, E.New("dns group[", d.Tag, "]: no valid transports to race")
	}

	var lastErr error
	attemptErrors := make(map[string]error, len(selected))
	retryableResponses := make(map[string]*mDNS.Msg)
	for received < launched {
		select {
		case r := <-ch:
			received++
			delete(outstanding, r.tag)
			if r.err == nil {
				r.err = responseRejection(message, r.resp, checker, d.RetryRCodes)
				if r.err == nil {
					rtt.Record(r.tag, r.rtt)
					cancel() // signal remaining goroutines to stop
					return r.resp, nil
				}
				if checker == nil && isRetryableResponse(message, r.resp, d.RetryRCodes) {
					retryableResponses[r.tag] = r.resp
				}
			}
			if isMemberFailure(r.err) {
				rtt.RecordFailure(r.tag)
			}
			lastErr = r.err
			attemptErrors[r.tag] = r.err
			for nextCandidate < len(selected) && launched-received < maxInflight {
				launch(nextCandidate)
				nextCandidate++
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				outstanding.recordFailures(rtt, 0)
			}
			return nil, ctx.Err()
		}
	}
	if response := firstRetryableResponse(selected, retryableResponses); response != nil {
		return response, nil
	}
	return nil, aggregateDispatchError(d.Tag, "all concurrent servers failed", selected, attemptErrors, lastErr)
}

// FallbackDispatcher sends to the primary server first; if it does not respond
// within FallbackDelay, it concurrently promotes the remaining servers
// (happy-eyeballs style) and returns the first success.
type FallbackDispatcher struct {
	Tag           string
	Logger        log.ContextLogger
	FallbackDelay time.Duration
	MaxRetries    int
	MaxInflight   int
	RetryRCodes   map[int]bool
	workers       *sync.WaitGroup
}

func (d *FallbackDispatcher) Dispatch(ctx context.Context, message *mDNS.Msg, selected []string, byTag map[string]adapter.DNSTransport, rtt RTTEstimator, checker adapter.DNSResponseChecker) (*mDNS.Msg, error) {
	limit := len(selected)
	if d.MaxRetries > 0 && d.MaxRetries < limit {
		limit = d.MaxRetries
	}
	selected = selected[:limit]

	if len(selected) == 1 {
		// Only one candidate after limiting: attempt directly without fallback machinery.
		transport, ok := byTag[selected[0]]
		if !ok {
			return nil, E.New("dns group[", d.Tag, "]: single fallback transport not found: ", selected[0])
		}
		rtt.Begin(selected[0])
		start := time.Now()
		resp, err := transport.Exchange(ctx, message.Copy())
		rtt.End(selected[0])
		if err == nil {
			err = responseRejection(message, resp, checker, d.RetryRCodes)
			if err == nil {
				rtt.Record(selected[0], time.Since(start))
				return resp, nil
			}
			if checker == nil && isRetryableResponse(message, resp, d.RetryRCodes) {
				rtt.RecordFailure(selected[0])
				return resp, nil
			}
		}
		if isMemberFailure(err) {
			rtt.RecordFailure(selected[0])
		}
		return nil, E.Cause(err, "dns group[", d.Tag, "]: server ", selected[0], " failed")
	}

	type result struct {
		tag  string
		resp *mDNS.Msg
		rtt  time.Duration
		err  error
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Channel sized for all servers.
	ch := make(chan result, len(selected))
	outstanding := make(outstandingAttempts, len(selected))
	maxInflight := d.MaxInflight
	if maxInflight <= 0 {
		maxInflight = len(selected)
	}

	launch := func(index int) bool {
		tag := selected[index]
		transport, ok := byTag[tag]
		if !ok {
			return false
		}
		queued := len(selected) - max(index+1, maxInflight)
		attemptCtx, cancelAttempt := attemptContext(ctx, 1+(max(queued, 0)+maxInflight-1)/maxInflight)
		attemptCtx = outstanding.track(attemptCtx, tag)
		if d.workers != nil {
			d.workers.Add(1)
		}
		go func(tag string, tr adapter.DNSTransport) {
			if d.workers != nil {
				defer d.workers.Done()
			}
			defer cancelAttempt()
			rtt.Begin(tag)
			defer rtt.End(tag)
			start := time.Now()
			resp, err := tr.Exchange(attemptCtx, message.Copy())
			ch <- result{tag: tag, resp: resp, rtt: time.Since(start), err: err}
		}(tag, transport)
		return true
	}

	// Launch primary immediately.
	primary := selected[0]
	launched := 0
	if launch(0) {
		launched = 1
	}

	fallbackTimer := time.NewTimer(d.FallbackDelay)
	defer fallbackTimer.Stop()
	fallbackLaunched := false
	received := 0

	nextCandidate := 1
	launchFallbacks := func() {
		if fallbackLaunched {
			return
		}
		fallbackLaunched = true
		for nextCandidate < len(selected) && launched-received < maxInflight {
			tag := selected[nextCandidate]
			nextCandidate++
			if launch(nextCandidate - 1) {
				d.Logger.DebugContext(ctx, "dns group[", d.Tag, "] fallback: promoting server ", tag)
				launched++
			}
		}
	}

	var lastErr error
	attemptErrors := make(map[string]error, len(selected))
	retryableResponses := make(map[string]*mDNS.Msg)

	// If primary is missing from byTag, promote fallbacks immediately.
	if launched == 0 {
		launchFallbacks()
		if launched == 0 {
			return nil, E.New("dns group[", d.Tag, "]: no valid member transports available for dispatch")
		}
	}

	for {
		// Only exit when all launched goroutines have reported.
		if received >= launched && (launched > 0 || nextCandidate >= len(selected)) {
			break
		}
		select {
		case <-fallbackTimer.C:
			launchFallbacks()
		case r := <-ch:
			received++
			delete(outstanding, r.tag)
			if r.err == nil {
				r.err = responseRejection(message, r.resp, checker, d.RetryRCodes)
				if r.err == nil {
					rtt.Record(r.tag, r.rtt)
					// A member that stayed silent past the hedge delay and lost to another one is
					// about to be canceled, which would otherwise hide an unresponsive server.
					outstanding.recordFailures(rtt, d.FallbackDelay)
					cancel()
					return r.resp, nil
				}
				if checker == nil && isRetryableResponse(message, r.resp, d.RetryRCodes) {
					retryableResponses[r.tag] = r.resp
				}
			}
			if isMemberFailure(r.err) {
				rtt.RecordFailure(r.tag)
			}
			d.Logger.DebugContext(ctx, "dns group[", d.Tag, "] fallback: server ", r.tag, " failed: ", r.err)
			lastErr = r.err
			attemptErrors[r.tag] = r.err
			// If primary failed immediately, promote fallbacks right away.
			if r.tag == primary && !fallbackLaunched {
				launchFallbacks()
			} else if fallbackLaunched && nextCandidate < len(selected) {
				fallbackLaunched = false
				launchFallbacks()
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				outstanding.recordFailures(rtt, 0)
			}
			return nil, ctx.Err()
		}
	}

	if response := firstRetryableResponse(selected, retryableResponses); response != nil {
		return response, nil
	}
	return nil, aggregateDispatchError(d.Tag, "all fallback servers failed", selected, attemptErrors, lastErr)
}

func firstRetryableResponse(selected []string, responses map[string]*mDNS.Msg) *mDNS.Msg {
	for _, tag := range selected {
		if response := responses[tag]; response != nil {
			return response
		}
	}
	return nil
}

func isRetryableResponse(request *mDNS.Msg, response *mDNS.Msg, retryRCodes map[int]bool) bool {
	if response == nil || !retryRCodes[response.Rcode] || len(response.Question) != len(request.Question) {
		return false
	}
	for index := range request.Question {
		if response.Question[index] != request.Question[index] {
			return false
		}
	}
	return true
}

func aggregateDispatchError(groupTag string, summary string, selected []string, attemptErrors map[string]error, fallback error) error {
	parts := make([]string, 0, len(attemptErrors))
	rejected := false
	for _, tag := range selected {
		if attemptErr, loaded := attemptErrors[tag]; loaded {
			parts = append(parts, fmt.Sprintf("%s: %v", tag, attemptErr))
			var rejection adapter.DNSResponseRejectedError
			rejected = rejected || errors.As(attemptErr, &rejection)
		}
	}
	if len(parts) == 0 {
		return E.Cause(fallback, "dns group[", groupTag, "]: ", summary)
	}
	dispatchErr := &groupDispatchError{message: fmt.Sprintf("dns group[%s]: %s (%s)", groupTag, summary, strings.Join(parts, "; ")), cause: fallback}
	if rejected {
		return &responseRejectedDispatchError{groupDispatchError: dispatchErr}
	}
	return dispatchErr
}

type groupDispatchError struct {
	message string
	cause   error
}

func (e *groupDispatchError) Error() string { return e.message }
func (e *groupDispatchError) Unwrap() error { return e.cause }

type responseRejectedDispatchError struct {
	*groupDispatchError
}

func (e *responseRejectedDispatchError) DNSResponseRejected() {}

type responseRejectedError struct {
	reason string
}

func (e *responseRejectedError) Error() string        { return e.reason }
func (e *responseRejectedError) DNSResponseRejected() {}

func acceptableResponse(request *mDNS.Msg, response *mDNS.Msg, checker adapter.DNSResponseChecker, retryRCodes map[int]bool) bool {
	return responseRejection(request, response, checker, retryRCodes) == nil
}

func responseRejection(request *mDNS.Msg, response *mDNS.Msg, checker adapter.DNSResponseChecker, retryRCodes map[int]bool) error {
	reject := func(reason string) error { return &responseRejectedError{reason: reason} }
	if response == nil {
		return reject("nil DNS response")
	}
	if len(response.Question) != len(request.Question) {
		return reject(fmt.Sprintf("DNS question count mismatch: expected %d, received %d", len(request.Question), len(response.Question)))
	}
	for index := range request.Question {
		if response.Question[index] != request.Question[index] {
			return reject(fmt.Sprintf("DNS question mismatch at index %d", index))
		}
	}
	if retryRCodes[response.Rcode] {
		return reject("retryable rcode " + mDNS.RcodeToString[response.Rcode])
	}
	if checker != nil && response.Rcode != mDNS.RcodeSuccess && response.Rcode != mDNS.RcodeNameError {
		return reject("response rcode rejected by DNS response checker: " + mDNS.RcodeToString[response.Rcode])
	}
	if response.Rcode == mDNS.RcodeSuccess || response.Rcode == mDNS.RcodeNameError {
		if checker != nil && !checker(response) {
			return reject("response rejected by DNS response checker")
		}
	}
	return nil
}
