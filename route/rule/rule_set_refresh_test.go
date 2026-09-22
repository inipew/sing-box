package rule

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"
)

type refreshTestNetworkManager struct {
	adapter.NetworkManager
}

// A manual refresh receives an HTTP request context, which has no registered services.
func TestLocalRuleSetManualRefreshKeepsNetworkConditions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":4,"rules":[{"domain_suffix":["example.com"],"wifi_ssid":["home"]}]}`), 0o600))
	ctx := service.ContextWith[adapter.NetworkManager](context.Background(), &refreshTestNetworkManager{})
	ruleSet, err := NewLocalRuleSet(ctx, log.NewNOPFactory().Logger(), "test", option.RuleSet{
		Type: C.RuleSetTypeLocal, Format: C.RuleSetFormatSource, LocalOptions: option.LocalRuleSet{Path: path},
	})
	require.NoError(t, err)
	ruleSet.IncRef()
	before := ruleSet.String()
	require.Contains(t, before, "wifi_ssid")
	require.NoError(t, ruleSet.Update(context.Background()))
	require.Equal(t, before, ruleSet.String())
}

type refreshTestTransport struct {
	adapter.HTTPTransport
}

type refreshTestHTTPClientManager struct {
	adapter.HTTPClientManager
}

func (m *refreshTestHTTPClientManager) DefaultTransport() adapter.HTTPTransport {
	return &refreshTestTransport{}
}

func (t *refreshTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return http.DefaultTransport.RoundTrip(request)
}
func (t *refreshTestTransport) CloseIdleConnections() {}

func TestRemoteRuleSetInitialPathIsUpdatedImmediately(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"version":4,"rules":[{"domain":["remote.example"]}]}`))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "initial.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":4,"rules":[{"domain":["initial.example"]}]}`), 0o600))
	ctx := service.ContextWith[adapter.HTTPClientManager](context.Background(), &refreshTestHTTPClientManager{})
	logger := log.NewNOPFactory().NewLogger("test")
	ruleSet, err := NewRemoteRuleSet(ctx, logger, "test", option.RuleSet{
		Type: C.RuleSetTypeRemote, Format: C.RuleSetFormatSource,
		RemoteOptions: option.RemoteRuleSet{URL: server.URL, InitialPath: path},
	})
	require.NoError(t, err)
	defer ruleSet.Close()
	ruleSet.IncRef()
	require.NoError(t, ruleSet.StartContext(ctx, adapter.NewHTTPStartContext()))
	require.True(t, ruleSet.Match(&adapter.InboundContext{Domain: "initial.example"}))

	updater := NewRuleSetUpdater(ctx, logger, []adapter.RuleSet{ruleSet})
	updater.Start()
	defer updater.Close()
	require.Eventually(t, func() bool {
		return ruleSet.Match(&adapter.InboundContext{Domain: "remote.example"})
	}, 5*time.Second, 10*time.Millisecond)
}
