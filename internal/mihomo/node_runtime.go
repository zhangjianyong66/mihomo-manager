package mihomo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
)

type NodeTestStatus string

const (
	NodeTestStatusSuccess NodeTestStatus = "success"
	NodeTestStatusFailed  NodeTestStatus = "failed"

	NodeTestMetricBoth     = "both"
	NodeTestMetricDelay    = "delay"
	NodeTestMetricDownload = "download"

	singleNodeDownloadBytes int64 = 10_000_000
	batchNodeDownloadBytes  int64 = 1_000_000
)

var (
	ErrProxyNotFound   = errors.New("mihomo proxy not found")
	ErrNodeNotInGroup  = errors.New("node is not a member of the proxy group")
	ErrNodeNotTestable = errors.New("node is not testable")
)

type NodeTestOptions struct {
	URL    string
	Metric string
}

func resolveNodeTestOptions(options []NodeTestOptions) (NodeTestOptions, error) {
	if len(options) == 0 {
		return NodeTestOptions{URL: domain.DefaultNodeTestURL, Metric: NodeTestMetricDelay}, nil
	}
	if len(options) != 1 {
		return NodeTestOptions{}, errors.New("expected one node test options value")
	}
	option := options[0]
	switch option.Metric {
	case "":
		option.Metric = NodeTestMetricDelay
	case NodeTestMetricBoth, NodeTestMetricDelay, NodeTestMetricDownload:
	default:
		return NodeTestOptions{}, errors.New("node test metric must be both, delay, or download")
	}
	option.URL = strings.TrimSpace(option.URL)
	if option.URL == "" {
		option.URL = domain.DefaultNodeTestURL
	}
	if err := domain.ValidateNodeTestURL(option.URL); err != nil {
		return NodeTestOptions{}, err
	}
	return option, nil
}

type nodeDownloadProbe interface {
	Measure(context.Context, string, int64) (float64, error)
	Close()
}

type ProxyNodeState struct {
	Name     string
	Type     string
	Testable bool
	Latest   *NodeDelay
}

type proxyHistory struct {
	Time  time.Time `json:"time"`
	Delay int       `json:"delay"`
}

type proxyEntry struct {
	Type    string         `json:"type"`
	Now     string         `json:"now"`
	All     []string       `json:"all"`
	History []proxyHistory `json:"history"`
}

type proxyListResponse struct {
	Proxies map[string]proxyEntry `json:"proxies"`
}

func (c *Client) GroupDetail(group string) (ProxyGroup, error) {
	return c.groupDetail(context.Background(), group)
}

func (c *Client) groupDetail(ctx context.Context, group string) (ProxyGroup, error) {
	group = strings.TrimSpace(group)
	if group == "" {
		return ProxyGroup{}, errors.New("proxy group must not be empty")
	}
	snapshot, err := c.proxySnapshot(ctx)
	if err != nil {
		return ProxyGroup{}, err
	}
	entry, ok := snapshot.Proxies[group]
	if !ok || len(entry.All) == 0 {
		return ProxyGroup{}, fmt.Errorf("proxy group %q: %w", group, ErrProxyNotFound)
	}
	nodes := dedupNonEmpty(entry.All)
	states := make([]ProxyNodeState, 0, len(nodes))
	for _, node := range nodes {
		state := proxyNodeState(node, snapshot.Proxies[node])
		states = append(states, state)
	}
	return ProxyGroup{Name: group, Type: entry.Type, Now: strings.TrimSpace(entry.Now), All: nodes, NodeStates: states}, nil
}

func (c *Client) TestNodeStreamWithStop(group, node string, stop <-chan struct{}, options ...NodeTestOptions) <-chan NodeTestEvent {
	output := make(chan NodeTestEvent, 2)
	option, optionErr := resolveNodeTestOptions(options)
	go func() {
		defer close(output)
		ctx, cancel := contextFromStop(stop)
		defer cancel()

		if optionErr != nil {
			output <- NodeTestEvent{Err: optionErr, Finished: true}
			return
		}
		node = strings.TrimSpace(node)
		if node == "" {
			output <- NodeTestEvent{Err: errors.New("node must not be empty"), Finished: true}
			return
		}
		snapshot, err := c.proxySnapshot(ctx)
		if err != nil {
			if ctx.Err() == nil {
				output <- NodeTestEvent{Err: err, Finished: true}
			}
			return
		}
		entry, ok := snapshot.Proxies[node]
		if !ok {
			output <- NodeTestEvent{Err: fmt.Errorf("node %q: %w", node, ErrProxyNotFound), Finished: true}
			return
		}
		if strings.TrimSpace(group) != "" {
			groupEntry, exists := snapshot.Proxies[strings.TrimSpace(group)]
			if !exists || len(groupEntry.All) == 0 {
				output <- NodeTestEvent{Err: fmt.Errorf("proxy group %q: %w", group, ErrProxyNotFound), Finished: true}
				return
			}
			if !stringSliceContains(groupEntry.All, node) {
				output <- NodeTestEvent{Err: fmt.Errorf("node %q: %w", node, ErrNodeNotInGroup), Finished: true}
				return
			}
		}
		if !proxyNodeState(node, entry).Testable {
			output <- NodeTestEvent{Err: fmt.Errorf("node %q: %w", node, ErrNodeNotTestable), Finished: true}
			return
		}

		c.runNodeTests(ctx, output, []string{node}, 1, singleNodeDownloadBytes, option)
	}()
	return output
}

func (c *Client) testNodesStreamWithStop(group string, concurrency, limit int, stop <-chan struct{}, options []NodeTestOptions) <-chan NodeTestEvent {
	output := make(chan NodeTestEvent, 32)
	option, optionErr := resolveNodeTestOptions(options)
	go func() {
		defer close(output)
		ctx, cancel := contextFromStop(stop)
		defer cancel()

		if optionErr != nil {
			output <- NodeTestEvent{Err: optionErr, Finished: true}
			return
		}
		snapshot, err := c.proxySnapshot(ctx)
		if err != nil {
			if ctx.Err() == nil {
				output <- NodeTestEvent{Err: err, Finished: true}
			}
			return
		}
		members, err := snapshot.groupMembers(group)
		if err != nil {
			output <- NodeTestEvent{Err: err, Finished: true}
			return
		}
		nodes := make([]string, 0, len(members))
		for _, node := range members {
			entry, ok := snapshot.Proxies[node]
			if ok && proxyNodeState(node, entry).Testable {
				nodes = append(nodes, node)
			}
		}
		if limit > 0 && len(nodes) > limit {
			nodes = nodes[:limit]
		}
		c.runNodeTests(ctx, output, nodes, concurrency, batchNodeDownloadBytes, option)
	}()
	return output
}

func (c *Client) runNodeTests(ctx context.Context, output chan<- NodeTestEvent, nodes []string, concurrency int, downloadBytes int64, option NodeTestOptions) {
	if len(nodes) == 0 {
		sendNodeTestEvent(ctx, output, NodeTestEvent{Finished: true})
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	concurrency = min(max(concurrency, 1), len(nodes))
	delayEnabled := option.Metric != NodeTestMetricDownload
	downloadEnabled := option.Metric != NodeTestMetricDelay
	results := make(chan NodeDelay, concurrency)
	var workers sync.WaitGroup
	if delayEnabled {
		jobs := make(chan string)
		workers.Add(concurrency + 1)
		for i := 0; i < concurrency; i++ {
			go func() {
				defer workers.Done()
				for node := range jobs {
					result := c.testNodeDelay(ctx, node, option.URL)
					select {
					case results <- result:
					case <-ctx.Done():
						return
					}
				}
			}()
		}
		go func() {
			defer workers.Done()
			defer close(jobs)
			for _, node := range nodes {
				select {
				case jobs <- node:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	if downloadEnabled {
		workers.Add(1)
		go func() {
			defer workers.Done()
			c.testNodeDownloads(ctx, nodes, downloadBytes, results)
		}()
	}
	go func() {
		workers.Wait()
		close(results)
	}()
	defer func() {
		cancel()
		workers.Wait()
	}()

	done := 0
	pending := make(map[string]NodeDelay)
	for result := range results {
		if previous, ok := pending[result.Name]; ok {
			delete(pending, result.Name)
			if result.Status == "" {
				result.Delay, result.Status, result.TestedAt = previous.Delay, previous.Status, previous.TestedAt
			} else {
				result.DownloadMBps, result.DownloadStatus, result.DownloadTestedAt = previous.DownloadMBps, previous.DownloadStatus, previous.DownloadTestedAt
			}
		} else if delayEnabled && downloadEnabled {
			pending[result.Name] = result
			continue
		}
		done++
		if !sendNodeTestEvent(ctx, output, NodeTestEvent{Done: done, Total: len(nodes), Result: &result}) {
			return
		}
	}
	sendNodeTestEvent(ctx, output, NodeTestEvent{Done: done, Total: len(nodes), Finished: true})
}

func (c *Client) testNodeDelay(ctx context.Context, node, targetURL string) NodeDelay {
	result := NodeDelay{Name: node, Delay: -1, Status: NodeTestStatusFailed}
	var response struct {
		Delay int `json:"delay"`
	}
	query := url.Values{"timeout": {"3000"}, "url": {targetURL}}
	path := "/proxies/" + url.PathEscape(node) + "/delay?" + query.Encode()
	if err := c.callJSON(ctx, http.MethodGet, path, nil, &response); err == nil && response.Delay > 0 {
		result.Delay = response.Delay
		result.Status = NodeTestStatusSuccess
	}
	result.TestedAt = time.Now()
	return result
}

func (c *Client) testNodeDownloads(ctx context.Context, nodes []string, size int64, results chan<- NodeDelay) {
	probe, probeErr := c.openDownloadProbe(ctx)
	if probeErr == nil {
		defer probe.Close()
	}
	for _, node := range nodes {
		if ctx.Err() != nil {
			return
		}
		result := NodeDelay{Name: node, DownloadStatus: NodeTestStatusFailed}
		if probeErr == nil {
			if speed, err := probe.Measure(ctx, node, size); err == nil && speed > 0 {
				result.DownloadMBps = speed
				result.DownloadStatus = NodeTestStatusSuccess
			}
		}
		result.DownloadTestedAt = time.Now()
		select {
		case results <- result:
		case <-ctx.Done():
			return
		}
	}
}

func sendNodeTestEvent(ctx context.Context, output chan<- NodeTestEvent, event NodeTestEvent) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case output <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *Client) proxySnapshot(ctx context.Context) (proxyListResponse, error) {
	var response proxyListResponse
	if err := c.callJSON(ctx, http.MethodGet, "/proxies", nil, &response); err != nil {
		return proxyListResponse{}, err
	}
	if response.Proxies == nil {
		response.Proxies = map[string]proxyEntry{}
	}
	return response, nil
}

func (r proxyListResponse) groupMembers(group string) ([]string, error) {
	group = strings.TrimSpace(group)
	if group == "" {
		group = "GLOBAL"
	}
	entry, ok := r.Proxies[group]
	if !ok || len(entry.All) == 0 {
		return nil, fmt.Errorf("proxy group %q: %w", group, ErrProxyNotFound)
	}
	return dedupNonEmpty(entry.All), nil
}

func proxyNodeState(name string, entry proxyEntry) ProxyNodeState {
	state := ProxyNodeState{Name: name, Type: entry.Type, Testable: isTestableProxy(name, entry)}
	for _, history := range entry.History {
		if state.Latest != nil && history.Time.Before(state.Latest.TestedAt) {
			continue
		}
		status := NodeTestStatusFailed
		if history.Delay > 0 {
			status = NodeTestStatusSuccess
		}
		latest := NodeDelay{Name: name, Delay: history.Delay, Status: status, TestedAt: history.Time}
		state.Latest = &latest
	}
	return state
}

func isTestableProxy(name string, entry proxyEntry) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "DIRECT") || strings.EqualFold(name, "REJECT") || strings.HasPrefix(name, "官网") || strings.HasPrefix(name, "有效期") {
		return false
	}
	if len(entry.All) > 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(entry.Type)) {
	case "", "selector", "urltest", "fallback", "loadbalance", "direct", "reject", "rejectdrop", "pass", "compatible":
		return false
	default:
		return true
	}
}

func stringSliceContains(values []string, target string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == target {
			return true
		}
	}
	return false
}

func contextFromStop(stop <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if isStopped(stop) {
		cancel()
	} else if stop != nil {
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

func (c *Client) callJSON(ctx context.Context, method, path string, payload, target any) error {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.paths.APIAddr+path, body)
	if err != nil {
		return err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, maxRuntimeResponseBytes+1))
	if err != nil {
		return err
	}
	if len(content) > maxRuntimeResponseBytes {
		return fmt.Errorf("mihomo response exceeds %d bytes", maxRuntimeResponseBytes)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("mihomo returned status %d", response.StatusCode)
	}
	if target == nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("mihomo returned multiple JSON values")
		}
		return err
	}
	return nil
}
