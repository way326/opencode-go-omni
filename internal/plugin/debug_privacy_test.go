//go:build debug

package plugin

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestDebugTraceRedactsExecutionMetadata(t *testing.T) {
	const child = "OMNI_TEST_DEBUG_TRACE_CHILD"
	if os.Getenv(child) == "1" {
		exerciseDebugExecution(t)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	testExe := filepath.Join(dir, "test"+filepath.Ext(exe))
	if err := os.WriteFile(testExe, data, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), testExe, "-test.run=^TestDebugTraceRedactsExecutionMetadata$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), child+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture subprocess: %v\n%s", err, output)
	}
	output, err := os.ReadFile(filepath.Join(dir, "opencode-go-debug.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"synthetic-header-identity", "synthetic-metadata-identity", "synthetic-upstream-id", "synthetic-downstream-id", "synthetic-network-error", "synthetic-read-error", "synthetic-close-error"} {
		if strings.Contains(string(output), marker) {
			t.Errorf("debug log exposed %s", marker)
		}
	}
	for _, field := range []string{"phase=send mode=non-stream", "phase=receive mode=non-stream", "phase=open", "phase=read", "phase=cleanup"} {
		if !strings.Contains(string(output), field) {
			t.Errorf("debug log missing %s", field)
		}
	}
}

func exerciseDebugExecution(t *testing.T) {
	var fail bool
	m, f := streamLifecycleManager(t, "", func(method string, _ []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodHostHTTPDo:
			if fail {
				return nil, errors.New("synthetic-network-error")
			}
			return hostOK(pluginapi.HTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"id":"r","model":"glm-5.3","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)}), nil
		case pluginabi.MethodHostHTTPDoStream:
			return hostOK(hostStreamStartResp{StatusCode: http.StatusOK, StreamID: "synthetic-upstream-id"}), nil
		case pluginabi.MethodHostHTTPStreamRead:
			return hostOK(hostStreamReadResp{Error: "synthetic-read-error", Done: true}), nil
		case pluginabi.MethodHostHTTPStreamClose:
			return nil, errors.New("synthetic-close-error")
		default:
			return hostOK(nil), nil
		}
	})
	body := []byte(`{"messages":[{"role":"user","content":"fixture"}]}`)
	for _, tc := range []struct {
		canonical, header string
		failure           bool
	}{
		{canonical: "synthetic-metadata-identity"},
		{header: "synthetic-header-identity", failure: true},
	} {
		fail = tc.failure
		wire := execReqBodyWithSessionInputs("opencode-go/glm-5.3", "openai", body, false, testKey, tc.canonical, tc.header)
		if result := decodeEnv(t, mustHandle(t, m, pluginabi.MethodExecutorExecute, wire)); result.OK == tc.failure {
			t.Fatalf("non-stream failure=%t envelope=%+v", tc.failure, result)
		}
	}
	wire := execStreamReqBody("opencode-go/glm-5.3", "openai", body, "synthetic-downstream-id")
	if result := decodeEnv(t, mustHandle(t, m, pluginabi.MethodExecutorExecuteStream, wire)); !result.OK {
		t.Fatalf("stream=%+v", result)
	}
	if !m.bridge.WaitForInFlight(5 * time.Second) {
		t.Fatal("stream failed to drain")
	}
	for _, call := range f.callsOf(pluginabi.MethodHostLog) {
		if strings.Contains(string(call.payload), "synthetic-") {
			t.Fatal("host.log exposed an execution fixture")
		}
	}
}

func TestDebugLogBoundedRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.log")
	for range 20 {
		t.Run("writer", func(t *testing.T) { t.Parallel(); writeDebugRecord(path, 32, "safe-phase-data\n") })
	}
	t.Cleanup(func() {
		for _, file := range []string{path, path + ".1"} {
			info, err := os.Stat(file)
			if err != nil || info.Size() > 32 {
				t.Errorf("log %s invalid: %v %v", file, info, err)
			}
		}
		writeDebugRecord(filepath.Join(path, "unwritable"), 32, "safe\n")
	})
}
