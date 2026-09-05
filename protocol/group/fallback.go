package group

import (
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"

	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

func RegisterFallback(registry *outbound.Registry) {
	outbound.Register[option.FallbackOutboundOptions](registry, C.TypeFallback, NewFallback)
}

var (
	_ adapter.URLTestGroup              = (*Fallback)(nil)
	_ adapter.OutboundGroupWithFailover = (*Fallback)(nil)
	_ adapter.Referrer                  = (*Fallback)(nil)
)

type Fallback struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       log.ContextLogger
	tags                         []string
	link                         string
	interval                     time.Duration
	idleTimeout                  time.Duration
	timeout                      time.Duration
	fallbackDelay                time.Duration
	group                        *FallbackGroup
	interruptExternalConnections bool
}

func NewFallback(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.FallbackOutboundOptions) (adapter.Outbound, error) {
	outbound := &Fallback{
		Adapter:                      outbound.NewAdapter(C.TypeFallback, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		idleTimeout:                  time.Duration(options.IdleTimeout),
		timeout:                      time.Duration(options.Timeout),
		fallbackDelay:                time.Duration(options.FallbackDelay),
		interruptExternalConnections: options.InterruptExistConnections,
	}
	if len(outbound.tags) == 0 {
		return nil, E.New("missing tags")
	}
	for i, tag := range outbound.tags {
		if slices.Contains(outbound.tags[:i], tag) {
			return nil, E.New("duplicate tag: ", tag)
		}
	}
	return outbound, nil
}

func (s *Fallback) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		outbounds := make([]adapter.Outbound, 0, len(s.tags))
		for i, tag := range s.tags {
			detour, loaded := s.outbound.Outbound(tag)
			if !loaded {
				return E.New("outbound ", i, " not found: ", tag)
			}
			outbounds = append(outbounds, detour)
		}
		group, err := NewFallbackGroup(s.ctx, s.outbound, s.logger, outbounds, s.link, s.interval, s.idleTimeout, s.timeout, s.fallbackDelay, s.interruptExternalConnections)
		if err != nil {
			return err
		}
		s.group = group
	case adapter.StartStateStarted:
		s.group.PostStart()
		scope.Add(s.group.Close)
	}
	return nil
}

func (s *Fallback) Selected(network string) adapter.Outbound {
	outbound, _ := s.group.Select(network)
	return outbound
}

func (s *Fallback) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	return s.group.interruptGroup.Add(closer, true)
}

func (s *Fallback) All() []string {
	return s.tags
}

func (s *Fallback) References() ([]string, []string) {
	group := s.group
	if group == nil {
		return nil, nil
	}
	var references []string
	tcpOutbound := group.selectedOutboundTCP.Load()
	if tcpOutbound == nil {
		tcpOutbound, _ = group.Select(N.NetworkTCP)
	}
	if tcpOutbound != nil {
		references = append(references, tcpOutbound.Tag())
	}
	udpOutbound := group.selectedOutboundUDP.Load()
	if udpOutbound == nil {
		udpOutbound, _ = group.Select(N.NetworkUDP)
	}
	if udpOutbound != nil && (tcpOutbound == nil || udpOutbound.Tag() != tcpOutbound.Tag()) {
		references = append(references, udpOutbound.Tag())
	}
	if len(references) == 0 && len(s.tags) > 0 {
		return s.tags[:1], nil
	}
	return references, nil
}

func (s *Fallback) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *Fallback) CheckOutbounds() {
	s.group.CheckOutbounds(true)
}

func (s *Fallback) PerformUpdateCheck() {
	if s.group.performUpdateCheck() {
		s.group.history.NotifyUpdated()
	}
}

// DialFailover makes the router dial through the group, which tries the next members
// when the selected one fails or, with fallback_delay, is slow to connect.
func (s *Fallback) DialFailover() bool {
	return true
}

func (s *Fallback) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	candidates := s.group.getOrderedOutbounds(network)
	if len(candidates) == 0 {
		return nil, E.New("missing supported outbound")
	}

	if len(candidates) == 1 {
		outbound := candidates[0]
		conn, err := outbound.DialContext(ctx, network, destination)
		if err == nil {
			return s.group.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
		}
		s.logger.ErrorContext(ctx, err)
		s.group.reportFailure(outbound, network, err)
		return nil, err
	}
	if s.fallbackDelay <= 0 {
		var firstErr error
		for _, outbound := range candidates {
			conn, err := outbound.DialContext(ctx, network, destination)
			if err == nil {
				return s.group.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
			}
			if firstErr == nil {
				firstErr = err
			}
			s.logger.ErrorContext(ctx, E.Cause(err, "dial fallback attempt for ", outbound.Tag()))
			s.group.reportFailure(outbound, network, err)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, firstErr
	}

	type dialResult struct {
		conn     net.Conn
		err      error
		outbound adapter.Outbound
	}

	resultChan := make(chan dialResult, len(candidates))
	dialCtx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	var wg sync.WaitGroup
	for i, outbound := range candidates {
		wg.Add(1)
		go func(idx int, target adapter.Outbound) {
			defer wg.Done()

			if idx > 0 {
				delay := time.Duration(idx) * s.fallbackDelay
				timer := time.NewTimer(delay)
				select {
				case <-dialCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}

			select {
			case <-dialCtx.Done():
				return
			default:
			}

			conn, err := target.DialContext(dialCtx, network, destination)
			select {
			case <-dialCtx.Done():
				if conn != nil {
					conn.Close()
				}
				return
			case resultChan <- dialResult{conn: conn, err: err, outbound: target}:
			}
		}(i, outbound)
	}

	var firstErr error
	var failedCount int

	for failedCount < len(candidates) {
		select {
		case <-ctx.Done():
			cancelAll()
			go func() {
				wg.Wait()
				close(resultChan)
				for r := range resultChan {
					if r.conn != nil {
						r.conn.Close()
					}
				}
			}()
			return nil, ctx.Err()
		case res := <-resultChan:
			if res.err != nil {
				failedCount++
				if firstErr == nil {
					firstErr = res.err
				}
				s.logger.ErrorContext(ctx, E.Cause(res.err, "dial fallback attempt for ", res.outbound.Tag()))
				s.group.reportFailure(res.outbound, network, res.err)
			} else {
				cancelAll()
				go func() {
					wg.Wait()
					close(resultChan)
					for r := range resultChan {
						if r.conn != nil {
							r.conn.Close()
						}
					}
				}()
				return s.group.interruptGroup.NewConn(res.conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
			}
		}
	}

	if firstErr != nil {
		return nil, firstErr
	}
	return nil, E.New("all dial attempts failed")
}

func (s *Fallback) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()
	candidates := s.group.getOrderedOutbounds(N.NetworkUDP)
	if len(candidates) == 0 {
		return nil, E.New("missing supported outbound")
	}

	var firstErr error
	for _, outbound := range candidates {
		conn, err := outbound.ListenPacket(ctx, destination)
		if err == nil {
			return s.group.interruptGroup.NewPacketConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
		}
		s.logger.ErrorContext(ctx, E.Cause(err, "listen packet fallback attempt for ", outbound.Tag()))
		s.group.reportFailure(outbound, N.NetworkUDP, err)
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, E.New("all listen packet attempts failed")
}

type FallbackGroup struct {
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	pause                        pause.Manager
	pauseCallback                *list.Element[pause.Callback]
	logger                       log.Logger
	outbounds                    []adapter.Outbound
	link                         string
	interval                     time.Duration
	idleTimeout                  time.Duration
	timeout                      time.Duration
	fallbackDelay                time.Duration
	history                      *urltest.HistoryStorage
	checking                     atomic.Bool
	selectedOutboundTCP          common.TypedValue[adapter.Outbound]
	selectedOutboundUDP          common.TypedValue[adapter.Outbound]
	updateAccess                 sync.Mutex
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	access                       sync.Mutex
	ticker                       *time.Ticker
	close                        chan struct{}
	started                      bool
	lastActive                   common.TypedValue[time.Time]
}

func NewFallbackGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, idleTimeout time.Duration, timeout time.Duration, fallbackDelay time.Duration, interruptExternalConnections bool) (*FallbackGroup, error) {
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	if history == nil {
		return nil, E.New("missing URL test history storage")
	}
	return &FallbackGroup{
		ctx:                          ctx,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		idleTimeout:                  idleTimeout,
		timeout:                      timeout,
		fallbackDelay:                fallbackDelay,
		history:                      history,
		close:                        make(chan struct{}),
		pause:                        service.FromContext[pause.Manager](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *FallbackGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	if g.started {
		return
	}
	g.started = true
	g.lastActive.Store(time.Now())
	go g.CheckOutbounds(false)
}

func (g *FallbackGroup) Touch() {
	g.access.Lock()
	defer g.access.Unlock()
	if !g.started {
		return
	}
	if g.ticker != nil {
		g.lastActive.Store(time.Now())
		return
	}
	ticker := time.NewTicker(g.interval)
	g.ticker = ticker
	g.pauseCallback = pause.RegisterTicker(g.pause, ticker, g.interval, nil)
	go g.loopCheck(ticker, g.close)
}

func (g *FallbackGroup) Close() error {
	g.access.Lock()
	defer g.access.Unlock()
	if !g.started {
		return nil
	}
	g.started = false
	if g.ticker == nil {
		close(g.close)
		return nil
	}
	g.ticker.Stop()
	g.ticker = nil
	g.pause.UnregisterCallback(g.pauseCallback)
	g.pauseCallback = nil
	close(g.close)
	return nil
}

// Select chooses the first healthy proxy in the order of outbounds.
func (g *FallbackGroup) Select(network string) (adapter.Outbound, bool) {
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history == nil {
			continue
		}
		return detour, true
	}
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		return detour, false
	}
	return nil, false
}

func (g *FallbackGroup) getOrderedOutbounds(network string) []adapter.Outbound {
	var healthy []adapter.Outbound
	var unhealthy []adapter.Outbound
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history != nil {
			healthy = append(healthy, detour)
		} else {
			unhealthy = append(unhealthy, detour)
		}
	}
	return append(healthy, unhealthy...)
}

func (g *FallbackGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}) {
	if time.Since(g.lastActive.Load()) > g.interval {
		g.lastActive.Store(time.Now())
		g.CheckOutbounds(false)
	}
	for {
		select {
		case <-closeChan:
			return
		case <-ticker.C:
		}
		if time.Since(g.lastActive.Load()) > g.idleTimeout {
			g.access.Lock()
			if g.ticker == ticker {
				g.ticker.Stop()
				g.ticker = nil
				g.pause.UnregisterCallback(g.pauseCallback)
				g.pauseCallback = nil
			}
			g.access.Unlock()
			return
		}
		g.CheckOutbounds(false)
	}
}

func (g *FallbackGroup) CheckOutbounds(force bool) {
	_, _ = g.urlTest(g.ctx, force)
}

func (g *FallbackGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return g.urlTest(ctx, true)
}

func (g *FallbackGroup) urlTest(ctx context.Context, force bool) (map[string]uint16, error) {
	if g.checking.Swap(true) {
		return make(map[string]uint16), nil
	}
	defer g.checking.Store(false)
	result := urlTestOutbounds(ctx, g.outbound, g.history, g.logger, g.outbounds, g.link, g.interval, g.timeout, force)
	g.performUpdateCheck()
	g.history.NotifyUpdated()
	return result, nil
}

// reportFailure marks the member as unavailable, unless the connection was canceled by the client.
func (g *FallbackGroup) reportFailure(outbound adapter.Outbound, network string, err error) {
	if E.IsClosedOrCanceled(err) {
		return
	}
	g.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkName(network)))
}

func (g *FallbackGroup) performUpdateCheck() bool {
	g.updateAccess.Lock()
	defer g.updateAccess.Unlock()
	tcpSelected, tcpReplaced := g.updateSelected(&g.selectedOutboundTCP, N.NetworkTCP)
	udpSelected, udpReplaced := g.updateSelected(&g.selectedOutboundUDP, N.NetworkUDP)
	if tcpReplaced || udpReplaced {
		g.interruptGroup.Interrupt(g.interruptExternalConnections)
	}
	return tcpSelected || udpSelected
}

func (g *FallbackGroup) updateSelected(value *common.TypedValue[adapter.Outbound], network string) (selected bool, replaced bool) {
	current := value.Load()
	outbound, healthy := g.Select(network)
	if outbound == nil || outbound == current || current != nil && !healthy {
		return false, false
	}
	value.Store(outbound)
	return true, current != nil
}
