package group

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"
)

func TestNewGroupRejectsDuplicateAndSelfMembers(t *testing.T) {
	testCases := []struct {
		name    string
		servers []string
		message string
	}{
		{"duplicate", []string{"a", "a"}, "dns group[test]: duplicate member tag: a"},
		{"self", []string{"a", "test"}, "dns group[test]: group cannot contain itself"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := NewGroupTransport(context.Background(), log.NewNOPFactory().NewLogger("test"), "test", option.GroupDNSServerOptions{
				Servers: testCase.servers,
				Policy:  "reliable",
			})
			require.EqualError(t, err, testCase.message)
		})
	}
}

func TestFallbackDispatcherReturnsImmediatelyWhenNoValidCandidates(t *testing.T) {
	dispatcher := &FallbackDispatcher{
		Tag:           "test",
		Logger:        log.NewNOPFactory().NewLogger("test"),
		FallbackDelay: 5 * time.Second,
	}
	query := new(mDNS.Msg)
	query.SetQuestion("example.com.", mDNS.TypeA)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := dispatcher.Dispatch(
		ctx,
		query,
		[]string{"missing-a", "missing-b"},
		map[string]adapter.DNSTransport{},
		newDefaultRTTEstimator(4, 1, time.Minute, 5*time.Minute, time.Now),
		nil,
	)
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestFallbackDispatcherPromotesFallbackWhenPrimaryMissing(t *testing.T) {
	dispatcher := &FallbackDispatcher{
		Tag:           "test",
		Logger:        log.NewNOPFactory().NewLogger("test"),
		FallbackDelay: 5 * time.Second,
	}
	query := new(mDNS.Msg)
	query.SetQuestion("example.com.", mDNS.TypeA)

	okTransport := &replyingTransport{closeErrorTransport: &closeErrorTransport{tag: "fb-ok"}}
	failTransport := &replyingTransport{
		closeErrorTransport: &closeErrorTransport{
			tag: "fb-fail",
			err: errors.New("upstream error"),
		},
	}

	t.Run("first fallback succeeds", func(t *testing.T) {
		resp, err := dispatcher.Dispatch(
			context.Background(),
			query,
			[]string{"missing-primary", "fb-ok"},
			map[string]adapter.DNSTransport{"fb-ok": okTransport},
			newDefaultRTTEstimator(4, 1, time.Minute, 5*time.Minute, time.Now),
			nil,
		)
		require.NoError(t, err)
		require.NotNil(t, resp)
	})

	t.Run("first fallback fails second succeeds", func(t *testing.T) {
		var workers sync.WaitGroup
		dispatcherWithWait := &FallbackDispatcher{
			Tag:           "test",
			Logger:        log.NewNOPFactory().NewLogger("test"),
			FallbackDelay: 5 * time.Second,
			workers:       &workers,
		}
		secondOK := &replyingTransport{closeErrorTransport: &closeErrorTransport{tag: "fb-ok"}}
		resp, err := dispatcherWithWait.Dispatch(
			context.Background(),
			query,
			[]string{"missing-primary", "fb-fail", "fb-ok"},
			map[string]adapter.DNSTransport{"fb-fail": failTransport, "fb-ok": secondOK},
			newDefaultRTTEstimator(4, 1, time.Minute, 5*time.Minute, time.Now),
			nil,
		)
		workers.Wait()
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, 1, secondOK.calls)
	})
}

func TestHealthProbeRespectsAdmissionAndSkipsOnQueueTimeout(t *testing.T) {
	member := &replyingTransport{closeErrorTransport: &closeErrorTransport{tag: "member-1"}}
	slots := make(chan struct{}, 1)
	admitted := &admissionTransport{
		DNSTransport: member,
		runtimeCtx:   context.Background(),
		slots:        slots,
	}
	estimator := newDefaultRTTEstimator(4, 2, time.Minute, 5*time.Minute, time.Now)
	estimator.RecordFailure("member-1")
	initialSnap := estimator.Snapshot("member-1")
	require.NotNil(t, initialSnap)
	require.Equal(t, 1, initialSnap.Failures)
	require.Equal(t, "closed", initialSnap.State)

	checker := &HealthChecker{
		members:   []adapter.DNSTransport{admitted},
		timeout:   20 * time.Millisecond,
		rtt:       estimator,
		logger:    log.NewNOPFactory().NewLogger("test"),
		ctx:       context.Background(),
		queryName: ".",
		queryType: mDNS.TypeNS,
	}

	// Occupy the single admission slot so the probe times out waiting for admission.
	slots <- struct{}{}
	checker.probe(admitted)
	<-slots

	require.Equal(t, 0, member.calls)
	snap := estimator.Snapshot("member-1")
	require.NotNil(t, snap)
	require.Equal(t, 1, snap.Failures)
	require.Equal(t, "closed", snap.State)
	require.EqualValues(t, 0, snap.ProbeAttempts)
	require.EqualValues(t, 0, snap.ProbeFailures)

	// Once the slot is free, the probe executes and succeeds.
	checker.probe(admitted)
	require.Equal(t, 1, member.calls)
	snap2 := estimator.Snapshot("member-1")
	require.NotNil(t, snap2)
	require.EqualValues(t, 1, snap2.ProbeAttempts)
	require.EqualValues(t, 0, snap2.ProbeFailures)
}

type delayedCancelContext struct {
	context.Context
	errCalls int
	cancelAt int
	err      error
}

func (c *delayedCancelContext) Err() error {
	c.errCalls++
	if c.errCalls >= c.cancelAt {
		return c.err
	}
	return nil
}

func TestAdmissionTransportAcquireRechecksCancelledContext(t *testing.T) {
	t.Run("cancelled query context after slot acquisition releases slot", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		admitted := &admissionTransport{
			runtimeCtx: context.Background(),
			slots:      slots,
		}
		ctx := &delayedCancelContext{
			Context:  context.Background(),
			cancelAt: 2,
			err:      context.Canceled,
		}

		release, err := admitted.acquire(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, release)
		require.Equal(t, 2, ctx.errCalls)
		require.Empty(t, slots)
	})

	t.Run("cancelled runtime context after slot acquisition releases slot", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		runtimeCtx := &delayedCancelContext{
			Context:  context.Background(),
			cancelAt: 2,
			err:      context.Canceled,
		}
		admitted := &admissionTransport{
			runtimeCtx: runtimeCtx,
			slots:      slots,
		}

		release, err := admitted.acquire(context.Background())
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, release)
		require.Equal(t, 2, runtimeCtx.errCalls)
		require.Empty(t, slots)
	})
}
