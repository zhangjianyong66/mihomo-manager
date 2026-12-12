package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zhangjianyong66/mihomo-manager/internal/config"
	"github.com/zhangjianyong66/mihomo-manager/internal/core"
	"github.com/zhangjianyong66/mihomo-manager/internal/daemon"
	"github.com/zhangjianyong66/mihomo-manager/internal/domain"
	"github.com/zhangjianyong66/mihomo-manager/internal/ipc"
	"github.com/zhangjianyong66/mihomo-manager/internal/platform"
	"github.com/zhangjianyong66/mihomo-manager/internal/ruleset"
)

// RuleSetCapability is optional to keep third-party/fake CapabilityAPI
// implementations source-compatible while exposing the deferred installer to
// clients that support it.
type RuleSetCapability interface {
	RuleSetStatus(context.Context, string) (RuleSetStatus, error)
	InstallRuleSets(context.Context, string) <-chan RuleSetInstallEvent
}

type RuleSetStatus = ruleset.Status

type RuleSetInstallEvent struct {
	Phase   string
	Status  *RuleSetStatus
	Warning string
	Err     error
	Done    bool
}

type CapabilityAPI interface {
	ModeStatus(context.Context, string) (RoutingModeStatus, error)
	SetMode(context.Context, SetRoutingModeRequest) (RoutingModeStatus, error)
	CoreStatus(context.Context, string) (CoreStatus, error)
	CoreAction(context.Context, string, string) error
	ValidateConfig(context.Context, string) error
	Groups(context.Context, string) ([]Group, error)
	Group(context.Context, string, string) (Group, error)
	SelectGroupNode(context.Context, string, string, string) error
	Nodes(context.Context, string, string) ([]Node, error)
	TestNodes(context.Context, NodeTestRequest) <-chan NodeTestEvent
	NodeTestURL(context.Context, string) (string, error)
	SetNodeTestURL(context.Context, string, string) error
	Subscription(context.Context, string) (Subscription, error)
	SetSubscription(context.Context, string, string) error
	UpdateSubscription(context.Context, string) error
	Whitelist(context.Context, string) ([]string, error)
	AddWhitelist(context.Context, string, string) error
	RemoveWhitelist(context.Context, string, string) error
	EditWhitelist(context.Context, string, string, string) error
	RouteRules(context.Context, string) (RouteRules, error)
	AddRouteRule(context.Context, string, string, string) error
	RemoveRouteRule(context.Context, string, string, string) error
	EditRouteRule(context.Context, string, string, string, string) error
	ApplyRoutePreset(context.Context, string, string) error
	DiagnoseRoute(context.Context, string, string) (RouteDiagnosis, error)
	Connections(context.Context, ConnectionRequest) ([]Connection, error)
	CloseAllConnections(context.Context, string) error
	FollowConnections(context.Context, ConnectionRequest) <-chan ConnectionEvent
	ConfigBackup(context.Context, string) error
	ConfigRestore(context.Context, string) error
	ReadConfig(context.Context, string) (ConfigDocument, error)
	ReplaceConfig(context.Context, string, string, []byte) error
	ListenerPorts(context.Context, string) (ListenerPortStatus, error)
	SetListenerPort(context.Context, SetListenerPortRequest) (ListenerPortStatus, error)
	ProxyStatus(context.Context, string, string) (ProxyConfigStatus, error)
	SetProxy(context.Context, ProxyRequest) (ProxyConfigStatus, error)
	RestoreProxy(context.Context, ProxyRequest) (ProxyConfigStatus, error)
	DisableProxy(context.Context, ProxyRequest) (ProxyConfigStatus, error)
	TailLogs(context.Context, LogRequest) ([]LogLine, error)
	FollowLogs(context.Context, LogRequest) <-chan LogEvent
}

type RouteRules struct {
	Direct []string `json:"direct"`
	Proxy  []string `json:"proxy"`
}

type PortConflict struct {
	Field   string
	Network string
	Host    string
	Port    int
}

type ListenerPort struct {
	Field    string
	Host     string
	Port     int
	Required bool
	Enabled  bool
	Networks []string
}

const (
	ListenerPortFieldMixed              = "mixed-port"
	ListenerPortFieldHTTP               = "port"
	ListenerPortFieldSocks              = "socks-port"
	ListenerPortFieldRedir              = "redir-port"
	ListenerPortFieldTProxy             = "tproxy-port"
	ListenerPortFieldExternalController = "external-controller"
)

type ListenerPortStatus struct {
	ProfileID     domain.ProfileID
	CoreState     domain.CoreState
	Restarted     bool
	NextStart     bool
	Ports         []ListenerPort
	PortConflicts []PortConflict
}

type SetListenerPortRequest struct {
	ProfileID string
	Field     string
	Port      int
	RequestID string
}

type ProxyEndpointStatus struct {
	Target  string
	Scheme  string
	Host    string
	Port    int
	State   string
	Warning string
}

type ProxyConfigStatus struct {
	Layer             string
	ProfileID         domain.ProfileID
	CoreState         domain.CoreState
	Managed           bool
	SnapshotAvailable bool
	NextStart         bool
	Endpoints         []ProxyEndpointStatus
	Warnings          []string
	UpdatedAt         time.Time
}

type ProxyRequest struct {
	Layer     string
	ProfileID string
	Action    string
	Target    string
	Host      string
	Port      int
	RequestID string
}

func (r SetListenerPortRequest) Validate() error {
	required := false
	switch strings.TrimSpace(r.Field) {
	case ListenerPortFieldMixed, ListenerPortFieldHTTP, ListenerPortFieldSocks, ListenerPortFieldRedir, ListenerPortFieldTProxy:
	case ListenerPortFieldExternalController:
		required = true
	default:
		return fmt.Errorf("不支持的监听端口字段 %q", r.Field)
	}
	if r.Port < 0 || r.Port > 65535 || (required && r.Port == 0) {
		return fmt.Errorf("%s 端口必须在 %d 到 65535 之间", r.Field, map[bool]int{false: 0, true: 1}[required])
	}
	return nil
}

type ConfigDocument struct {
	Content []byte
	SHA256  string
}

type DaemonCapabilities struct {
	client    *ipc.Client
	lookupEnv func(string) (string, bool)
}

func NewCapabilityService(paths config.ManagerPaths) *DaemonCapabilities {
	return &DaemonCapabilities{client: ipc.NewClient(paths.Socket), lookupEnv: os.LookupEnv}
}

func (c *DaemonCapabilities) RuleSetStatus(ctx context.Context, profileID string) (RuleSetStatus, error) {
	if c == nil || c.client == nil {
		return RuleSetStatus{}, &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	target, err := c.ruleSetTargetFromEnv()
	if err != nil {
		return RuleSetStatus{}, err
	}
	path := "/v1/rulesets/status"
	path = addQuery(path, "source", target.Source)
	path = addQuery(path, "ref", target.Ref)
	path = addQuery(path, "domainSha256", target.DomainSHA256)
	path = addQuery(path, "ipSha256", target.IPSHA256)
	var value RuleSetStatus
	if err := c.do(ctx, http.MethodGet, path, "", nil, &value); err != nil {
		return value, c.mapError(err)
	}
	return value, nil
}

func (c *DaemonCapabilities) InstallRuleSets(ctx context.Context, profileID string) <-chan RuleSetInstallEvent {
	result := make(chan RuleSetInstallEvent, 16)
	go func() {
		defer close(result)
		if c == nil || c.client == nil {
			result <- RuleSetInstallEvent{Err: &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}, Done: true}
			return
		}
		target, targetErr := c.ruleSetTargetFromEnv()
		if targetErr != nil {
			result <- RuleSetInstallEvent{Err: targetErr, Done: true}
			return
		}
		proxyEndpoint, proxyErr := rulesetProxyFromEnv(c.lookupEnv)
		if proxyErr != nil {
			result <- RuleSetInstallEvent{Err: proxyErr, Done: true}
			return
		}
		body, err := c.client.OpenStream(ctx, http.MethodPost, "/v1/rulesets/install", newRequestID("ruleset-install"), map[string]string{"profileId": profileID, "proxy": proxyEndpoint, "source": target.Source, "ref": target.Ref, "domainSha256": target.DomainSHA256, "ipSha256": target.IPSHA256})
		if err != nil {
			result <- RuleSetInstallEvent{Err: c.mapError(err), Done: true}
			return
		}
		defer body.Close()
		decoder := ipc.NewStreamDecoder(body)
		for {
			event, decodeErr := decoder.Next(ctx)
			if decodeErr != nil {
				result <- RuleSetInstallEvent{Err: c.mapError(decodeErr), Done: true}
				return
			}
			switch event.Kind {
			case "event":
				var value struct {
					Phase   string         `json:"phase"`
					Status  *RuleSetStatus `json:"status,omitempty"`
					Warning string         `json:"warning,omitempty"`
				}
				if err := json.Unmarshal(event.Data, &value); err != nil {
					result <- RuleSetInstallEvent{Err: err, Done: true}
					return
				}
				result <- RuleSetInstallEvent{Phase: value.Phase, Status: value.Status, Warning: value.Warning}
			case "done":
				result <- RuleSetInstallEvent{Done: true}
				return
			case "error":
				if event.Error != nil {
					result <- RuleSetInstallEvent{Err: c.mapError(&ipc.Error{Body: *event.Error}), Done: true}
				} else {
					result <- RuleSetInstallEvent{Err: errors.New("规则集安装流错误"), Done: true}
				}
				return
			}
		}
	}()
	return result
}

func rulesetProxyFromEnv(lookup func(string) (string, bool)) (string, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy"} {
		value, ok := lookup(key)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		parsed, err := ruleset.ValidateProxy(value)
		if err != nil {
			code := ErrorCodeInvalidArgument
			message := "规则集下载代理设置无效"
			if errors.Is(err, ruleset.ErrProxyAuthUnsupported) {
				code = ErrorCode("RULESET_PROXY_AUTH_UNSUPPORTED")
				message = "规则集下载不支持带认证信息的代理"
			}
			return "", &Error{Category: ErrorCategoryInvalidArgument, Code: code, Message: message, Err: err}
		}
		return fmt.Sprintf("%s://%s", parsed.Scheme, net.JoinHostPort(parsed.Host, strconv.Itoa(parsed.Port))), nil
	}
	return "", nil
}

func (c *DaemonCapabilities) ruleSetTargetFromEnv() (ruleset.Target, error) {
	catalog := ruleset.DefaultCatalog()
	target := ruleset.Target{Source: catalog.Source, Ref: catalog.Ref, DomainSHA256: catalog.DomainSHA, IPSHA256: catalog.IPSHA}
	lookup := c.lookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	read := func(key string) string { value, _ := lookup(key); return strings.TrimSpace(value) }
	source, ref := read("MM_RULESET_BASE_URL"), read("MM_RULESET_REF")
	domainSHA, ipSHA := read("MM_RULESET_DOMAIN_SHA256"), read("MM_RULESET_IP_SHA256")
	customSource := source != "" || ref != ""
	if source != "" {
		target.Source = strings.TrimRight(source, "/")
	}
	if ref != "" {
		target.Ref = ref
	}
	if customSource && (domainSHA == "" || ipSHA == "") {
		return ruleset.Target{}, &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCodeInvalidArgument, Message: "覆盖规则集来源时必须成对提供可信摘要"}
	}
	if (domainSHA == "") != (ipSHA == "") {
		return ruleset.Target{}, &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCodeInvalidArgument, Message: "规则集摘要必须成对覆盖"}
	}
	if domainSHA != "" {
		target.DomainSHA256, target.IPSHA256 = strings.ToLower(domainSHA), strings.ToLower(ipSHA)
	}
	if err := target.Validate(); err != nil {
		return ruleset.Target{}, &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCodeInvalidArgument, Message: "规则集来源或摘要无效", Err: err}
	}
	return target, nil
}

func (c *DaemonCapabilities) ModeStatus(ctx context.Context, profileID string) (RoutingModeStatus, error) {
	if c == nil || c.client == nil {
		return RoutingModeStatus{}, &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	var value daemon.ModeStatus
	if err := c.client.Do(ctx, http.MethodGet, capabilityPath("/v1/mode", profileID), "", nil, &value); err != nil {
		decodeModeStatusError(err, &value)
		return c.convertModeStatus(value), c.mapError(err)
	}
	return c.convertModeStatus(value), nil
}

func (c *DaemonCapabilities) SetMode(ctx context.Context, request SetRoutingModeRequest) (RoutingModeStatus, error) {
	if err := request.Mode.Validate(); err != nil {
		return RoutingModeStatus{}, &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCode("INVALID_ROUTING_MODE"), Message: "路由模式必须为 global、rule 或 direct", Err: err}
	}
	if c == nil || c.client == nil {
		return RoutingModeStatus{}, &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	requestID := strings.TrimSpace(request.RequestID)
	if requestID == "" {
		requestID = newRequestID("routing-mode")
	}
	var value daemon.ModeStatus
	err := c.client.Do(ctx, http.MethodPut, "/v1/mode", requestID, map[string]any{
		"profileId": request.ProfileID, "mode": request.Mode, "closeConnections": request.CloseConnections,
	}, &value)
	if err == nil {
		return c.convertModeStatus(value), nil
	}
	decodeModeStatusError(err, &value)
	return c.convertModeStatus(value), c.mapError(err)
}

func decodeModeStatusError(err error, value *daemon.ModeStatus) {
	var ipcErr *ipc.Error
	if value == nil || !errors.As(err, &ipcErr) {
		return
	}
	raw, ok := ipcErr.Body.Details["status"]
	if !ok {
		return
	}
	if encoded, marshalErr := json.Marshal(raw); marshalErr == nil {
		_ = json.Unmarshal(encoded, value)
	}
}

func (c *DaemonCapabilities) CoreStatus(ctx context.Context, profileID string) (CoreStatus, error) {
	var value daemon.CoreStatus
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/core/status", profileID), "", nil, &value); err != nil {
		return CoreStatus{}, err
	}
	return CoreStatus{
		Type: domain.CoreTypeMihomo, State: value.State, ProfileID: value.ProfileID, PID: value.PID,
		PortConflicts: convertPortConflicts(value.PortConflicts),
	}, nil
}

func convertPortConflicts(values []core.PortConflict) []PortConflict {
	result := make([]PortConflict, 0, len(values))
	for _, value := range values {
		result = append(result, PortConflict{Field: value.Field, Network: value.Network, Host: value.Host, Port: value.Port})
	}
	return result
}

func (c *DaemonCapabilities) CoreAction(ctx context.Context, profileID, action string) error {
	var result map[string]any
	request := map[string]string{"profileId": profileID}
	return c.do(ctx, http.MethodPost, "/v1/core/"+url.PathEscape(action), newRequestID("core-"+action), request, &result)
}

func (c *DaemonCapabilities) ValidateConfig(ctx context.Context, profileID string) error {
	var result map[string]any
	return c.do(ctx, http.MethodPost, "/v1/config/validate", newRequestID("config-validate"), map[string]string{"profileId": profileID}, &result)
}

func (c *DaemonCapabilities) Groups(ctx context.Context, profileID string) ([]Group, error) {
	var values []daemon.GroupInfo
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/groups", profileID), "", nil, &values); err != nil {
		return nil, err
	}
	return convertGroups(values), nil
}

func (c *DaemonCapabilities) Group(ctx context.Context, profileID, groupID string) (Group, error) {
	var value daemon.GroupInfo
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/groups/"+url.PathEscape(groupID), profileID), "", nil, &value); err != nil {
		return Group{}, err
	}
	return convertGroup(value), nil
}

func (c *DaemonCapabilities) SelectGroupNode(ctx context.Context, profileID, groupID, nodeID string) error {
	var result map[string]any
	request := map[string]string{"profileId": profileID, "nodeId": nodeID}
	return c.do(ctx, http.MethodPost, "/v1/groups/"+url.PathEscape(groupID), newRequestID("group-select"), request, &result)
}

func (c *DaemonCapabilities) Nodes(ctx context.Context, profileID, groupID string) ([]Node, error) {
	path := capabilityPath("/v1/nodes", profileID)
	if groupID != "" {
		path = addQuery(path, "groupId", groupID)
	}
	var values []daemon.NodeInfo
	if err := c.do(ctx, http.MethodGet, path, "", nil, &values); err != nil {
		return nil, err
	}
	result := make([]Node, 0, len(values))
	for _, value := range values {
		result = append(result, Node{ID: value.ID, Name: value.Name, Protocol: value.Protocol})
	}
	return result, nil
}

func (c *DaemonCapabilities) NodeTestURL(ctx context.Context, profileID string) (string, error) {
	var result struct {
		URL string `json:"url"`
	}
	err := c.do(ctx, http.MethodGet, capabilityPath("/v1/nodes/test-url", profileID), "", nil, &result)
	return result.URL, err
}

func (c *DaemonCapabilities) SetNodeTestURL(ctx context.Context, profileID, value string) error {
	request := map[string]string{"profileId": profileID, "url": value}
	var result struct {
		URL string `json:"url"`
	}
	return c.do(ctx, http.MethodPut, "/v1/nodes/test-url", newRequestID("node-test-url"), request, &result)
}

func (c *DaemonCapabilities) TestNodes(ctx context.Context, request NodeTestRequest) <-chan NodeTestEvent {
	result := make(chan NodeTestEvent, 32)
	go func() {
		defer close(result)
		path := "/v1/nodes/test"
		payload := map[string]any{"profileId": request.ProfileID, "groupId": request.GroupID, "concurrency": request.Concurrency, "limit": request.Limit}
		if request.NodeID != "" {
			path = "/v1/nodes/test-single"
			payload = map[string]any{"profileId": request.ProfileID, "groupId": request.GroupID, "nodeId": request.NodeID}
		}
		if request.URL != "" {
			payload["url"] = request.URL
		}
		metric := request.Metric
		if metric == "" {
			metric = "delay"
		}
		// Earlier daemons that support downloads default to both metrics.
		payload["metric"] = metric
		body, err := c.client.OpenStream(ctx, http.MethodPost, path, newRequestID("node-test"), payload)
		if err != nil {
			sendNodeTestEvent(ctx, result, NodeTestEvent{Err: c.mapError(err), Finished: true})
			return
		}
		defer body.Close()
		decoder := ipc.NewStreamDecoder(body)
		for {
			event, decodeErr := decoder.Next(ctx)
			if decodeErr != nil {
				if errors.Is(decodeErr, ipc.ErrRequestCancelled) || ctx.Err() != nil {
					sendNodeTestEvent(ctx, result, NodeTestEvent{Err: ctx.Err(), Finished: true})
					return
				}
				sendNodeTestEvent(ctx, result, NodeTestEvent{Err: c.mapError(decodeErr), Finished: true})
				return
			}
			switch event.Kind {
			case "event":
				var value struct {
					Done             int            `json:"done"`
					Total            int            `json:"total"`
					Name             string         `json:"name"`
					Delay            int            `json:"delayMs"`
					Status           NodeTestStatus `json:"status"`
					DownloadStatus   NodeTestStatus `json:"downloadStatus"`
					DownloadMBps     float64        `json:"downloadMBps"`
					DownloadTestedAt time.Time      `json:"downloadTestedAt"`
					TestedAt         time.Time      `json:"testedAt"`
				}
				if err := json.Unmarshal(event.Data, &value); err != nil {
					sendNodeTestEvent(ctx, result, NodeTestEvent{Err: err, Finished: true})
					return
				}
				status := value.Status
				if status == "" && value.DownloadStatus == "" {
					status = NodeTestStatusFailed
					if value.Delay > 0 {
						status = NodeTestStatusSuccess
					}
				}
				measured := &NodeDelay{
					NodeID: domain.NodeID(value.Name), Status: status,
					Delay: time.Duration(value.Delay) * time.Millisecond, TestedAt: value.TestedAt,
					DownloadStatus: value.DownloadStatus, DownloadMBps: value.DownloadMBps, DownloadTestedAt: value.DownloadTestedAt,
				}
				sendNodeTestEvent(ctx, result, NodeTestEvent{Done: value.Done, Total: value.Total, Result: measured})
			case "done":
				var value struct{ Done, Total int }
				_ = json.Unmarshal(event.Data, &value)
				sendNodeTestEvent(ctx, result, NodeTestEvent{Done: value.Done, Total: value.Total, Finished: true})
				return
			case "error":
				if event.Error == nil {
					sendNodeTestEvent(ctx, result, NodeTestEvent{Err: errors.New("stream error event is missing details"), Finished: true})
				} else {
					sendNodeTestEvent(ctx, result, NodeTestEvent{Err: c.mapError(&ipc.Error{Body: *event.Error}), Finished: true})
				}
				return
			}
		}
	}()
	return result
}

func (c *DaemonCapabilities) Subscription(ctx context.Context, profileID string) (Subscription, error) {
	var value daemon.SubscriptionInfo
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/subscription", profileID), "", nil, &value); err != nil {
		return Subscription{}, err
	}
	return Subscription{ID: value.ID, Name: value.Name, URL: value.URL, Enabled: value.Enabled}, nil
}

func (c *DaemonCapabilities) SetSubscription(ctx context.Context, profileID, value string) error {
	var result map[string]any
	return c.do(ctx, http.MethodPut, "/v1/subscription", newRequestID("subscription-set"), map[string]string{"profileId": profileID, "url": value}, &result)
}

func (c *DaemonCapabilities) UpdateSubscription(ctx context.Context, profileID string) error {
	var result map[string]any
	return c.do(ctx, http.MethodPost, "/v1/subscription", newRequestID("subscription-update"), map[string]string{"profileId": profileID}, &result)
}

func (c *DaemonCapabilities) Whitelist(ctx context.Context, profileID string) ([]string, error) {
	var value []string
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/routes/whitelist", profileID), "", nil, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (c *DaemonCapabilities) AddWhitelist(ctx context.Context, profileID, value string) error {
	return c.whitelistMutation(ctx, http.MethodPost, "add", profileID, value, "")
}
func (c *DaemonCapabilities) RemoveWhitelist(ctx context.Context, profileID, value string) error {
	return c.whitelistMutation(ctx, http.MethodDelete, "remove", profileID, value, "")
}
func (c *DaemonCapabilities) EditWhitelist(ctx context.Context, profileID, oldValue, newValue string) error {
	return c.whitelistMutation(ctx, http.MethodPut, "edit", profileID, newValue, oldValue)
}
func (c *DaemonCapabilities) RouteRules(ctx context.Context, profileID string) (RouteRules, error) {
	var value RouteRules
	err := c.do(ctx, http.MethodGet, capabilityPath("/v1/routes/rules", profileID), "", nil, &value)
	return value, err
}
func (c *DaemonCapabilities) AddRouteRule(ctx context.Context, profileID, target, value string) error {
	return c.routeRuleMutation(ctx, http.MethodPost, profileID, target, "", value)
}
func (c *DaemonCapabilities) RemoveRouteRule(ctx context.Context, profileID, target, value string) error {
	return c.routeRuleMutation(ctx, http.MethodDelete, profileID, target, "", value)
}
func (c *DaemonCapabilities) EditRouteRule(ctx context.Context, profileID, target, oldValue, value string) error {
	return c.routeRuleMutation(ctx, http.MethodPut, profileID, target, oldValue, value)
}
func (c *DaemonCapabilities) routeRuleMutation(ctx context.Context, method, profileID, target, oldValue, value string) error {
	var result map[string]any
	request := map[string]string{"profileId": profileID, "target": target, "value": value, "oldValue": oldValue}
	return c.do(ctx, method, "/v1/routes/rules", newRequestID("route-rule"), request, &result)
}
func (c *DaemonCapabilities) whitelistMutation(ctx context.Context, method, action, profileID, value, oldValue string) error {
	var result map[string]any
	request := map[string]string{"profileId": profileID, "domain": value}
	if oldValue != "" {
		request["oldDomain"] = oldValue
	}
	return c.do(ctx, method, "/v1/routes/whitelist", newRequestID("whitelist-"+action), request, &result)
}

func (c *DaemonCapabilities) ApplyRoutePreset(ctx context.Context, profileID, preset string) error {
	var result map[string]any
	return c.do(ctx, http.MethodPost, "/v1/routes/preset", newRequestID("route-preset"), map[string]string{"profileId": profileID, "preset": preset}, &result)
}

func (c *DaemonCapabilities) DiagnoseRoute(ctx context.Context, profileID, input string) (RouteDiagnosis, error) {
	var value daemon.RouteInfo
	path := addQuery(capabilityPath("/v1/routes/diagnose", profileID), "input", input)
	if err := c.do(ctx, http.MethodGet, path, "", nil, &value); err != nil {
		return RouteDiagnosis{}, err
	}
	return RouteDiagnosis{Input: value.Input, Host: value.Host, MatchedRule: value.MatchedRule, Target: value.Target, CurrentNode: value.CurrentNode, Confidence: value.Confidence, Note: value.Note}, nil
}

func (c *DaemonCapabilities) Connections(ctx context.Context, request ConnectionRequest) ([]Connection, error) {
	var values []daemon.ConnectionInfo
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/connections", request.ProfileID.String()), "", nil, &values); err != nil {
		return nil, err
	}
	result := make([]Connection, 0, len(values))
	for _, value := range values {
		result = append(result, convertConnectionInfo(value))
	}
	return result, nil
}

func (c *DaemonCapabilities) CloseAllConnections(ctx context.Context, profileID string) error {
	request := map[string]string{"profileId": profileID}
	var result struct {
		Closed bool `json:"closed"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/connections/close-all", newRequestID("connections-close-all"), request, &result); err != nil {
		return err
	}
	if !result.Closed {
		return &Error{Code: ErrorCodeDaemonUnavailable, Message: "daemon 未确认断开连接的结果"}
	}
	return nil
}

func (c *DaemonCapabilities) FollowConnections(ctx context.Context, request ConnectionRequest) <-chan ConnectionEvent {
	result := make(chan ConnectionEvent, 64)
	go func() {
		defer close(result)
		if c == nil || c.client == nil {
			sendConnectionEvent(ctx, result, ConnectionEvent{Err: &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}, Finished: true})
			return
		}
		path := capabilityPath("/v1/connections/follow", request.ProfileID.String())
		if request.IncludeTraffic {
			path = addQuery(path, "includeTraffic", "true")
		}
		body, err := c.client.OpenStream(ctx, http.MethodGet, path, newRequestID("connections-follow"), nil)
		if err != nil {
			sendConnectionEvent(ctx, result, ConnectionEvent{Err: c.mapError(err), Finished: true})
			return
		}
		defer body.Close()
		decoder := ipc.NewStreamDecoder(body)
		for {
			event, decodeErr := decoder.Next(ctx)
			if decodeErr != nil {
				if ctx.Err() != nil || errors.Is(decodeErr, ipc.ErrRequestCancelled) {
					sendConnectionEvent(ctx, result, ConnectionEvent{Err: ctx.Err(), Finished: true})
				} else {
					sendConnectionEvent(ctx, result, ConnectionEvent{Err: c.mapError(decodeErr), Finished: true})
				}
				return
			}
			switch event.Kind {
			case "event":
				var value daemon.ConnectionEvent
				if err := json.Unmarshal(event.Data, &value); err != nil {
					sendConnectionEvent(ctx, result, ConnectionEvent{Seq: event.Seq, Err: err, Finished: true})
					return
				}
				action := ConnectionAction(value.Action)
				next := ConnectionEvent{Seq: event.Seq, Action: action, Time: value.Time}
				switch {
				case action == ConnectionActionTraffic && request.IncludeTraffic && value.Traffic != nil && value.Connection == nil:
					next.Traffic = convertConnectionTraffic(value.Traffic)
				case (action == ConnectionActionOpen || action == ConnectionActionUpdate || action == ConnectionActionClosed) && value.Connection != nil && value.Traffic == nil:
					connection := convertConnectionInfo(*value.Connection)
					next.Connection = &connection
				default:
					sendConnectionEvent(ctx, result, ConnectionEvent{Seq: event.Seq, Err: errors.New("connection stream action is invalid"), Finished: true})
					return
				}
				if !sendConnectionEvent(ctx, result, next) {
					return
				}
			case "done":
				sendConnectionEvent(ctx, result, ConnectionEvent{Seq: event.Seq, Finished: true})
				return
			case "error":
				if event.Error == nil {
					sendConnectionEvent(ctx, result, ConnectionEvent{Seq: event.Seq, Err: errors.New("stream error event is missing details"), Finished: true})
				} else {
					sendConnectionEvent(ctx, result, ConnectionEvent{Seq: event.Seq, Err: c.mapError(&ipc.Error{Body: *event.Error}), Finished: true})
				}
				return
			}
		}
	}()
	return result
}

func convertConnectionTraffic(value *daemon.ConnectionTraffic) *ConnectionTraffic {
	traffic := &ConnectionTraffic{Total: TrafficRate(value.Total), Connections: make(map[string]TrafficRate, len(value.Connections))}
	for id, rate := range value.Connections {
		traffic.Connections[id] = TrafficRate(rate)
	}
	return traffic
}

func convertConnectionInfo(value daemon.ConnectionInfo) Connection {
	return Connection{
		ID: value.ID, Host: value.Host, DestinationIP: value.DestinationIP, DestinationPort: value.DestinationPort,
		Network: value.Network, Rule: value.Rule, RulePayload: value.RulePayload,
		Chains: append([]string(nil), value.Chains...), FinalNode: value.FinalNode,
		Upload: value.Upload, Download: value.Download, Start: value.Start,
		Warnings: append([]string(nil), value.Warnings...),
	}
}

func (c *DaemonCapabilities) ConfigBackup(ctx context.Context, profileID string) error {
	return c.configMutation(ctx, "backup", profileID)
}
func (c *DaemonCapabilities) ConfigRestore(ctx context.Context, profileID string) error {
	return c.configMutation(ctx, "restore", profileID)
}
func (c *DaemonCapabilities) configMutation(ctx context.Context, action, profileID string) error {
	var result map[string]any
	return c.do(ctx, http.MethodPost, "/v1/config/"+action, newRequestID("config-"+action), map[string]string{"profileId": profileID}, &result)
}

func (c *DaemonCapabilities) ReadConfig(ctx context.Context, profileID string) (ConfigDocument, error) {
	var value daemon.ConfigDocument
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/config/edit", profileID), "", nil, &value); err != nil {
		return ConfigDocument{}, err
	}
	return ConfigDocument{Content: value.Content, SHA256: value.SHA256}, nil
}

func (c *DaemonCapabilities) ReplaceConfig(ctx context.Context, profileID, expectedSHA256 string, content []byte) error {
	var result map[string]any
	request := map[string]any{"profileId": profileID, "expectedSha256": expectedSHA256, "content": content}
	return c.do(ctx, http.MethodPut, "/v1/config/edit", newRequestID("config-edit"), request, &result)
}

func (c *DaemonCapabilities) ListenerPorts(ctx context.Context, profileID string) (ListenerPortStatus, error) {
	var value daemon.ListenerPortStatus
	if err := c.do(ctx, http.MethodGet, capabilityPath("/v1/config/ports", profileID), "", nil, &value); err != nil {
		return ListenerPortStatus{}, err
	}
	return convertListenerPortStatus(value), nil
}

func (c *DaemonCapabilities) SetListenerPort(ctx context.Context, request SetListenerPortRequest) (ListenerPortStatus, error) {
	if err := request.Validate(); err != nil {
		return ListenerPortStatus{}, &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCodeInvalidArgument, Message: "监听端口参数无效", Err: err}
	}
	if c == nil || c.client == nil {
		return ListenerPortStatus{}, &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	requestID := strings.TrimSpace(request.RequestID)
	if requestID == "" {
		requestID = newRequestID("config-port")
	}
	var value daemon.ListenerPortStatus
	err := c.client.Do(ctx, http.MethodPut, "/v1/config/ports", requestID, map[string]any{
		"profileId": request.ProfileID, "field": request.Field, "port": request.Port,
	}, &value)
	if err == nil {
		return convertListenerPortStatus(value), nil
	}
	decodeListenerPortStatusError(err, &value)
	return convertListenerPortStatus(value), c.mapError(err)
}

func decodeListenerPortStatusError(err error, value *daemon.ListenerPortStatus) {
	var ipcErr *ipc.Error
	if value == nil || !errors.As(err, &ipcErr) {
		return
	}
	raw, ok := ipcErr.Body.Details["status"]
	if !ok {
		return
	}
	if encoded, marshalErr := json.Marshal(raw); marshalErr == nil {
		_ = json.Unmarshal(encoded, value)
	}
}

func convertListenerPortStatus(value daemon.ListenerPortStatus) ListenerPortStatus {
	ports := make([]ListenerPort, 0, len(value.Ports))
	for _, item := range value.Ports {
		ports = append(ports, ListenerPort{
			Field: item.Field, Host: item.Host, Port: item.Port, Required: item.Required,
			Enabled: item.Enabled, Networks: append([]string(nil), item.Networks...),
		})
	}
	return ListenerPortStatus{
		ProfileID: value.ProfileID, CoreState: value.CoreState, Restarted: value.Restarted, NextStart: value.NextStart,
		Ports: ports, PortConflicts: convertPortConflicts(value.PortConflicts),
	}
}

func (c *DaemonCapabilities) ProxyStatus(ctx context.Context, layer, profileID string) (ProxyConfigStatus, error) {
	path, err := proxyCapabilityPath(layer)
	if err != nil {
		return ProxyConfigStatus{}, err
	}
	var value daemon.ProxyConfigStatus
	if err := c.do(ctx, http.MethodGet, capabilityPath(path, profileID), "", nil, &value); err != nil {
		return ProxyConfigStatus{}, err
	}
	return convertProxyConfigStatus(value), nil
}

func (c *DaemonCapabilities) SetProxy(ctx context.Context, request ProxyRequest) (ProxyConfigStatus, error) {
	request.Action = "set"
	return c.proxyMutation(ctx, request)
}

func (c *DaemonCapabilities) RestoreProxy(ctx context.Context, request ProxyRequest) (ProxyConfigStatus, error) {
	request.Action = "restore"
	return c.proxyMutation(ctx, request)
}

func (c *DaemonCapabilities) DisableProxy(ctx context.Context, request ProxyRequest) (ProxyConfigStatus, error) {
	request.Action = "disable"
	return c.proxyMutation(ctx, request)
}

func (c *DaemonCapabilities) proxyMutation(ctx context.Context, request ProxyRequest) (ProxyConfigStatus, error) {
	if c == nil || c.client == nil {
		return ProxyConfigStatus{}, &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	path, err := proxyCapabilityPath(request.Layer)
	if err != nil {
		return ProxyConfigStatus{}, err
	}
	requestID := strings.TrimSpace(request.RequestID)
	if requestID == "" {
		requestID = newRequestID("proxy-" + request.Layer)
	}
	var value daemon.ProxyConfigStatus
	err = c.client.Do(ctx, http.MethodPut, path, requestID, map[string]any{
		"profileId": request.ProfileID, "action": request.Action, "target": request.Target,
		"host": request.Host, "port": request.Port,
	}, &value)
	if err != nil {
		return convertProxyConfigStatus(value), c.mapError(err)
	}
	return convertProxyConfigStatus(value), nil
}

func proxyCapabilityPath(layer string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case "system":
		return "/v1/proxy/system", nil
	case "env":
		return "/v1/proxy/env", nil
	default:
		return "", &Error{Category: ErrorCategoryInvalidArgument, Code: ErrorCodeInvalidArgument, Message: "代理层必须为 system 或 env"}
	}
}

func convertProxyConfigStatus(value daemon.ProxyConfigStatus) ProxyConfigStatus {
	endpoints := make([]ProxyEndpointStatus, 0, len(value.Endpoints))
	for _, item := range value.Endpoints {
		endpoints = append(endpoints, ProxyEndpointStatus{
			Target: item.Target, Scheme: item.Scheme, Host: item.Host, Port: item.Port,
			State: item.State, Warning: item.Warning,
		})
	}
	return ProxyConfigStatus{
		Layer: string(value.Layer), ProfileID: value.ProfileID, CoreState: value.CoreState,
		Managed: value.Managed, SnapshotAvailable: value.SnapshotAvailable, NextStart: value.NextStart,
		Endpoints: endpoints, Warnings: append([]string(nil), value.Warnings...), UpdatedAt: value.UpdatedAt,
	}
}

func (c *DaemonCapabilities) TailLogs(ctx context.Context, request LogRequest) ([]LogLine, error) {
	path := addQuery(capabilityPath("/v1/logs", request.ProfileID.String()), "lines", strconv.Itoa(request.Lines))
	var value struct {
		Content string `json:"content"`
	}
	if err := c.do(ctx, http.MethodGet, path, "", nil, &value); err != nil {
		return nil, err
	}
	return splitLogLines(value.Content), nil
}

func (c *DaemonCapabilities) FollowLogs(ctx context.Context, request LogRequest) <-chan LogEvent {
	result := make(chan LogEvent, 32)
	go func() {
		defer close(result)
		path := addQuery(capabilityPath("/v1/logs/follow", request.ProfileID.String()), "lines", strconv.Itoa(request.Lines))
		body, err := c.client.OpenStream(ctx, http.MethodGet, path, newRequestID("logs-follow"), nil)
		if err != nil {
			sendLogEvent(ctx, result, LogEvent{Err: c.mapError(err), Finished: true})
			return
		}
		defer body.Close()
		decoder := ipc.NewStreamDecoder(body)
		for {
			event, decodeErr := decoder.Next(ctx)
			if decodeErr != nil {
				if ctx.Err() != nil {
					sendLogEvent(ctx, result, LogEvent{Err: ctx.Err(), Finished: true})
				} else {
					sendLogEvent(ctx, result, LogEvent{Err: c.mapError(decodeErr), Finished: true})
				}
				return
			}
			switch event.Kind {
			case "event":
				var value struct {
					Line string `json:"line"`
				}
				if err := json.Unmarshal(event.Data, &value); err != nil {
					sendLogEvent(ctx, result, LogEvent{Err: err, Finished: true})
					return
				}
				sendLogEvent(ctx, result, LogEvent{Line: &LogLine{Message: value.Line}})
			case "done":
				sendLogEvent(ctx, result, LogEvent{Finished: true})
				return
			case "error":
				if event.Error == nil {
					sendLogEvent(ctx, result, LogEvent{Err: errors.New("stream error event is missing details"), Finished: true})
				} else {
					sendLogEvent(ctx, result, LogEvent{Err: c.mapError(&ipc.Error{Body: *event.Error}), Finished: true})
				}
				return
			}
		}
	}()
	return result
}

func (c *DaemonCapabilities) do(ctx context.Context, method, path, requestID string, request, result any) error {
	if c == nil || c.client == nil {
		return &Error{Category: ErrorCategoryDaemonUnavailable, Code: ErrorCodeDaemonUnavailable, Message: "daemon 客户端未配置"}
	}
	return c.mapError(c.client.Do(ctx, method, path, requestID, request, result))
}

func (c *DaemonCapabilities) mapError(err error) error {
	if err == nil {
		return nil
	}
	return mapIPCError(err)
}

func capabilityPath(path, profileID string) string {
	if strings.TrimSpace(profileID) == "" {
		return path
	}
	return addQuery(path, "profileId", profileID)
}

func addQuery(path, key, value string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + url.QueryEscape(key) + "=" + url.QueryEscape(value)
}

func convertGroups(values []daemon.GroupInfo) []Group {
	result := make([]Group, 0, len(values))
	for _, value := range values {
		result = append(result, convertGroup(value))
	}
	return result
}

func convertGroup(value daemon.GroupInfo) Group {
	nodes := make([]domain.NodeID, 0, len(value.Nodes))
	for _, node := range value.Nodes {
		nodes = append(nodes, domain.NodeID(node))
	}
	states := make([]GroupNodeState, 0, len(value.NodeStates))
	for _, value := range value.NodeStates {
		state := GroupNodeState{NodeID: value.NodeID, Testable: value.Testable}
		if value.Latest != nil {
			state.Latest = &NodeDelay{
				NodeID: value.NodeID, Status: NodeTestStatus(value.Latest.Status),
				Delay: time.Duration(value.Latest.DelayMS) * time.Millisecond, TestedAt: value.Latest.TestedAt,
				DownloadStatus: NodeTestStatus(value.Latest.DownloadStatus), DownloadMBps: value.Latest.DownloadMBps, DownloadTestedAt: value.Latest.DownloadTestedAt,
			}
		}
		states = append(states, state)
	}
	return Group{ID: value.ID, Name: value.Name, Type: value.Type, SelectedNodeID: domain.NodeID(value.SelectedNode), NodeIDs: nodes, NodeStates: states, TestURL: value.TestURL}
}

func (c *DaemonCapabilities) convertModeStatus(value daemon.ModeStatus) RoutingModeStatus {
	rules := make([]RuleSetHealth, 0, len(value.RuleSets))
	for _, item := range value.RuleSets {
		rules = append(rules, RuleSetHealth{Name: item.Name, Available: item.Available, Loaded: item.Loaded})
	}
	result := RoutingModeStatus{
		ProfileID: value.ProfileID, ConfigMode: value.ConfigMode, RuntimeMode: value.RuntimeMode,
		RuntimeAvailable: value.RuntimeAvailable, CoreState: value.CoreState,
		EffectiveGroup: value.EffectiveGroup, EffectiveNode: value.EffectiveNode,
		RuleSets: rules, ActiveConnections: value.ActiveConnections,
		ConnectionsAvailable: value.ConnectionsAvailable, ConnectionsClosed: value.ConnectionsClosed,
		NextStart: value.NextStart, OperationID: value.OperationID, OperationPhase: value.OperationPhase,
		Warnings: append([]string(nil), value.Warnings...), Listeners: convertListeners(value.Listeners),
		SystemProxy: convertProxySources(value.SystemProxy),
	}
	if c != nil && c.lookupEnv != nil {
		environment := platform.DiagnoseProxySources(value.Listeners, platform.InspectProxyEnvironment(c.lookupEnv))
		result.EnvironmentProxy = convertProxySources(environment)
		for _, source := range environment {
			if source.Warning != "" {
				result.Warnings = appendUniqueWarning(result.Warnings, source.Warning)
			}
		}
	}
	if result.EnvironmentProxy == nil {
		result.EnvironmentProxy = []ProxySourceStatus{}
	}
	return result
}

func appendUniqueWarning(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func convertListeners(values []platform.ProxyListener) []ProxyListener {
	result := make([]ProxyListener, 0, len(values))
	for _, value := range values {
		result = append(result, ProxyListener{Protocol: value.Protocol, Host: value.Host, Port: value.Port})
	}
	return result
}

func convertProxySources(values []platform.ProxySource) []ProxySourceStatus {
	result := make([]ProxySourceStatus, 0, len(values))
	for _, value := range values {
		var endpoint *ProxyEndpoint
		if value.Endpoint != nil {
			endpoint = &ProxyEndpoint{Scheme: value.Endpoint.Scheme, Host: value.Endpoint.Host, Port: value.Endpoint.Port}
		}
		result = append(result, ProxySourceStatus{Source: value.Source, ExpectedProtocol: value.ExpectedProtocol, State: string(value.State), Endpoint: endpoint, Warning: value.Warning})
	}
	return result
}

func splitLogLines(content string) []LogLine {
	lines := strings.Split(content, "\n")
	result := make([]LogLine, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			result = append(result, LogLine{Message: line})
		}
	}
	return result
}

func sendNodeTestEvent(ctx context.Context, output chan<- NodeTestEvent, event NodeTestEvent) bool {
	select {
	case output <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func sendLogEvent(ctx context.Context, output chan<- LogEvent, event LogEvent) bool {
	select {
	case output <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func sendConnectionEvent(ctx context.Context, output chan<- ConnectionEvent, event ConnectionEvent) bool {
	select {
	case output <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

var _ CapabilityAPI = (*DaemonCapabilities)(nil)
