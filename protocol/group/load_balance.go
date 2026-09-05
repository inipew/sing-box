package group

import (
	"context"
	"hash/fnv"
	"io"
	"math/rand"
	"net"
	"slices"
	"sort"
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

func RegisterLoadBalance(registry *outbound.Registry) {
	outbound.Register[option.LoadBalanceOutboundOptions](registry, C.TypeLoadBalance, NewLoadBalance)
}

var (
	_ adapter.URLTestGroup              = (*LoadBalance)(nil)
	_ adapter.OutboundGroupWithMetadata = (*LoadBalance)(nil)
	_ adapter.Referrer                  = (*LoadBalance)(nil)
)

type LoadBalance struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       log.ContextLogger
	tags                         []string
	link                         string
	interval                     time.Duration
	idleTimeout                  time.Duration
	timeout                      time.Duration
	group                        *LoadBalanceGroup
	interruptExternalConnections bool
}

func NewLoadBalance(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.LoadBalanceOutboundOptions) (adapter.Outbound, error) {
	outbound := &LoadBalance{
		Adapter:                      outbound.NewAdapter(C.TypeLoadBalance, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		idleTimeout:                  time.Duration(options.IdleTimeout),
		timeout:                      time.Duration(options.Timeout),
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

	group, err := NewLoadBalanceGroup(ctx, outbound.outbound, logger, nil, outbound.link, outbound.interval, outbound.idleTimeout, outbound.timeout, options.Strategy, outbound.interruptExternalConnections)
	if err != nil {
		return nil, err
	}
	outbound.group = group
	return outbound, nil
}

func (s *LoadBalance) Start(stage adapter.StartStage, scope *adapter.Scope) error {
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
		s.group.outbounds = outbounds
	case adapter.StartStateStarted:
		s.group.PostStart()
		scope.Add(s.group.Close)
	}
	return nil
}

func (s *LoadBalance) Selected(network string) adapter.Outbound {
	return s.group.SelectTarget(context.Background(), network, M.Socksaddr{})
}

func (s *LoadBalance) SelectedFor(metadata *adapter.InboundContext) adapter.Outbound {
	return s.group.selectTarget(metadata.Network, metadata.Source, metadata.Destination)
}

func (s *LoadBalance) TrackSelected(selected adapter.Outbound) (release func()) {
	return s.group.trackConnection(selected.Tag())
}

// PerformUpdateCheck does nothing, since members are selected per connection.
func (s *LoadBalance) PerformUpdateCheck() {
}

func (s *LoadBalance) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	return s.group.interruptGroup.Add(closer, true)
}

func (s *LoadBalance) All() []string {
	return s.tags
}

func (s *LoadBalance) References() ([]string, []string) {
	group := s.group
	if group == nil {
		return nil, nil
	}
	var references []string
	seen := make(map[string]bool)

	for _, network := range []string{N.NetworkTCP, N.NetworkUDP} {
		healthy := group.getHealthyOutbounds(network)
		if len(healthy) == 0 {
			if fallback := group.fallbackOutbound(network); fallback != nil {
				tag := fallback.Tag()
				if !seen[tag] {
					seen[tag] = true
					references = append(references, tag)
				}
			}
		} else {
			for _, outbound := range healthy {
				tag := outbound.Tag()
				if !seen[tag] {
					seen[tag] = true
					references = append(references, tag)
				}
			}
		}
	}
	if len(references) == 0 && len(s.tags) > 0 {
		return s.tags[:1], nil
	}
	return references, nil
}

func (s *LoadBalance) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *LoadBalance) CheckOutbounds() {
	s.group.CheckOutbounds(true)
}

func (s *LoadBalance) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	outbound := s.group.SelectTarget(ctx, network, destination)
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}

	decrement := s.group.trackConnection(outbound.Tag())

	conn, err := outbound.DialContext(ctx, network, destination)
	if err == nil {
		wrappedConn := &LoadBalanceConn{
			Conn:    conn,
			onClose: decrement,
		}
		return s.group.interruptGroup.NewConn(wrappedConn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	decrement()
	s.logger.ErrorContext(ctx, err)
	if !E.IsClosedOrCanceled(err) {
		s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkName(network)))
	}
	return nil, err
}

func (s *LoadBalance) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()
	outbound := s.group.SelectTarget(ctx, N.NetworkUDP, destination)
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}

	decrement := s.group.trackConnection(outbound.Tag())

	conn, err := outbound.ListenPacket(ctx, destination)
	if err == nil {
		wrappedConn := &LoadBalancePacketConn{
			PacketConn: conn,
			onClose:    decrement,
		}
		return s.group.interruptGroup.NewPacketConn(wrappedConn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	decrement()
	s.logger.ErrorContext(ctx, err)
	if !E.IsClosedOrCanceled(err) {
		s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkUDP))
	}
	return nil, err
}

const (
	stickySessionTimeout  = 10 * time.Minute
	stickyCleanupInterval = time.Minute
	stickyMaxConnections  = 50
)

type stickySession struct {
	proxy      adapter.Outbound
	assignedAt time.Time
}

type LoadBalanceGroup struct {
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
	strategy                     string
	history                      *urltest.HistoryStorage
	checking                     atomic.Bool
	activeConns                  map[string]*atomic.Int32
	connMutex                    sync.Mutex
	stickyCache                  map[string]stickySession
	stickyMutex                  sync.Mutex
	stickyCleanedAt              time.Time
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	access                       sync.Mutex
	ticker                       *time.Ticker
	close                        chan struct{}
	started                      bool
	lastActive                   common.TypedValue[time.Time]
}

func NewLoadBalanceGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, idleTimeout time.Duration, timeout time.Duration, strategy string, interruptExternalConnections bool) (*LoadBalanceGroup, error) {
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
	return &LoadBalanceGroup{
		ctx:                          ctx,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		idleTimeout:                  idleTimeout,
		timeout:                      timeout,
		strategy:                     strategy,
		history:                      history,
		activeConns:                  make(map[string]*atomic.Int32),
		stickyCache:                  make(map[string]stickySession),
		close:                        make(chan struct{}),
		pause:                        service.FromContext[pause.Manager](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *LoadBalanceGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	if g.started {
		return
	}
	g.started = true
	g.lastActive.Store(time.Now())
	go g.CheckOutbounds(false)
}

func (g *LoadBalanceGroup) Touch() {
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

func (g *LoadBalanceGroup) Close() error {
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

func (g *LoadBalanceGroup) getHealthyOutbounds(network string) []adapter.Outbound {
	var healthy []adapter.Outbound
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history != nil {
			healthy = append(healthy, detour)
		}
	}
	return healthy
}

func (g *LoadBalanceGroup) fallbackOutbound(network string) adapter.Outbound {
	for _, detour := range g.outbounds {
		if common.Contains(detour.Network(), network) {
			return detour
		}
	}
	return nil
}

func (g *LoadBalanceGroup) SelectTarget(ctx context.Context, network string, destination M.Socksaddr) adapter.Outbound {
	var source M.Socksaddr
	if metadata := adapter.ContextFrom(ctx); metadata != nil {
		source = metadata.Source
	}
	return g.selectTarget(N.NetworkName(network), source, destination)
}

func (g *LoadBalanceGroup) selectTarget(network string, source M.Socksaddr, destination M.Socksaddr) adapter.Outbound {
	healthy := g.getHealthyOutbounds(network)
	if len(healthy) == 0 {
		return g.fallbackOutbound(network)
	}
	// Ports are ignored: a client uses a new source port for each connection.
	switch g.strategy {
	case "consistent-hashing":
		return g.selectConsistentHashing(healthy, destination.AddrString())
	case "sticky-sessions":
		if !source.IsValid() {
			return g.selectConsistentHashing(healthy, destination.AddrString())
		}
		return g.selectStickySessions(healthy, source.AddrString(), destination.AddrString())
	default:
		return g.selectRoundRobin(healthy)
	}
}

// trackConnection counts an active connection of the member until release is called.
func (g *LoadBalanceGroup) trackConnection(tag string) (release func()) {
	counter := g.connectionCounter(tag)
	counter.Add(1)
	return sync.OnceFunc(func() {
		counter.Add(-1)
	})
}

func (g *LoadBalanceGroup) connectionCounter(tag string) *atomic.Int32 {
	g.connMutex.Lock()
	defer g.connMutex.Unlock()
	counter, loaded := g.activeConns[tag]
	if !loaded {
		counter = new(atomic.Int32)
		g.activeConns[tag] = counter
	}
	return counter
}

func (g *LoadBalanceGroup) selectRoundRobin(healthy []adapter.Outbound) adapter.Outbound {
	var totalWeight uint32
	weights := make([]uint32, len(healthy))
	for i, detour := range healthy {
		history := g.history.LoadURLTestHistory(RealTag(detour, N.NetworkTCP))
		weight := uint32(1)
		if history != nil && history.Delay > 0 {
			w := 2000 / uint32(history.Delay)
			if w > 40 {
				w = 40
			}
			if w < 1 {
				w = 1
			}
			weight = w
		} else if history != nil {
			weight = 40
		}
		weights[i] = weight
		totalWeight += weight
	}

	r := uint32(rand.Int31n(int32(totalWeight)))
	var current uint32
	for i, w := range weights {
		current += w
		if r < current {
			return healthy[i]
		}
	}
	return healthy[0]
}

func (g *LoadBalanceGroup) selectConsistentHashing(healthy []adapter.Outbound, target string) adapter.Outbound {
	type ringNode struct {
		hash  uint32
		proxy adapter.Outbound
	}
	var ring []ringNode

	for _, detour := range healthy {
		history := g.history.LoadURLTestHistory(RealTag(detour, N.NetworkTCP))
		weight := 5
		if history != nil && history.Delay > 0 {
			w := 2000 / int(history.Delay)
			if w > 100 {
				w = 100
			}
			if w < 2 {
				w = 2
			}
			weight = w
		} else if history != nil {
			weight = 100
		}

		tag := detour.Tag()
		for v := 0; v < weight; v++ {
			vnodeStr := tag + "#vnode" + string(rune(v))
			h := fnvHash(vnodeStr)
			ring = append(ring, ringNode{hash: h, proxy: detour})
		}
	}

	sort.Slice(ring, func(i, j int) bool {
		return ring[i].hash < ring[j].hash
	})

	targetHash := fnvHash(target)
	idx := sort.Search(len(ring), func(i int) bool {
		return ring[i].hash >= targetHash
	})
	if idx == len(ring) {
		idx = 0
	}
	return ring[idx].proxy
}

func (g *LoadBalanceGroup) selectStickySessions(healthy []adapter.Outbound, source string, target string) adapter.Outbound {
	sessionKey := source + "=>" + target
	now := time.Now()

	g.stickyMutex.Lock()
	defer g.stickyMutex.Unlock()
	if now.Sub(g.stickyCleanedAt) > stickyCleanupInterval {
		g.stickyCleanedAt = now
		for key, session := range g.stickyCache {
			if now.Sub(session.assignedAt) > stickySessionTimeout {
				delete(g.stickyCache, key)
			}
		}
	}

	session, found := g.stickyCache[sessionKey]
	if found && now.Sub(session.assignedAt) <= stickySessionTimeout &&
		common.Contains(healthy, session.proxy) &&
		g.connectionCounter(session.proxy.Tag()).Load() < stickyMaxConnections {
		return session.proxy
	}

	// Start from a random member, so that ties do not always select the first one.
	offset := rand.Intn(len(healthy))
	var (
		bestProxy adapter.Outbound
		minConns  int32
	)
	for i := range healthy {
		detour := healthy[(offset+i)%len(healthy)]
		conns := g.connectionCounter(detour.Tag()).Load()
		if bestProxy == nil || conns < minConns {
			minConns = conns
			bestProxy = detour
		}
	}
	g.stickyCache[sessionKey] = stickySession{
		proxy:      bestProxy,
		assignedAt: now,
	}
	return bestProxy
}

// fnvHash is FNV-1a followed by the MurmurHash3 finalizer. FNV-1a alone places keys that
// differ only in their last characters, such as virtual nodes, close together on the ring.
func fnvHash(s string) uint32 {
	hasher := fnv.New32a()
	hasher.Write([]byte(s))
	hash := hasher.Sum32()
	hash ^= hash >> 16
	hash *= 0x85ebca6b
	hash ^= hash >> 13
	hash *= 0xc2b2ae35
	hash ^= hash >> 16
	return hash
}

func (g *LoadBalanceGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}) {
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

func (g *LoadBalanceGroup) CheckOutbounds(force bool) {
	_, _ = g.urlTest(g.ctx, force)
}

func (g *LoadBalanceGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return g.urlTest(ctx, true)
}

func (g *LoadBalanceGroup) urlTest(ctx context.Context, force bool) (map[string]uint16, error) {
	if g.checking.Swap(true) {
		return make(map[string]uint16), nil
	}
	defer g.checking.Store(false)
	result := urlTestOutbounds(ctx, g.outbound, g.history, g.logger, g.outbounds, g.link, g.interval, g.timeout, force)
	g.history.NotifyUpdated()
	return result, nil
}

type LoadBalanceConn struct {
	net.Conn
	onClose func()
	once    sync.Once
}

func (c *LoadBalanceConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.onClose)
	return err
}

type LoadBalancePacketConn struct {
	net.PacketConn
	onClose func()
	once    sync.Once
}

func (c *LoadBalancePacketConn) Close() error {
	err := c.PacketConn.Close()
	c.once.Do(c.onClose)
	return err
}
