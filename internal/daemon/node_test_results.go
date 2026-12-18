package daemon

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
	"github.com/zhangjianyong66/mihomo-manager/internal/store"
)

const (
	nodeTestURLSetting = "node.test-url"
	maxNodeTestResults = 4096
)

var (
	errInvalidNodeTestURL     = errors.New("invalid node test URL")
	errInvalidNodeTestMetric  = errors.New("invalid node test metric")
	errInvalidNodeTestSetting = errors.New("invalid stored node test URL")
)

type NodeTestURLInfo struct {
	URL string `json:"url"`
}

func (r NodeTestResultInfo) MarshalJSON() ([]byte, error) {
	type result NodeTestResultInfo
	wire := struct {
		result
		TestedAt         *time.Time `json:"testedAt,omitempty"`
		DownloadTestedAt *time.Time `json:"downloadTestedAt,omitempty"`
	}{result: result(r)}
	if !r.TestedAt.IsZero() {
		wire.TestedAt = &r.TestedAt
	}
	if !r.DownloadTestedAt.IsZero() {
		wire.DownloadTestedAt = &r.DownloadTestedAt
	}
	return json.Marshal(wire)
}

func (s *CapabilityService) NodeTestURL(ctx context.Context, profileID string) (NodeTestURLInfo, error) {
	profile, _, err := s.profile(ctx, profileID)
	if err != nil {
		return NodeTestURLInfo{}, err
	}
	value, err := s.nodeTestURL(ctx, profile.ID)
	return NodeTestURLInfo{URL: value}, err
}

func (s *CapabilityService) SetNodeTestURL(ctx context.Context, profileID, value string) (NodeTestURLInfo, error) {
	if value != "" && domain.ValidateNodeTestURL(value) != nil {
		return NodeTestURLInfo{}, errInvalidNodeTestURL
	}
	profile, _, err := s.profile(ctx, profileID)
	if err != nil {
		return NodeTestURLInfo{}, err
	}
	if value == "" {
		err := s.store.DeleteSetting(ctx, &profile.ID, nodeTestURLSetting)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return NodeTestURLInfo{}, err
		}
		return NodeTestURLInfo{URL: domain.DefaultNodeTestURL}, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return NodeTestURLInfo{}, err
	}
	err = s.store.SetSetting(ctx, domain.Setting{
		ProfileID: &profile.ID, Key: nodeTestURLSetting, Value: data, UpdatedAt: s.clock().UTC(),
	})
	return NodeTestURLInfo{URL: value}, err
}

func (s *CapabilityService) nodeTestURL(ctx context.Context, profileID domain.ProfileID) (string, error) {
	setting, err := s.store.GetSetting(ctx, &profileID, nodeTestURLSetting)
	if errors.Is(err, store.ErrNotFound) {
		return domain.DefaultNodeTestURL, nil
	}
	if err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(setting.Value, &value); err != nil || domain.ValidateNodeTestURL(value) != nil {
		return "", errInvalidNodeTestSetting
	}
	return value, nil
}

func (s *CapabilityService) nodeTestOptions(ctx context.Context, profileID domain.ProfileID, options mihomo.NodeTestOptions) (mihomo.NodeTestOptions, error) {
	switch options.Metric {
	case "":
		options.Metric = mihomo.NodeTestMetricDelay
	case mihomo.NodeTestMetricBoth, mihomo.NodeTestMetricDelay, mihomo.NodeTestMetricDownload:
	default:
		return options, errInvalidNodeTestMetric
	}
	if options.URL != "" {
		if err := domain.ValidateNodeTestURL(options.URL); err != nil {
			return options, errInvalidNodeTestURL
		}
		return options, nil
	}
	var err error
	options.URL, err = s.nodeTestURL(ctx, profileID)
	return options, err
}

func (s *CapabilityService) TestNodes(ctx context.Context, profileID, groupID string, concurrency, limit int, options mihomo.NodeTestOptions) (<-chan mihomo.NodeTestEvent, error) {
	profile, migration, err := s.profileWithMigration(ctx, profileID)
	if err != nil {
		return nil, err
	}
	options, err = s.nodeTestOptions(ctx, profile.ID, options)
	if err != nil {
		return nil, err
	}
	scope := s.nodeTestScope(profile, migration)
	stream, err := s.legacy.TestNodes(ctx, migration.ID, groupID, concurrency, limit, options)
	if err != nil {
		return nil, err
	}
	return s.trackNodeTests(ctx, stream, scope, profile.ConfigPath), nil
}

func (s *CapabilityService) TestNode(ctx context.Context, profileID, groupID, nodeID string, options mihomo.NodeTestOptions) (<-chan mihomo.NodeTestEvent, error) {
	profile, migration, err := s.profileWithMigration(ctx, profileID)
	if err != nil {
		return nil, err
	}
	options, err = s.nodeTestOptions(ctx, profile.ID, options)
	if err != nil {
		return nil, err
	}
	scope := s.nodeTestScope(profile, migration)
	stream, err := s.legacy.TestNode(ctx, migration.ID, groupID, nodeID, options)
	if err != nil {
		return nil, err
	}
	return s.trackNodeTests(ctx, stream, scope, profile.ConfigPath), nil
}

type nodeTestScope struct {
	profileID domain.ProfileID
	revision  int64
	migration domain.RestorePointID
	digest    string
	modified  int64
	size      int64
	process   uint64
}

func (s *CapabilityService) nodeTestProcessSequence(profileID domain.ProfileID) uint64 {
	if s.core == nil || s.core.supervisor == nil {
		return 0
	}
	return s.core.supervisor.runningProcessSequence(profileID)
}

func (s *CapabilityService) nodeTestScope(profile domain.Profile, migration domain.LegacyMigration) nodeTestScope {
	process := s.nodeTestProcessSequence(profile.ID)
	if process == 0 {
		return nodeTestScope{}
	}
	for _, file := range migration.Files {
		if file.RelativePath != "config.yaml" || !file.ExpectedExists {
			continue
		}
		info, err := os.Stat(profile.ConfigPath)
		if err != nil {
			break
		}
		return nodeTestScope{
			profileID: profile.ID, revision: profile.Revision, migration: migration.ID,
			digest: file.ExpectedSHA256, modified: info.ModTime().UnixNano(), size: info.Size(), process: process,
		}
	}
	return nodeTestScope{}
}

func (s *CapabilityService) nodeTestScopeCurrent(scope nodeTestScope, configPath string) bool {
	if scope.profileID == "" || scope.process != s.nodeTestProcessSequence(scope.profileID) {
		return false
	}
	info, err := os.Stat(configPath)
	return err == nil && info.ModTime().UnixNano() == scope.modified && info.Size() == scope.size
}

func (s *CapabilityService) trackNodeTests(ctx context.Context, source <-chan mihomo.NodeTestEvent, scope nodeTestScope, configPath string) <-chan mihomo.NodeTestEvent {
	if scope.profileID == "" {
		return source
	}
	output := make(chan mihomo.NodeTestEvent)
	go func() {
		defer close(output)
		defer func() {
			for range source {
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-source:
				if !ok {
					return
				}
				if event.Result != nil && s.nodeTestScopeCurrent(scope, configPath) {
					s.nodeTests.remember(scope, event.Result)
				}
				select {
				case <-ctx.Done():
					return
				case output <- event:
				}
			}
		}
	}()
	return output
}

type nodeTestCacheKey struct {
	scope nodeTestScope
	node  domain.NodeID
}

type nodeTestCacheEntry struct {
	key    nodeTestCacheKey
	result NodeTestResultInfo
}

type nodeTestCache struct {
	mu      sync.Mutex
	entries map[nodeTestCacheKey]*list.Element
	order   list.List
}

func reportedNodeDelayStatus(result *mihomo.NodeDelay) mihomo.NodeTestStatus {
	if result.Status == "" {
		switch {
		case result.Delay > 0:
			return mihomo.NodeTestStatusSuccess
		case result.Delay < 0 || result.DownloadStatus == "":
			return mihomo.NodeTestStatusFailed
		}
	}
	return result.Status
}

func (c *nodeTestCache) remember(scope nodeTestScope, result *mihomo.NodeDelay) {
	status := reportedNodeDelayStatus(result)
	if status == "" && result.DownloadStatus == "" {
		return
	}
	key := nodeTestCacheKey{scope: scope, node: domain.NodeID(result.Name)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[nodeTestCacheKey]*list.Element)
	}
	element := c.entries[key]
	if element == nil {
		if c.order.Len() == maxNodeTestResults {
			oldest := c.order.Back()
			delete(c.entries, oldest.Value.(*nodeTestCacheEntry).key)
			c.order.Remove(oldest)
		}
		element = c.order.PushFront(&nodeTestCacheEntry{key: key})
		c.entries[key] = element
	}
	latest := &element.Value.(*nodeTestCacheEntry).result
	if status != "" && !result.TestedAt.Before(latest.TestedAt) {
		latest.Status, latest.DelayMS, latest.TestedAt = status, result.Delay, result.TestedAt
	}
	if result.DownloadStatus != "" && !result.DownloadTestedAt.Before(latest.DownloadTestedAt) {
		latest.DownloadStatus, latest.DownloadMBps, latest.DownloadTestedAt = result.DownloadStatus, result.DownloadMBps, result.DownloadTestedAt
	}
	c.order.MoveToFront(element)
}

func (c *nodeTestCache) latest(scope nodeTestScope, node domain.NodeID, history *NodeTestResultInfo) *NodeTestResultInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	element := c.entries[nodeTestCacheKey{scope: scope, node: node}]
	if element == nil {
		return history
	}
	result := element.Value.(*nodeTestCacheEntry).result
	if history != nil && (result.Status == "" || history.TestedAt.After(result.TestedAt)) {
		result.Status, result.DelayMS, result.TestedAt = history.Status, history.DelayMS, history.TestedAt
	}
	return &result
}
