package mihomo

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
	"github.com/zhangjianyong66/mihomo-manager/internal/core"
)

const (
	downloadProbeURL      = "https://speed.cloudflare.com/__down"
	downloadProbeMaxSize  = 10_000_000
	downloadProbeTimeout  = 20 * time.Second
	downloadProbeListener = "mm-download"
)

type downloadProbe struct {
	dir        string
	process    *managedProcess
	controller *Client
	client     *http.Client
	selector   string
	providers  []string
	started    time.Time
}

func newDownloadProbe(ctx context.Context, paths config.Paths) (*downloadProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	content, err := readConfig(paths.ConfigFile)
	if err != nil {
		return nil, errors.New("cannot read configuration for download probe")
	}
	dir, err := os.MkdirTemp("", "mm-download-")
	if err != nil {
		return nil, fmt.Errorf("create download probe directory: %w", err)
	}
	probe := &downloadProbe{dir: dir}
	ready := false
	defer func() {
		if !ready {
			probe.Close()
		}
	}()

	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, fmt.Errorf("create download probe credentials: %w", err)
	}
	password := hex.EncodeToString(secret[:])
	probe.selector = "mm-download-" + password
	sourceDir := paths.ConfigDir
	if sourceDir == "" {
		sourceDir = filepath.Dir(paths.ConfigFile)
	}
	content, probe.providers, err = renderDownloadProbe(ctx, content, sourceDir, dir, probe.selector, password, paths.APIAddr)
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, content, 0o600); err != nil {
		return nil, fmt.Errorf("write download probe configuration: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	logPath := filepath.Join(dir, "core.log")
	probe.process, err = startDownloadProbeProcess(paths.MihomoBin, dir, configPath, logPath)
	if err != nil {
		return nil, err
	}
	probe.started = time.Now()
	socketPath := filepath.Join(dir, "controller.sock")
	dialer := &net.Dialer{}
	probe.controller = &Client{
		paths: config.Paths{APIAddr: "http://localhost"},
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, "unix", socketPath)
				},
			},
			Timeout:       time.Second,
			CheckRedirect: denyDownloadRedirect,
		},
	}
	addr, err := probe.waitReady(ctx, logPath)
	if err != nil {
		return nil, err
	}
	proxyURL := &url.URL{Scheme: "http", Host: addr, User: url.UserPassword("mm", password)}
	proxyDialer := &net.Dialer{Timeout: 2 * time.Second}
	probe.client = &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyURL(proxyURL),
			DialContext:           proxyDialer.DialContext,
			DisableCompression:    true,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 12 * time.Second,
		},
		CheckRedirect: denyDownloadRedirect,
		Timeout:       downloadProbeTimeout,
	}
	ready = true
	return probe, nil
}

func startDownloadProbeProcess(binary, dir, configPath, logPath string) (*managedProcess, error) {
	if strings.ContainsRune(binary, filepath.Separator) {
		var err error
		binary, err = filepath.Abs(binary)
		if err != nil {
			return nil, err
		}
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open download probe log: %w", err)
	}
	defer logFile.Close()

	cmd := exec.Command(binary, "-d", dir, "-f", configPath)
	cmd.Dir = dir
	inherited := cmd.Environ()
	cmd.Env = make([]string, 0, len(inherited))
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "SAFE_PATHS", "SKIP_SAFE_PATH_CHECK", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		}
		if !strings.HasPrefix(key, "CLASH_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	configureProcess(cmd)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start download probe core: %w", err)
	}
	process := &managedProcess{cmd: cmd, done: make(chan error, 1), stopTimeout: time.Second}
	go func() {
		process.done <- cmd.Wait()
		close(process.done)
	}()
	return process, nil
}

func renderDownloadProbe(ctx context.Context, content []byte, sourceDir, dir, selector, password, activeEndpoint string) ([]byte, []string, error) {
	var source map[string]any
	if err := yaml.Unmarshal(content, &source); err != nil || source == nil {
		return nil, nil, errors.New("cannot parse configuration for download probe")
	}
	probe := map[string]any{
		"mode":                     "rule",
		"log-level":                "info",
		"find-process-mode":        "off",
		"rules":                    []string{"MATCH,REJECT"},
		"external-controller-unix": "controller.sock",
		"listeners": []map[string]any{{
			"name": downloadProbeListener, "type": "http", "listen": "127.0.0.1",
			"port": "0", "proxy": selector,
			"users": []map[string]string{{"username": "mm", "password": password}},
		}},
	}
	for _, key := range []string{
		"proxies", "hosts", "ipv6", "interface-name", "routing-mark", "tcp-concurrent",
		"global-client-fingerprint", "keep-alive-idle", "keep-alive-interval", "disable-keep-alive",
	} {
		if value, exists := source[key]; exists {
			probe[key] = value
		}
	}
	if tls, ok := source["tls"].(map[string]any); ok {
		if certificates, exists := tls["custom-certifactes"]; exists {
			probe["tls"] = map[string]any{"custom-certifactes": certificates}
		}
	}
	dependencies := make(map[string]bool)
	if dns, ok := source["dns"].(map[string]any); ok {
		probe["dns"] = downloadProbeDNS(dns)
		collectDownloadProbeDNSDependencies(probe["dns"], dependencies)
	}
	prepareDownloadProbeProxies(probe["proxies"], sourceDir, dependencies)

	providers, err := downloadProbeProviderCopies(ctx, source["proxy-providers"], sourceDir, dir, dependencies)
	if err != nil {
		return nil, nil, err
	}
	probe["proxy-providers"] = providers
	providerNames := make([]string, 0, len(providers))
	for name := range providers {
		providerNames = append(providerNames, name)
	}
	slices.Sort(providerNames)
	groups, err := downloadProbeGroups(ctx, source, activeEndpoint, providers, providerNames, dependencies)
	if err != nil {
		return nil, nil, err
	}
	probe["proxy-groups"] = append(groups, map[string]any{
		"name": selector, "type": "select", "proxies": []string{"REJECT"},
		"include-all-proxies": true, "use": providerNames, "empty-fallback": "REJECT",
	})
	encoded, err := yaml.Marshal(probe)
	if err != nil {
		return nil, nil, errors.New("cannot encode configuration for download probe")
	}
	return encoded, providerNames, nil
}

func downloadProbeDNS(source map[string]any) map[string]any {
	dns := make(map[string]any)
	for _, key := range []string{
		"enable", "prefer-h3", "ipv6", "ipv6-timeout", "use-hosts", "use-system-hosts",
		"nameserver", "default-nameserver", "proxy-server-nameserver", "direct-nameserver",
	} {
		if value, exists := source[key]; exists {
			dns[key] = value
		}
	}
	for _, key := range []string{"nameserver-policy", "proxy-server-nameserver-policy"} {
		if policy, ok := source[key].(map[string]any); ok {
			filtered := make(map[string]any)
			for domain, server := range policy {
				if !strings.Contains(domain, "rule-set:") && !strings.Contains(domain, "geosite:") {
					filtered[domain] = server
				}
			}
			dns[key] = filtered
		}
	}
	return dns
}

func collectDownloadProbeDNSDependencies(value any, dependencies map[string]bool) {
	switch field := value.(type) {
	case map[string]any:
		for _, item := range field {
			collectDownloadProbeDNSDependencies(item, dependencies)
		}
	case []any:
		for _, item := range field {
			collectDownloadProbeDNSDependencies(item, dependencies)
		}
	case string:
		u, err := url.Parse(field)
		if err != nil {
			return
		}
		for _, option := range strings.Split(u.Fragment, "&") {
			if option != "" && !strings.Contains(option, "=") {
				dependencies[option] = true
			}
		}
	}
}

func downloadProbeGroups(ctx context.Context, source map[string]any, endpoint string, providers map[string]any, providerNames []string, dependencies map[string]bool) ([]map[string]any, error) {
	groups := make(map[string]map[string]any)
	if entries, ok := source["proxy-groups"].([]any); ok {
		for _, entry := range entries {
			if group, ok := entry.(map[string]any); ok {
				if name, ok := group["name"].(string); ok {
					groups[name] = group
				}
			}
		}
	}
	var active *Client
	if normalized, _, err := parseControllerEndpoint(endpoint); err == nil {
		active = &Client{
			paths: config.Paths{APIAddr: normalized},
			http: &http.Client{
				Transport: &http.Transport{DisableKeepAlives: true},
				Timeout:   time.Second, CheckRedirect: denyDownloadRedirect,
			},
		}
	}
	staticNodes := map[string]bool{"DIRECT": true, "REJECT": true, "REJECT-DROP": true}
	if proxies, ok := source["proxies"].([]any); ok {
		for _, item := range proxies {
			if mapping, ok := item.(map[string]any); ok {
				if name, ok := mapping["name"].(string); ok {
					staticNodes[name] = true
				}
			}
		}
	}
	if _, exists := groups["GLOBAL"]; !exists && !staticNodes["GLOBAL"] {
		groups["GLOBAL"] = map[string]any{"type": "select", "include-all-proxies": true}
	}
	pinned := make(map[string]map[string]any)
	visiting := make(map[string]bool)
	var pin func(string, bool) bool
	pin = func(name string, resolve bool) bool {
		group, exists := groups[name]
		if !exists {
			return staticNodes[name]
		}
		if visiting[name] {
			return false
		}
		if existing, exists := pinned[name]; exists {
			return existing["default-selected"] != "REJECT"
		}
		visiting[name] = true
		defer delete(visiting, name)

		selection := map[string]any{"name": name, "type": "select", "empty-fallback": "REJECT"}
		pinned[name] = selection
		if _, overlapsProvider := providers[name]; overlapsProvider {
			// Mihomo requires the group name to be distinct from any provider
			// when it has a direct proxies list.
			selection["use"] = []string{name}
			selection["filter"] = "(?!)"
		} else {
			selection["proxies"] = []string{"REJECT"}
		}
		selection["default-selected"] = "REJECT"
		var current proxyEntry
		if !resolve || active == nil || group["type"] != "select" ||
			active.callJSON(ctx, http.MethodGet, "/proxies/"+url.PathEscape(name), nil, &current) != nil ||
			!strings.EqualFold(current.Type, "Selector") || current.Now == "" || current.Now == name {
			return false
		}
		count := 0
		for _, candidate := range current.All {
			if candidate == current.Now {
				count++
			}
		}
		if count != 1 {
			return false
		}

		uses, _ := group["use"].([]any)
		includesProviders := group["include-all"] == true || group["include-all-providers"] == true
		groupStatic, _ := group["proxies"].([]any)
		if slices.ContainsFunc(groupStatic, func(candidate any) bool { return candidate == current.Now }) ||
			(group["include-all"] == true || group["include-all-proxies"] == true) && staticNodes[current.Now] ||
			name == "GLOBAL" && len(uses) == 0 && !includesProviders {
			if _, overlapsProvider := providers[name]; overlapsProvider || !pin(current.Now, true) {
				return false
			}
			selection["proxies"] = []string{current.Now}
		} else {
			var selectedProviders []string
			if includesProviders {
				selectedProviders = providerNames
			} else {
				for _, item := range uses {
					if provider, ok := item.(string); ok {
						selectedProviders = append(selectedProviders, provider)
					}
				}
			}
			if len(selectedProviders) == 0 {
				return false
			}
			delete(selection, "proxies")
			selection["use"] = selectedProviders
			selection["filter"] = "^" + regexp.QuoteMeta(current.Now) + "$"
		}
		selection["default-selected"] = current.Now
		return current.Now != "REJECT"
	}
	names := make([]string, 0, len(dependencies))
	for name := range dependencies {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pin(name, true)
	}
	if _, alreadyPinned := pinned["GLOBAL"]; !alreadyPinned {
		// Prevent the implicit GLOBAL selector from starting with DIRECT.
		pin("GLOBAL", false)
	}
	result := make([]map[string]any, 0, len(pinned))
	for _, group := range pinned {
		result = append(result, group)
	}
	return result, ctx.Err()
}

func downloadProbeProviderCopies(ctx context.Context, value any, sourceDir, dir string, dependencies map[string]bool) (map[string]any, error) {
	input, _ := value.(map[string]any)
	providers := make(map[string]any, len(input))
	for name, value := range input {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		provider, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("invalid download probe proxy provider")
		}
		provider["health-check"] = map[string]bool{"enable": false}
		addDownloadProbeDependency(provider, dependencies)
		if override, ok := provider["override"].(map[string]any); ok {
			addDownloadProbeDependency(override, dependencies)
		}
		prepareDownloadProbeProxies(provider["payload"], sourceDir, dependencies)
		switch provider["type"] {
		case "inline":
		case "file", "http":
			path, _ := provider["path"].(string)
			if path == "" && provider["type"] == "http" {
				remote, _ := provider["url"].(string)
				// Mihomo v1.19 caches providers without an explicit path by URL MD5.
				path = filepath.Join("proxies", fmt.Sprintf("%x", md5.Sum([]byte(remote))))
			}
			content, err := readDownloadProbeFile(sourceDir, path)
			delete(provider, "payload")
			if err != nil {
				// Preserve the provider name for groups that refer to it. Available
				// static and cached nodes can still be tested.
				provider["type"], provider["path"] = "file", fmt.Sprintf("missing-provider-%d.yaml", len(providers))
				break
			}
			var cached map[string]any
			if yaml.Unmarshal(content, &cached) == nil && cached["proxies"] != nil {
				if prepareDownloadProbeProxies(cached["proxies"], sourceDir, dependencies) {
					content, err = yaml.Marshal(cached)
					if err != nil {
						return nil, errors.New("cannot encode cached proxy provider for download probe")
					}
				}
			}
			cachePath := fmt.Sprintf("provider-%d.yaml", len(providers))
			if err := os.WriteFile(filepath.Join(dir, cachePath), content, 0o600); err != nil {
				return nil, fmt.Errorf("copy cached proxy provider for download probe: %w", err)
			}
			provider["type"], provider["path"] = "file", cachePath
		default:
			return nil, errors.New("unsupported download probe proxy provider type")
		}
		for _, key := range []string{"url", "header", "proxy", "interval"} {
			delete(provider, key)
		}
		if provider["type"] == "inline" {
			delete(provider, "path")
		}
		providers[name] = provider
	}
	return providers, nil
}

func addDownloadProbeDependency(mapping map[string]any, dependencies map[string]bool) {
	if name, ok := mapping["dialer-proxy"].(string); ok && name != "" {
		dependencies[name] = true
	}
}

func prepareDownloadProbeProxies(value any, sourceDir string, dependencies map[string]bool) bool {
	proxies, _ := value.([]any)
	changed := false
	for index, item := range proxies {
		proxy, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if proxy["type"] == "tailscale" {
			// Its private state includes the live node's network identity.
			proxies[index] = map[string]any{"name": proxy["name"], "type": "reject"}
			changed = true
			continue
		}
		addDownloadProbeDependency(proxy, dependencies)
		if embedDownloadProbeKeyFiles(proxy, sourceDir) {
			changed = true
		}
	}
	return changed
}

func embedDownloadProbeKeyFiles(value any, sourceDir string) bool {
	changed := false
	switch node := value.(type) {
	case []any:
		for _, child := range node {
			if embedDownloadProbeKeyFiles(child, sourceDir) {
				changed = true
			}
		}
	case map[string]any:
		for key, child := range node {
			if key == "certificate" || key == "private-key" {
				path, _ := child.(string)
				if !strings.ContainsAny(path, "\r\n") {
					if content, err := readDownloadProbeFile(sourceDir, path); err == nil && strings.HasPrefix(string(content), "-----BEGIN ") {
						node[key] = string(content)
						changed = true
					}
				}
			} else if embedDownloadProbeKeyFiles(child, sourceDir) {
				changed = true
			}
		}
	}
	return changed
}

func readDownloadProbeFile(sourceDir, path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(sourceDir, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxAdapterConfigBytes {
		return nil, errors.New("invalid download probe dependency file")
	}
	return readConfig(path)
}

func (p *downloadProbe) waitReady(ctx context.Context, logPath string) (string, error) {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		if addr := downloadProbeAddress(logPath); addr != "" {
			var selector proxyEntry
			if err := p.controller.callJSON(ctx, http.MethodGet, "/proxies/"+p.selector, nil, &selector); err == nil && selector.Now == "REJECT" {
				return addr, nil
			}
		}
		select {
		case <-p.process.Done():
			return "", fmt.Errorf("download probe core exited: %w", core.ErrProcessExited)
		case <-ctx.Done():
			return "", fmt.Errorf("download probe core was not ready: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func downloadProbeAddress(logPath string) string {
	file, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer file.Close()

	// The isolated mihomo asks the OS for a free port itself, then reports
	// the bound address. There is no gap between port allocation and bind.
	const marker = "level=info msg=\"HTTP[" + downloadProbeListener + "] proxy listening at: "
	scanner := bufio.NewScanner(io.LimitReader(file, 64<<10))
	for scanner.Scan() {
		_, suffix, ok := strings.Cut(scanner.Text(), marker)
		if !ok {
			continue
		}
		addr, closed := strings.CutSuffix(suffix, "\"")
		if !closed {
			continue
		}
		address, err := netip.ParseAddrPort(addr)
		if err == nil && address.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) && address.Port() != 0 {
			return address.String()
		}
	}
	return ""
}

func (p *downloadProbe) Measure(ctx context.Context, node string, size int64) (float64, error) {
	if size <= 0 || size > downloadProbeMaxSize {
		return 0, errors.New("invalid download probe size")
	}
	if err := p.selectNode(ctx, node); err != nil {
		return 0, err
	}
	return measureDownload(ctx, p.client, size)
}

func (p *downloadProbe) selectNode(ctx context.Context, node string) error {
	path := "/proxies/" + p.selector
	for {
		var selector proxyEntry
		if err := p.controller.callJSON(ctx, http.MethodGet, path, nil, &selector); err != nil {
			return fmt.Errorf("read download probe selector: %w", err)
		}
		count := 0
		for _, candidate := range selector.All {
			if candidate == node {
				count++
			}
		}
		if count > 1 {
			return errors.New("ambiguous proxy in download probe")
		}
		if count == 1 {
			break
		}
		if time.Since(p.started) >= time.Second {
			return ErrProxyNotFound
		}
		// The local controller and listener are bound before file providers
		// finish loading. Allow their initial startup to publish candidates.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	entry, err := p.findNode(ctx, node)
	if err != nil {
		return err
	}
	switch strings.ToLower(entry.Type) {
	case "rematch", "dns", "relay", "tailscale", "unknown":
		return ErrNodeNotTestable
	}
	if !isTestableProxy(node, entry) {
		return ErrNodeNotTestable
	}
	if err := p.controller.callJSON(ctx, http.MethodPut, path, map[string]string{"name": node}, nil); err != nil {
		return fmt.Errorf("select download probe node: %w", err)
	}
	var selector proxyEntry
	if err := p.controller.callJSON(ctx, http.MethodGet, path, nil, &selector); err != nil {
		return fmt.Errorf("verify download probe node: %w", err)
	}
	if selector.Now != node {
		return errors.New("download probe selector did not select the requested node")
	}
	return nil
}

func (p *downloadProbe) findNode(ctx context.Context, node string) (proxyEntry, error) {
	var entry proxyEntry
	escaped := url.PathEscape(node)
	if err := p.controller.callJSON(ctx, http.MethodGet, "/proxies/"+escaped, nil, &entry); err == nil {
		return entry, nil
	}
	if err := ctx.Err(); err != nil {
		return proxyEntry{}, err
	}
	for _, provider := range p.providers {
		path := "/providers/proxies/" + url.PathEscape(provider) + "/" + escaped
		entry = proxyEntry{}
		if err := p.controller.callJSON(ctx, http.MethodGet, path, nil, &entry); err == nil {
			return entry, nil
		}
		if err := ctx.Err(); err != nil {
			return proxyEntry{}, err
		}
	}
	return proxyEntry{}, ErrProxyNotFound
}

func measureDownload(ctx context.Context, client *http.Client, size int64) (float64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadProbeURL+"?bytes="+strconv.FormatInt(size, 10), nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Accept-Encoding", "identity")
	start := time.Now()
	response, err := client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("download probe request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download probe returned status %d", response.StatusCode)
	}
	for _, encoding := range response.Header.Values("Content-Encoding") {
		if encoding != "" && !strings.EqualFold(encoding, "identity") {
			return 0, errors.New("download probe returned an encoded response")
		}
	}
	if response.ContentLength >= 0 && response.ContentLength != size {
		return 0, errors.New("download probe response length does not match the requested size")
	}
	n, err := io.Copy(io.Discard, io.LimitReader(response.Body, size+1))
	if err != nil {
		return 0, fmt.Errorf("read download probe response: %w", err)
	}
	if n != size {
		return 0, errors.New("download probe body size does not match the requested size")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return float64(n) / 1_000_000 / time.Since(start).Seconds(), nil
}

func denyDownloadRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (p *downloadProbe) Close() {
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	if p.controller != nil {
		p.controller.http.CloseIdleConnections()
	}
	if p.process != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = p.process.Stop(ctx)
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}
