package group_test

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/dns/transport/group"
	"github.com/stretchr/testify/require"
)

func memberSnapshot(transport *group.GroupTransport, tag string) adapter.DNSGroupMemberSnapshot {
	for _, member := range transport.GroupSnapshot().Members {
		if member.Tag == tag {
			return member
		}
	}
	return adapter.DNSGroupMemberSnapshot{}
}

func TestGroupHedgeOpensCircuitForUnresponsiveMember(t *testing.T) {
	dead := &fakeTransport{tag: "dead", delay: time.Hour}
	good := &fakeTransport{tag: "good"}
	transport := group.ExportNewGroupWithMembersAndDelay(t, "group", "fallback", 20*time.Millisecond, []adapter.DNSTransport{dead, good})
	for range 20 {
		_, err := transport.Exchange(context.Background(), makeMsg())
		require.NoError(t, err)
	}
	require.Equal(t, "open", memberSnapshot(transport, "dead").State)
	require.EqualValues(t, 3, dead.callCount.Load())
	require.Zero(t, memberSnapshot(transport, "good").TotalFailures)
}

func TestGroupHedgeKeepsLateFallbackHealthy(t *testing.T) {
	primary := &fakeTransport{tag: "primary", delay: 60 * time.Millisecond}
	fallback := &fakeTransport{tag: "fallback", delay: time.Hour}
	transport := group.ExportNewGroupWithMembersAndDelay(t, "group", "fallback", 50*time.Millisecond, []adapter.DNSTransport{primary, fallback})
	_, err := transport.Exchange(context.Background(), makeMsg())
	require.NoError(t, err)
	require.Zero(t, memberSnapshot(transport, "fallback").TotalFailures)
}

func TestGroupFailoverSkipsUnresponsiveMemberWithinQuery(t *testing.T) {
	dead := &fakeTransport{tag: "dead", delay: time.Hour}
	transport := group.ExportNewGroupWithMembersOrdered(t, "group", "sequential", 0, []adapter.DNSTransport{dead, &fakeTransport{tag: "good"}})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err := transport.Exchange(ctx, makeMsg())
	require.NoError(t, err)
	require.EqualValues(t, 1, memberSnapshot(transport, "dead").TotalFailures)
}

func TestGroupReachesQueuedMemberWithinQuery(t *testing.T) {
	// The test constructor limits hedging to two inflight attempts.
	transport := group.ExportNewGroupWithMembersAndDelay(t, "group", "fallback", time.Millisecond, []adapter.DNSTransport{
		&fakeTransport{tag: "dead1", delay: time.Hour}, &fakeTransport{tag: "dead2", delay: time.Hour}, &fakeTransport{tag: "good"},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err := transport.Exchange(ctx, makeMsg())
	require.NoError(t, err)
}

func TestGroupDeadlineRecordsUnresponsiveMembers(t *testing.T) {
	for _, mode := range []string{"concurrent", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			transport := group.ExportNewGroupWithMembersAndDelay(t, "group", mode, time.Millisecond,
				[]adapter.DNSTransport{&fakeTransport{tag: "a", delay: time.Hour}, &fakeTransport{tag: "b", delay: time.Hour}})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := transport.Exchange(ctx, makeMsg())
			require.Error(t, err)
			require.EqualValues(t, 1, memberSnapshot(transport, "a").TotalFailures)
			require.EqualValues(t, 1, memberSnapshot(transport, "b").TotalFailures)
		})
	}
}

func TestGroupQueueTimeoutIsNotMemberFailure(t *testing.T) {
	busy := &fakeTransport{tag: "busy", delay: time.Hour}
	transport := group.ExportNewGroupWithMaxConcurrent(t, "group", "round_robin", "sequential", 1, []adapter.DNSTransport{busy})
	holderCtx, releaseHolder := context.WithCancel(context.Background())
	defer releaseHolder()
	go transport.Exchange(holderCtx, makeMsg())
	require.Eventually(t, func() bool { return busy.callCount.Load() == 1 }, time.Second, time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := transport.Exchange(ctx, makeMsg())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, memberSnapshot(transport, "busy").TotalFailures)
}
