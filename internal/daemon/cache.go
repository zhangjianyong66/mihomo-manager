package daemon

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
)

type cacheEntry struct {
	signature [32]byte
	status    int
	header    http.Header
	body      []byte
	expiresAt time.Time
	createdAt time.Time
}

func (e cacheEntry) writeTo(w http.ResponseWriter) {
	copyHeader(w.Header(), e.header)
	w.WriteHeader(e.status)
	_, _ = w.Write(e.body)
}

type pendingRequest struct {
	signature [32]byte
	done      chan struct{}
	response  *cacheEntry
}

type RequestCache struct {
	mu            sync.Mutex
	entries       map[string]cacheEntry
	pending       map[string]*pendingRequest
	coalescedPath string
	ttl           time.Duration
	capacity      int
	clock         func() time.Time
}

func NewRequestCache(ttl time.Duration, capacity int) *RequestCache {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if capacity <= 0 {
		capacity = 1024
	}
	return &RequestCache{
		entries: make(map[string]cacheEntry), pending: make(map[string]*pendingRequest),
		ttl: ttl, capacity: capacity, clock: time.Now,
	}
}

func (c *RequestCache) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get(ipc.RequestIDHeader)
		if requestID == "" || r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, ipc.MaxBodySize+1))
		if err != nil || len(body) > ipc.MaxBodySize {
			_ = ipc.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "请求体无效", false, nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		signature := sha256.Sum256(append([]byte(r.Method+"\x00"+r.URL.Path+"\x00"), body...))
		coalesce := r.Method == http.MethodPost && r.URL.Path == c.coalescedPath
		entry, pending, owner, conflict := c.lookup(requestID, signature, coalesce)
		if entry != nil {
			entry.writeTo(w)
			return
		}
		if conflict {
			_ = ipc.WriteError(w, http.StatusConflict, "REQUEST_ID_CONFLICT", "request ID 已用于不同请求", false, map[string]any{"requestId": requestID})
			return
		}
		if pending != nil && !owner {
			select {
			case <-r.Context().Done():
				return
			case <-pending.done:
				if pending.response == nil {
					_ = ipc.WriteError(w, http.StatusBadGateway, "UPSTREAM_FAILURE", "无法获取原请求结果", true, nil)
					return
				}
				pending.response.writeTo(w)
				return
			}
		}
		if pending != nil {
			defer c.finishPending(requestID, pending, nil)
		}

		recorder := &responseRecorder{target: w, header: make(http.Header), status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		if recorder.passthrough {
			return
		}
		response := cacheEntry{signature: signature, status: recorder.status, header: recorder.header, body: recorder.body.Bytes()}
		if recorder.status < 500 && !isStreaming(recorder.header) {
			c.store(requestID, response)
		}
		if pending != nil {
			c.finishPending(requestID, pending, &response)
		}
		response.writeTo(w)
	})
}

func (c *RequestCache) lookup(id string, signature [32]byte, coalesce bool) (entry *cacheEntry, pending *pendingRequest, owner, conflict bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	c.prune(now)
	if cached, ok := c.entries[id]; ok {
		if cached.signature != signature {
			return nil, nil, false, true
		}
		return &cached, nil, false, false
	}
	if active, ok := c.pending[id]; ok {
		return nil, active, false, active.signature != signature
	}
	if coalesce {
		pending = &pendingRequest{signature: signature, done: make(chan struct{})}
		c.pending[id] = pending
		return nil, pending, true, false
	}
	return nil, nil, false, false
}

func (c *RequestCache) finishPending(id string, pending *pendingRequest, response *cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[id] == pending {
		pending.response = response
		delete(c.pending, id)
		close(pending.done)
	}
}

func (c *RequestCache) store(id string, response cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	c.prune(now)
	if active := c.pending[id]; active != nil && active.signature != response.signature {
		return
	}
	if cached, ok := c.entries[id]; ok && cached.signature != response.signature {
		return
	}
	if len(c.entries) >= c.capacity {
		var oldestID string
		var oldest time.Time
		for entryID, entry := range c.entries {
			if oldestID == "" || entry.createdAt.Before(oldest) {
				oldestID, oldest = entryID, entry.createdAt
			}
		}
		delete(c.entries, oldestID)
	}
	response.header = response.header.Clone()
	response.body = append([]byte(nil), response.body...)
	response.createdAt = now
	response.expiresAt = now.Add(c.ttl)
	c.entries[id] = response
}

func (c *RequestCache) prune(now time.Time) {
	for id, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, id)
		}
	}
}

type responseRecorder struct {
	target      http.ResponseWriter
	header      http.Header
	status      int
	body        bytes.Buffer
	wroteHeader bool
	passthrough bool
}

func (r *responseRecorder) Header() http.Header { return r.header }

func (r *responseRecorder) WriteHeader(statusCode int) {
	if r.wroteHeader {
		return
	}
	r.status = statusCode
	r.wroteHeader = true
}

func (r *responseRecorder) Write(data []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.passthrough {
		return r.target.Write(data)
	}
	return r.body.Write(data)
}

func (r *responseRecorder) Flush() {
	_ = r.FlushError()
}

func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.target }

func (r *responseRecorder) FlushError() error {
	if r.target == nil {
		return http.ErrNotSupported
	}
	if !r.passthrough {
		if !r.wroteHeader {
			r.WriteHeader(http.StatusOK)
		}
		copyHeader(r.target.Header(), r.header)
		r.target.WriteHeader(r.status)
		r.passthrough = true
		if r.body.Len() > 0 {
			_, err := r.target.Write(r.body.Bytes())
			r.body.Reset()
			if err != nil {
				return err
			}
		}
	}
	return http.NewResponseController(r.target).Flush()
}

func copyHeader(destination, source http.Header) {
	for key, values := range source {
		destination[key] = append([]string(nil), values...)
	}
}

func isStreaming(header http.Header) bool {
	return header.Get("Content-Type") == "application/x-ndjson"
}
