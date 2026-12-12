package daemon

import (
	"testing"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
)

func TestNodeTestCacheMergesMeasurementsIndependently(t *testing.T) {
	var cache nodeTestCache
	scope := nodeTestScope{profileID: "legacy-a", migration: "migration-a", process: 1, digest: "config-a"}
	started := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	delayAt := started.Add(time.Second)
	downloadAt := started.Add(2 * time.Second)
	cache.remember(scope, &mihomo.NodeDelay{Name: "node-a", Delay: 30, Status: mihomo.NodeTestStatusSuccess, TestedAt: delayAt})
	cache.remember(scope, &mihomo.NodeDelay{Name: "node-a", DownloadStatus: mihomo.NodeTestStatusSuccess, DownloadMBps: 4.2, DownloadTestedAt: downloadAt})
	cache.remember(scope, &mihomo.NodeDelay{Name: "node-a", Delay: -1, Status: mihomo.NodeTestStatusFailed, TestedAt: started})

	latest := cache.latest(scope, "node-a", nil)
	if latest == nil || latest.Status != mihomo.NodeTestStatusSuccess || latest.DelayMS != 30 || !latest.TestedAt.Equal(delayAt) ||
		latest.DownloadStatus != mihomo.NodeTestStatusSuccess || latest.DownloadMBps != 4.2 || !latest.DownloadTestedAt.Equal(downloadAt) {
		t.Fatalf("latest measurements = %+v", latest)
	}
	historyAt := started.Add(3 * time.Second)
	history := &NodeTestResultInfo{Status: mihomo.NodeTestStatusSuccess, DelayMS: 15, TestedAt: historyAt}
	latest = cache.latest(scope, "node-a", history)
	if latest.DelayMS != 15 || !latest.TestedAt.Equal(historyAt) || latest.DownloadMBps != 4.2 || !latest.DownloadTestedAt.Equal(downloadAt) {
		t.Fatalf("latest measurements with newer runtime history = %+v", latest)
	}

	profileChanged := scope
	profileChanged.profileID = "legacy-b"
	coreChanged := scope
	coreChanged.process++
	configChanged := scope
	configChanged.digest = "config-b"
	for _, other := range []nodeTestScope{profileChanged, coreChanged, configChanged} {
		if result := cache.latest(other, "node-a", nil); result != nil {
			t.Fatalf("scope %+v inherited a result: %+v", other, result)
		}
	}
}
