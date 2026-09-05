package group

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"

	mDNS "github.com/miekg/dns"
)

const (
	defaultHealthCheckInterval = 10 * time.Minute
	defaultHealthCheckTimeout  = 5 * time.Second
	maxHealthCheckConcurrency  = 4

	// healthCheckQuery is the probe domain. Using "." (root) with TypeNS is a
	// lightweight query that almost all resolvers answer quickly.
	healthCheckQuery = "."
)

// HealthChecker runs periodic active probes to all member transports and
// records RTT results into the shared RTTEstimator.
type HealthChecker struct {
	members   []adapter.DNSTransport
	interval  time.Duration
	timeout   time.Duration
	rtt       RTTEstimator
	logger    log.ContextLogger
	ctx       context.Context
	cancel    context.CancelFunc
	waiter    sync.WaitGroup
	queryName string
	queryType uint16
}

func NewHealthChecker(
	parentCtx context.Context,
	members []adapter.DNSTransport,
	opts *option.DNSGroupActiveProbeOptions,
	rtt RTTEstimator,
	logger log.ContextLogger,
) *HealthChecker {
	interval := time.Duration(opts.Interval)
	if interval == 0 {
		interval = defaultHealthCheckInterval
	}
	timeout := time.Duration(opts.Timeout)
	if timeout == 0 {
		timeout = defaultHealthCheckTimeout
	}
	ctx, cancel := context.WithCancel(parentCtx)
	queryName := opts.Name
	if queryName == "" {
		queryName = healthCheckQuery
	}
	queryType := mDNS.TypeNS
	if opts.Type != "" {
		if parsedType, loaded := mDNS.StringToType[strings.ToUpper(opts.Type)]; loaded {
			queryType = parsedType
		}
	}
	return &HealthChecker{
		members:   members,
		interval:  interval,
		timeout:   timeout,
		rtt:       rtt,
		logger:    logger,
		ctx:       ctx,
		cancel:    cancel,
		queryName: mDNS.Fqdn(queryName),
		queryType: queryType,
	}
}

// Start launches the background health-check goroutine.
func (h *HealthChecker) Start() {
	h.waiter.Add(1)
	go func() {
		defer h.waiter.Done()
		h.loop()
	}()
}

// Close stops the background health-check goroutine.
func (h *HealthChecker) Close() {
	h.cancel()
	h.waiter.Wait()
}

func (h *HealthChecker) loop() {
	// Small initial delay so we don't hit the network at startup before
	// connections are warmed up.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-h.ctx.Done():
			return
		case <-timer.C:
			h.probeAll()
			timer.Reset(h.interval)
		}
	}
}

func (h *HealthChecker) probeAll() {
	workerCount := min(len(h.members), maxHealthCheckConcurrency)
	if workerCount == 0 {
		return
	}
	jobs := make(chan adapter.DNSTransport)
	var waiter sync.WaitGroup
	for range workerCount {
		waiter.Add(1)
		go func() {
			defer waiter.Done()
			for transport := range jobs {
				h.probe(transport)
			}
		}()
	}
	for _, transport := range h.members {
		select {
		case jobs <- transport:
		case <-h.ctx.Done():
			close(jobs)
			waiter.Wait()
			return
		}
	}
	close(jobs)
	waiter.Wait()
}

// probe sends a lightweight NS query for "." to the given transport and
// records the RTT. Retryable RCODEs and malformed responses are counted as
// failures in the same way as user traffic.
func (h *HealthChecker) probe(transport adapter.DNSTransport) {
	msg := &mDNS.Msg{
		MsgHdr: mDNS.MsgHdr{
			RecursionDesired: true,
		},
		Question: []mDNS.Question{{
			Name:   h.queryName,
			Qtype:  h.queryType,
			Qclass: mDNS.ClassINET,
		}},
	}

	tag := transport.Tag()
	targetTransport := transport
	if admitted, ok := transport.(*admissionTransport); ok {
		admitCtx, admitCancel := context.WithTimeout(h.ctx, h.timeout)
		release, err := admitted.acquire(admitCtx)
		admitCancel()
		if err != nil {
			if h.ctx.Err() != nil {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				h.logger.DebugContext(h.ctx, "dns group health[", tag, "] probe skipped: admission queue overloaded")
				return
			}
			return
		}
		defer release()
		targetTransport = admitted.DNSTransport
	}

	probeCtx, cancel := context.WithTimeout(h.ctx, h.timeout)
	defer cancel()

	start := time.Now()
	response, err := targetTransport.Exchange(probeCtx, msg)
	elapsed := time.Since(start)

	if h.ctx.Err() != nil {
		return
	}
	if err == nil && !acceptableResponse(msg, response, nil, map[int]bool{mDNS.RcodeServerFailure: true, mDNS.RcodeRefused: true}) {
		err = errors.New("unacceptable DNS probe response")
	}
	if err != nil {
		h.rtt.RecordProbe(tag, elapsed, err)
		if !errors.Is(err, context.Canceled) {
			h.logger.DebugContext(probeCtx, "dns group health[", tag, "] probe failed: ", err)
		}
		return
	}
	h.rtt.RecordProbe(tag, elapsed, nil)
	h.logger.DebugContext(probeCtx, "dns group health[", tag, "] probe succeeded: ", elapsed.Milliseconds(), "ms")
}
