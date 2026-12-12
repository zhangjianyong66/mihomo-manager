package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
	"github.com/zhangjianyong66/mihomo-manager/internal/core"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
	"github.com/zhangjianyong66/mihomo-manager/internal/legacy"
	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
	"github.com/zhangjianyong66/mihomo-manager/internal/platform"
	"github.com/zhangjianyong66/mihomo-manager/internal/store"
)

func TestCloseAllConnectionsRoute(t *testing.T) {
	var deletes atomic.Int32
	var fail atomic.Bool
	service, handler := closeConnectionsTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.RequestURI() != "/connections" {
			t.Errorf("unexpected controller request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		deletes.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	for _, test := range []struct {
		name, method, requestID, body, code string
		status                              int
	}{
		{"method", http.MethodGet, "", "", "INVALID_REQUEST", http.StatusBadRequest},
		{"missing request id", http.MethodPost, "", "{}", "REQUEST_ID_REQUIRED", http.StatusBadRequest},
		{"invalid body", http.MethodPost, "invalid", `{"typo":true}`, "INVALID_REQUEST", http.StatusBadRequest},
		{"unknown profile", http.MethodPost, "unknown", `{"profileId":"missing"}`, "NOT_FOUND", http.StatusNotFound},
		{"inactive profile", http.MethodPost, "inactive", `{"profileId":"legacy-inactive"}`, "PROFILE_MODE_UNSUPPORTED", http.StatusConflict},
		{"managed profile", http.MethodPost, "managed", `{"profileId":"managed"}`, "PROFILE_MODE_UNSUPPORTED", http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := performCloseConnectionsRequest(handler, test.method, test.requestID, test.body)
			assertCloseConnectionsError(t, response, test.status, test.code)
			if got := deletes.Load(); got != 0 {
				t.Fatalf("controller DELETE calls = %d, want 0", got)
			}
		})
	}

	for _, state := range []domain.CoreState{
		domain.CoreStateStopped, domain.CoreStateStarting, domain.CoreStateStopping, domain.CoreStateDegraded, domain.CoreStateFailed,
	} {
		t.Run(string(state), func(t *testing.T) {
			service.core.supervisor.setStatus(CoreStatus{State: state, ProfileID: "legacy-active"})
			response := performCloseConnectionsRequest(handler, http.MethodPost, string(state), "{}")
			assertCloseConnectionsError(t, response, http.StatusConflict, "CORE_NOT_RUNNING")
			if got := deletes.Load(); got != 0 {
				t.Fatalf("controller DELETE calls = %d, want 0", got)
			}
		})
	}

	service.core.supervisor.setStatus(CoreStatus{State: domain.CoreStateRunning, ProfileID: "legacy-inactive"})
	mismatch := performCloseConnectionsRequest(handler, http.MethodPost, "profile-mismatch", "{}")
	assertCloseConnectionsError(t, mismatch, http.StatusConflict, "CONFLICT")
	if got := deletes.Load(); got != 0 {
		t.Fatalf("controller DELETE calls for a mismatched running profile = %d, want 0", got)
	}

	service.core.supervisor.setStatus(CoreStatus{State: domain.CoreStateRunning, ProfileID: "legacy-active"})
	release, err := service.coordinator.TryAcquire(context.Background(), "occupied", "core.stop")
	if err != nil {
		t.Fatal(err)
	}
	busy := performCloseConnectionsRequest(handler, http.MethodPost, "busy", "{}")
	release()
	assertCloseConnectionsError(t, busy, http.StatusConflict, "CONFLICT")
	if got := deletes.Load(); got != 0 {
		t.Fatalf("controller DELETE calls during another operation = %d, want 0", got)
	}

	first := performCloseConnectionsRequest(handler, http.MethodPost, "close-1", "{}")
	replay := performCloseConnectionsRequest(handler, http.MethodPost, "close-1", "{}")
	if first.Code != http.StatusOK || first.Body.String() != replay.Body.String() || replay.Code != http.StatusOK {
		t.Fatalf("first response = %d %s, replay = %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	var envelope struct {
		Kind string          `json:"kind"`
		Data map[string]bool `json:"data"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &envelope); err != nil || envelope.Kind != "ConnectionsClosed" || len(envelope.Data) != 1 || !envelope.Data["closed"] {
		t.Fatalf("unexpected close success envelope: %s (%v)", first.Body, err)
	}
	conflict := performCloseConnectionsRequest(handler, http.MethodPost, "close-1", `{"profileId":"legacy-active"}`)
	assertCloseConnectionsError(t, conflict, http.StatusConflict, "REQUEST_ID_CONFLICT")
	if got := deletes.Load(); got != 1 {
		t.Fatalf("controller DELETE calls after replay = %d, want 1", got)
	}

	fail.Store(true)
	failed := performCloseConnectionsRequest(handler, http.MethodPost, "close-2", `{"profileId":"legacy-active"}`)
	assertCloseConnectionsError(t, failed, http.StatusBadGateway, "CONNECTION_CLOSE_FAILED")
	if got := deletes.Load(); got != 2 {
		t.Fatalf("controller DELETE calls after failed operation = %d, want 2", got)
	}
	if status := service.core.Status(); status.State != domain.CoreStateRunning || status.ProfileID != "legacy-active" {
		t.Fatalf("core changed after failed operation: %+v", status)
	}
	fail.Store(false)
	next := performCloseConnectionsRequest(handler, http.MethodPost, "close-3", "")
	if next.Code != http.StatusOK || deletes.Load() != 3 {
		t.Fatalf("next request = %d %s, DELETE calls = %d", next.Code, next.Body, deletes.Load())
	}
}

func TestCloseAllConnectionsConcurrentReplay(t *testing.T) {
	var deletes atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	_, handler := closeConnectionsTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			close(started)
		}
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	var once sync.Once
	releaseController := func() { once.Do(func() { close(release) }) }
	defer releaseController()

	firstResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstResult <- performCloseConnectionsRequest(handler, http.MethodPost, "concurrent", "{}")
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("controller did not receive the first request")
	}

	replayContext := &doneObservedContext{Context: context.Background(), observed: make(chan struct{})}
	replayRequest := httptest.NewRequest(http.MethodPost, closeAllConnectionsPath, strings.NewReader("{}")).WithContext(replayContext)
	replayRequest.Header.Set(ipc.RequestIDHeader, "concurrent")
	replayResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, replayRequest)
		replayResult <- recorder
	}()
	select {
	case <-replayContext.observed:
	case <-time.After(time.Second):
		t.Fatal("concurrent replay did not reach the request wait")
	}
	conflict := performCloseConnectionsRequest(handler, http.MethodPost, "concurrent", `{"profileId":"legacy-active"}`)
	assertCloseConnectionsError(t, conflict, http.StatusConflict, "REQUEST_ID_CONFLICT")
	releaseController()

	first, replay := <-firstResult, <-replayResult
	if first.Code != http.StatusOK || first.Body.String() != replay.Body.String() || replay.Code != http.StatusOK {
		t.Fatalf("first response = %d %s, concurrent replay = %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	if got := deletes.Load(); got != 1 {
		t.Fatalf("controller DELETE calls = %d, want 1", got)
	}
}

type doneObservedContext struct {
	context.Context
	once     sync.Once
	observed chan struct{}
}

func (c *doneObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func closeConnectionsTestHandler(t *testing.T, controller http.HandlerFunc) (*CapabilityService, http.Handler) {
	t.Helper()
	upstream := httptest.NewServer(controller)
	t.Cleanup(upstream.Close)
	manager := NewCoreManager(CoreManagerOptions{Adapter: mihomo.NewAdapter(mihomo.AdapterOptions{HTTPClient: upstream.Client()})})
	manager.supervisor.spec = core.RuntimeSpec{ProfileID: "legacy-active", ControllerEndpoint: strings.TrimPrefix(upstream.URL, "http://")}
	manager.supervisor.process = &managerFakeProcess{}
	manager.supervisor.setStatus(CoreStatus{State: domain.CoreStateRunning, ProfileID: "legacy-active"})
	service := NewCapabilityService(closeConnectionsTestStore{}, manager, &legacy.Compatibility{}, config.Paths{})
	mux := http.NewServeMux()
	registerCapabilityRoutes(mux, service, context.Background())
	cache := NewRequestCache(time.Minute, 64)
	cache.coalescedPath = closeAllConnectionsPath
	return service, cache.Middleware(mux)
}

type closeConnectionsTestStore struct{ CapabilityStore }

func (closeConnectionsTestStore) ActiveProfileID(context.Context) (domain.ProfileID, bool, error) {
	return "legacy-active", true, nil
}

func (closeConnectionsTestStore) GetProfile(_ context.Context, id domain.ProfileID) (domain.Profile, error) {
	switch id {
	case "legacy-active", "legacy-inactive":
		return domain.Profile{ID: id, Mode: domain.ProfileModeLegacy, Active: id == "legacy-active"}, nil
	case "managed":
		return domain.Profile{ID: id, Mode: domain.ProfileModeManaged}, nil
	default:
		return domain.Profile{}, store.ErrNotFound
	}
}

func (closeConnectionsTestStore) ListLegacyMigrations(context.Context) ([]domain.LegacyMigration, error) {
	return []domain.LegacyMigration{
		{ID: "active-backup", ProfileID: "legacy-active", State: domain.LegacyMigrationStateSucceeded},
		{ID: "inactive-backup", ProfileID: "legacy-inactive", State: domain.LegacyMigrationStateSucceeded},
	}, nil
}

func performCloseConnectionsRequest(handler http.Handler, method, requestID, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, closeAllConnectionsPath, strings.NewReader(body))
	request.Header.Set(ipc.RequestIDHeader, requestID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func assertCloseConnectionsError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var value struct {
		Error *ipc.ErrorBody `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil || response.Code != status || value.Error == nil || value.Error.Code != code {
		t.Fatalf("response = %d %s (%v), want %d %s", response.Code, response.Body, err, status, code)
	}
}

func TestProduceConnectionEventsEmitsOpenUpdateClosedAndError(t *testing.T) {
	snapshots := [][]mihomo.RuntimeConnection{
		{{ID: "a", Host: "one.example", DestinationIP: "203.0.113.7", Upload: 1, Chains: []string{"node-a", "GLOBAL"}}},
		{{ID: "a", Host: "one.example", DestinationIP: "203.0.113.7", Upload: 2, Chains: []string{"node-a", "GLOBAL"}}, {ID: "b", Host: "dns.example", DestinationIP: "2001:db8::1", Chains: []string{"DIRECT"}}},
		{{ID: "b", Host: "dns.example", DestinationIP: "2001:db8::1", Chains: []string{"DIRECT"}}},
	}
	var call atomic.Int32
	upstreamErr := errors.New("upstream unavailable")
	output := make(chan ConnectionEvent, 16)
	go produceConnectionEvents(context.Background(), output, time.Millisecond, func() time.Time {
		return time.Date(2026, 7, 22, 10, 0, 0, 0, time.UTC)
	}, func(context.Context) (mihomo.RuntimeConnectionSnapshot, error) {
		index := int(call.Add(1)) - 1
		if index >= len(snapshots) {
			return mihomo.RuntimeConnectionSnapshot{}, upstreamErr
		}
		return mihomo.RuntimeConnectionSnapshot{Connections: snapshots[index]}, nil
	}, nil)

	var events []ConnectionEvent
	for event := range output {
		events = append(events, event)
	}
	if len(events) != 5 {
		t.Fatalf("events=%+v", events)
	}
	wantActions := []string{"open", "update", "open", "closed"}
	wantIDs := []string{"a", "a", "b", "a"}
	for index := range wantActions {
		if events[index].Action != wantActions[index] || events[index].Connection.ID != wantIDs[index] {
			t.Fatalf("event[%d]=%+v", index, events[index])
		}
	}
	if events[0].Connection.Host != "one.example" || events[0].Connection.DestinationIP != "203.0.113.7" ||
		events[2].Connection.Host != "dns.example" || events[2].Connection.DestinationIP != "2001:db8::1" {
		t.Fatalf("connection targets were not preserved: events=%+v", events[:3])
	}
	if !errors.Is(events[4].Err, upstreamErr) || !events[4].Finished {
		t.Fatalf("terminal=%+v", events[4])
	}
}

func TestWriteConnectionStreamProducesMonotonicTerminalNDJSON(t *testing.T) {
	stream := make(chan ConnectionEvent, 3)
	stream <- ConnectionEvent{Action: "open", Connection: &ConnectionInfo{ID: "a", Host: "example.com", DestinationIP: "2001:db8::1", Chains: []string{}, Warnings: []string{}}, Time: time.Now()}
	stream <- ConnectionEvent{Action: "closed", Connection: &ConnectionInfo{ID: "a", Chains: []string{}, Warnings: []string{}}, Time: time.Now()}
	close(stream)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/v1/connections/follow", nil)
	writeConnectionStream(recorder, request, stream)
	decoder := ipc.NewStreamDecoder(recorder.Body)
	for seq, kind := range []string{"event", "event", "done"} {
		event, err := decoder.Next(context.Background())
		if err != nil || event.Seq != uint64(seq+1) || event.Kind != kind {
			t.Fatalf("event[%d]=%+v err=%v", seq, event, err)
		}
		if seq == 0 {
			var data struct {
				Connection ConnectionInfo `json:"connection"`
			}
			if err := json.Unmarshal(event.Data, &data); err != nil ||
				data.Connection.Host != "example.com" || data.Connection.DestinationIP != "2001:db8::1" {
				t.Fatalf("connection target fields were not serialized: %+v err=%v", data, err)
			}
		}
	}
}

type fakeProxyInspector struct{ sources []platform.ProxySource }

func (f fakeProxyInspector) Inspect(context.Context) []platform.ProxySource {
	return append([]platform.ProxySource(nil), f.sources...)
}

func TestCapabilityServiceEnrichProxyStatusAddsMismatchWarning(t *testing.T) {
	service := &CapabilityService{proxyInspector: fakeProxyInspector{sources: []platform.ProxySource{{
		Source: "gnome.http", ExpectedProtocol: "http", Endpoint: &platform.ProxyEndpoint{Scheme: "http", Host: "127.0.0.1", Port: 10808},
	}}}}
	status := ModeStatus{Listeners: []platform.ProxyListener{{Protocol: "mixed", Host: "127.0.0.1", Port: 7890}}, Warnings: []string{}}
	service.enrichProxyStatus(context.Background(), &status)
	if len(status.SystemProxy) != 1 || status.SystemProxy[0].State != platform.ProxyStateMismatched || len(status.Warnings) != 1 {
		t.Fatalf("status=%+v", status)
	}
}

func TestProduceConnectionEventsCancellationStopsProducer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	output := make(chan ConnectionEvent, 1)
	started := make(chan struct{})
	var once atomic.Bool
	go produceConnectionEvents(ctx, output, time.Millisecond, time.Now, func(context.Context) (mihomo.RuntimeConnectionSnapshot, error) {
		if once.CompareAndSwap(false, true) {
			close(started)
		}
		return mihomo.RuntimeConnectionSnapshot{}, nil
	}, nil)
	<-started
	cancel()
	select {
	case _, ok := <-output:
		if ok {
			t.Fatal("unexpected event after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("connection producer did not stop")
	}
}

func TestConvertConnectionUsesRuntimeChainWithoutGuessing(t *testing.T) {
	value := convertConnection(mihomo.RuntimeConnection{ID: "a", Chains: []string{"unknown-node", "custom-group"}})
	if value.FinalNode != "unknown-node" || len(value.Chains) != 2 {
		t.Fatalf("connection=%+v", value)
	}
	empty := convertConnection(mihomo.RuntimeConnection{ID: "b"})
	if empty.FinalNode != "" || empty.Chains == nil || empty.Warnings == nil {
		t.Fatalf("empty connection=%+v", empty)
	}
}
