package plugin

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func assertShutdownDiagnostic(t *testing.T, m *Manager, phase string, minHostWork int) {
	t.Helper()
	request, err := json.Marshal(pluginapi.ManagementRequest{
		Method: http.MethodGet, Path: "/v8/management/plugins/" + pluginName + "/catalog-diagnostics",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "read-only shutdown diagnostic for "+phase, func() bool {
		response, err := m.HandleCall(pluginabi.MethodManagementHandle, request)
		if err != nil {
			t.Fatal(err)
		}
		env := decodeEnv(t, response)
		if !env.OK {
			return false
		}
		var management pluginapi.ManagementResponse
		if err := json.Unmarshal(env.Result, &management); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Timeout *struct {
				Phase    string `json:"phase"`
				HostWork int    `json:"host_work"`
			} `json:"shutdown_timeout"`
		}
		if err := json.Unmarshal(management.Body, &result); err != nil {
			t.Fatal(err)
		}
		return result.Timeout != nil && result.Timeout.Phase == phase && result.Timeout.HostWork >= minHostWork
	})
}

func TestShutdownObservesBlockedRefreshStop(t *testing.T) {
	setShutdownDrainForTest(t, 20*time.Millisecond)
	m := NewManager(nil)
	m.stop, m.done = make(chan struct{}), make(chan struct{})
	entered, release := make(chan struct{}), make(chan struct{})
	stop, done := m.stop, m.done
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	go func() {
		<-stop
		close(entered)
		<-release
		close(done)
	}()
	shutdown := startShutdown(m)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not signal the refresh loop")
	}
	assertShutdownDiagnostic(t, m, "refresh", 0)
	requireShutdownBlocked(t, shutdown)
	unblock()
	awaitShutdown(t, shutdown)
	awaitShutdown(t, startShutdown(m))
	assertShutdownDiagnostic(t, m, "refresh", 0)
}
