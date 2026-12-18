package tui

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/zhangjianyong66/mihomo-manager/internal/app"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
)

type nodeTestURLSavedMsg struct {
	url string
	err error
}

func newNodeTestURLInput() textinput.Model {
	input := textinput.New()
	input.Placeholder = "留空恢复默认"
	input.Width = nodeTestURLInputWidth(0)
	return input
}

func nodeTestURLInputWidth(width int) int {
	if width <= 0 {
		return 70
	}
	return max(1, min(70, width-14))
}

func (m Model) editNodeTestURL() (tea.Model, tea.Cmd) {
	m.nodeTestURLInput.Width = nodeTestURLInputWidth(m.width)
	m.nodeTestURLInput.SetValue(m.defaultNodeTestURL())
	m.nodeTestURLInput.CursorEnd()
	return m, m.nodeTestURLInput.Focus()
}

func (m *Model) closeNodeTestURLInput() {
	m.nodeTestURLInput.SetValue("")
	m.nodeTestURLInput.Blur()
	m.nodeTestURLError = ""
}

func (m Model) updateNodeTestURLInput(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.closeNodeTestURLInput()
		return m, nil
	case "enter", "ctrl+s":
		value := strings.TrimSpace(m.nodeTestURLInput.Value())
		if value != "" {
			if err := domain.ValidateNodeTestURL(value); err != nil {
				m.nodeTestURLError = err.Error()
				return m, nil
			}
		}
		m.nodeTestURLError = ""
		m.busy = true
		return m, saveNodeTestURLCmd(m.ctx, m.client, value)
	default:
		m.nodeTestURLError = ""
		var cmd tea.Cmd
		m.nodeTestURLInput, cmd = m.nodeTestURLInput.Update(msg)
		return m, cmd
	}
}

func saveNodeTestURLCmd(ctx context.Context, service Capabilities, value string) tea.Cmd {
	return func() tea.Msg {
		return nodeTestURLSavedMsg{url: value, err: service.SetNodeTestURL(ctx, "", value)}
	}
}

func (m Model) defaultNodeTestURL() string {
	if m.nodeTestURL != "" {
		return m.nodeTestURL
	}
	return domain.DefaultNodeTestURL
}

func (m *Model) cycleNodeTestMetric() {
	switch m.nodeTestMetric {
	case "delay":
		m.nodeTestMetric = "download"
	case "download":
		m.nodeTestMetric = "both"
	default:
		m.nodeTestMetric = "delay"
	}
}

func (m *Model) nodeTestRequest(nodeID domain.NodeID) app.NodeTestRequest {
	return app.NodeTestRequest{
		GroupID: domain.GroupID(m.currentGroupID), NodeID: nodeID, Metric: m.nodeTestMetric,
	}
}

func (m Model) renderNodeTestSettings() string {
	var lines []string
	if m.nodeTestURLInput.Focused() {
		controls := "Enter 保存档案 Esc 放弃 | 留空恢复默认"
		if m.width > 0 && lipgloss.Width(controls) > m.width-2 {
			controls = "Enter 保存 Esc 放弃"
		}
		lines = []string{"延迟 URL " + m.nodeTestURLInput.View(), fitFooter(controls, m.width)}
		if m.nodeTestURLError != "" {
			lines = append(lines, wrapDisplayText(m.nodeTestURLError, m.width-2))
		} else if m.busy {
			lines = append(lines, fitFooter("正在保存档案默认延迟 URL", m.width))
		}
	} else {
		metric := "双项"
		switch m.nodeTestMetric {
		case "delay":
			metric = "仅延迟"
		case "download":
			metric = "仅下载"
		}
		lines = []string{fitFooter("Tab 指标 "+metric+" | u 延迟 URL", m.width), fitFooter("默认 URL "+redactURL(m.defaultNodeTestURL()), m.width)}
	}
	return strings.Join(lines, "\n")
}

func (m Model) nodeTestSettingsRows() int {
	return strings.Count(m.renderNodeTestSettings(), "\n") + 1
}

func (m *Model) mergeNodeTestResult(result app.NodeDelay) {
	key := result.NodeID.String()
	current := m.nodeResults[key]
	current.NodeID = result.NodeID
	if result.Status != "" {
		current.Status = result.Status
		current.Delay = result.Delay
		current.TestedAt = result.TestedAt
	}
	if result.DownloadStatus != "" {
		current.DownloadStatus = result.DownloadStatus
		current.DownloadMBps = result.DownloadMBps
		current.DownloadTestedAt = result.DownloadTestedAt
	}
	m.nodeResults[key] = current
}

func (m Model) renderNodeTestResult(result app.NodeDelay) string {
	delay := "未测速"
	switch result.Status {
	case app.NodeTestStatusSuccess:
		delay = fmt.Sprintf("%dms", result.Delay.Milliseconds())
	case app.NodeTestStatusFailed:
		delay = "延迟失败"
	}
	delayWithAge := delay
	if result.Status != "" && !result.TestedAt.IsZero() {
		delayWithAge += " · " + relativeTestTime(m.clockNow(), result.TestedAt)
	}
	download := "下载未测"
	switch result.DownloadStatus {
	case app.NodeTestStatusSuccess:
		download = fmt.Sprintf("%.2f MB/s", result.DownloadMBps)
	case app.NodeTestStatusFailed:
		download = "下载失败"
	}
	downloadWithAge := download
	if result.DownloadStatus != "" && !result.DownloadTestedAt.IsZero() {
		downloadWithAge += " · " + relativeTestTime(m.clockNow(), result.DownloadTestedAt)
	}
	status := fmt.Sprintf("[%s] [%s]", delayWithAge, downloadWithAge)
	if m.width <= 0 || lipgloss.Width(status) <= m.width-7 {
		return status
	}
	if result.DownloadStatus == "" {
		status = fmt.Sprintf("[%s] [未测]", delayWithAge)
		if lipgloss.Width(status) <= m.width-7 {
			return status
		}
	}
	return fmt.Sprintf("[%s] [%s]", delay, download)
}

var nodeTestURLInError = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

func redactNodeTestError(err error) string {
	return nodeTestURLInError.ReplaceAllStringFunc(err.Error(), redactURL)
}
