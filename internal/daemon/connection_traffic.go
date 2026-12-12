package daemon

import (
	"strings"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/mihomo"
)

// TrafficRate holds bytes per second. Nil means that two comparable counters
// were not available, while zero is a measured idle interval.
type TrafficRate struct {
	Download *float64 `json:"download,omitempty"`
	Upload   *float64 `json:"upload,omitempty"`
}

type ConnectionTraffic struct {
	Total       TrafficRate            `json:"total"`
	Connections map[string]TrafficRate `json:"connections,omitempty"`
}

type trafficSampler struct {
	at               time.Time
	process          uint64
	download, upload *int64
	connections      map[string]connectionCounters
}

// Only retain the counters and identity needed to compare the next sample.
type connectionCounters struct {
	start                                  time.Time
	download, upload                       int64
	downloadUnavailable, uploadUnavailable bool
}

func (s *trafficSampler) sample(snapshot mihomo.RuntimeConnectionSnapshot, now time.Time, process uint64) *ConnectionTraffic {
	elapsed := now.Sub(s.at).Seconds()
	comparable := s.connections != nil && process == s.process && elapsed > 0
	rates := &ConnectionTraffic{Connections: make(map[string]TrafficRate, len(snapshot.Connections))}
	if comparable {
		// Totals include short-lived connections that never appear in the list.
		rates.Total.Download = bytesPerSecond(s.download, snapshot.DownloadTotal, elapsed)
		rates.Total.Upload = bytesPerSecond(s.upload, snapshot.UploadTotal, elapsed)
	}
	next := make(map[string]connectionCounters, len(snapshot.Connections))
	for _, c := range snapshot.Connections {
		if strings.TrimSpace(c.ID) == "" {
			continue
		}
		next[c.ID] = connectionCounters{
			start: c.Start, download: c.Download, upload: c.Upload,
			downloadUnavailable: c.DownloadUnavailable, uploadUnavailable: c.UploadUnavailable,
		}
		prev, ok := s.connections[c.ID]
		if !comparable || !ok || !c.Start.Equal(prev.start) {
			continue
		}
		var rate TrafficRate
		if !prev.downloadUnavailable && !c.DownloadUnavailable {
			rate.Download = bytesPerSecond(&prev.download, &c.Download, elapsed)
		}
		if !prev.uploadUnavailable && !c.UploadUnavailable {
			rate.Upload = bytesPerSecond(&prev.upload, &c.Upload, elapsed)
		}
		rates.Connections[c.ID] = rate
	}
	*s = trafficSampler{at: now, process: process, download: snapshot.DownloadTotal, upload: snapshot.UploadTotal, connections: next}
	return rates
}

func bytesPerSecond(before, after *int64, seconds float64) *float64 {
	if before == nil || after == nil || *after < *before {
		return nil
	}
	rate := float64(*after-*before) / seconds
	return &rate
}
