package mihomo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
)

type Client struct {
	paths             config.Paths
	http              *http.Client
	openDownloadProbe func(context.Context) (nodeDownloadProbe, error)
}

const defaultSubscriptionTransactionTimeout = 40 * time.Second

var ErrSubscriptionRestoreFailed = errors.New("subscription update restore failed")

type RouteRuleTarget string

const (
	RouteRuleDirect RouteRuleTarget = "direct"
	RouteRuleProxy  RouteRuleTarget = "proxy"
)

type RouteRules struct {
	Direct []string `json:"direct" yaml:"direct"`
	Proxy  []string `json:"proxy" yaml:"proxy"`
}

func New(paths config.Paths) *Client {
	return &Client{
		paths: paths,
		http:  &http.Client{Timeout: 8 * time.Second},
		openDownloadProbe: func(ctx context.Context) (nodeDownloadProbe, error) {
			return newDownloadProbe(ctx, paths)
		},
	}
}

func (c *Client) ServiceStatus() string {
	out, err := exec.Command("pgrep", "-f", "mihomo.*-f.*config.yaml").Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return "running"
	}
	return "stopped"
}

func (c *Client) Start() error {
	cmd := c.startCommand()
	logFile, err := os.OpenFile(c.paths.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	return cmd.Start()
}

func (c *Client) startCommand() *exec.Cmd {
	cmd := exec.Command(c.paths.MihomoBin, "-d", c.paths.ConfigDir, "-f", c.paths.ConfigFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

func (c *Client) Stop() error {
	return exec.Command("pkill", "-f", "mihomo.*-f.*config.yaml").Run()
}

func (c *Client) Restart() error {
	_ = c.Stop()
	time.Sleep(500 * time.Millisecond)
	return c.Start()
}

func (c *Client) Reload() error {
	return c.ReloadContext(context.Background())
}

func (c *Client) ReloadContext(ctx context.Context) error {
	_, err := c.callContext(ctx, http.MethodPut, "/configs?force=true", bytes.NewBufferString(`{"path":"`+c.paths.ConfigFile+`"}`))
	return err
}

func (c *Client) TestConfig() error {
	return c.TestConfigContext(context.Background())
}

func (c *Client) TestConfigContext(ctx context.Context) error {
	if strings.TrimSpace(c.paths.MihomoBin) == "" {
		return errors.New("MIHOMO_BIN is empty")
	}
	configDir := c.paths.ConfigDir
	if configDir == "" {
		configDir = filepath.Dir(c.paths.ConfigFile)
	}
	return exec.CommandContext(ctx, c.paths.MihomoBin, "-t", "-d", configDir, "-f", c.paths.ConfigFile).Run()
}

func (c *Client) Proxies() (map[string]any, error) {
	body, err := c.call(http.MethodGet, "/proxies", nil)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	err = json.Unmarshal(body, &data)
	return data, err
}

func (c *Client) GlobalNodes() ([]string, error) {
	body, err := c.call(http.MethodGet, "/proxies/GLOBAL", nil)
	if err != nil {
		return nil, err
	}
	var v struct {
		All []string `json:"all"`
	}
	if err = json.Unmarshal(body, &v); err != nil {
		return nil, err
	}

	// 过滤掉代理组名称，只保留实际节点
	proxies, _ := c.Proxies()
	pmap := map[string]any{}
	if proxies != nil {
		if ps, ok := proxies["proxies"].(map[string]any); ok {
			pmap = ps
		}
	}
	groupTypes := map[string]bool{
		"Selector": true, "URLTest": true, "Fallback": true, "LoadBalance": true,
		"Direct": true, "Reject": true, "RejectDrop": true, "Pass": true, "Compatible": true,
	}
	out := make([]string, 0, len(v.All))
	for _, name := range v.All {
		if raw, ok := pmap[name].(map[string]any); ok {
			if t, ok2 := raw["type"].(string); ok2 && groupTypes[t] {
				continue
			}
		}
		out = append(out, name)
	}
	return out, nil
}

func (c *Client) CurrentNode() (string, error) {
	body, err := c.call(http.MethodGet, "/proxies/GLOBAL", nil)
	if err != nil {
		return "", err
	}
	var v struct {
		Now string `json:"now"`
	}
	if err = json.Unmarshal(body, &v); err != nil {
		return "", err
	}
	return v.Now, nil
}

func (c *Client) SwitchNode(name string) error {
	payload := map[string]string{"name": name}
	b, _ := json.Marshal(payload)
	_, err := c.call(http.MethodPut, "/proxies/GLOBAL", bytes.NewBuffer(b))
	return err
}

type NodeDelay struct {
	Name             string
	Delay            int
	Status           NodeTestStatus
	TestedAt         time.Time
	DownloadMBps     float64
	DownloadStatus   NodeTestStatus
	DownloadTestedAt time.Time
}

type ProxyGroup struct {
	Name       string
	Type       string
	Now        string
	All        []string
	NodeStates []ProxyNodeState
}

type NodeTestEvent struct {
	Done     int
	Total    int
	Result   *NodeDelay
	Err      error
	Finished bool
}

type LogEvent struct {
	Line     string
	Err      error
	Finished bool
}

type RouteDiagnosisResult struct {
	Input       string
	Host        string
	MatchedRule string
	Target      string
	CurrentNode string
	Confidence  string
	Note        string
}

func (c *Client) ListSelectableGroups() ([]ProxyGroup, error) {
	proxies, err := c.Proxies()
	if err != nil {
		return nil, err
	}
	pmap, _ := proxies["proxies"].(map[string]any)
	if pmap == nil {
		return []ProxyGroup{}, nil
	}
	allowed := map[string]bool{
		"Selector": true, "URLTest": true, "Fallback": true, "LoadBalance": true, "Compatible": true, "Pass": true,
	}
	out := make([]ProxyGroup, 0)
	for name, raw := range pmap {
		pm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := pm["type"].(string)
		if !allowed[typ] {
			continue
		}
		now, _ := pm["now"].(string)
		all := anyToStrings(pm["all"])
		if len(all) == 0 {
			continue
		}
		out = append(out, ProxyGroup{Name: name, Type: typ, Now: now, All: all})
	}
	sort.Slice(out, func(i, j int) bool {
		ai := strings.EqualFold(out[i].Name, "GLOBAL")
		aj := strings.EqualFold(out[j].Name, "GLOBAL")
		if ai != aj {
			return ai
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (c *Client) DiagnoseRoute(input string) (RouteDiagnosisResult, error) {
	host := normalizeDomain(input)
	if strings.Contains(input, "://") {
		if u, err := url.Parse(strings.TrimSpace(input)); err == nil && u.Host != "" {
			host = u.Hostname()
		}
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return RouteDiagnosisResult{}, fmt.Errorf("invalid input: %s", input)
	}
	cfg, err := c.readConfigMap()
	if err != nil {
		return RouteDiagnosisResult{}, err
	}
	rules := anyToStrings(cfg["rules"])
	res := RouteDiagnosisResult{Input: input, Host: host, Confidence: "high"}
	for _, r := range rules {
		rule := strings.TrimSpace(strings.Trim(r, "\""))
		parts := strings.Split(rule, ",")
		if len(parts) < 2 {
			continue
		}
		tp := strings.ToUpper(strings.TrimSpace(parts[0]))
		switch tp {
		case "DOMAIN":
			if len(parts) >= 3 && strings.EqualFold(strings.TrimSpace(parts[1]), host) {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
			}
		case "DOMAIN-SUFFIX":
			if len(parts) >= 3 {
				suffix := strings.ToLower(strings.Trim(strings.TrimSpace(parts[1]), "."))
				if host == suffix || strings.HasSuffix(host, "."+suffix) {
					res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
				}
			}
		case "DOMAIN-WILDCARD":
			if len(parts) >= 3 && wildcardDomainMatch(strings.TrimSpace(parts[1]), host) {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
			}
		case "GEOSITE":
			// v1: conservative CN heuristic
			if len(parts) >= 3 && strings.EqualFold(strings.TrimSpace(parts[1]), "CN") && isCNLikeDomain(host) {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
				res.Confidence = "medium"
				res.Note = "GEOSITE,CN uses heuristic in v1"
			}
		case "GEOIP":
			// domain-level diagnosis can't resolve GEOIP accurately without DNS result
			if len(parts) >= 3 && strings.EqualFold(strings.TrimSpace(parts[1]), "CN") && isCNLikeDomain(host) {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
				res.Confidence = "low"
				res.Note = "GEOIP,CN diagnosis is approximate without DNS resolution"
			}
		case "RULE-SET":
			if len(parts) >= 3 {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[2])
				res.Confidence = "low"
				res.Note = "RULE-SET membership cannot be proven statically; use live connections as the source of truth"
			}
		case "MATCH":
			if len(parts) >= 2 {
				res.MatchedRule, res.Target = rule, strings.TrimSpace(parts[1])
			}
		}
		if res.Target != "" {
			break
		}
	}
	if res.Target == "" {
		return RouteDiagnosisResult{
			Input: input, Host: host, Confidence: "low",
			Note: "No supported rule matched (v1 supports DOMAIN/DOMAIN-SUFFIX/DOMAIN-WILDCARD/GEOSITE,GEOIP,MATCH)",
		}, nil
	}
	if up := strings.ToUpper(res.Target); up == "DIRECT" || up == "REJECT" {
		res.CurrentNode = up
		return res, nil
	}
	if now, err := c.CurrentNodeForTarget(res.Target); err == nil {
		res.CurrentNode = now
	} else {
		res.Note = strings.TrimSpace(strings.TrimSpace(res.Note) + " failed to query current node")
	}
	return res, nil
}

func (c *Client) CurrentNodeForTarget(target string) (string, error) {
	body, err := c.call(http.MethodGet, "/proxies/"+url.PathEscape(target), nil)
	if err != nil {
		return "", err
	}
	var v struct {
		Now string `json:"now"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", err
	}
	if strings.TrimSpace(v.Now) == "" {
		return target, nil
	}
	return v.Now, nil
}

func (c *Client) GroupNodes(group string) ([]string, string, error) {
	return c.GroupNodesContext(context.Background(), group)
}

func (c *Client) GroupNodesContext(ctx context.Context, group string) ([]string, string, error) {
	body, err := c.callContext(ctx, http.MethodGet, "/proxies/"+url.PathEscape(group), nil)
	if err != nil {
		return nil, "", err
	}
	var v struct {
		Now string `json:"now"`
		All []any  `json:"all"`
	}
	if err = json.Unmarshal(body, &v); err != nil {
		return nil, "", err
	}
	nodes := dedupNonEmpty(anyToStrings(v.All))
	return nodes, strings.TrimSpace(v.Now), nil
}

func (c *Client) SwitchNodeInGroup(group, node string) error {
	return c.SwitchNodeInGroupContext(context.Background(), group, node)
}

func (c *Client) SwitchNodeInGroupContext(ctx context.Context, group, node string) error {
	payload := map[string]string{"name": node}
	b, _ := json.Marshal(payload)
	_, err := c.callContext(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), bytes.NewBuffer(b))
	return err
}

func (c *Client) TestNodes(concurrency int) ([]NodeDelay, error) {
	res := make([]NodeDelay, 0)
	for event := range c.TestNodesStream(concurrency, 120) {
		if event.Err != nil {
			return nil, event.Err
		}
		if event.Result != nil && event.Result.Status == NodeTestStatusSuccess {
			res = append(res, *event.Result)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Delay < res[j].Delay })
	return res, nil
}

func (c *Client) TestNodesStream(concurrency, maxProbeNodes int) <-chan NodeTestEvent {
	return c.TestNodesStreamWithStop(concurrency, maxProbeNodes, nil)
}

func (c *Client) TestNodesStreamWithStop(concurrency, maxProbeNodes int, stop <-chan struct{}, options ...NodeTestOptions) <-chan NodeTestEvent {
	return c.testNodesStreamWithStop("", concurrency, maxProbeNodes, stop, options)
}

func (c *Client) TestGroupNodesStreamWithStop(group string, concurrency, maxProbeNodes int, stop <-chan struct{}, options ...NodeTestOptions) <-chan NodeTestEvent {
	return c.testNodesStreamWithStop(group, concurrency, maxProbeNodes, stop, options)
}

func isStopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func dedupNonEmpty(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (c *Client) SaveSubscriptionURL(v string) error {
	return os.WriteFile(c.paths.SubscriptionURL, []byte(strings.TrimSpace(v)+"\n"), 0644)
}

func (c *Client) ReadSubscriptionURL() (string, error) {
	b, err := os.ReadFile(c.paths.SubscriptionURL)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

type SubscriptionUpdateResult struct {
	Warnings            []string
	Reloaded            bool
	previous            []groupSelection
	transactionDeadline time.Time
}

func (r SubscriptionUpdateResult) TransactionDeadline() time.Time {
	return r.transactionDeadline
}

type groupSelection struct {
	Group    string
	Selected string
}

func (c *Client) UpdateSubscription() error {
	_, err := c.UpdateSubscriptionWithResult()
	return err
}

func (c *Client) UpdateSubscriptionWithResult() (SubscriptionUpdateResult, error) {
	return c.UpdateSubscriptionWithResultContext(context.Background())
}

func (c *Client) UpdateSubscriptionWithResultContext(ctx context.Context) (SubscriptionUpdateResult, error) {
	return c.updateSubscription(ctx, nil)
}

func (c *Client) UpdateSubscriptionWithRuntimeContext(ctx context.Context, running bool) (SubscriptionUpdateResult, error) {
	return c.updateSubscription(ctx, &running)
}

func (c *Client) updateSubscription(ctx context.Context, running *bool) (SubscriptionUpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SubscriptionUpdateResult{}, err
	}
	urlValue, err := c.ReadSubscriptionURL()
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}
	oldCfg, err := c.readConfigMap()
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}
	routeRules, err := c.routeRules(oldCfg)
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}
	policy, err := ParseRoutingPolicyWithRules(oldCfg, routeRules)
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}
	var selections []groupSelection
	if running == nil || *running {
		selections, err = c.captureManagedSelectionsContext(ctx)
		if err != nil {
			return SubscriptionUpdateResult{}, err
		}
	}
	body, err := c.downloadSubscriptionWithRetry(ctx, urlValue, 3)
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}

	subscriptionCfg, err := parseSubscriptionConfig(body)
	if err != nil {
		return SubscriptionUpdateResult{}, err
	}
	proxyNames := subscriptionProxyNames(subscriptionCfg)
	if len(proxyNames) == 0 {
		return SubscriptionUpdateResult{}, errors.New("subscription contains no usable proxies")
	}

	cfg := cloneStringMap(oldCfg)
	cfg["proxies"] = cloneYAMLValue(subscriptionCfg["proxies"])
	if providers, ok := subscriptionCfg["proxy-providers"]; ok {
		cfg["proxy-providers"] = cloneYAMLValue(providers)
	} else {
		delete(cfg, "proxy-providers")
	}
	delete(cfg, "port")
	cfg["mixed-port"] = anyOrDefault(oldCfg["mixed-port"], 7890)
	cfg["socks-port"] = anyOrDefault(oldCfg["socks-port"], 7891)
	cfg["external-controller"] = anyOrDefault(oldCfg["external-controller"], "127.0.0.1:9090")
	cfg["proxy-groups"] = []any{
		map[string]any{"name": ProxyGroupName, "type": "select", "proxies": stringsToAny(proxyNames)},
		map[string]any{"name": DirectGroupName, "type": "select", "proxies": []any{"DIRECT"}},
	}
	if err := ApplyRoutingPolicy(cfg, policy, c.paths); err != nil {
		return SubscriptionUpdateResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SubscriptionUpdateResult{}, err
	}
	commitCtx, cancel := subscriptionCommitContext(ctx)
	defer cancel()
	if err := c.writeValidatedConfigMapContext(commitCtx, cfg); err != nil {
		return SubscriptionUpdateResult{}, err
	}

	commitDeadline, _ := commitCtx.Deadline()
	result := SubscriptionUpdateResult{
		Warnings: append([]string(nil), policy.Warnings...), previous: append([]groupSelection(nil), selections...),
		transactionDeadline: commitDeadline,
	}
	shouldReload := len(selections) > 0 || running != nil && *running
	if !shouldReload {
		return result, nil
	}
	if err := c.ReloadContext(commitCtx); err != nil {
		return SubscriptionUpdateResult{}, c.rollbackSubscriptionUpdate(selections, fmt.Errorf("reload updated subscription: %w", err))
	}
	result.Reloaded = true
	for _, selection := range selections {
		desired := selection.Selected
		if !selectionExists(selection.Group, desired, proxyNames) {
			desired = deterministicFallback(proxyNames)
			result.Warnings = append(result.Warnings, fmt.Sprintf("组 %s 原节点 %q 已消失，已回退到 %q", selection.Group, selection.Selected, desired))
		}
		if err := c.SwitchNodeInGroupContext(commitCtx, selection.Group, desired); err != nil {
			return SubscriptionUpdateResult{}, c.rollbackSubscriptionUpdate(selections, fmt.Errorf("restore selection for %s: %w", selection.Group, err))
		}
	}
	return result, nil
}

func (c *Client) captureManagedSelectionsContext(ctx context.Context) ([]groupSelection, error) {
	if strings.TrimSpace(c.paths.APIAddr) == "" {
		return nil, nil
	}
	result := make([]groupSelection, 0, 2)
	for _, group := range []string{"GLOBAL", ProxyGroupName} {
		_, selected, err := c.GroupNodesContext(ctx, group)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil && selected != "" {
			result = append(result, groupSelection{Group: group, Selected: selected})
		}
	}
	return result, nil
}

func (c *Client) rollbackSubscriptionUpdate(selections []groupSelection, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultSubscriptionTransactionTimeout)
	defer cancel()
	restoreErr := c.RestoreConfig()
	if restoreErr == nil {
		restoreErr = c.ReloadContext(ctx)
	}
	if restoreErr == nil {
		for _, selection := range selections {
			if err := c.SwitchNodeInGroupContext(ctx, selection.Group, selection.Selected); err != nil {
				restoreErr = errors.Join(restoreErr, err)
			}
		}
	}
	if restoreErr != nil {
		return errors.Join(ErrSubscriptionRestoreFailed, cause, fmt.Errorf("restore previous subscription state: %w", restoreErr))
	}
	return cause
}

func (c *Client) RestoreSubscriptionUpdate(ctx context.Context, result SubscriptionUpdateResult) error {
	if !result.Reloaded {
		return nil
	}
	if err := c.ReloadContext(ctx); err != nil {
		return errors.Join(ErrSubscriptionRestoreFailed, fmt.Errorf("reload restored subscription config: %w", err))
	}
	for _, selection := range result.previous {
		if err := c.SwitchNodeInGroupContext(ctx, selection.Group, selection.Selected); err != nil {
			return errors.Join(ErrSubscriptionRestoreFailed, fmt.Errorf("restore selection for %s: %w", selection.Group, err))
		}
	}
	return nil
}

func subscriptionProxyNames(cfg map[string]any) []string {
	proxies, _ := cfg["proxies"].([]any)
	names := make([]string, 0, len(proxies))
	for _, value := range proxies {
		proxy, ok := value.(map[string]any)
		if !ok {
			continue
		}
		name, _ := proxy["name"].(string)
		name = strings.TrimSpace(name)
		if name != "" && !strings.EqualFold(name, "DIRECT") && !strings.EqualFold(name, "REJECT") {
			names = append(names, name)
		}
	}
	return dedupNonEmpty(names)
}

func stringsToAny(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = value
	}
	return result
}

func selectionExists(group, selected string, proxies []string) bool {
	for _, candidate := range proxies {
		if candidate == selected {
			return true
		}
	}
	return group == "GLOBAL" && (selected == ProxyGroupName || selected == DirectGroupName)
}

func deterministicFallback(proxies []string) string {
	candidates := append([]string(nil), proxies...)
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func parseSubscriptionConfig(body []byte) (map[string]any, error) {
	if proxies, ok, err := parseURIProxies(body); ok {
		if err != nil {
			return nil, err
		}
		return map[string]any{"proxies": proxies}, nil
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(body, &cfg); err != nil {
		return nil, fmt.Errorf("parse subscription config failed: %w", err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	return cfg, nil
}

func parseURIProxies(body []byte) ([]any, bool, error) {
	lines := subscriptionLines(string(body))
	foundURI := false
	proxies := make([]any, 0)
	errs := make([]string, 0)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !isProxyURI(line) {
			continue
		}
		foundURI = true
		proxy, err := parseProxyURI(line)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		proxies = append(proxies, proxy)
	}
	if !foundURI {
		return nil, false, nil
	}
	if len(proxies) == 0 {
		return nil, true, fmt.Errorf("parse subscription URI failed: %s", strings.Join(errs, "; "))
	}
	return proxies, true, nil
}

func subscriptionLines(content string) []string {
	raw := strings.TrimSpace(content)
	if decoded, ok := decodeSubscriptionBase64(raw); ok && containsProxyURI(decoded) {
		raw = decoded
	}
	return strings.Split(raw, "\n")
}

func decodeSubscriptionBase64(s string) (string, bool) {
	compact := strings.Join(strings.Fields(s), "")
	if compact == "" {
		return "", false
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		b, err := enc.DecodeString(compact)
		if err == nil {
			return string(b), true
		}
	}
	return "", false
}

func containsProxyURI(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if isProxyURI(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

func isProxyURI(s string) bool {
	return strings.HasPrefix(s, "vless://") ||
		strings.HasPrefix(s, "vmess://") ||
		strings.HasPrefix(s, "trojan://") ||
		strings.HasPrefix(s, "ss://")
}

func parseProxyURI(raw string) (map[string]any, error) {
	switch {
	case strings.HasPrefix(raw, "vless://"):
		return parseVLESSURI(raw)
	case strings.HasPrefix(raw, "vmess://"):
		return parseVMessURI(raw)
	case strings.HasPrefix(raw, "trojan://"):
		return parseTrojanURI(raw)
	case strings.HasPrefix(raw, "ss://"):
		return parseSSURI(raw)
	default:
		return nil, fmt.Errorf("unsupported proxy URI: %s", truncate(raw, 32))
	}
}

func parseVLESSURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	port, err := uriPort(u, 443)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	proxy := map[string]any{
		"name":   uriName(u),
		"type":   "vless",
		"server": u.Hostname(),
		"port":   port,
		"uuid":   u.User.Username(),
		"cipher": "auto",
		"udp":    true,
	}
	switch q.Get("type") {
	case "ws":
		proxy["network"] = "ws"
		host := q.Get("host")
		if host == "" {
			host = u.Hostname()
		}
		proxy["ws-opts"] = map[string]any{
			"path":    defaultString(q.Get("path"), "/"),
			"headers": map[string]any{"Host": host},
		}
	case "grpc":
		proxy["network"] = "grpc"
		proxy["grpc-opts"] = map[string]any{"grpc-service-name": defaultString(q.Get("serviceName"), q.Get("path"))}
	case "tcp":
		proxy["network"] = "tcp"
	}
	switch q.Get("security") {
	case "tls":
		proxy["tls"] = true
		proxy["servername"] = defaultString(q.Get("sni"), u.Hostname())
	case "reality":
		proxy["tls"] = true
		proxy["servername"] = defaultString(q.Get("sni"), u.Hostname())
		proxy["reality-opts"] = map[string]any{"public-key": q.Get("pbk"), "short-id": q.Get("sid")}
		proxy["client-fingerprint"] = defaultString(q.Get("fp"), "chrome")
	}
	if flow := q.Get("flow"); flow != "" {
		proxy["flow"] = flow
	}
	return proxy, validateProxy(proxy)
}

func parseVMessURI(raw string) (map[string]any, error) {
	encoded := strings.TrimPrefix(raw, "vmess://")
	decoded, err := decodeBase64Payload(encoded)
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(decoded, &cfg); err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(fmt.Sprint(cfg["port"]))
	if err != nil {
		return nil, err
	}
	alterID, _ := strconv.Atoi(defaultString(fmt.Sprint(cfg["aid"]), "0"))
	proxy := map[string]any{
		"name":    defaultString(fmt.Sprint(cfg["ps"]), "未命名节点"),
		"type":    "vmess",
		"server":  fmt.Sprint(cfg["add"]),
		"port":    port,
		"uuid":    fmt.Sprint(cfg["id"]),
		"cipher":  defaultString(fmt.Sprint(cfg["scy"]), "auto"),
		"alterId": alterID,
		"udp":     true,
	}
	if fmt.Sprint(cfg["tls"]) == "tls" {
		proxy["tls"] = true
		proxy["servername"] = defaultString(fmt.Sprint(cfg["host"]), fmt.Sprint(cfg["add"]))
	}
	if fmt.Sprint(cfg["net"]) == "ws" {
		proxy["network"] = "ws"
		proxy["ws-opts"] = map[string]any{
			"path":    defaultString(fmt.Sprint(cfg["path"]), "/"),
			"headers": map[string]any{"Host": defaultString(fmt.Sprint(cfg["host"]), fmt.Sprint(cfg["add"]))},
		}
	}
	return proxy, validateProxy(proxy)
}

func parseTrojanURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	port, err := uriPort(u, 443)
	if err != nil {
		return nil, err
	}
	proxy := map[string]any{
		"name":             uriName(u),
		"type":             "trojan",
		"server":           u.Hostname(),
		"port":             port,
		"password":         u.User.Username(),
		"udp":              true,
		"skip-cert-verify": false,
	}
	if sni := u.Query().Get("sni"); sni != "" {
		proxy["sni"] = sni
	}
	return proxy, validateProxy(proxy)
}

func parseSSURI(raw string) (map[string]any, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	port, err := uriPort(u, 8388)
	if err != nil {
		return nil, err
	}
	user := u.User.Username()
	if password, ok := u.User.Password(); ok {
		user += ":" + password
	}
	if !strings.Contains(user, ":") {
		decoded, err := decodeBase64Payload(user)
		if err != nil {
			return nil, err
		}
		user = string(decoded)
	}
	parts := strings.SplitN(user, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid ss user info: %s", truncate(raw, 32))
	}
	proxy := map[string]any{
		"name":     uriName(u),
		"type":     "ss",
		"server":   u.Hostname(),
		"port":     port,
		"cipher":   parts[0],
		"password": parts[1],
		"udp":      true,
	}
	return proxy, validateProxy(proxy)
}

func decodeBase64Payload(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, fmt.Errorf("invalid base64 payload")
}

func uriPort(u *url.URL, fallback int) (int, error) {
	if u.Hostname() == "" {
		return 0, fmt.Errorf("missing host: %s", truncate(u.String(), 32))
	}
	if u.Port() == "" {
		return fallback, nil
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return 0, err
	}
	return port, nil
}

func uriName(u *url.URL) string {
	name := u.Fragment
	if decoded, err := url.QueryUnescape(name); err == nil {
		name = decoded
	}
	if name == "" {
		name = u.Hostname()
	}
	return name
}

func validateProxy(proxy map[string]any) error {
	for _, key := range []string{"name", "type", "server"} {
		if strings.TrimSpace(fmt.Sprint(proxy[key])) == "" {
			return fmt.Errorf("missing %s in proxy", key)
		}
	}
	if port, ok := proxy["port"].(int); !ok || port <= 0 {
		return fmt.Errorf("invalid port in proxy %s", proxy["name"])
	}
	return nil
}

func defaultString(v, fallback string) string {
	if v == "" || v == "<nil>" {
		return fallback
	}
	return v
}

func anyOrDefault(v any, fallback any) any {
	if v == nil {
		return fallback
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		return fallback
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func subscriptionCommitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), defaultSubscriptionTransactionTimeout)
}

func (c *Client) downloadSubscriptionWithRetry(ctx context.Context, urlValue string, attempts int) ([]byte, error) {
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	var lastData []byte
	noProxyClient := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	defer noProxyClient.CloseIdleConnections()
	for i := 1; i <= attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, urlValue, nil)
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("User-Agent", "mihomo-manager/mm")
		resp, err := noProxyClient.Do(req)
		if err != nil {
			lastErr = err
		} else {
			func() {
				defer resp.Body.Close()
				if resp.StatusCode >= 400 {
					lastErr = fmt.Errorf("subscription download failed: %s", resp.Status)
					return
				}
				b, readErr := io.ReadAll(resp.Body)
				if readErr != nil {
					lastErr = readErr
					return
				}
				lastErr = nil
				lastData = b
			}()
			if lastErr == nil {
				return lastData, nil
			}
		}
		if i < attempts {
			timer := time.NewTimer(time.Duration(i) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, fmt.Errorf("subscription download failed after %d attempts: %w", attempts, lastErr)
}

func (c *Client) BackupConfig() error {
	b, err := os.ReadFile(c.paths.ConfigFile)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, statErr := os.Stat(c.paths.ConfigFile); statErr == nil {
		mode = info.Mode().Perm()
	}
	return writeFileAtomic(c.paths.BackupFile, b, mode)
}

func (c *Client) RestoreConfig() error {
	b, err := os.ReadFile(c.paths.BackupFile)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, statErr := os.Stat(c.paths.ConfigFile); statErr == nil {
		mode = info.Mode().Perm()
	}
	return writeFileAtomic(c.paths.ConfigFile, b, mode)
}

func (c *Client) TailLogs(lines int) (string, error) {
	if lines <= 0 {
		lines = 50
	}
	b, err := os.ReadFile(c.paths.LogFile)
	if err != nil {
		return "", err
	}
	all := strings.Split(string(b), "\n")
	start := 0
	if len(all) > lines {
		start = len(all) - lines
	}
	return strings.Join(all[start:], "\n"), nil
}

func (c *Client) TailLogsStreamWithStop(initialLines int, stop <-chan struct{}) <-chan LogEvent {
	ch := make(chan LogEvent, 128)
	go func() {
		defer close(ch)
		if initialLines <= 0 {
			initialLines = 50
		}
		initial, offset, err := readTailWithOffset(c.paths.LogFile, initialLines)
		if err != nil {
			ch <- LogEvent{Err: err, Finished: true}
			return
		}
		for _, line := range initial {
			if line == "" {
				continue
			}
			if !sendLogEvent(stop, ch, LogEvent{Line: line}) {
				return
			}
		}
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			if isStopped(stop) {
				_ = sendLogEvent(stop, ch, LogEvent{Finished: true})
				return
			}
			<-ticker.C
			lines, newOffset, readErr := readAppendedLines(c.paths.LogFile, offset)
			if readErr != nil {
				_ = sendLogEvent(stop, ch, LogEvent{Err: readErr, Finished: true})
				return
			}
			offset = newOffset
			for _, line := range lines {
				if line == "" {
					continue
				}
				if !sendLogEvent(stop, ch, LogEvent{Line: line}) {
					return
				}
			}
		}
	}()
	return ch
}

func sendLogEvent(stop <-chan struct{}, output chan<- LogEvent, value LogEvent) bool {
	if stop == nil {
		output <- value
		return true
	}
	select {
	case output <- value:
		return true
	case <-stop:
		return false
	}
}

func readTailWithOffset(path string, lines int) ([]string, int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	all := strings.Split(string(b), "\n")
	start := 0
	if len(all) > lines {
		start = len(all) - lines
	}
	out := all[start:]
	return out, int64(len(b)), nil
}

func readAppendedLines(path string, offset int64) ([]string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, offset, err
	}
	// handle log truncation/rotation in-place
	if st.Size() < offset {
		offset = 0
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	sc := bufio.NewScanner(f)
	lines := make([]string, 0, 32)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if sc.Err() != nil {
		return nil, offset, sc.Err()
	}
	return lines, st.Size(), nil
}

func (c *Client) OpenConfigEditor() error {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command(editor, c.paths.ConfigFile)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (c *Client) AddWhitelist(domain string) error {
	return c.AddRouteRule(RouteRuleDirect, domain)
}

func (c *Client) RemoveWhitelist(domain string) error {
	return c.RemoveRouteRule(RouteRuleDirect, domain)
}

func (c *Client) AddRouteRule(target RouteRuleTarget, value string) error {
	cfg, err := c.readConfigMap()
	if err != nil {
		return err
	}
	rules, err := c.routeRules(cfg)
	if err != nil {
		return err
	}
	normalized, err := normalizeRouteRule(value)
	if err != nil {
		return err
	}
	if target == RouteRuleDirect {
		if containsRouteRule(rules.Proxy, normalized) {
			return fmt.Errorf("route rule %q already routes through proxy", normalized)
		}
		rules.Direct = normalizeRouteRuleList(append(rules.Direct, normalized))
	} else if target == RouteRuleProxy {
		if containsRouteRule(rules.Direct, normalized) {
			return fmt.Errorf("route rule %q already routes directly", normalized)
		}
		rules.Proxy = normalizeRouteRuleList(append(rules.Proxy, normalized))
	} else {
		return fmt.Errorf("unknown route rule target %q", target)
	}
	return c.applyRouteRules(cfg, rules)
}

func (c *Client) ListWhitelist() ([]string, error) {
	cfg, err := c.readConfigMap()
	if err != nil {
		return nil, err
	}
	rules, err := c.routeRules(cfg)
	return rules.Direct, err
}

func (c *Client) RemoveRouteRule(target RouteRuleTarget, value string) error {
	cfg, err := c.readConfigMap()
	if err != nil {
		return err
	}
	rules, err := c.routeRules(cfg)
	if err != nil {
		return err
	}
	normalized, err := normalizeRouteRule(value)
	if err != nil {
		return err
	}
	previous := rules
	if target == RouteRuleDirect {
		rules.Direct = removeRouteRule(rules.Direct, normalized)
	} else if target == RouteRuleProxy {
		rules.Proxy = removeRouteRule(rules.Proxy, normalized)
	} else {
		return fmt.Errorf("unknown route rule target %q", target)
	}
	stripManagedRouteRules(cfg, previous)
	return c.applyRouteRules(cfg, rules)
}

func (c *Client) EditRouteRule(target RouteRuleTarget, oldValue, value string) error {
	cfg, err := c.readConfigMap()
	if err != nil {
		return err
	}
	rules, err := c.routeRules(cfg)
	if err != nil {
		return err
	}
	oldRule, err := normalizeRouteRule(oldValue)
	if err != nil {
		return err
	}
	newRule, err := normalizeRouteRule(value)
	if err != nil {
		return err
	}
	previous := rules
	if target == RouteRuleDirect {
		rules.Direct = append(removeRouteRule(rules.Direct, oldRule), newRule)
		rules.Direct = normalizeRouteRuleList(rules.Direct)
		if containsRouteRule(rules.Proxy, newRule) {
			return fmt.Errorf("route rule %q already routes through proxy", newRule)
		}
	} else if target == RouteRuleProxy {
		rules.Proxy = append(removeRouteRule(rules.Proxy, oldRule), newRule)
		rules.Proxy = normalizeRouteRuleList(rules.Proxy)
		if containsRouteRule(rules.Direct, newRule) {
			return fmt.Errorf("route rule %q already routes directly", newRule)
		}
	} else {
		return fmt.Errorf("unknown route rule target %q", target)
	}
	stripManagedRouteRules(cfg, previous)
	return c.applyRouteRules(cfg, rules)
}

func (c *Client) ListRouteRules() (RouteRules, error) {
	cfg, err := c.readConfigMap()
	if err != nil {
		return RouteRules{}, err
	}
	return c.routeRules(cfg)
}

// ReadRoutingPolicy inspects routing state without creating a derived
// whitelist file. Read-only daemon status calls must not mutate legacy files.
func (c *Client) ReadRoutingPolicy() (RoutingPolicy, error) {
	cfg, err := c.readConfigMap()
	if err != nil {
		return RoutingPolicy{}, err
	}
	rules, err := c.loadRouteRules()
	if errors.Is(err, os.ErrNotExist) {
		rules.Direct = extractWhitelistDomains(anyToStrings(cfg["rules"]))
		err = nil
	}
	if err != nil {
		return RoutingPolicy{}, err
	}
	return ParseRoutingPolicyWithRules(cfg, rules)
}

// RoutingModeCandidate returns a complete M2 routing policy with only the
// requested mode changed. The caller owns validation and publication.
func (c *Client) RoutingModeCandidate(mode domain.RoutingMode) ([]byte, RoutingPolicy, error) {
	if err := mode.Validate(); err != nil {
		return nil, RoutingPolicy{}, err
	}
	cfg, err := c.readConfigMap()
	if err != nil {
		return nil, RoutingPolicy{}, err
	}
	policy, err := c.ReadRoutingPolicy()
	if err != nil {
		return nil, RoutingPolicy{}, err
	}
	policy.Mode = mode
	if err := ApplyRoutingPolicy(cfg, policy, c.paths); err != nil {
		return nil, RoutingPolicy{}, err
	}
	content, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, RoutingPolicy{}, err
	}
	return content, policy, nil
}

func (c *Client) ApplyRouteCN() error {
	cfg, err := c.readConfigMap()
	if err != nil {
		return err
	}
	routeRules, err := c.routeRules(cfg)
	if err != nil {
		return err
	}
	policy, err := ParseRoutingPolicyWithRules(cfg, routeRules)
	if err != nil {
		return err
	}
	policy.Mode = domain.RoutingModeRule
	if err := ApplyRoutingPolicy(cfg, policy, c.paths); err != nil {
		return err
	}
	if err := c.writeValidatedConfigMap(cfg); err != nil {
		return fmt.Errorf("config test failed after applying route rules: %w", err)
	}
	return nil
}

func (c *Client) applyWhitelistPolicy(cfg map[string]any, oldDomains, domains []string) error {
	stripWhitelistRules(cfg, oldDomains)
	policy, err := ParseRoutingPolicy(cfg, domains)
	if err != nil {
		return err
	}
	if err := ApplyRoutingPolicy(cfg, policy, c.paths); err != nil {
		return err
	}
	if err := c.writeValidatedConfigMap(cfg); err != nil {
		return err
	}
	if err := c.saveWhitelistDomains(domains); err != nil {
		_ = c.RestoreConfig()
		return err
	}
	return nil
}

func (c *Client) call(method, path string, body io.Reader) ([]byte, error) {
	return c.callContext(context.Background(), method, path, body)
}

func (c *Client) callContext(ctx context.Context, method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.paths.APIAddr+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("api error: %s", string(b))
	}
	return b, nil
}

func (c *Client) readConfigMap() (map[string]any, error) {
	b, err := os.ReadFile(c.paths.ConfigFile)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (c *Client) writeConfigMap(m map[string]any) error {
	if len(m) == 0 {
		return errors.New("empty config")
	}
	if err := c.BackupConfig(); err != nil {
		return err
	}
	b, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, statErr := os.Stat(c.paths.ConfigFile); statErr == nil {
		mode = info.Mode().Perm()
	}
	if err := writeFileAtomic(c.paths.ConfigFile, b, mode); err != nil {
		_ = c.RestoreConfig()
		return err
	}
	return nil
}

func (c *Client) writeValidatedConfigMap(m map[string]any) error {
	return c.writeValidatedConfigMapContext(context.Background(), m)
}

func (c *Client) writeValidatedConfigMapContext(ctx context.Context, m map[string]any) error {
	if err := c.writeConfigMap(m); err != nil {
		return err
	}
	if err := c.TestConfigContext(ctx); err != nil {
		_ = c.RestoreConfig()
		return err
	}
	return nil
}

type whitelistConfig struct {
	Domains []string `yaml:"domains"`
	Direct  []string `yaml:"direct"`
	Proxy   []string `yaml:"proxy"`
}

func (c *Client) whitelistPath() string {
	if c.paths.WhitelistFile != "" {
		return c.paths.WhitelistFile
	}
	if c.paths.ConfigDir != "" {
		return filepath.Join(c.paths.ConfigDir, "whitelist.yaml")
	}
	if c.paths.ConfigFile != "" {
		return filepath.Join(filepath.Dir(c.paths.ConfigFile), "whitelist.yaml")
	}
	return "whitelist.yaml"
}

func (c *Client) whitelistDomains(cfg map[string]any) ([]string, error) {
	rules, err := c.routeRules(cfg)
	return rules.Direct, err
}

func (c *Client) loadWhitelistDomains() ([]string, error) {
	rules, err := c.loadRouteRules()
	return rules.Direct, err
}

func (c *Client) saveWhitelistDomains(domains []string) error {
	return c.saveRouteRules(RouteRules{Direct: domains})
}

func (c *Client) routeRules(cfg map[string]any) (RouteRules, error) {
	rules, err := c.loadRouteRules()
	if err == nil {
		return rules, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return RouteRules{}, err
	}
	rules.Direct = extractWhitelistDomains(anyToStrings(cfg["rules"]))
	if len(rules.Direct) > 0 {
		if err := c.saveRouteRules(rules); err != nil {
			return RouteRules{}, err
		}
	}
	return rules, nil
}

func (c *Client) loadRouteRules() (RouteRules, error) {
	b, err := os.ReadFile(c.whitelistPath())
	if err != nil {
		return RouteRules{}, err
	}
	var stored whitelistConfig
	if err := yaml.Unmarshal(b, &stored); err != nil {
		return RouteRules{}, err
	}
	return RouteRules{Direct: normalizeRouteRuleList(append(stored.Domains, stored.Direct...)), Proxy: normalizeRouteRuleList(stored.Proxy)}, nil
}

func (c *Client) saveRouteRules(rules RouteRules) error {
	direct := normalizeRouteRuleList(rules.Direct)
	out := whitelistConfig{Domains: direct, Direct: direct, Proxy: normalizeRouteRuleList(rules.Proxy)}
	b, err := yaml.Marshal(out)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, statErr := os.Stat(c.whitelistPath()); statErr == nil {
		mode = info.Mode().Perm()
	}
	return writeFileAtomic(c.whitelistPath(), b, mode)
}

func (c *Client) applyRouteRules(cfg map[string]any, rules RouteRules) error {
	policy, err := ParseRoutingPolicyWithRules(cfg, rules)
	if err != nil {
		return err
	}
	if err := ApplyRoutingPolicy(cfg, policy, c.paths); err != nil {
		return err
	}
	if err := c.writeValidatedConfigMap(cfg); err != nil {
		return err
	}
	if err := c.saveRouteRules(rules); err != nil {
		_ = c.RestoreConfig()
		return err
	}
	return nil
}

func normalizeRouteRule(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty route rule")
	}
	if address, err := netip.ParseAddr(value); err == nil {
		return netip.PrefixFrom(address, address.BitLen()).String(), nil
	}
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Masked().String(), nil
	}
	domain := normalizeDomain(value)
	if domain == "" || strings.ContainsAny(domain, " :/") {
		return "", fmt.Errorf("invalid route rule %q", value)
	}
	return domain, nil
}

func normalizeRouteRuleList(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		normalized, err := normalizeRouteRule(value)
		if err != nil || seen[strings.ToLower(normalized)] {
			continue
		}
		seen[strings.ToLower(normalized)] = true
		out = append(out, normalized)
	}
	sort.Strings(out)
	return out
}

func containsRouteRule(values []string, value string) bool {
	for _, candidate := range values {
		if strings.EqualFold(candidate, value) {
			return true
		}
	}
	return false
}
func removeRouteRule(values []string, value string) []string {
	out := make([]string, 0, len(values))
	for _, candidate := range values {
		if !strings.EqualFold(candidate, value) {
			out = append(out, candidate)
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".mihomo-manager-*.tmp")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(mode.Perm()); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryName, path)
}

func extractWhitelistDomains(rules []string) []string {
	out := make([]string, 0)
	for _, r := range rules {
		parts := strings.Split(strings.TrimSpace(strings.Trim(r, "\"")), ",")
		if len(parts) < 3 {
			continue
		}
		tp := strings.ToUpper(strings.TrimSpace(parts[0]))
		if tp != "DOMAIN" && tp != "DOMAIN-SUFFIX" && tp != "DOMAIN-WILDCARD" {
			continue
		}
		target := strings.TrimSpace(parts[2])
		if !isDirectTarget(target) {
			continue
		}
		out = append(out, strings.TrimSpace(parts[1]))
	}
	return normalizeDomainList(out)
}

func isDirectTarget(target string) bool {
	return strings.EqualFold(target, "DIRECT") || strings.TrimSpace(target) == "🎯 直连"
}

func normalizeDomainList(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, d := range in {
		n := normalizeDomain(d)
		if n == "" {
			continue
		}
		key := strings.ToLower(n)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

func anyToStrings(v any) []string {
	if v == nil {
		return []string{}
	}
	arr, ok := v.([]any)
	if !ok {
		if sarr, ok2 := v.([]string); ok2 {
			return sarr
		}
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func normalizeDomain(v string) string {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(v, "https://"), "http://"))
	if i := strings.Index(v, "/"); i >= 0 {
		v = v[:i]
	}
	v = strings.TrimPrefix(v, "*.")
	return strings.ToLower(strings.Trim(v, "."))
}

func wildcardDomainMatch(pattern, host string) bool {
	pattern = strings.ToLower(strings.Trim(strings.TrimSpace(pattern), "."))
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "."))
	var re strings.Builder
	re.WriteString("^")
	for _, r := range pattern {
		switch r {
		case '*':
			re.WriteString(".*")
		case '?':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re.WriteString("$")
	ok, err := regexp.MatchString(re.String(), host)
	return err == nil && ok
}

func isCNLikeDomain(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasSuffix(host, ".cn") {
		return true
	}
	// common mainland services heuristic
	suffixes := []string{
		"qq.com", "baidu.com", "bilibili.com", "jd.com", "taobao.com", "tmall.com",
		"alicdn.com", "youku.com", "iqiyi.com", "douyin.com", "weibo.com", "163.com",
		"sina.com", "mi.com", "huawei.com", "meituan.com", "pinduoduo.com",
	}
	for _, s := range suffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}
