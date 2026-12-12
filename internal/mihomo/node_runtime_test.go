package mihomo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
)

func TestGroupDetailParsesLatestHistoryAndTestableNodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"proxies": {
				"GLOBAL": {"type":"Selector","now":"node-a","all":["node-a","node-b","nested","DIRECT"]},
				"node-a": {"type":"VLESS","history":[{"time":"2026-07-22T11:00:00Z","delay":80},{"time":"2026-07-22T12:00:00Z","delay":120}]},
				"node-b": {"type":"Trojan","history":[{"time":"2026-07-22T12:01:00Z","delay":0}]},
				"nested": {"type":"Selector","all":["node-a"]},
				"DIRECT": {"type":"Direct","history":null}
			}
		}`))
	}))
	defer server.Close()

	client := New(config.Paths{APIAddr: server.URL})
	group, err := client.GroupDetail("GLOBAL")
	if err != nil {
		t.Fatal(err)
	}
	if group.Now != "node-a" || len(group.NodeStates) != 4 {
		t.Fatalf("unexpected group: %+v", group)
	}
	states := map[string]ProxyNodeState{}
	for _, state := range group.NodeStates {
		states[state.Name] = state
	}
	if !states["node-a"].Testable || states["node-a"].Latest == nil || states["node-a"].Latest.Delay != 120 || states["node-a"].Latest.Status != NodeTestStatusSuccess {
		t.Fatalf("unexpected successful history: %+v", states["node-a"])
	}
	if states["node-b"].Latest == nil || states["node-b"].Latest.Status != NodeTestStatusFailed {
		t.Fatalf("unexpected failed history: %+v", states["node-b"])
	}
	if states["nested"].Testable || states["DIRECT"].Testable || states["DIRECT"].Latest != nil {
		t.Fatalf("non-leaf nodes became testable: %+v", states)
	}
}

func TestSingleNodeTestValidatesMembershipAndMakesOneDelayRequest(t *testing.T) {
	var delayCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxies":
			_, _ = w.Write([]byte(`{"proxies":{"GLOBAL":{"type":"Selector","all":["node-a"]},"node-a":{"type":"VLESS"},"node-b":{"type":"VLESS"}}}`))
		case "/proxies/node-a/delay":
			delayCalls.Add(1)
			_, _ = w.Write([]byte(`{"delay":25}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(config.Paths{APIAddr: server.URL})

	events := collectNodeTestEvents(client.TestNodeStreamWithStop("GLOBAL", "node-a", nil))
	if len(events) != 2 || events[0].Result == nil || events[0].Result.Status != NodeTestStatusSuccess || events[0].Total != 1 || !events[1].Finished || delayCalls.Load() != 1 {
		t.Fatalf("unexpected single-node stream: events=%+v calls=%d", events, delayCalls.Load())
	}

	events = collectNodeTestEvents(client.TestNodeStreamWithStop("GLOBAL", "node-b", nil))
	if len(events) != 1 || !events[0].Finished || !strings.Contains(events[0].Err.Error(), ErrNodeNotInGroup.Error()) || delayCalls.Load() != 1 {
		t.Fatalf("membership validation was not enforced: events=%+v calls=%d", events, delayCalls.Load())
	}
}

func TestGroupNodeTestLimitZeroDoesNotTruncateAt120(t *testing.T) {
	const nodeCount = 125
	proxies := map[string]any{}
	members := make([]string, 0, nodeCount)
	for index := 0; index < nodeCount; index++ {
		name := fmt.Sprintf("node-%03d", index)
		members = append(members, name)
		proxies[name] = map[string]any{"type": "VLESS"}
	}
	proxies["GLOBAL"] = map[string]any{"type": "Selector", "all": members}
	payload, err := json.Marshal(map[string]any{"proxies": proxies})
	if err != nil {
		t.Fatal(err)
	}
	var delayCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/proxies" {
			_, _ = w.Write(payload)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/delay") {
			delayCalls.Add(1)
			_, _ = w.Write([]byte(`{"delay":10}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client := New(config.Paths{APIAddr: server.URL})

	events := collectNodeTestEvents(client.TestGroupNodesStreamWithStop("GLOBAL", 5, 0, nil))
	if len(events) != nodeCount+1 || !events[len(events)-1].Finished || events[len(events)-1].Done != nodeCount || events[len(events)-1].Total != nodeCount || delayCalls.Load() != nodeCount {
		t.Fatalf("batch was truncated: events=%d terminal=%+v calls=%d", len(events), events[len(events)-1], delayCalls.Load())
	}
}

func TestNodeTestCancellationCancelsDelayRequest(t *testing.T) {
	requestStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxies":
			_, _ = w.Write([]byte(`{"proxies":{"GLOBAL":{"type":"Selector","all":["node-a"]},"node-a":{"type":"VLESS"}}}`))
		case "/proxies/node-a/delay":
			close(requestStarted)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(config.Paths{APIAddr: server.URL})
	stop := make(chan struct{})
	stream := client.TestNodeStreamWithStop("GLOBAL", "node-a", stop)
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("delay request did not start")
	}
	close(stop)
	select {
	case _, ok := <-stream:
		if ok {
			t.Fatal("cancelled stream emitted a result")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled stream did not close")
	}
}

func TestBatchNodeTestsRunBothMetricsIndependently(t *testing.T) {
	const target = "https://example.com/health?a=one%20two&b=2"
	delayStarted := make(chan string, 2)
	downloadStarted := make(chan string, 2)
	releaseDelay, releaseDownload := make(chan struct{}), make(chan struct{})
	probeClosed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxies":
			_, _ = w.Write([]byte(`{"proxies":{"GLOBAL":{"type":"Selector","all":["node-a","node-b"]},"node-a":{"type":"VLESS"},"node-b":{"type":"Trojan"}}}`))
		case "/proxies/node-a/delay", "/proxies/node-b/delay":
			if r.URL.Query().Get("url") != target || r.URL.Query().Get("timeout") != "3000" {
				t.Errorf("unexpected delay query: %v", r.URL.Query())
			}
			delayStarted <- r.URL.Path
			select {
			case <-releaseDelay:
			case <-r.Context().Done():
				return
			}
			if r.URL.Path == "/proxies/node-a/delay" {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			_, _ = w.Write([]byte(`{"delay":27}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(config.Paths{APIAddr: server.URL})
	var probeOpens atomic.Int32
	client.openDownloadProbe = func(context.Context) (nodeDownloadProbe, error) {
		probeOpens.Add(1)
		return nodeDownloadProbeStub{
			measure: func(ctx context.Context, node string, size int64) (float64, error) {
				if size != 1_000_000 {
					t.Errorf("unexpected batch download size: %d", size)
				}
				downloadStarted <- node
				if node == "node-b" {
					select {
					case <-releaseDownload:
					default:
						t.Error("second download started before the first finished")
					}
					return 0, errors.New("download failed")
				}
				select {
				case <-releaseDownload:
					return 2.5, nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			},
			close: func() { close(probeClosed) },
		}, nil
	}
	stop := make(chan struct{})
	defer close(stop)
	stream := client.TestGroupNodesStreamWithStop("GLOBAL", 2, 0, stop, NodeTestOptions{URL: target, Metric: NodeTestMetricBoth})
	for range 2 {
		select {
		case <-delayStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("delay requests did not run concurrently")
		}
	}
	select {
	case node := <-downloadStarted:
		if node != "node-a" {
			t.Fatalf("unexpected first download: %s", node)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download did not run alongside delay requests")
	}
	close(releaseDelay)
	close(releaseDownload)

	events := collectNodeTestEvents(stream)
	if len(events) != 3 || !events[2].Finished || events[2].Done != 2 || events[2].Total != 2 || probeOpens.Load() != 1 {
		t.Fatalf("unexpected batch: events=%+v probe opens=%d", events, probeOpens.Load())
	}
	byNode := make(map[string]NodeDelay)
	for _, event := range events[:2] {
		if event.Result == nil || event.Result.TestedAt.IsZero() || event.Result.DownloadTestedAt.IsZero() {
			t.Fatalf("missing result or timestamps: %+v", event)
		}
		byNode[event.Result.Name] = *event.Result
	}
	if result := byNode["node-a"]; result.Status != NodeTestStatusFailed || result.DownloadStatus != NodeTestStatusSuccess || result.DownloadMBps != 2.5 {
		t.Fatalf("delay failure changed download outcome: %+v", result)
	}
	if result := byNode["node-b"]; result.Status != NodeTestStatusSuccess || result.Delay != 27 || result.DownloadStatus != NodeTestStatusFailed || result.DownloadMBps != 0 {
		t.Fatalf("download failure changed delay outcome: %+v", result)
	}
	select {
	case <-probeClosed:
	default:
		t.Fatal("download probe remained open after the batch")
	}
}

func TestSingleDownloadCancellationClosesDownloadProbe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies" {
			t.Errorf("unexpected controller request: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"proxies":{"node-a":{"type":"VLESS"}}}`))
	}))
	defer server.Close()
	client := New(config.Paths{APIAddr: server.URL})
	started, closed := make(chan struct{}), make(chan struct{})
	client.openDownloadProbe = func(context.Context) (nodeDownloadProbe, error) {
		return nodeDownloadProbeStub{
			measure: func(ctx context.Context, node string, size int64) (float64, error) {
				if node != "node-a" || size != 10_000_000 {
					t.Errorf("unexpected single download: node=%s size=%d", node, size)
				}
				close(started)
				<-ctx.Done()
				return 0, ctx.Err()
			},
			close: func() { close(closed) },
		}, nil
	}
	stop := make(chan struct{})
	stream := client.TestNodeStreamWithStop("", "node-a", stop, NodeTestOptions{Metric: NodeTestMetricDownload})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(stop)
		t.Fatal("download did not start")
	}
	close(stop)
	select {
	case event, ok := <-stream:
		if ok {
			t.Fatalf("cancelled stream emitted an event: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled stream did not close")
	}
	select {
	case <-closed:
	default:
		t.Fatal("download probe remained open after cancellation")
	}
}

type nodeDownloadProbeStub struct {
	measure func(context.Context, string, int64) (float64, error)
	close   func()
}

func (p nodeDownloadProbeStub) Measure(ctx context.Context, node string, size int64) (float64, error) {
	return p.measure(ctx, node, size)
}

func (p nodeDownloadProbeStub) Close() { p.close() }

func collectNodeTestEvents(stream <-chan NodeTestEvent) []NodeTestEvent {
	result := make([]NodeTestEvent, 0)
	for event := range stream {
		result = append(result, event)
	}
	return result
}
