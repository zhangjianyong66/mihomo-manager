//go:build linux

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
)

func TestCapabilityRoutesLegacyThroughUnixIPC(t *testing.T) {
	const storedTestURL = "https://example.invalid/delay?code=204"
	const explicitTestURL = "https://example.invalid/other"
	var lastDelayURL atomic.Value
	runtimeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/proxies":
			_, _ = w.Write([]byte(`{"proxies":{"GLOBAL":{"type":"Selector","now":"node-a","all":["node-a"]},"node-a":{"type":"VLESS","history":[{"time":"2026-07-22T12:00:00Z","delay":25}]},"node-b":{"type":"VLESS"}}}`))
		case r.URL.Path == "/proxies/GLOBAL" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"now":"node-a","all":["node-a"]}`))
		case r.URL.Path == "/proxies/node-a/delay":
			lastDelayURL.Store(r.URL.Query().Get("url"))
			_, _ = w.Write([]byte(`{"delay":25}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer runtimeAPI.Close()
	parsed, err := url.Parse(runtimeAPI.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := parsed.Port()
	root := t.TempDir()
	configDir := filepath.Join(root, "legacy")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(configDir, "config.yaml")
	content := fmt.Sprintf("mixed-port: 7890\nexternal-controller: 127.0.0.1:%s\nproxies:\n  - {name: demo, type: socks5, server: 127.0.0.1, port: 1080}\nproxy-groups:\n  - {name: \"🌐 代理\", type: select, proxies: [demo]}\nrules:\n  - MATCH,DIRECT\n", port)
	if err := os.WriteFile(configFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "subscription.url"), []byte("https://example.invalid/redacted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "whitelist.yaml"), []byte("domains:\n  - example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeCore := filepath.Join(root, "mihomo")
	probeFixture := filepath.Join(root, "probe")
	if err := os.Mkdir(probeFixture, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MM_TEST_PROBE_FIXTURE", probeFixture)
	probeScript := `#!/bin/sh
if [ "$1" != "-d" ]; then
	exit 0
fi
printf '%s\n' "$2" >> "$MM_TEST_PROBE_FIXTURE/started"
if [ ! -f "$MM_TEST_PROBE_FIXTURE/enable" ]; then
	exit 0
fi
trap 'printf "%s\n" "$$" > "$MM_TEST_PROBE_FIXTURE/terminated"; while [ ! -f "$MM_TEST_PROBE_FIXTURE/release" ]; do sleep 0.01; done; exit 0' TERM
printf "%s\n" "$2" > "$MM_TEST_PROBE_FIXTURE/dir"
while :; do sleep 0.01; done
`
	if err := os.WriteFile(fakeCore, []byte(probeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("MIHOMO_BIN", fakeCore)
	t.Setenv("MIHOMO_API_PORT", port)

	paths := testPaths(t)
	if err := os.MkdirAll(filepath.Dir(paths.CoreLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.CoreLog, []byte("level=info token=private-value ready\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := New(Options{Paths: paths, CoreAdapter: &managerFakeAdapter{}})
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	waitForSocket(t, paths.Socket)
	client := ipc.NewClient(paths.Socket)

	var migration map[string]any
	if err := client.Do(context.Background(), http.MethodPost, "/v1/migrations/apply", "apply-integration", nil, &migration); err != nil {
		cancel()
		t.Fatal(err)
	}
	var modeStatus ModeStatus
	modeRequest := map[string]any{"mode": "direct", "closeConnections": false}
	if err := client.Do(context.Background(), http.MethodPut, "/v1/mode", "mode-integration", modeRequest, &modeStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if modeStatus.ConfigMode != domain.RoutingModeDirect || !modeStatus.NextStart || modeStatus.RuntimeAvailable || modeStatus.OperationID == "" {
		cancel()
		t.Fatalf("unexpected stopped mode status: %+v", modeStatus)
	}
	backupPattern := filepath.Join(configDir, "config.yaml.mode-*.bak")
	backups, _ := filepath.Glob(backupPattern)
	var replay ModeStatus
	if err := client.Do(context.Background(), http.MethodPut, "/v1/mode", "mode-integration", modeRequest, &replay); err != nil {
		cancel()
		t.Fatal(err)
	}
	replayedBackups, _ := filepath.Glob(backupPattern)
	if replay.OperationID != modeStatus.OperationID || len(replayedBackups) != len(backups) {
		cancel()
		t.Fatalf("mode replay executed twice: first=%+v replay=%+v backups=%d/%d", modeStatus, replay, len(backups), len(replayedBackups))
	}
	assertIPCCode := func(err error, code string) {
		t.Helper()
		var ipcErr *ipc.Error
		got := ""
		if errors.As(err, &ipcErr) {
			got = ipcErr.Body.Code
		}
		if got != code {
			cancel()
			t.Fatalf("error=%v code=%q, want %q", err, got, code)
		}
	}
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/mode", "mode-integration", map[string]any{"mode": "rule"}, &modeStatus), "REQUEST_ID_CONFLICT")
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/mode", "", modeRequest, &modeStatus), "REQUEST_ID_REQUIRED")
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/mode", "mode-invalid", map[string]any{"mode": "invalid"}, &modeStatus), "INVALID_ROUTING_MODE")
	var testURL NodeTestURLInfo
	if err := client.Do(context.Background(), http.MethodGet, "/v1/nodes/test-url", "", nil, &testURL); err != nil || testURL.URL != domain.DefaultNodeTestURL {
		cancel()
		t.Fatalf("default node test URL = %+v, %v", testURL, err)
	}
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/nodes/test-url", "invalid-test-url", map[string]string{"url": "file:///tmp/input"}, &testURL), "INVALID_REQUEST")
	if err := client.Do(context.Background(), http.MethodPut, "/v1/nodes/test-url", "set-test-url", map[string]string{"url": storedTestURL}, &testURL); err != nil || testURL.URL != storedTestURL {
		cancel()
		t.Fatalf("set node test URL = %+v, %v", testURL, err)
	}
	for id, body := range map[string]map[string]any{"missing-url": {}, "null-url": {"url": nil}} {
		assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/nodes/test-url", id, body, &testURL), "INVALID_REQUEST")
	}
	otherClient := ipc.NewClient(paths.Socket)
	if err := otherClient.Do(context.Background(), http.MethodGet, "/v1/nodes/test-url?profileId=legacy-mihomo", "", nil, &testURL); err != nil || testURL.URL != storedTestURL {
		cancel()
		t.Fatalf("persisted node test URL = %+v, %v", testURL, err)
	}
	if err := client.Do(context.Background(), http.MethodGet, "/v1/mode", "", nil, &modeStatus); err != nil || modeStatus.ConfigMode != domain.RoutingModeDirect {
		cancel()
		t.Fatalf("mode GET status=%+v err=%v", modeStatus, err)
	}
	var envStatus ProxyConfigStatus
	if err := client.Do(context.Background(), http.MethodGet, "/v1/proxy/env", "", nil, &envStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if envStatus.Managed || len(envStatus.Endpoints) != 3 {
		cancel()
		t.Fatalf("unexpected initial env proxy status: %+v", envStatus)
	}
	envRequest := map[string]any{"action": "set", "target": "all", "host": "127.0.0.1", "port": 7890}
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/proxy/env", "", envRequest, &envStatus), "REQUEST_ID_REQUIRED")
	if err := client.Do(context.Background(), http.MethodPut, "/v1/proxy/env", "proxy-env-set", envRequest, &envStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if !envStatus.Managed || !envStatus.SnapshotAvailable || len(envStatus.Endpoints) != 3 {
		cancel()
		t.Fatalf("unexpected env proxy set status: %+v", envStatus)
	}
	bashrc, err := os.ReadFile(paths.Bashrc)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	for _, expected := range []string{"HTTP_PROXY='http://127.0.0.1:7890'", "ALL_PROXY='socks5://127.0.0.1:7890'", "_mm_proxy_item", "'localhost'", "'127.0.0.1'", "'::1'"} {
		if !strings.Contains(string(bashrc), expected) {
			cancel()
			t.Fatalf("bashrc missing %q: %s", expected, bashrc)
		}
	}
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/proxy/env", "proxy-env-set", map[string]any{"action": "set", "target": "http", "host": "127.0.0.1", "port": 10808}, &envStatus), "REQUEST_ID_CONFLICT")
	if err := client.Do(context.Background(), http.MethodPut, "/v1/proxy/env", "proxy-env-disable", map[string]any{"action": "disable"}, &envStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if envStatus.Managed {
		cancel()
		t.Fatalf("env proxy should be disabled: %+v", envStatus)
	}
	var portStatus ListenerPortStatus
	if err := client.Do(context.Background(), http.MethodGet, "/v1/config/ports", "", nil, &portStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if portStatus.ProfileID != "legacy-mihomo" || portStatus.CoreState != domain.CoreStateStopped || len(portStatus.Ports) != 6 {
		cancel()
		t.Fatalf("unexpected listener ports: %+v", portStatus)
	}
	stoppedPort := availableTCPPort(t)
	portRequest := map[string]any{"field": "mixed-port", "port": stoppedPort}
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/config/ports", "", portRequest, &portStatus), "REQUEST_ID_REQUIRED")
	assertIPCCode(client.Do(context.Background(), http.MethodPut, "/v1/config/ports", "port-invalid", map[string]any{"field": "unknown", "port": stoppedPort}, &portStatus), "INVALID_REQUEST")
	if err := client.Do(context.Background(), http.MethodPut, "/v1/config/ports", "port-stopped", portRequest, &portStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if !portStatus.NextStart || portStatus.Restarted || portStatus.CoreState != domain.CoreStateStopped {
		cancel()
		t.Fatalf("unexpected stopped listener port result: %+v", portStatus)
	}
	var subscription SubscriptionInfo
	if err := client.Do(context.Background(), http.MethodGet, "/v1/subscription", "", nil, &subscription); err != nil {
		cancel()
		t.Fatal(err)
	}
	if subscription.ID != legacySubscriptionID || !strings.Contains(subscription.URL, "example.invalid") {
		cancel()
		t.Fatalf("unexpected subscription: %+v", subscription)
	}
	var groups []GroupInfo
	if err := client.Do(context.Background(), http.MethodGet, "/v1/groups", "", nil, &groups); err != nil {
		cancel()
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].ID != "GLOBAL" || groups[0].SelectedNode != "node-a" {
		cancel()
		t.Fatalf("unexpected groups: %+v", groups)
	}
	var group GroupInfo
	if err := client.Do(context.Background(), http.MethodGet, "/v1/groups/GLOBAL", "", nil, &group); err != nil {
		cancel()
		t.Fatal(err)
	}
	if len(group.NodeStates) != 1 || !group.NodeStates[0].Testable || group.NodeStates[0].Latest == nil || group.NodeStates[0].Latest.DelayMS != 25 || group.TestURL != storedTestURL {
		cancel()
		t.Fatalf("unexpected group node states: %+v", group)
	}
	var validated map[string]any
	if err := client.Do(context.Background(), http.MethodPost, "/v1/config/validate", "validate-integration", map[string]string{}, &validated); err != nil {
		cancel()
		t.Fatal(err)
	}
	var document ConfigDocument
	if err := client.Do(context.Background(), http.MethodGet, "/v1/config/edit", "", nil, &document); err != nil || len(document.Content) == 0 || len(document.SHA256) != 64 {
		cancel()
		t.Fatalf("unexpected config document: value=%+v err=%v", document, err)
	}
	updatedConfig := append(append([]byte(nil), document.Content...), []byte("# edited by integration\n")...)
	var editResult map[string]any
	if err := client.Do(context.Background(), http.MethodPut, "/v1/config/edit", "edit-integration", map[string]any{"expectedSha256": document.SHA256, "content": updatedConfig}, &editResult); err != nil {
		cancel()
		t.Fatal(err)
	}
	var coreAction map[string]any
	if err := client.Do(context.Background(), http.MethodPost, "/v1/core/start", "start-integration", map[string]string{}, &coreAction); err != nil {
		cancel()
		t.Fatal(err)
	}
	runningPort := availableTCPPort(t)
	if err := client.Do(context.Background(), http.MethodPut, "/v1/config/ports", "port-running", map[string]any{"field": "mixed-port", "port": runningPort}, &portStatus); err != nil {
		cancel()
		t.Fatal(err)
	}
	if !portStatus.Restarted || portStatus.NextStart || portStatus.CoreState != domain.CoreStateRunning {
		cancel()
		t.Fatalf("unexpected running listener port result: %+v", portStatus)
	}
	updatedContent, err := os.ReadFile(configFile)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if !strings.Contains(string(updatedContent), fmt.Sprintf("mixed-port: %d", runningPort)) {
		cancel()
		t.Fatalf("listener port was not persisted: %s", updatedContent)
	}
	info, err := os.Stat(configFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		cancel()
		t.Fatalf("unexpected config permission: info=%v err=%v", info, err)
	}
	var coreStatus CoreStatus
	if err := client.Do(context.Background(), http.MethodGet, "/v1/core/status", "", nil, &coreStatus); err != nil || coreStatus.State != domain.CoreStateRunning || coreStatus.ProfileID != "legacy-mihomo" {
		cancel()
		t.Fatalf("unexpected core status: value=%+v err=%v", coreStatus, err)
	}
	runNodeTest := func(client *ipc.Client, path, requestID string, payload map[string]any) ipc.StreamEvent {
		t.Helper()
		stream, err := client.OpenStream(context.Background(), http.MethodPost, path, requestID, payload)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		decoder := ipc.NewStreamDecoder(stream)
		event, err := decoder.Next(context.Background())
		if err != nil || event.Kind != "event" {
			t.Fatalf("unexpected node event for %s: event=%+v err=%v", requestID, event, err)
		}
		last, err := decoder.Next(context.Background())
		if err != nil || last.Kind != "done" {
			t.Fatalf("unexpected terminal event for %s: event=%+v err=%v", requestID, last, err)
		}
		return event
	}
	first := runNodeTest(client, "/v1/nodes/test", "test-integration", map[string]any{"concurrency": 1, "limit": 1})
	if !strings.Contains(string(first.Data), `"delayMs":25`) || strings.Contains(string(first.Data), `"downloadStatus"`) || strings.Contains(string(first.Data), `"downloadTestedAt"`) {
		t.Fatalf("default batch did not report only delay: %s", first.Data)
	}
	if value := lastDelayURL.Load(); value != storedTestURL {
		t.Fatalf("delay endpoint received URL %v", value)
	}
	singleEvent := runNodeTest(client, "/v1/nodes/test-single", "test-single-integration", map[string]any{"groupId": "GLOBAL", "nodeId": "node-a", "url": explicitTestURL})
	if !strings.Contains(string(singleEvent.Data), `"status":"success"`) || !strings.Contains(string(singleEvent.Data), `"testedAt"`) || strings.Contains(string(singleEvent.Data), `"downloadStatus"`) || strings.Contains(string(singleEvent.Data), `"downloadTestedAt"`) {
		t.Fatalf("default single test did not report only delay: %s", singleEvent.Data)
	}
	if value := lastDelayURL.Load(); value != explicitTestURL {
		t.Fatalf("delay endpoint ignored the override URL: %v", value)
	}
	probeMarker := filepath.Join(probeFixture, "started")
	if _, err := os.Stat(probeMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default node tests must not launch a download probe: %v", err)
	}
	bothEvent := runNodeTest(client, "/v1/nodes/test", "test-both", map[string]any{"concurrency": 1, "limit": 1, "metric": "both"})
	if !strings.Contains(string(bothEvent.Data), `"delayMs":25`) || !strings.Contains(string(bothEvent.Data), `"downloadStatus":"failed"`) || !strings.Contains(string(bothEvent.Data), `"downloadTestedAt"`) {
		t.Fatalf("explicit both metric did not report delay and download: %s", bothEvent.Data)
	}
	if content, err := os.ReadFile(probeMarker); err != nil || len(content) == 0 {
		t.Fatalf("explicit both metric did not launch a download probe: %q, %v", content, err)
	}
	if err := otherClient.Do(context.Background(), http.MethodGet, "/v1/groups/GLOBAL", "", nil, &group); err != nil {
		cancel()
		t.Fatal(err)
	}
	latest := group.NodeStates[0].Latest
	if latest == nil || latest.DelayMS != 25 || latest.DownloadStatus != mihomo.NodeTestStatusFailed || latest.DownloadTestedAt.IsZero() || group.TestURL != storedTestURL {
		cancel()
		t.Fatalf("group refresh did not preserve results and the stored URL: %+v", latest)
	}
	delayAt := latest.TestedAt
	downloadEvent := runNodeTest(otherClient, "/v1/nodes/test-single", "test-download-only", map[string]any{"groupId": "GLOBAL", "nodeId": "node-a", "metric": "download"})
	if !strings.Contains(string(downloadEvent.Data), `"status":""`) || strings.Contains(string(downloadEvent.Data), `"testedAt"`) || !strings.Contains(string(downloadEvent.Data), `"downloadTestedAt"`) {
		t.Fatalf("unexpected download-only event: %s", downloadEvent.Data)
	}
	group = GroupInfo{}
	if err := client.Do(context.Background(), http.MethodGet, "/v1/groups/GLOBAL", "", nil, &group); err != nil {
		cancel()
		t.Fatal(err)
	}
	latest = group.NodeStates[0].Latest
	if latest == nil || !latest.TestedAt.Equal(delayAt) || latest.DownloadStatus != mihomo.NodeTestStatusFailed {
		cancel()
		t.Fatalf("download-only test updated the delay result: %+v", latest)
	}
	for _, id := range []string{"reset-url", "reset-url-again"} {
		var reset NodeTestURLInfo
		if err := client.Do(context.Background(), http.MethodPut, "/v1/nodes/test-url", id, map[string]string{"url": ""}, &reset); err != nil || reset.URL != domain.DefaultNodeTestURL {
			t.Fatalf("reset URL: %+v, %v", reset, err)
		}
	}
	if err := otherClient.Do(context.Background(), http.MethodGet, "/v1/groups/GLOBAL", "", nil, &group); err != nil || group.TestURL != domain.DefaultNodeTestURL {
		t.Fatalf("group after reset: URL=%q err=%v", group.TestURL, err)
	}
	runNodeTest(client, "/v1/nodes/test-single", "single-after-reset", map[string]any{"groupId": "GLOBAL", "nodeId": "node-a"})
	if lastDelayURL.Load() != domain.DefaultNodeTestURL {
		t.Fatal("single test did not use the built-in URL")
	}
	lastDelayURL.Store("")
	runNodeTest(client, "/v1/nodes/test", "batch-after-reset", map[string]any{"concurrency": 1, "limit": 1})
	if lastDelayURL.Load() != domain.DefaultNodeTestURL {
		t.Fatal("batch test did not use the built-in URL")
	}
	invalidStream, err := client.OpenStream(context.Background(), http.MethodPost, "/v1/nodes/test-single", "test-single-invalid", map[string]any{"groupId": "GLOBAL", "nodeId": "node-b"})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	invalidDecoder := ipc.NewStreamDecoder(invalidStream)
	invalidEvent, err := invalidDecoder.Next(context.Background())
	_ = invalidStream.Close()
	if err != nil || invalidEvent.Kind != "error" || invalidEvent.Error == nil || invalidEvent.Error.Code != "INVALID_REQUEST" {
		cancel()
		t.Fatalf("unexpected single membership error: event=%+v err=%v", invalidEvent, err)
	}
	var logs map[string]string
	if err := client.Do(context.Background(), http.MethodGet, "/v1/logs?lines=5", "", nil, &logs); err != nil || !strings.Contains(logs["content"], "ready") {
		cancel()
		t.Fatalf("unexpected logs: value=%v err=%v", logs, err)
	}
	if err := client.Do(context.Background(), http.MethodPost, "/v1/core/stop", "stop-integration", map[string]string{}, &coreAction); err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := client.Do(context.Background(), http.MethodPost, "/v1/core/start", "restart-integration", map[string]string{}, &coreAction); err != nil {
		cancel()
		t.Fatal(err)
	}
	group = GroupInfo{}
	if err := otherClient.Do(context.Background(), http.MethodGet, "/v1/groups/GLOBAL", "", nil, &group); err != nil {
		cancel()
		t.Fatal(err)
	}
	latest = group.NodeStates[0].Latest
	if latest == nil || latest.DownloadStatus != "" || !latest.DownloadTestedAt.IsZero() {
		cancel()
		t.Fatalf("group refresh after core restart inherited a download result: %+v", latest)
	}

	runProbe := func(ctx context.Context) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(probeFixture, "enable"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		go func() {
			stream, err := client.OpenStream(ctx, http.MethodPost, "/v1/nodes/test", "test-probe-cleanup", map[string]any{"concurrency": 1, "metric": "download"})
			if err == nil {
				_ = stream.Close()
			}
		}()
		dir := strings.TrimSpace(string(waitForProbeFile(t, filepath.Join(probeFixture, "dir"))))
		if dir == "" {
			t.Fatal("probe did not write its working directory")
		}
		return dir
	}
	releaseProbe := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(probeFixture, "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	probeDir := runProbe(requestCtx)
	cancelRequest()
	waitForProbeFile(t, filepath.Join(probeFixture, "terminated"))
	releaseProbe()
	waitForProbeExit(t, probeDir)
	for _, file := range []string{"dir", "terminated", "release"} {
		if err := os.Remove(filepath.Join(probeFixture, file)); err != nil {
			t.Fatal(err)
		}
	}

	probeDir = runProbe(context.Background())
	cancel()
	waitForProbeFile(t, filepath.Join(probeFixture, "terminated"))
	select {
	case err := <-done:
		t.Fatalf("daemon stopped before the probe could finish cleaning up: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	releaseProbe()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after releasing the probe")
	}
	if _, err := os.Stat(probeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe directory still exists after daemon stopped: %v", err)
	}
}

func waitForProbeFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		value, err := os.ReadFile(path)
		if err == nil && len(value) > 0 {
			return value
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
	return nil
}

func waitForProbeExit(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("probe directory was not removed: %s", dir)
}

func availableTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
