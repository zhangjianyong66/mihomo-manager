package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/daemon"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
)

func TestConvertGroupPreservesAdditiveNodeStatesByID(t *testing.T) {
	testedAt := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	group := convertGroup(daemon.GroupInfo{
		ID: "GLOBAL", Nodes: []string{"node-a", "node-b"},
		NodeStates: []daemon.NodeStateInfo{
			{NodeID: "node-b", Testable: true, Latest: &daemon.NodeTestResultInfo{Status: "failed", TestedAt: testedAt}},
			{NodeID: "node-a", Testable: true, Latest: &daemon.NodeTestResultInfo{Status: "success", DelayMS: 20, TestedAt: testedAt}},
		},
	})
	if len(group.NodeStates) != 2 || group.NodeStates[0].NodeID != "node-b" || group.NodeStates[1].Latest.Delay != 20*time.Millisecond {
		t.Fatalf("node states were not preserved by id: %+v", group)
	}
}

func TestDaemonCapabilitiesNodeTestSelectsSingleRouteAndDecodesStatus(t *testing.T) {
	testedAt := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	var requestedPath string
	var requestedBody map[string]any
	streamBody := nodeTestIPCStream(t,
		map[string]any{"done": 1, "total": 1, "name": "node-a", "status": "failed", "delayMs": -1, "testedAt": testedAt,
			"downloadStatus": "success", "downloadMBps": 1.75, "downloadTestedAt": testedAt},
		map[string]any{"done": 1, "total": 1},
	)
	httpClient := &http.Client{Transport: modeRoundTripper(func(request *http.Request) (*http.Response, error) {
		requestedPath = request.URL.Path
		if err := json.NewDecoder(request.Body).Decode(&requestedBody); err != nil {
			return nil, err
		}
		response := connectionIPCResponse(http.StatusOK, streamBody)
		response.Header.Set("Content-Type", "application/x-ndjson")
		return response, nil
	})}
	service := &DaemonCapabilities{client: &ipc.Client{HTTPClient: httpClient, MinVersion: 1, MaxVersion: 1}}
	events := service.TestNodes(context.Background(), NodeTestRequest{ProfileID: "legacy", GroupID: "GLOBAL", NodeID: "node-a", URL: "https://example.org/test", Metric: "both"})
	first := <-events
	terminal := <-events
	if requestedPath != "/v1/nodes/test-single" || requestedBody["nodeId"] != "node-a" || first.Result == nil || first.Result.Status != NodeTestStatusFailed || !first.Result.TestedAt.Equal(testedAt) || !terminal.Finished {
		t.Fatalf("unexpected single route/decode: path=%q body=%v first=%+v terminal=%+v", requestedPath, requestedBody, first, terminal)
	}
	if requestedBody["url"] != "https://example.org/test" || requestedBody["metric"] != "both" || first.Result.DownloadStatus != NodeTestStatusSuccess || first.Result.DownloadMBps != 1.75 || !first.Result.DownloadTestedAt.Equal(testedAt) {
		t.Fatalf("URL override, explicit metric or independent download result lost: body=%v result=%+v", requestedBody, first.Result)
	}
}

func TestDaemonCapabilitiesNodeTestKeepsBatchRouteAndOldEventCompatibility(t *testing.T) {
	var requestedPath string
	var requestedBody map[string]any
	streamBody := nodeTestIPCStream(t,
		map[string]any{"done": 1, "total": 1, "name": "node-a", "delayMs": 30},
		map[string]any{"done": 1, "total": 1},
	)
	httpClient := &http.Client{Transport: modeRoundTripper(func(request *http.Request) (*http.Response, error) {
		requestedPath = request.URL.Path
		if err := json.NewDecoder(request.Body).Decode(&requestedBody); err != nil {
			return nil, err
		}
		response := connectionIPCResponse(http.StatusOK, streamBody)
		response.Header.Set("Content-Type", "application/x-ndjson")
		return response, nil
	})}
	service := &DaemonCapabilities{client: &ipc.Client{HTTPClient: httpClient, MinVersion: 1, MaxVersion: 1}}
	first := <-service.TestNodes(context.Background(), NodeTestRequest{GroupID: domain.GroupID("GLOBAL"), Concurrency: 5})
	if requestedBody["metric"] != "delay" {
		t.Fatalf("batch request must send the delay default explicitly: body=%v", requestedBody)
	}
	if requestedPath != "/v1/nodes/test" || first.Result == nil || first.Result.Status != NodeTestStatusSuccess || first.Result.Delay != 30*time.Millisecond {
		t.Fatalf("old batch event was not decoded: path=%q event=%+v", requestedPath, first)
	}
}

func TestDaemonCapabilitiesNodeTestDoesNotRetryWhenDaemonRejectsMetric(t *testing.T) {
	var requests int
	var requestedPath string
	var requestedBody map[string]any
	httpClient := &http.Client{Transport: modeRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests++
		requestedPath = request.URL.Path
		if err := json.NewDecoder(request.Body).Decode(&requestedBody); err != nil {
			return nil, err
		}
		return connectionIPCResponse(http.StatusBadRequest, `{"apiVersion":"mm/v1","kind":"Error","error":{"code":"INVALID_REQUEST","message":"JSON 请求体无效"}}`), nil
	})}
	service := &DaemonCapabilities{client: &ipc.Client{HTTPClient: httpClient, MinVersion: 1, MaxVersion: 1}}
	events := service.TestNodes(context.Background(), NodeTestRequest{NodeID: "node-a"})
	event := <-events
	_, hasMore := <-events
	var appErr *Error
	if requests != 1 || requestedPath != "/v1/nodes/test-single" || requestedBody["metric"] != "delay" || hasMore || !event.Finished || !errors.As(event.Err, &appErr) || appErr.Classification() != ErrorCategoryInvalidArgument {
		t.Fatalf("expected one explicit delay request and a terminal error: requests=%d path=%s body=%v event=%+v", requests, requestedPath, requestedBody, event)
	}
}

func nodeTestIPCStream(t *testing.T, event, terminal map[string]any) string {
	t.Helper()
	var buffer bytes.Buffer
	writer := ipc.NewStreamWriter(&buffer)
	eventData, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	terminalData, err := json.Marshal(terminal)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Write(context.Background(), ipc.StreamEvent{Kind: "event", Data: eventData}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Write(context.Background(), ipc.StreamEvent{Kind: "done", Data: terminalData}); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}
