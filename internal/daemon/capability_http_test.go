package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/core"
	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
)

func TestCapabilityErrorDetailsPreservesAllPortConflicts(t *testing.T) {
	conflicts := []core.PortConflict{
		{Field: "mixed-port", Network: "tcp", Host: "127.0.0.1", Port: 17890},
		{Field: "mixed-port", Network: "udp", Host: "127.0.0.1", Port: 17890},
		{Field: "external-controller", Network: "tcp", Host: "127.0.0.1", Port: 19090},
	}
	err := fmt.Errorf("start mihomo: %w", &core.PortConflictError{Conflicts: conflicts})
	details := capabilityErrorDetails(err)
	got, ok := details["conflicts"].([]core.PortConflict)
	if !ok || len(got) != len(conflicts) {
		t.Fatalf("port conflicts were not preserved: %#v", details)
	}
	for index := range conflicts {
		if got[index] != conflicts[index] {
			t.Fatalf("conflict %d = %+v, want %+v", index, got[index], conflicts[index])
		}
	}
}

func TestNodeTestStreamWaitsForCleanupAfterWriteFailure(t *testing.T) {
	lifetime, stop := context.WithCancel(context.Background())
	defer stop()
	handler := &capabilityHandler{service: &CapabilityService{}, lifetime: lifetime}
	cancelled, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})

	cache := NewRequestCache(time.Minute, 1)
	endpoint := cache.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.serveNodeTestStream(w, r, func(ctx context.Context) (<-chan mihomo.NodeTestEvent, error) {
			source := make(chan mihomo.NodeTestEvent, 1)
			source <- mihomo.NodeTestEvent{Result: &mihomo.NodeDelay{Name: "node-a", Delay: 20}}
			go func() {
				defer close(source)
				<-ctx.Done()
				close(cancelled)
				<-release
			}()
			return handler.service.trackNodeTests(ctx, source, nodeTestScope{profileID: "legacy"}, ""), nil
		})
	}))
	request := httptest.NewRequest(http.MethodPost, "/v1/nodes/test", nil)
	request.Header.Set(ipc.RequestIDHeader, "failed-write")
	go func() {
		defer close(returned)
		endpoint.ServeHTTP(rejectStreamWrite{httptest.NewRecorder()}, request)
	}()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the first flush error did not cancel the probe")
	}
	select {
	case <-returned:
		t.Fatal("the stream handler returned before the producer closed")
	default:
	}
	close(release)
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("the stream handler remained blocked after the producer closed")
	}
}

type rejectStreamWrite struct{ http.ResponseWriter }

func (rejectStreamWrite) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
