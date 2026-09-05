package route

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/group"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"
)

type groupMember struct {
	adapter.Outbound
	tag   string
	dial  func(ctx context.Context) (net.Conn, error)
	calls int
}

func (o *groupMember) Type() string           { return "test" }
func (o *groupMember) Tag() string            { return o.tag }
func (o *groupMember) Network() []string      { return []string{N.NetworkTCP, N.NetworkUDP} }
func (o *groupMember) Dependencies() []string { return nil }
func (o *groupMember) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	o.calls++
	return o.dial(ctx)
}

type groupMemberManager struct {
	adapter.OutboundManager
	members map[string]adapter.Outbound
}

func (m *groupMemberManager) Outbound(tag string) (adapter.Outbound, bool) {
	member, loaded := m.members[tag]
	return member, loaded
}

func newGroupContext(members ...*groupMember) (context.Context, *urltest.HistoryStorage) {
	manager := &groupMemberManager{members: make(map[string]adapter.Outbound)}
	history := urltest.NewHistoryStorage()
	for _, member := range members {
		manager.members[member.tag] = member
		history.StoreURLTestHistory(member.tag, &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
	}
	ctx := service.ContextWith[adapter.OutboundManager](context.Background(), manager)
	return service.ContextWithPtr(ctx, history), history
}

func startGroup(t *testing.T, ctx context.Context, outbound adapter.Outbound, err error) adapter.OutboundGroup {
	require.NoError(t, err)
	scope := adapter.NewScope(ctx, log.NewNOPFactory().Logger())
	require.NoError(t, outbound.(adapter.Lifecycle).Start(adapter.StartStateStart, scope))
	return outbound.(adapter.OutboundGroup)
}

func newLoadBalance(t *testing.T, ctx context.Context, strategy string) adapter.OutboundGroup {
	outbound, err := group.NewLoadBalance(ctx, nil, log.NewNOPFactory().Logger(), "balance", option.LoadBalanceOutboundOptions{
		Outbounds: []string{"a", "b", "c"}, Strategy: strategy,
	})
	return startGroup(t, ctx, outbound, err)
}

func routedMember(t *testing.T, outbound adapter.Outbound, source string, destination string) string {
	chain, err := resolveOutbound(outbound, &adapter.InboundContext{
		Network: N.NetworkTCP, Source: M.ParseSocksaddr(source), Destination: M.ParseSocksaddr(destination),
	})
	require.NoError(t, err)
	require.Len(t, chain, 2)
	return chain[1].Tag()
}

func TestRouteLoadBalanceConsistentHashing(t *testing.T) {
	ctx, _ := newGroupContext(&groupMember{tag: "a"}, &groupMember{tag: "b"}, &groupMember{tag: "c"})
	balance := newLoadBalance(t, ctx, "consistent-hashing")
	counts := make(map[string]int)
	for i := range 6000 {
		destination := fmt.Sprintf("host%d.example.com", i)
		selected := routedMember(t, balance, "192.0.2.1:1000", destination+":443")
		require.Equal(t, selected, routedMember(t, balance, "192.0.2.2:2000", destination+":80"))
		counts[selected]++
	}
	for _, tag := range []string{"a", "b", "c"} {
		require.Greater(t, counts[tag], 900, "%v", counts)
	}
}

func TestRouteLoadBalanceStickySessions(t *testing.T) {
	ctx, _ := newGroupContext(&groupMember{tag: "a"}, &groupMember{tag: "b"}, &groupMember{tag: "c"})
	balance := newLoadBalance(t, ctx, "sticky-sessions")
	selected := routedMember(t, balance, "192.0.2.1:1000", "example.com:443")
	for port := range 100 {
		require.Equal(t, selected, routedMember(t, balance, fmt.Sprintf("192.0.2.1:%d", 2000+port), "example.com:443"))
	}

	// Active connections are counted per member, so new clients spread evenly.
	counts := make(map[string]int)
	var removers []func()
	for client := range 90 {
		metadata := &adapter.InboundContext{
			Network: N.NetworkTCP, Source: M.ParseSocksaddr(fmt.Sprintf("198.51.100.%d:1000", client+1)), Destination: M.ParseSocksaddr("example.com:443"),
		}
		chain, err := resolveOutbound(balance, metadata)
		require.NoError(t, err)
		conn, _ := net.Pipe()
		removers = append(removers, attachConnection(chain, conn)...)
		counts[chain[1].Tag()]++
	}
	require.Equal(t, map[string]int{"a": 30, "b": 30, "c": 30}, counts)

	// Overloading the sticky member moves the session, and releasing twice counts once.
	member := &groupMember{tag: selected}
	tracker := balance.(adapter.OutboundGroupWithMetadata)
	for range 50 {
		removers = append(removers, tracker.TrackSelected(member))
	}
	require.NotEqual(t, selected, routedMember(t, balance, "192.0.2.1:1000", "example.com:443"))
	for _, remove := range removers {
		remove()
		remove()
	}
}

func TestRouteFallbackFailsOverWithinConnection(t *testing.T) {
	for _, delay := range []time.Duration{0, 20 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			failed := &groupMember{tag: "a", dial: func(ctx context.Context) (net.Conn, error) {
				if delay > 0 { // unresponsive
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, errors.New("unreachable")
			}}
			working := &groupMember{tag: "b", dial: func(context.Context) (net.Conn, error) { return client, nil }}
			ctx, history := newGroupContext(failed, working)
			options := option.FallbackOutboundOptions{Outbounds: []string{"a", "b"}}
			require.NoError(t, options.FallbackDelay.UnmarshalJSON([]byte(`"`+delay.String()+`"`)))
			outbound, err := group.NewFallback(ctx, nil, log.NewNOPFactory().Logger(), "fallback", options)
			fallback := startGroup(t, ctx, outbound, err)

			chain, err := resolveOutbound(fallback, &adapter.InboundContext{Network: N.NetworkTCP})
			require.NoError(t, err)
			require.Equal(t, "a", chain[1].Tag())
			conn, err := connectionDialer(chain).DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("example.com:443"))
			require.NoError(t, err)
			require.NotNil(t, conn)
			if delay == 0 {
				require.Nil(t, history.LoadURLTestHistory("a"))
				require.Equal(t, "b", fallback.Selected(N.NetworkTCP).Tag())
			}
		})
	}
}

func TestRouteFallbackKeepsHistoryOnClientCancel(t *testing.T) {
	member := &groupMember{tag: "a", dial: func(context.Context) (net.Conn, error) { return nil, context.Canceled }}
	ctx, history := newGroupContext(member)
	outbound, err := group.NewFallback(ctx, nil, log.NewNOPFactory().Logger(), "fallback", option.FallbackOutboundOptions{Outbounds: []string{"a"}})
	fallback := startGroup(t, ctx, outbound, err)
	_, err = fallback.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("example.com:443"))
	require.Error(t, err)
	require.NotNil(t, history.LoadURLTestHistory("a"))
}

func TestConnectionFailureUpdatesFallbackAndLoadBalance(t *testing.T) {
	ctx, history := newGroupContext(&groupMember{tag: "a"}, &groupMember{tag: "b"}, &groupMember{tag: "c"})
	outbound, err := group.NewFallback(ctx, nil, log.NewNOPFactory().Logger(), "fallback", option.FallbackOutboundOptions{Outbounds: []string{"a", "b"}})
	fallback := startGroup(t, ctx, outbound, err)
	manager := &ConnectionManager{urlTestHistory: history}
	for _, outboundGroup := range []adapter.OutboundGroup{fallback, newLoadBalance(t, ctx, "")} {
		history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
		manager.deleteURLTestHistory([]adapter.Outbound{outboundGroup, &groupMember{tag: "a"}}, errors.New("unreachable"))
		require.Nil(t, history.LoadURLTestHistory("a"))
	}
	require.Equal(t, "b", fallback.Selected(N.NetworkUDP).Tag())
}
