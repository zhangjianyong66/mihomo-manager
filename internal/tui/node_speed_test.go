package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/zhangjianyong66/mihomo-manager/internal/app"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
)

type nodeSpeedTUIService struct {
	fakeTUIService
	savedURLs []string
	saveErr   error
}

func (f *nodeSpeedTUIService) SetNodeTestURL(_ context.Context, _ string, value string) error {
	f.savedURLs = append(f.savedURLs, value)
	return f.saveErr
}

func TestNodeListTabCyclesTestMetricWithoutStartingTest(t *testing.T) {
	fake := &fakeTUIService{}
	model := New(fake)
	next, _ := model.enterLoadedGroup(app.Group{ID: "GLOBAL", NodeIDs: []domain.NodeID{"node-a"}})
	model = next.(Model)
	if view := model.View(); !strings.Contains(view, "Tab 指标 仅延迟") {
		t.Fatalf("default metric is not shown as delay only: %s", view)
	}

	for _, want := range []struct {
		metric string
		label  string
	}{
		{metric: "download", label: "仅下载"},
		{metric: "both", label: "双项"},
		{metric: "delay", label: "仅延迟"},
	} {
		next, command := model.Update(tea.KeyMsg{Type: tea.KeyTab})
		model = next.(Model)
		if command != nil || fake.testCalls != 0 || model.nodeTestMode != nodeTestIdle {
			t.Fatalf("Tab started a test for %q", want.metric)
		}
		if view := model.View(); model.nodeTestMetric != want.metric || !strings.Contains(view, "Tab 指标 "+want.label) {
			t.Fatalf("Tab did not select %q: metric=%q view=%s", want.metric, model.nodeTestMetric, view)
		}
	}
}

func TestNodeListEditsLatencyURLInline(t *testing.T) {
	const configured = "https://old.example.test/private-path?token=original"
	const replacement = "https://new.example.test/health?token=replacement"
	fake := &nodeSpeedTUIService{}
	model := New(fake)
	next, _ := model.enterLoadedGroup(app.Group{
		ID: "GLOBAL", Name: "GLOBAL", TestURL: configured, NodeIDs: []domain.NodeID{"node-a", "node-b"},
	})
	model = next.(Model)
	model.actionIndex = 1
	view := model.View()
	if !strings.Contains(view, "old.example.test") || strings.Contains(view, "original") || strings.Contains(view, "private-path") {
		t.Fatalf("configured URL shown without expected redaction: %s", view)
	}

	next, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	model = next.(Model)
	if model.page != actionMenu || model.actionCtx != "group_nodes" || !model.nodeTestURLInput.Focused() || model.nodeTestURLInput.Value() != configured {
		t.Fatalf("URL editor did not open inline with configured value: %s", model.View())
	}
	if view := model.View(); !strings.Contains(view, "Enter 保存档案 Esc 放弃") {
		t.Fatalf("URL editor did not show save and discard controls: %s", view)
	}
	model.nodeTestURLInput.SetValue("ftp://invalid.test/path?secret=bad")
	next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(Model)
	if command != nil || !model.nodeTestURLInput.Focused() || model.nodeTestURLError == "" || strings.Contains(model.nodeTestURLError, "secret") {
		t.Fatalf("invalid URL unexpectedly accepted or included in validation error: %q", model.nodeTestURLError)
	}
	model.nodeTestURLInput.SetValue(replacement)
	fake.saveErr = errors.New("could not save " + replacement)
	next, command = model.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	model = next.(Model)
	if command == nil || !model.busy || len(fake.savedURLs) != 0 {
		t.Fatalf("URL save was not deferred: command=%v busy=%v saves=%v", command != nil, model.busy, fake.savedURLs)
	}
	next, _ = model.Update(command())
	model = next.(Model)
	if model.busy || !model.nodeTestURLInput.Focused() || model.nodeTestURL != configured || strings.Contains(model.nodeTestURLError, replacement) {
		t.Fatalf("failed save did not preserve editor and redact error: %s", model.View())
	}
	fake.saveErr = nil
	next, command = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(Model)
	if command == nil {
		t.Fatal("Enter did not schedule the profile URL save")
	}
	next, _ = model.Update(command())
	model = next.(Model)
	if model.page != actionMenu || model.actionCtx != "group_nodes" || model.actionIndex != 1 || model.nodeTestURLInput.Focused() || model.nodeTestURL != replacement || len(fake.savedURLs) != 2 || fake.savedURLs[1] != replacement || fake.testCalls != 0 {
		t.Fatalf("save did not return to the same node list and cursor: %s", model.View())
	}
	view = model.View()
	if !strings.Contains(view, "new.example.test") || strings.Contains(view, "token=") {
		t.Fatalf("saved URL shown without expected redaction: %s", view)
	}

	next, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")})
	model = next.(Model)
	if model.nodeTestURLInput.Value() != replacement {
		t.Fatalf("reopened editor did not load the saved URL: %s", model.View())
	}
	model.nodeTestURLInput.SetValue("https://abandoned.example.test/health")
	next, command = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = next.(Model)
	if command != nil || model.nodeTestURLInput.Focused() || model.nodeTestURL != replacement || len(fake.savedURLs) != 2 || model.actionIndex != 1 {
		t.Fatalf("Esc did not discard the edit and preserve the node cursor: %s", model.View())
	}

	for _, key := range "tata" {
		next, command = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{key}})
		model = next.(Model)
		if command == nil {
			t.Fatalf("%c did not schedule a test", key)
		}
		_ = command()
		request := fake.testRequests[len(fake.testRequests)-1]
		if request.URL != "" || request.Metric != "delay" {
			t.Fatalf("%c did not defer to the saved profile URL: %+v", key, request)
		}
	}
	model.cancelNodeTest("")
}

func TestNodeListMetricIsCapturedWhenQueued(t *testing.T) {
	fake := &fakeTUIService{}
	model := New(fake)
	next, _ := model.enterLoadedGroup(app.Group{ID: "GLOBAL", NodeIDs: []domain.NodeID{"node-a", "node-b"}})
	model = next.(Model)
	press := func(key tea.KeyType, runes ...rune) tea.Cmd {
		t.Helper()
		next, command := model.Update(tea.KeyMsg{Type: key, Runes: runes})
		model = next.(Model)
		return command
	}
	press(tea.KeyTab)
	started := press(tea.KeyRunes, 't')().(nodeTestStartedMsg)
	request := fake.testRequests[0]
	if request.Metric != "download" || request.URL != "" {
		t.Fatalf("single test did not use the selected metric: %+v", request)
	}
	model.actionIndex = 1
	press(tea.KeyTab)
	press(tea.KeyRunes, 't')
	if len(model.nodeTestQueue) != 1 {
		t.Fatalf("single test was not queued: %+v", model.nodeTestQueue)
	}
	press(tea.KeyTab)
	press(tea.KeyTab)
	next, command := model.Update(switchNodeTestMsg{generation: started.generation, event: app.NodeTestEvent{Done: 1, Total: 1, Finished: true}, ok: true})
	model = next.(Model)
	_ = command()
	if request = fake.testRequests[1]; request.NodeID != "node-b" || request.Metric != "both" || request.URL != "" {
		t.Fatalf("queued test lost its metric: %+v", request)
	}
	_ = press(tea.KeyRunes, 'a')()
	if request = fake.testRequests[2]; request.Metric != "download" || request.URL != "" || request.NodeID != "" || request.Concurrency != 5 {
		t.Fatalf("batch did not use the selected metric: %+v", request)
	}
	model.cancelNodeTest("")
}

func TestNodeListKeepsLatencyAndDownloadResultsIndependent(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	model := New(&fakeTUIService{})
	model.now = func() time.Time { return now }
	next, _ := model.enterLoadedGroup(app.Group{
		ID: "GLOBAL", NodeIDs: []domain.NodeID{"node"},
		NodeStates: []app.GroupNodeState{{NodeID: "node", Testable: true, Latest: &app.NodeDelay{
			NodeID: "node", Status: app.NodeTestStatusSuccess, Delay: 48 * time.Millisecond, TestedAt: now.Add(-5 * time.Minute),
		}}},
	})
	model = next.(Model)
	model.mergeNodeTestResult(app.NodeDelay{NodeID: "node", DownloadStatus: app.NodeTestStatusSuccess, DownloadMBps: 12.34, DownloadTestedAt: now.Add(-2 * time.Minute)})
	if view := model.View(); !strings.Contains(view, "48ms · 5分钟前") || !strings.Contains(view, "12.34 MB/s · 2分钟前") {
		t.Fatalf("download result overwrote old latency or lost metric age: %s", view)
	}
	model.mergeNodeTestResult(app.NodeDelay{NodeID: "node", Status: app.NodeTestStatusFailed})
	if view := model.View(); !strings.Contains(view, "[延迟失败]") || !strings.Contains(view, "12.34 MB/s · 2分钟前") || !model.nodeResults["node"].TestedAt.IsZero() {
		t.Fatalf("latency failure overwrote good download result: %s", view)
	}
	model.width = 32
	if row := model.renderNodeListRow("node", true); !strings.Contains(row, "延迟失败") || !strings.Contains(row, "12.34 MB/s") || lipgloss.Width(row) > model.width {
		t.Fatalf("narrow list lost a result or wrapped: %s", row)
	}
}

func TestNodeListClearLatencyURL(t *testing.T) {
	const configured = "https://old.example.test/path"
	fake := &nodeSpeedTUIService{}
	next, _ := New(fake).enterLoadedGroup(app.Group{ID: "GLOBAL", TestURL: configured, NodeIDs: []domain.NodeID{"a", "b"}})
	model := next.(Model)
	model.actionIndex = 1
	press := func(key tea.KeyMsg) tea.Cmd {
		next, cmd := model.Update(key)
		model = next.(Model)
		return cmd
	}
	edit := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("u")}
	press(edit)
	press(tea.KeyMsg{Type: tea.KeyCtrlU})
	if model.nodeTestURLInput.Value() != "" || !strings.Contains(model.View(), "留空恢复默认") {
		t.Fatalf("missing reset hint after clearing: %s", model.View())
	}
	press(tea.KeyMsg{Type: tea.KeyEsc})
	if model.defaultNodeTestURL() != configured || len(fake.savedURLs) != 0 {
		t.Fatal("discarding a cleared URL reset the profile")
	}
	for i, input := range []string{"", "   "} {
		press(edit)
		model.nodeTestURLInput.SetValue(input)
		cmd := press(tea.KeyMsg{Type: tea.KeyEnter})
		if cmd == nil || len(fake.savedURLs) != i {
			t.Fatal("expected deferred reset")
		}
		next, _ := model.Update(cmd())
		model = next.(Model)
		if len(fake.savedURLs) != i+1 || fake.savedURLs[i] != "" || model.defaultNodeTestURL() != domain.DefaultNodeTestURL || model.actionIndex != 1 || model.nodeTestURLInput.Focused() || model.switchTestMessage != "已恢复默认延迟 URL" || fake.testCalls != 0 {
			t.Fatalf("unexpected reset state: %s", model.View())
		}
	}
	press(edit)
	if model.nodeTestURLInput.Value() != domain.DefaultNodeTestURL {
		t.Fatal("reopened editor did not show the built-in URL")
	}
}
