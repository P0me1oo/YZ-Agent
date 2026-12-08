package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/P0me1oo/YZ-Agent/internal/binding"
	"github.com/P0me1oo/YZ-Agent/internal/config"
	"github.com/P0me1oo/YZ-Agent/internal/nlog"
	"github.com/go-viper/mapstructure/v2"
)

var (
	trafficMapPool = sync.Pool{New: func() interface{} { return make(map[string][2]int64) }}
	aliveMapPool   = sync.Pool{New: func() interface{} { return make(map[string][]string) }}
	onlineMapPool  = sync.Pool{New: func() interface{} { return make(map[string]int) }}
)

// Client communicates with the Xboard panel API.
// When machineID > 0 the client uses machine-level authentication
// (machine_id + token) instead of the legacy (token + node_type) scheme.
type Client struct {
	scopedAccounting atomic.Bool
	onBindingDeleted func(binding.Confirmation)

	baseURL                string
	token                  string
	nodeID                 int
	nodeType               string
	machineID              int
	httpClient             *http.Client
	snapshotSlots          chan struct{}
	hostMonitoringParent   *Client
	hostMonitoringDisabled atomic.Bool
	hostMetricsEnabled     atomic.Bool
	lastHostSample         atomic.Int64

	configETag string
	userETag   string
	etagMu     sync.Mutex

	apiSuccess              atomic.Uint64
	accessLog               atomic.Pointer[accessLogState]
	blockLog                atomic.Bool
	agentLog                atomic.Bool
	agentLogEvents          atomic.Bool
	agentLogMinLevel        atomic.Int32
	apiFailure              atomic.Uint64
	realtime                realtimeClient
	deviceHandover          atomic.Bool
	deviceHandoverWS        atomic.Bool
	deviceHandoverRenewal   atomic.Bool
	deviceHandoverAdmitSync atomic.Bool
	deviceLeaseCache        atomic.Bool
}

// NewClient creates a new panel API client.
func NewClient(cfg config.PanelConfig) *Client {
	return &Client{
		baseURL:       strings.TrimRight(cfg.URL, "/"),
		token:         cfg.Token,
		nodeID:        cfg.NodeID,
		nodeType:      cfg.NodeType,
		machineID:     cfg.MachineID,
		snapshotSlots: make(chan struct{}, 1),
		httpClient: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: sameOriginRedirect,
			Transport: &http.Transport{
				MaxIdleConns:        10,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	origin := via[0].URL
	if len(via) >= 10 || req.URL.User != nil || req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

// ForNode returns a new client bound to a specific node_id, sharing the
// same base URL, auth and HTTP transport. ETags and metric counters start fresh.
func (c *Client) ForNode(nodeID int) *Client {
	return &Client{
		baseURL:              c.baseURL,
		token:                c.token,
		nodeID:               nodeID,
		nodeType:             c.nodeType,
		machineID:            c.machineID,
		httpClient:           c.httpClient,
		snapshotSlots:        c.snapshotSlots,
		hostMonitoringParent: c,
	}
}

// ResetConfigETag clears the cached config ETag so the next GetConfig call
// returns a full response instead of 304. Used by machine mode after a
// pre-fetch to probe the transport type.
func (c *Client) ResetConfigETag() {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	c.configETag = ""
}

// ETags 返回当前已提交的条件请求标识，供一次完整同步失败时回滚。
func (c *Client) ETags() (configETag, userETag string) {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	return c.configETag, c.userETag
}

// RestoreETags 恢复上一次完整同步前的条件请求标识。
func (c *Client) RestoreETags(configETag, userETag string) {
	c.etagMu.Lock()
	c.configETag = configETag
	c.userETag = userETag
	c.etagMu.Unlock()
}

// Handshake calls the new v2 API to get WS config + initial data in one shot.
func (c *Client) Handshake() (*HandshakeResponse, error) {
	return c.HandshakeContext(context.Background())
}
func (c *Client) HandshakeContext(ctx context.Context) (*HandshakeResponse, error) {
	payload := map[string]interface{}{"device_handover": 1, "traffic_accounting": "routes-v1", "traffic_accounting_versions": []string{scopedTrafficVersion}, "relay_firewall": 1, "access_policy": 1}
	if runtime.GOOS == "linux" {
		payload["wireguard_relay"] = 1
	}
	c.injectAuth(payload)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.doRequestContext(ctx, "POST", "/api/v2/server/handshake", body, "")
	if err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUpgradeRequired {
			return nil, fmt.Errorf("面板要求升级 Agent 的流量计量协议 (HTTP %d)", resp.StatusCode)
		}
		return nil, fmt.Errorf("handshake status %d", resp.StatusCode)
	}

	var hs HandshakeResponse
	if err := json.NewDecoder(resp.Body).Decode(&hs); err != nil {
		return nil, fmt.Errorf("decode handshake: %w", err)
	}
	if hs.TrafficAccounting != "" && hs.TrafficAccounting != scopedTrafficVersion && hs.TrafficAccounting != "routes-v1" {
		return nil, fmt.Errorf("面板选择了不支持的计量协议 %q", hs.TrafficAccounting)
	}
	if hs.TrafficAccounting == scopedTrafficVersion && (hs.Realtime.Version != 1 || !hs.Realtime.TrafficAck) {
		return nil, fmt.Errorf("分项计量需要面板确认每个流量批次")
	}
	c.scopedAccounting.Store(hs.TrafficAccounting == scopedTrafficVersion)
	if hs.WebSocket.Enabled {
		ws, err := url.Parse(hs.WebSocket.WSURL)
		if err != nil || ws.Hostname() == "" || ws.User != nil ||
			(ws.Scheme != "ws" && ws.Scheme != "wss") || (strings.HasPrefix(strings.ToLower(c.baseURL), "https://") && ws.Scheme != "wss") {
			hs.WebSocket.Enabled, hs.WebSocket.WSURL = false, ""
			nlog.Core().Warn("面板返回的 WebSocket 地址无效，继续使用 HTTP 接口")
		}
	}
	c.applyLogPolicy(hs.LogPolicy)
	c.applyHostMonitoring(hs.HostMonitoring)
	c.realtime.enabled.Store(hs.Realtime.Version == 1 && hs.Realtime.TrafficAck)
	c.applyAccessLog(&hs.AccessLog)
	c.blockLog.Store(hs.BlockLog.Version == 1)
	c.agentLog.Store(hs.AgentLog.Version == 1)
	c.agentLogEvents.Store(hs.AgentLog.Version == 1 && containsXrayCrash(hs.AgentLog.Events))
	c.agentLogMinLevel.Store(agentLogLevel(hs.AgentLog.MinLevel))
	c.deviceHandover.Store(hs.Realtime.DeviceHandover == 1)
	c.deviceHandoverWS.Store(hs.Realtime.DeviceHandover == 1 && hs.Realtime.DeviceHandoverWS == 1)
	c.deviceHandoverRenewal.Store(hs.Realtime.DeviceHandover == 1 && hs.Realtime.DeviceHandoverRenewal == 1)
	c.deviceHandoverAdmitSync.Store(hs.Realtime.DeviceHandover == 1 && hs.Realtime.DeviceHandoverAdmitSync == 1)
	c.deviceLeaseCache.Store(hs.Realtime.DeviceHandover == 1 && hs.Realtime.DeviceLeaseCache == 1)
	return &hs, nil
}

// Report sends consolidated traffic + alive + status data to the panel.
// The optional metrics map allows the node to submit richer telemetry
// (active connections, per-core CPU, GC stats, limiter hits, etc.)
// without changing the core schema of status.
// relayTraffic 是入口内部出站按逻辑节点统计的中转流量，只用于落地线路运营数据，
// 不作为用户套餐流量。
// relayUserTraffic 是同一组计数按用户和逻辑落地节点拆分的归属数据。
type ConnectionSnapshot struct {
	IPs   map[int]map[string]int
	Users map[int]int
	Relay map[int]map[int]int
}

func (c *Client) Report(reportID string, traffic map[int][2]int64, relayTraffic map[int][2]int64,
	relayUserTraffic map[int]map[int][2]int64,
	relayUserAlive map[int]map[int][]string,
	alive map[int][]string, online map[int]int,
	cpu float64, mem, swap, disk [2]uint64,
	metrics map[string]interface{},
	limitEvents []LimitEvent, counts ...ConnectionSnapshot,
) error {
	return c.ReportContext(context.Background(), reportID, traffic, relayTraffic, relayUserTraffic, relayUserAlive, alive, online, cpu, mem, swap, disk, metrics, limitEvents, counts...)
}

func (c *Client) ReportContext(ctx context.Context, reportID string, traffic map[int][2]int64, relayTraffic map[int][2]int64,
	relayUserTraffic map[int]map[int][2]int64,
	relayUserAlive map[int]map[int][]string,
	alive map[int][]string, online map[int]int,
	cpu float64, mem, swap, disk [2]uint64,
	metrics map[string]interface{},
	limitEvents []LimitEvent, counts ...ConnectionSnapshot,
) error {
	if c.scopedAccounting.Load() {
		return fmt.Errorf("当前面板要求分项流量账单")
	}
	payload := make(map[string]interface{})
	payload["traffic_accounting"] = "routes-v1"
	if reportID != "" {
		payload["report_id"] = reportID
	}

	if len(relayTraffic) > 0 {
		r := make(map[string][2]int64, len(relayTraffic))
		loads := map[string][2]int64{}
		for nodeID, d := range relayTraffic {
			if nodeID < 0 {
				loads[strconv.Itoa(-nodeID)] = d
				continue
			}
			r[strconv.Itoa(nodeID)] = d
		}
		if len(loads) > 0 {
			payload["relay_loads"] = loads
		}
		if len(r) > 0 {
			payload["relay_traffic"] = r
		}
	}

	if len(relayUserTraffic) > 0 {
		r := make(map[string]map[string][2]int64, len(relayUserTraffic))
		for userID, nodes := range relayUserTraffic {
			if len(nodes) == 0 {
				continue
			}
			entry := make(map[string][2]int64, len(nodes))
			for nodeID, d := range nodes {
				entry[strconv.Itoa(nodeID)] = d
			}
			if len(entry) > 0 {
				r[strconv.Itoa(userID)] = entry
			}
		}
		if len(r) > 0 {
			payload["relay_user_traffic"] = r
		}
	}

	if len(traffic) > 0 {
		t := trafficMapPool.Get().(map[string][2]int64)
		for uid, d := range traffic {
			t[strconv.Itoa(uid)] = d
		}
		payload["traffic"] = t
		defer func() {
			for k := range t {
				delete(t, k)
			}
			trafficMapPool.Put(t)
		}()
	}

	if len(limitEvents) > 0 {
		payload["limit_events"] = limitEvents
	}

	if c.RealtimeEnabled() {
		return c.reportRealtime(ctx, payload)
	}

	if len(relayUserAlive) > 0 {
		r := make(map[string]map[string][]string, len(relayUserAlive))
		for userID, nodes := range relayUserAlive {
			entry := make(map[string][]string, len(nodes))
			for nodeID, ips := range nodes {
				if len(ips) > 0 {
					entry[strconv.Itoa(nodeID)] = ips
				}
			}
			if len(entry) > 0 {
				r[strconv.Itoa(userID)] = entry
			}
		}
		if len(r) > 0 {
			payload["relay_user_alive"] = r
		}
	}

	if alive != nil {
		a := aliveMapPool.Get().(map[string][]string)
		for uid, ips := range alive {
			a[strconv.Itoa(uid)] = ips
		}
		payload["alive"] = a
		defer func() {
			for k := range a {
				delete(a, k)
			}
			aliveMapPool.Put(a)
		}()
	}

	if online != nil {
		o := onlineMapPool.Get().(map[string]int)
		for uid, count := range online {
			o[strconv.Itoa(uid)] = count
		}
		payload["online"] = o
		defer func() {
			for k := range o {
				delete(o, k)
			}
			onlineMapPool.Put(o)
		}()
	}
	if len(counts) > 0 {
		if ips := counts[0].IPs; ips != nil {
			payload["ip_connection_counts"] = ips
		}
		if users := counts[0].Users; users != nil {
			payload["connection_counts"] = users
		}
		if relay := counts[0].Relay; len(relay) > 0 {
			payload["relay_connection_counts"] = relay
		}
	}

	status := map[string]interface{}{
		"cpu":  cpu,
		"mem":  map[string]interface{}{"total": mem[0], "used": mem[1]},
		"swap": map[string]interface{}{"total": swap[0], "used": swap[1]},
		"disk": map[string]interface{}{"total": disk[0], "used": disk[1]},
	}
	state := c.filterHostState(StatePayload{Status: status, Metrics: metrics})
	if state.Status != nil {
		payload["status"] = state.Status
	}
	if len(state.Metrics) > 0 {
		payload["metrics"] = state.Metrics
	}

	return c.postJSONContext(ctx, "/api/v2/server/report", payload)
}

// decodeWeakRaw decodes an interface (from JSON map) into a struct using weak type conversion.
func decodeWeakRaw(input map[string]interface{}, output interface{}) error {
	config := &mapstructure.DecoderConfig{
		Metadata:         nil,
		Result:           output,
		WeaklyTypedInput: true,
		TagName:          "json",
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			func(f, t reflect.Type, v interface{}) (interface{}, error) {
				// Handle []interface{} -> StringOrArray
				if t == reflect.TypeOf(StringOrArray("")) && f.Kind() == reflect.Slice {
					arr, _ := v.([]interface{})
					var strs []string
					for _, x := range arr {
						if s, ok := x.(string); ok {
							strs = append(strs, s)
						}
					}
					return StringOrArray(strings.Join(strs, "\n")), nil
				}
				return v, nil
			},
			mapstructure.StringToSliceHookFunc(","),
		),
	}
	decoder, _ := mapstructure.NewDecoder(config)
	return decoder.Decode(input)
}

// configPath returns the API path for config fetching.
// Machine mode uses the v2 endpoint; legacy mode uses the v1 UniProxy endpoint.
func (c *Client) configPath() string {
	if c.machineID > 0 {
		return "/api/v2/server/config"
	}
	return "/api/v1/server/UniProxy/config"
}

// userPath returns the API path for user fetching.
func (c *Client) userPath() string {
	if c.machineID > 0 {
		return "/api/v2/server/user"
	}
	return "/api/v1/server/UniProxy/user"
}

// GetConfig fetches node configuration. Returns nil if not modified (304).
func (c *Client) GetConfig() (*NodeConfig, error) {
	return c.GetConfigContext(context.Background())
}

func (c *Client) GetConfigContext(ctx context.Context) (*NodeConfig, error) {
	configETag, _ := c.ETags()
	resp, err := c.doRequestContext(ctx, "GET", c.configPath(), nil, configETag)
	if err != nil {
		return nil, fmt.Errorf("get config: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusNotModified {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}

	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode raw config: %w", err)
	}

	var cfg NodeConfig
	// Use mapstructure for weak type conversion (string -> int, bool -> string, etc.)
	if err := decodeWeakRaw(raw, &cfg); err != nil {
		return nil, fmt.Errorf("weak decode config: %w", err)
	}

	// Basic validation
	if cfg.Protocol == "" {
		return nil, fmt.Errorf("invalid config: missing protocol")
	}

	if etag := resp.Header.Get("ETag"); etag != "" {
		c.etagMu.Lock()
		c.configETag = etag
		c.etagMu.Unlock()
	}
	return &cfg, nil
}

// GetUsers fetches available users. Returns nil if not modified (304).
func (c *Client) GetUsers() ([]User, error) {
	return c.GetUsersContext(context.Background())
}

func (c *Client) GetUsersContext(ctx context.Context) ([]User, error) {
	_, userETag := c.ETags()
	resp, err := c.doRequestContext(ctx, "GET", c.userPath(), nil, userETag)
	if err != nil {
		return nil, fmt.Errorf("get users: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusNotModified {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}

	var usersResp UsersResponse
	if err := json.NewDecoder(resp.Body).Decode(&usersResp); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	if etag := resp.Header.Get("ETag"); etag != "" {
		c.etagMu.Lock()
		c.userETag = etag
		c.etagMu.Unlock()
	}
	return usersResp.Users, nil
}

// PushTraffic submits per-user traffic data
func (c *Client) PushTraffic(data map[int][2]int64) error {
	if len(data) == 0 {
		return nil
	}
	payload := make(map[string]interface{}, len(data))
	for uid, traffic := range data {
		payload[strconv.Itoa(uid)] = traffic
	}
	return c.postJSON("/api/v1/server/UniProxy/push", payload)
}

// PushAlive submits online user IPs
func (c *Client) PushAlive(data map[int][]string) error {
	if len(data) == 0 {
		return nil
	}
	payload := make(map[string]interface{}, len(data))
	for uid, ips := range data {
		payload[strconv.Itoa(uid)] = ips
	}
	return c.postJSON("/api/v1/server/UniProxy/alive", payload)
}

// PushStatus submits system status to the panel
func (c *Client) PushStatus(cpu float64, mem, swap, disk [2]uint64) error {
	payload := map[string]interface{}{
		"cpu":  cpu,
		"mem":  map[string]interface{}{"total": mem[0], "used": mem[1]},
		"swap": map[string]interface{}{"total": swap[0], "used": swap[1]},
		"disk": map[string]interface{}{"total": disk[0], "used": disk[1]},
	}
	return c.postJSON("/api/v1/server/UniProxy/status", payload)
}

// ResetETags clears cached ETags, forcing full responses
func (c *Client) ResetETags() {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	c.configETag = ""
	c.userETag = ""
}

// GetMachineNodes fetches the list of active nodes bound to this machine.
func (c *Client) GetMachineNodes() (*MachineNodesResponse, error) {
	return c.GetMachineNodesContext(context.Background())
}

func (c *Client) GetMachineNodesContext(ctx context.Context) (*MachineNodesResponse, error) {
	resp, err := c.doRequestContext(ctx, "POST", "/api/v2/server/machine/nodes", nil, "")
	if err != nil {
		return nil, fmt.Errorf("get machine nodes: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("machine nodes status %d: %s", resp.StatusCode, body)
	}

	var out MachineNodesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode machine nodes: %w", err)
	}
	c.applyLogPolicy(out.LogPolicy)
	c.applyHostMonitoring(out.HostMonitoring)
	c.applyAccessLog(out.AccessLog)
	return &out, nil
}

// ReportMachineStatus sends machine-level load metrics to the panel.
// netIn/netOut are bytes/sec; negative values mean "unavailable" (first sample).
func (c *Client) ReportMachineStatus(cpu float64, mem, swap, disk [2]uint64, netIn, netOut float64) error {
	return c.ReportMachineStatusContext(context.Background(), cpu, mem, swap, disk, netIn, netOut)
}

func (c *Client) ReportMachineStatusContext(ctx context.Context, cpu float64, mem, swap, disk [2]uint64, netIn, netOut float64) error {
	if !c.HostMonitoringEnabled() {
		return nil
	}
	payload := map[string]interface{}{
		"cpu":  cpu,
		"mem":  map[string]interface{}{"total": mem[0], "used": mem[1]},
		"swap": map[string]interface{}{"total": swap[0], "used": swap[1]},
		"disk": map[string]interface{}{"total": disk[0], "used": disk[1]},
	}
	if netIn >= 0 && netOut >= 0 {
		payload["net"] = map[string]interface{}{"in_speed": netIn, "out_speed": netOut}
	}
	return c.postJSONContext(ctx, "/api/v2/server/machine/status", payload)
}

// injectAuth writes authentication fields into a payload map.
func (c *Client) injectAuth(m map[string]interface{}) {
	m["token"] = c.token
	if c.machineID > 0 {
		m["machine_id"] = c.machineID
		if c.nodeID > 0 {
			m["node_id"] = c.nodeID
		}
	} else {
		m["node_id"] = c.nodeID
		if c.nodeType != "" {
			m["node_type"] = c.nodeType
		}
	}
}

// authQuery builds URL query parameters for GET requests.
func (c *Client) authQuery() url.Values {
	q := url.Values{}
	q.Set("token", c.token)
	if c.machineID > 0 {
		q.Set("machine_id", strconv.Itoa(c.machineID))
		if c.nodeID > 0 {
			q.Set("node_id", strconv.Itoa(c.nodeID))
		}
	} else {
		q.Set("node_id", strconv.Itoa(c.nodeID))
		if c.nodeType != "" {
			q.Set("node_type", c.nodeType)
		}
	}
	return q
}

// postJSON marshals a map payload (with auth fields injected) and POSTs it.
func (c *Client) postJSON(path string, payload map[string]interface{}) error {
	return c.postJSONContext(context.Background(), path, payload)
}

func (c *Client) postJSONContext(ctx context.Context, path string, payload map[string]interface{}) error {
	c.injectAuth(payload)

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	resp, err := c.doRequestContext(ctx, "POST", path, body, "")
	if err != nil {
		return fmt.Errorf("post %s: %w", path, err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("status %d: %s", resp.StatusCode, respBody)
	}
	// 成功次数已在 doRequest 中按响应状态计入，这里不再重复累加。
	return nil
}

func (c *Client) doRequest(method, path string, body []byte, ifNoneMatch string) (*http.Response, error) {
	return c.doRequestContext(context.Background(), method, path, body, ifNoneMatch)
}

func (c *Client) doRequestContext(ctx context.Context, method, path string, body []byte, ifNoneMatch string) (*http.Response, error) {
	fullURL := c.baseURL + path

	var bodyReader io.Reader
	if method == "GET" {
		u, err := url.Parse(fullURL)
		if err != nil {
			return nil, panelRequestError(err, method, path)
		}
		query := u.Query()
		for key, values := range c.authQuery() {
			query[key] = values
		}
		u.RawQuery = query.Encode()
		fullURL = u.String()
	} else if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		authOnly := make(map[string]interface{})
		c.injectAuth(authOnly)
		merged, _ := json.Marshal(authOnly)
		bodyReader = bytes.NewReader(merged)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, panelRequestError(err, method, path)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodGet {
		req.Header.Set("X-YZ-Snapshot-Chunks", "1")
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}

	if !strings.Contains(path, "agent-log") {
		nlog.Core().Debug("panel request", "method", method, "path", path)
	}

	trace := tracePanelRequest(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.apiFailure.Add(1)
		return nil, trace.failure(panelRequestError(err, method, path))
	}
	const maxPanelResponse = 32 << 20
	if resp.ContentLength > maxPanelResponse {
		resp.Body.Close()
		c.apiFailure.Add(1)
		return nil, errors.New("面板响应超过大小限制")
	}
	trace.response(resp)
	resp.Body = &boundedPanelBody{body: &tracedPanelBody{ReadCloser: resp.Body, trace: trace}, remaining: maxPanelResponse}

	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		c.apiSuccess.Add(1)
	} else {
		c.apiFailure.Add(1)
	}

	if !strings.Contains(path, "agent-log") {
		nlog.Core().Debug("panel response", "method", method, "path", path, "status", resp.StatusCode)
	}
	return resp, nil
}

type boundedPanelBody struct {
	body      io.ReadCloser
	remaining int64
}

func (b *boundedPanelBody) Read(p []byte) (int, error) {
	if b.remaining == 0 && len(p) != 0 {
		var extra [1]byte
		n, err := b.body.Read(extra[:])
		if n != 0 {
			return 0, errors.New("面板响应超过大小限制")
		}
		return 0, err
	}
	n, err := b.body.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedPanelBody) Close() error { return b.body.Close() }

// 请求失败只保留接口路径与底层原因，避免认证查询参数进入调用方日志。
func panelRequestError(err error, method, path string) error {
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return &url.Error{Op: method, URL: strings.SplitN(path, "?", 2)[0], Err: panelRequestError(requestErr.Err, method, path)}
	}
	return err
}

// drainAndClose reads any remaining bytes (up to 512B) and closes the body.
// This allows the HTTP transport to reuse the underlying TCP connection.
func drainAndClose(body io.ReadCloser) {
	io.CopyN(io.Discard, body, 512)
	body.Close()
}

// APIMetrics holds aggregated API call statistics.
type APIMetrics struct {
	Success uint64
	Failure uint64
}

// SnapshotMetrics returns a snapshot of API metrics.
func (c *Client) SnapshotMetrics() APIMetrics {
	return APIMetrics{
		Success: c.apiSuccess.Load(),
		Failure: c.apiFailure.Load(),
	}
}
