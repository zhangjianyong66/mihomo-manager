package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
)

func TestTrafficSamplerUsesIndependentComparableCounters(t *testing.T) {
	var s trafficSampler
	now := time.Unix(100, 0)
	sample := func(ms int, process uint64, down, up int64, connections ...mihomo.RuntimeConnection) *ConnectionTraffic {
		return s.sample(mihomo.RuntimeConnectionSnapshot{DownloadTotal: &down, UploadTotal: &up, Connections: connections}, now.Add(time.Duration(ms)*time.Millisecond), process)
	}
	c := mihomo.RuntimeConnection{ID: "a", Download: 1000, Upload: 200}
	if first := sample(0, 1, 9000, 500, c); first.Total != (TrafficRate{}) || len(first.Connections) != 0 {
		t.Fatalf("unexpected first sample: %+v", first)
	}
	c.Download += 150
	r := sample(1500, 1, 12000, 800, c, mihomo.RuntimeConnection{ID: "b", Download: 400})
	assertTrafficRate(t, r.Total, 2000, 200)
	assertTrafficRate(t, r.Connections["a"], 100, 0)
	if r.Connections["b"] != (TrafficRate{}) {
		t.Fatal("new connection has no baseline")
	}
	c.Download, c.UploadUnavailable = 1, true
	r = sample(2500, 1, 1, 800, c)
	if r.Total.Download != nil || r.Total.Upload == nil || *r.Total.Upload != 0 || r.Connections["a"] != (TrafficRate{}) {
		t.Fatalf("rollback or unavailable counters: %+v", r)
	}
	if _, ok := r.Connections["b"]; ok {
		t.Fatal("closed connection retained")
	}
	c.Download, c.UploadUnavailable = 10, false
	r = sample(3500, 1, 10, 800, c)
	if rate := r.Connections["a"]; rate.Download == nil || *rate.Download != 9 || rate.Upload != nil {
		t.Fatalf("invalid baseline after reset: %+v", rate)
	}
	c.Start = now
	r = sample(4500, 1, 10, 800, c)
	if r.Connections["a"] != (TrafficRate{}) {
		t.Fatal("reused id retained baseline")
	}
	for _, tc := range []struct {
		ms      int
		process uint64
	}{{4500, 1}, {4400, 1}, {5500, 2}} {
		r = sample(tc.ms, tc.process, 10000, 1000, c)
		if r.Total != (TrafficRate{}) || len(r.Connections) != 0 {
			t.Fatalf("invalid interval or new process retained baseline: %+v", r)
		}
	}
	r = sample(6500, 2, 11000, 1000)
	assertTrafficRate(t, r.Total, 1000, 0)
	if len(r.Connections) != 0 {
		t.Fatal("expected empty active list")
	}
	r = s.sample(mihomo.RuntimeConnectionSnapshot{}, now.Add(7500*time.Millisecond), 2)
	if r.Total != (TrafficRate{}) || sample(8500, 2, 12000, 1500).Total != (TrafficRate{}) {
		t.Fatal("missing totals must break the baseline")
	}
}

func assertTrafficRate(t *testing.T, got TrafficRate, down, up float64) {
	t.Helper()
	if got.Download == nil || got.Upload == nil || *got.Download != down || *got.Upload != up {
		encoded, _ := json.Marshal(got)
		t.Fatalf("rate %s, want download=%g upload=%g", encoded, down, up)
	}
}

func TestConnectionTrafficOptInStream(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("traffic=%t", enabled), func(t *testing.T) {
			payloads := []string{
				`{"downloadTotal":100,"uploadTotal":30,"connections":[{"id":"a","download":30,"upload":10}]}`,
				`{"downloadTotal":300,"uploadTotal":70,"connections":[{"id":"a","download":130,"upload":10}]}`,
				`{"downloadTotal":300,"uploadTotal":70,"connections":[{"id":"a","download":130,"upload":10}]}`,
				`{"downloadTotal":380,"uploadTotal":90,"connections":null}`,
			}
			var calls atomic.Int32
			service, handler := closeConnectionsTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.RequestURI() != "/connections" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				i := int(calls.Add(1)) - 1
				if i >= len(payloads) {
					w.WriteHeader(502)
					return
				}
				fmt.Fprint(w, payloads[i])
			})
			service.connectionPollInterval = time.Millisecond
			service.core.supervisor.processSeq = 1
			service.clock = func() time.Time { return time.Unix(int64(calls.Load()), 0) }
			path := "/v1/connections/follow"
			want := []string{"open", "update", "closed"}
			if enabled {
				path += "?includeTraffic=true"
				want = []string{"open", "traffic", "update", "traffic", "traffic", "closed", "traffic"}
			}
			recorder := httptest.NewRecorder()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
			if calls.Load() != 5 {
				t.Fatalf("controller calls=%d, response %s", calls.Load(), recorder.Body)
			}
			decoder := ipc.NewStreamDecoder(recorder.Body)
			for i, action := range want {
				event, err := decoder.Next(ctx)
				var data ConnectionEvent
				if err != nil || event.Seq != uint64(i+1) || event.Kind != "event" || json.Unmarshal(event.Data, &data) != nil || data.Action != action {
					t.Fatalf("event %d: %+v %v, want %s", i, event, err, action)
				}
				if action != "traffic" {
					if data.Connection == nil || data.Traffic != nil {
						t.Fatalf("invalid connection event %s", event.Data)
					}
					continue
				}
				if data.Traffic == nil || data.Connection != nil {
					t.Fatalf("invalid traffic event %s", event.Data)
				}
				switch i {
				case 1:
					if data.Traffic.Total != (TrafficRate{}) {
						t.Fatal("first sample must be unknown")
					}
				case 3:
					assertTrafficRate(t, data.Traffic.Total, 200, 40)
					assertTrafficRate(t, data.Traffic.Connections["a"], 100, 0)
				case 4:
					assertTrafficRate(t, data.Traffic.Total, 0, 0)
					assertTrafficRate(t, data.Traffic.Connections["a"], 0, 0)
				case 6:
					assertTrafficRate(t, data.Traffic.Total, 80, 20)
					if len(data.Traffic.Connections) != 0 {
						t.Fatal("retained closed connection")
					}
				}
			}
			if end, err := decoder.Next(ctx); err != nil || end.Kind != "error" || end.Seq != uint64(len(want)+1) {
				t.Fatalf("terminal: %+v err=%v", end, err)
			}
		})
	}
}

func TestConnectionTrafficAtConnectionLimit(t *testing.T) {
	var s trafficSampler
	now := time.Now()
	snapshot := mihomo.RuntimeConnectionSnapshot{Connections: make([]mihomo.RuntimeConnection, mihomo.MaxRuntimeConnections)}
	for i := range snapshot.Connections {
		snapshot.Connections[i].ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	s.sample(snapshot, now, 1)
	for i := range snapshot.Connections {
		snapshot.Connections[i].Download = 123456
		snapshot.Connections[i].Upload = 789012
	}
	rates := s.sample(snapshot, now.Add(999*time.Millisecond), 1)
	if len(rates.Connections) != mihomo.MaxRuntimeConnections {
		t.Fatalf("rates=%d", len(rates.Connections))
	}
	stream := make(chan ConnectionEvent, 1)
	stream <- ConnectionEvent{Action: "traffic", Traffic: rates, Time: now}
	close(stream)
	recorder := httptest.NewRecorder()
	writeConnectionStream(recorder, httptest.NewRequest("GET", "/v1/connections/follow?includeTraffic=true", nil), stream)
	decoder := ipc.NewStreamDecoder(recorder.Body)
	for _, kind := range []string{"event", "done"} {
		if event, err := decoder.Next(context.Background()); err != nil || event.Kind != kind {
			t.Fatalf("4096 connection sample: kind=%s err=%v", event.Kind, err)
		}
	}
}
