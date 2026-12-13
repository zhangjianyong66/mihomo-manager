package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/zhangjianyong66/mihomo-manager/internal/app"
)

func testRate(value float64) *float64 {
	return &value
}

func TestConnectionsTrafficRateUnits(t *testing.T) {
	for _, test := range []struct {
		rate *float64
		want string
	}{
		{nil, "—"},
		{testRate(0), "0 B/s"},
		{testRate(12.5), "12.5 B/s"},
		{testRate(1023), "1023 B/s"},
		{testRate(1024), "1.00 KB/s"},
		{testRate(1.25 * 1024 * 1024), "1.25 MB/s"},
		{testRate(2.5 * 1024 * 1024 * 1024), "2.50 GB/s"},
		{testRate(-1), "—"},
		{testRate(math.Inf(1)), "—"},
		{testRate(math.NaN()), "—"},
	} {
		if got := tuiFormatConnectionRate(test.rate); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

func TestConnectionsTrafficStylesWorkWithAndWithoutColor(t *testing.T) {
	previous := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })
	rate := app.TrafficRate{Download: testRate(1024), Upload: testRate(0)}
	lipgloss.SetColorProfile(termenv.Ascii)
	if got := renderConnectionRates(rate, connectionTotalStyle); got != "↓ 1.00 KB/s  ↑ 0 B/s" {
		t.Fatalf("plain rates = %q", got)
	}
	lipgloss.SetColorProfile(termenv.ANSI)
	if got := renderConnectionRates(rate, connectionTotalStyle); got != "\x1b[1;32m↓ 1.00 KB/s\x1b[0m  \x1b[1;34m↑ 0 B/s\x1b[0m" {
		t.Fatalf("colored rates = %q", got)
	}
}

func TestConnectionsCumulativeBytes(t *testing.T) {
	for _, test := range []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.00 KB"},
		{1536, "1.50 KB"},
		{1<<20 - 6, "1023.99 KB"},
		{1<<20 - 5, "1.00 MB"},
		{1 << 20, "1.00 MB"},
		{3 << 29, "1.50 GB"},
		{1 << 40, "1.00 TB"},
		{1 << 50, "1.00 PB"},
		{1 << 60, "1.00 EB"},
		{math.MaxInt64, "8.00 EB"},
	} {
		if got := tuiFormatConnectionBytes(test.bytes); got != test.want {
			t.Errorf("%d bytes formatted as %q, want %q", test.bytes, got, test.want)
		}
	}
}

func TestConnectionsTrafficNarrowDetailsKeepLargeCumulativeCounts(t *testing.T) {
	connection := app.Connection{
		Rule: strings.Repeat("长规则", 15), Chains: []string{strings.Repeat("长链路", 20)},
		Upload: math.MaxInt64, Download: math.MaxInt64 / 2,
	}
	got := renderConnectionDetails(connection, 46)
	if lipgloss.Width(got) > 46 || !strings.HasSuffix(got, " | 累计 ↑ 8.00 EB ↓ 4.00 EB") {
		t.Fatalf("narrow details = %q", got)
	}
}

func TestConnectionsTrafficLayoutsAndScrolling(t *testing.T) {
	for _, width := range []int{48, 96, 120, 133, 134, 136, 160} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			model := New(&fakeTUIService{})
			model.actionCtx, model.page = "connections_live", actionMenu
			model.width, model.height = width, 16
			model.connections = make(map[string]app.Connection)
			for index := range 12 {
				id := fmt.Sprintf("%02d", index)
				model.reduceConnectionEvent(app.ConnectionEvent{Action: app.ConnectionActionOpen, Connection: &app.Connection{
					ID: id, Host: "test-" + id + ".example.com", DestinationIP: "2001:db8::1", DestinationPort: 443,
					Network: "tcp", Rule: "Match", Chains: []string{strings.Repeat("长链路", 20)}, FinalNode: "Proxy",
					Upload: 1<<20 - 6, Download: 3 << 29,
				}})
			}
			model.reduceConnectionEvent(app.ConnectionEvent{Action: app.ConnectionActionTraffic, Traffic: &app.ConnectionTraffic{
				Total: app.TrafficRate{Download: testRate(12.36 * 1024 * 1024), Upload: testRate(856.42 * 1024)},
				Connections: map[string]app.TrafficRate{
					"00": {Download: testRate(1024), Upload: testRate(0)},
					"01": {Download: testRate(2.5 * 1024 * 1024), Upload: testRate(2048)},
				},
			}})
			view := model.View()
			lines := strings.Split(view, "\n")
			if lines[3] != "Core 总速  ↓ 12.36 MB/s  ↑ 856.42 KB/s" || !strings.HasPrefix(lines[4], "过滤") {
				t.Fatalf("traffic summary is missing above filter: %s", view)
			}
			if len(lines) > model.height {
				t.Errorf("view has %d lines for height %d", len(lines), model.height)
			}
			for _, line := range lines {
				if size := lipgloss.Width(line); size > width {
					t.Errorf("line width %d exceeds %d: %q", size, width, line)
				}
			}
			if width < 134 {
				if len(lines) < 9 || !strings.Contains(lines[5], "open  域名 test-00.example.com:443") ||
					!strings.Contains(lines[6], "2001:db8::1") || lines[7] != "  ↓ 1.00 KB/s  ↑ 0 B/s" ||
					!strings.Contains(lines[8], "Match | ") || !strings.HasSuffix(lines[8], " | 累计 ↑ 1023.99 KB ↓ 1.50 GB") {
					t.Fatalf("narrow view does not show four separate lines: %s", view)
				}
			} else {
				header := lines[5]
				beforeDownload, _, foundDownload := strings.Cut(header, "↓ 下载速度")
				beforeUpload, _, foundUpload := strings.Cut(header, "↑ 上传速度")
				if !foundDownload || !foundUpload || !strings.HasSuffix(header, "上传        下载") {
					t.Fatalf("wide header does not include speed and cumulative columns: %q", header)
				}
				downloadRight := lipgloss.Width(beforeDownload + "↓ 下载速度")
				uploadRight := lipgloss.Width(beforeUpload + "↑ 上传速度")
				for index, rates := range [][2]string{{"1.00 KB/s", "0 B/s"}, {"2.50 MB/s", "2.00 KB/s"}} {
					row := lines[6+index]
					if !strings.HasSuffix(row, "1023.99 KB     1.50 GB") || lipgloss.Width(row) != lipgloss.Width(header) {
						t.Errorf("cumulative counts do not align with header in row %q", row)
					}
					for column, right := range []int{downloadRight, uploadRight} {
						prefix, _, found := strings.Cut(row, rates[column])
						if !found || lipgloss.Width(prefix+rates[column]) != right {
							t.Errorf("speed %q does not align with header in row %q", rates[column], row)
						}
					}
				}
			}
			for range len(model.connections) {
				next, _ := model.Update(tea.KeyMsg{Type: tea.KeyDown})
				model = next.(Model)
			}
			if view := model.View(); strings.Contains(view, "test-00.example.com") || !strings.Contains(view, "test-11.example.com") {
				t.Fatalf("scroll did not reach last connection: %s", view)
			}
			model.connectionFilter = "test-00"
			if view := model.View(); !strings.Contains(view, "Core 总速  ↓ 12.36 MB/s  ↑ 856.42 KB/s") ||
				!strings.Contains(view, "test-00.example.com") || strings.Contains(view, "test-11.example.com") {
				t.Fatalf("filter changed Core total or left an incorrect scroll window: %s", view)
			}
		})
	}
}

func TestConnectionsTrafficReplacesSamplesAndClearsOnTermination(t *testing.T) {
	for _, end := range []struct {
		name    string
		event   app.ConnectionEvent
		message string
	}{
		{name: "done", event: app.ConnectionEvent{Finished: true}, message: "连接流已结束"},
		{name: "error", event: app.ConnectionEvent{Err: errors.New("连接中断")}, message: "读取失败：连接中断"},
		{name: "cancelled", event: app.ConnectionEvent{Err: context.Canceled}, message: "连接流已结束"},
		{name: "channel closed", message: "连接流已结束"},
	} {
		t.Run(end.name, func(t *testing.T) {
			first := app.Connection{ID: "first", Host: "test.example.com"}
			second := app.Connection{ID: "second", Host: "other.example.com"}
			fake := &fakeTUIService{connectionEvents: []app.ConnectionEvent{
				{Action: app.ConnectionActionOpen, Connection: &first},
				{Action: app.ConnectionActionOpen, Connection: &second},
				{Action: app.ConnectionActionTraffic, Traffic: &app.ConnectionTraffic{
					Total: app.TrafficRate{Download: testRate(200)},
					Connections: map[string]app.TrafficRate{
						"first":  {Download: testRate(100)},
						"second": {Upload: testRate(0)},
					},
				}},
				{Action: app.ConnectionActionClosed, Connection: &second},
				{Action: app.ConnectionActionTraffic, Traffic: &app.ConnectionTraffic{
					Total: app.TrafficRate{Upload: testRate(90)},
				}},
			}}
			if end.name != "channel closed" {
				fake.connectionEvents = append(fake.connectionEvents, end.event)
			}
			model := New(fake)
			model.width, model.height = 48, 24
			model.mainIndex = 1
			next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
			model = next.(Model)
			advance := func() {
				t.Helper()
				if command == nil {
					t.Fatal("expected next stream read")
				}
				next, command = model.Update(command())
				model = next.(Model)
			}
			advance() // started
			if len(fake.connectionRequests) != 1 || !fake.connectionRequests[0].IncludeTraffic {
				t.Fatal("connections page did not request traffic samples")
			}
			advance() // first connection
			advance() // second connection
			if view := model.View(); !strings.Contains(view, "Core 总速  ↓ —  ↑ —") || !strings.Contains(view, "  ↓ —  ↑ —\n") {
				t.Fatalf("connections before first sample should show unknown rates: %s", view)
			}
			advance() // first traffic sample
			if model.connectionLastAction["first"] != app.ConnectionActionOpen || len(model.connectionRates) != 2 ||
				!strings.Contains(model.View(), "Core 总速  ↓ 200 B/s  ↑ —") {
				t.Fatalf("traffic sample should update rates and preserve connection actions: %s", model.View())
			}
			advance() // second connection closed
			if _, exists := model.connectionRates["second"]; exists {
				t.Fatal("closed connection retained its speed")
			}
			advance() // second traffic sample replaces the first
			if len(model.connectionRates) != 0 || !strings.Contains(model.View(), "Core 总速  ↓ —  ↑ 90 B/s") {
				t.Fatalf("new sample did not replace rates: %s", model.View())
			}
			advance() // terminal event or channel close
			if command != nil || fake.connectionContexts[0].Err() != context.Canceled || !model.connectionFinished ||
				!strings.Contains(model.View(), "Core 总速  ↓ —  ↑ —") || !strings.Contains(model.View(), end.message) {
				t.Fatalf("terminal event should cancel and clear speeds: %s", model.View())
			}
		})
	}
}

func TestConnectionsTrafficDiscardsPreviousSubscriptionMessages(t *testing.T) {
	fake := &fakeTUIService{connectionEvents: []app.ConnectionEvent{{
		Action:  app.ConnectionActionTraffic,
		Traffic: &app.ConnectionTraffic{Total: app.TrafficRate{Download: testRate(256)}},
	}}}
	model := New(fake)
	model.width, model.height = 96, 24
	model.mainIndex = 1
	next, start := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(Model)
	oldStarted := start()
	next, read := model.Update(oldStarted)
	model = next.(Model)
	oldEvent := read()
	next, _ = model.Update(oldEvent)
	model = next.(Model)
	if !strings.Contains(model.View(), "256 B/s") {
		t.Fatal("first stream speed did not render")
	}
	for range 2 {
		next, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
		model = next.(Model)
	}
	if model.page != mainMenu || fake.connectionContexts[0].Err() != context.Canceled || model.connectionTotalRate.Download != nil {
		t.Fatal("leaving the page did not cancel the stream and clear traffic")
	}
	fake.connectionEvents = nil
	next, start = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(Model)
	defer model.cancelConnectionFollow()
	for _, message := range []tea.Msg{oldStarted, oldEvent, connectionEventMsg{generation: oldStarted.(connectionStreamStartedMsg).generation}} {
		next, command := model.Update(message)
		model = next.(Model)
		if command != nil || model.connectionFinished || !strings.Contains(model.View(), "Core 总速  ↓ —  ↑ —") {
			t.Fatalf("reopened page accepted stale stream message %T: %s", message, model.View())
		}
	}
	_, read = model.Update(start())
	if read == nil {
		t.Fatal("current stream did not start")
	}
}
