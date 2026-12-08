package xray

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/ntp"
	singService "github.com/sagernet/sing/service"
	"github.com/xtls/xray-core/common/platform"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/uuid"
	xrayCore "github.com/xtls/xray-core/core"
	featurebandwidth "github.com/xtls/xray-core/features/bandwidth"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/infra/conf/serial"
	xrayProxy "github.com/xtls/xray-core/proxy"
	hysteriaaccount "github.com/xtls/xray-core/proxy/hysteria/account"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	ss2022 "github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/proxy/trojan"
	"github.com/xtls/xray-core/proxy/vless"
	"github.com/xtls/xray-core/proxy/vmess"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/time/rate"

	_ "github.com/xtls/xray-core/main/distro/all"

	"github.com/P0me1oo/YZ-Agent/internal/accesslog"
	"github.com/P0me1oo/YZ-Agent/internal/config"
	"github.com/P0me1oo/YZ-Agent/internal/devicegate"
	"github.com/P0me1oo/YZ-Agent/internal/deviceip"
	"github.com/P0me1oo/YZ-Agent/internal/kernel"
	"github.com/P0me1oo/YZ-Agent/internal/kernel/geodata"
	"github.com/P0me1oo/YZ-Agent/internal/model"
	"github.com/P0me1oo/YZ-Agent/internal/nlog"
	"github.com/P0me1oo/YZ-Agent/internal/systemwg"
	"github.com/P0me1oo/YZ-Agent/internal/timesync"
)

const (
	// drainTimeout is how long Stop waits for in-flight connections to finish
	// before hard-killing the instance. Skipped during hot-reload for speed.
	drainTimeout = 5 * time.Second
	// startTimeout caps how long instance.Start() may block.
	startTimeout = 30 * time.Second
)

// Xray implements kernel.Kernel by embedding xray-core as a Go library.
//
// Lifecycle:  Start  →  running  →  Stop / Reload
//
// Lock discipline:
//   - mu is held only for brief field swaps (microseconds).
//   - instance.Start() and instance.Close() run OUTSIDE the lock.
//   - running (atomic) skips instance checks when the wrapper is stopped.
type Xray struct {
	accessLog *accesslog.Recorder
	blockLog  *accesslog.Recorder
	cfg       config.KernelConfig

	// mu protects instance, limitDispatcher, users, protocol, inboundTag,
	// lastKernelHash, and cumTraffic. Never held during slow I/O.
	mu                  sync.Mutex
	lifecycleMu         sync.Mutex
	instance            *xrayCore.Instance
	cancel              context.CancelFunc
	systemWG            *systemwg.Runtime
	retired             []*retiredXray
	limitDispatcher     *LimitDispatcher
	users               []model.UserSpec
	nodeConfig          *model.NodeSpec
	tls                 kernel.TLSCert
	protocol            string
	inboundTag          string
	lastKernelHash      string
	cumTraffic          map[int][2]int64
	cumRelayTraffic     map[int][2]int64
	cumRelayUserTraffic map[int]map[int][2]int64
	speedLimitFunc      func(string) *rate.Limiter

	// connLimiter 做连接数和新建速率准入，每次重启后转发给新的 LimitDispatcher。
	connLimiter        model.ConnLimiter
	deviceGate         *devicegate.Manager
	deviceFilter       *deviceip.Filter
	proxyTrust         *internet.ProxyProtocolTrust
	proxyProtocol      *bool
	proxyPrefixes      []netip.Prefix
	ownsDeviceFilter   bool
	globalDevices      map[int][]string
	globalDeviceUpdate time.Time

	// running is set after a successful Start and cleared before shutdown.
	// 实例停止前先清除；IsRunning 还会核对实际实例状态。
	running atomic.Bool
}

func New(cfg config.KernelConfig) *Xray {
	return &Xray{
		cfg:                 cfg,
		cumTraffic:          make(map[int][2]int64),
		cumRelayTraffic:     make(map[int][2]int64),
		cumRelayUserTraffic: make(map[int]map[int][2]int64),
		deviceFilter:        deviceip.DefaultFilter(),
		proxyTrust:          &internet.ProxyProtocolTrust{},
	}
}

// SetDeviceIPExclude 更新设备排除名单，不改变 PROXY 接收开关。
func (x *Xray) SetDeviceIPExclude(entries []string) ([]string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.ownsDeviceFilter {
		x.deviceFilter = &deviceip.Filter{}
		x.ownsDeviceFilter = true
	}
	invalid, changed := x.deviceFilter.SetExcluded(entries)
	return invalid, changed
}

func (x *Xray) Name() string { return "xray" }

func (x *Xray) Capabilities() kernel.Capabilities {
	return kernel.Capabilities{
		PerUserSpeedLimit:    true,
		DeviceLimit:          true,
		BuiltInTrafficStats:  true,
		AliveIPTracking:      true,
		ForceCloseConnection: false,
		ForceCloseUser:       false,
	}
}

func (x *Xray) Protocols() []string {
	return []string{
		"vmess", "vless", "trojan", "shadowsocks", "socks", "http",
		"hysteria", "wireguard",
	}
}

// ─── Lifecycle ──────────────────────────────────────────────────────────────

// Start 构造候选实例后关闭旧监听，避免依赖特定平台的同端口复用行为。
// 新实例启动失败直接返回错误，旧连接在独立实例中继续排空和结算。
func (x *Xray) Start(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	return x.StartContext(context.Background(), nodeConfig, users, tls)
}

func (x *Xray) StartContext(ctx context.Context, nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	return x.startLockedContext(ctx, nodeConfig, users, tls)
}

func (x *Xray) startLocked(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	return x.startLockedContext(context.Background(), nodeConfig, users, tls)
}

func (x *Xray) startLockedContext(prepareCtx context.Context, nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	if err := prepareCtx.Err(); err != nil {
		return err
	}
	if _, err := config.ResolveKernelLogLevel(x.cfg.LogLevel, nodeConfig.KernelLogLevel); err != nil {
		return err
	}
	if err := kernel.ValidateSourcePolicy(nodeConfig); err != nil {
		return err
	}
	if realityGuardEnabled(nodeConfig) {
		// 防盗用入口选端口至监听启动之间需要互斥；先准备规则库，避免该锁跨过下载。
		// 防盗用只增加本机回源规则，关闭它不改变地理数据依赖。
		withoutGuard := *nodeConfig
		withoutGuard.TLSSettings = maps.Clone(nodeConfig.TLSSettings)
		withoutGuard.TLSSettings["anti_abuse"] = false
		data, err := json.Marshal(buildConfig(x.cfg, &withoutGuard, users, tls))
		if err != nil {
			return err
		}
		if err := x.withAssetsContext(prepareCtx, data, func() error { return nil }); err != nil {
			return err
		}
		realityStartMu.Lock()
		defer realityStartMu.Unlock()
		if err := prepareCtx.Err(); err != nil {
			return err
		}
	}
	// ── Phase 1: Build config (no shared state) ─────────────────────────
	cfgMap, directGuards := buildConfigWithGuards(x.cfg, nodeConfig, users, tls)
	if realityGuardEnabled(nodeConfig) && !hasRealityGuard(cfgMap) {
		return fmt.Errorf("已启用 Reality 防盗用，但无法建立对应入口")
	}
	if err := validateHysteriaECHKeys(nodeConfig, cfgMap); err != nil {
		return err
	}
	wgRuntime, err := systemwg.Prepare(nodeConfig, "xray", cfgMap)
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			wgRuntime.Close()
		}
	}()
	data, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}

	// ── Phase 2: Create instance (global lock for LD capture) ───────────
	ctx, cancel := context.WithCancel(context.Background())
	ctx = systemWGContext(ctx, wgRuntime)
	ctx = hysteriaCompatibilityContext(ctx)
	ctx = context.WithValue(ctx, protectedDirectKey{}, directGuards)
	x.mu.Lock()
	previousProxyProtocol := x.proxyProtocol
	previousProxyPrefixes := x.proxyPrefixes
	x.proxyProtocol = nodeConfig.ProxyProtocolSetting()
	x.proxyPrefixes = kernel.ProxyProtocolPrefixesForNode(nodeConfig)
	x.proxyTrust.Set(x.proxyPrefixes)
	x.mu.Unlock()
	defer func() {
		if !started {
			x.mu.Lock()
			x.proxyProtocol = previousProxyProtocol
			x.proxyPrefixes = previousProxyPrefixes
			x.proxyTrust.Set(x.proxyPrefixes)
			x.mu.Unlock()
		}
	}()
	ctx = internet.ContextWithProxyProtocolTrust(ctx, x.proxyTrust)
	ctx = context.WithValue(ctx, deviceFilterContextKey{}, x.deviceFilter)
	ctx = context.WithValue(ctx, accessLogContextKey{}, x.accessLog)
	ctx = context.WithValue(ctx, blockLogContextKey{}, x.blockLog)
	ctx = context.WithValue(ctx, accessLogNodesContextKey{}, nodeConfig.RelayNodeIDByTag())
	ctx = singService.ContextWithDefaultRegistry(ctx)
	singService.MustRegister[ntp.TimeService](ctx, timesync.Default())
	var inst *xrayCore.Instance
	var ld *LimitDispatcher
	err = x.withAssetsContext(prepareCtx, data, func() error {
		pbConfig, err := serial.LoadJSONConfig(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("parse xray config: %w", err)
		}
		xrayCreationMu.Lock()
		defer xrayCreationMu.Unlock()
		useTrafficStats(pbConfig)
		inst, err = xrayCore.NewWithContext(ctx, pbConfig)
		ld = globalLimitDispatcher.Load()
		return err
	})
	if err != nil {
		cancel()
		return fmt.Errorf("create xray: %w", err)
	}
	if err := attachSystemWG(ctx, inst, wgRuntime); err != nil {
		cancel()
		_ = inst.Close()
		return fmt.Errorf("接入 Xray WG 隧道失败: %w", err)
	}
	if ld != nil && nodeConfig.HealthProbeIdentity() != nil {
		ld.probeUUID = nodeConfig.HealthProbeIdentity().UUID
	}
	setDispatcherLimits(ld, users)
	if ld != nil {
		ld.SetRelayRoutes(relayRouteNodes(nodeConfig))
		ld.SetRelayAccess(nodeConfig, users)
	}
	x.mu.Lock()
	limitFunc := x.speedLimitFunc
	x.mu.Unlock()
	setBandwidthLimits(inst, limitFunc, users)
	x.mu.Lock()
	oldInstance := x.instance
	x.mu.Unlock()
	if oldInstance != nil {
		x.running.Store(false)
		closeXrayListeners(oldInstance)
		x.systemWG.Close()
	}

	// ── Phase 3: Start new (no lock, potentially slow) ──────────────────
	startErr := startWithTimeout(inst, startTimeout)
	if startErr == nil {
		startErr = wgRuntime.Start()
	}
	if startErr != nil {
		cancel()
		inst.Close()
		if oldInstance != nil {
			x.mu.Lock()
			previous := x.retireCurrentLocked()
			x.instance, x.limitDispatcher, x.cancel = nil, nil, nil
			x.mu.Unlock()
			x.closeOld(previous)
		}
		return startErr
	}

	// ── Phase 4: Swap old → new (brief kernel lock) ─────────────────────
	x.mu.Lock()
	old := x.retireCurrentLocked()
	x.instance = inst
	x.systemWG = wgRuntime
	started = true
	x.cancel = cancel
	x.limitDispatcher = ld
	if ld != nil {
		ld.SetConnLimiter(x.connLimiter)
		ld.deviceGate.Store(x.deviceGate)
		ld.UpdateGlobalDevices(x.globalDevices, x.globalDeviceUpdate)
	}
	x.users = users
	x.nodeConfig = nodeConfig
	x.tls = tls
	x.protocol = nodeConfig.Protocol
	x.inboundTag = nodeConfig.Protocol + "-in"
	x.lastKernelHash = kernel.ComputeHash(nodeConfig, users)
	x.running.Store(true)
	x.mu.Unlock()

	// ── Phase 5: Recycle old (background, non-blocking) ─────────────────
	x.updateDispatcherLimits(users)
	x.closeOld(old)

	x.logger().Info("xray started",
		"users", len(users),
		"protocol", nodeConfig.Protocol,
	)
	return nil
}

// Reload updates dispatcher limits and handles configuration changes.
// Since Xray does not support granular inbound reconstruction without an
// instance restart for most transport/TLS settings, it triggers a full restart
// if any kernel-affecting fields (hash mismatch) have changed.
func (x *Xray) Reload(nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	return x.ReloadContext(context.Background(), nodeConfig, users, tls)
}

func (x *Xray) ReloadContext(ctx context.Context, nodeConfig *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) error {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	newHash := kernel.ComputeHash(nodeConfig, users)

	x.mu.Lock()
	same := x.instance != nil && x.lastKernelHash == newHash && tlsEqual(x.tls, tls)
	if same {
		x.users = users
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		x.updateBandwidthLimits(users)
		x.logger().Debug("xray: limits updated, kernel configuration unchanged")
		return nil
	}
	x.mu.Unlock()

	if applied, err := x.tryHotRoutesLocked(ctx, nodeConfig, users, tls); applied || err != nil {
		return err
	}
	x.logger().Info("xray: configuration changed, performing full restart")
	return x.startLockedContext(ctx, nodeConfig, users, tls)
}

// Stop gracefully shuts down the kernel, draining active connections first.
func (x *Xray) Stop() {
	x.stop(false)
}

func (x *Xray) StopNow() { x.stop(true) }

func (x *Xray) stop(immediate bool) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.stopLocked(immediate)
}

func (x *Xray) stopLocked(immediate bool) {
	x.running.Store(false)

	x.mu.Lock()
	old := x.retireCurrentLocked()
	x.instance = nil
	x.cancel = nil
	x.systemWG = nil
	x.limitDispatcher = nil
	retired := append([]*retiredXray(nil), x.retired...)
	x.mu.Unlock()

	x.closeOld(old)
	for _, previous := range retired {
		if immediate && previous.force != nil {
			select {
			case <-previous.force:
			default:
				close(previous.force)
			}
		}
		select {
		case <-previous.stop:
		default:
			close(previous.stop)
		}
	}
	for _, previous := range retired {
		<-previous.done
	}
}

func (x *Xray) IsRunning() bool {
	if !x.running.Load() {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.instance != nil && x.instance.IsRunning()
}

func tlsEqual(a, b kernel.TLSCert) bool {
	return bytes.Equal(a.CertPEM, b.CertPEM) && bytes.Equal(a.KeyPEM, b.KeyPEM)
}

// ─── Observability ──────────────────────────────────────────────────────────

// GetUserTraffic returns per-user cumulative traffic from xray's built-in
// stats pipeline and connection state from the admission dispatcher when
// available. The dispatcher intentionally no longer wraps transport links,
// so traffic accounting must come from xray-core itself.
func (x *Xray) GetUserTraffic(_ context.Context) (traffic map[int][2]int64, aliveIPs map[int]map[string]bool, connCount int, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.collectStatsLocked()
	traffic = copyTraffic(x.cumTraffic)
	aliveIPs = make(map[int]map[string]bool)
	addConnections := func(ld *LimitDispatcher) {
		if ld == nil {
			return
		}
		ips, count := ld.GetConnectionState()
		connCount += count
		for uid, userIPs := range ips {
			if aliveIPs[uid] == nil {
				aliveIPs[uid] = make(map[string]bool)
			}
			for ip := range userIPs {
				aliveIPs[uid][ip] = true
			}
		}
	}
	addConnections(x.limitDispatcher)
	for _, previous := range x.retired {
		addConnections(previous.dispatcher)
	}
	return traffic, aliveIPs, connCount, nil
}

func (x *Xray) CloseConnection(_ context.Context, _ string) error {
	// No-op: xray doesn't support force-closing individual connections.
	// User removal goes through RemoveUsers which removes the inbound user.
	return nil
}

func (x *Xray) CloseUserConnections(_ context.Context, _ string) error {
	// No-op: handled by RemoveUsers at the xray core level.
	return nil
}

// NeedsStableSpeedLimiter 表示 Xray 在连接建立时固定持有限速器对象，
// 需要每个用户都有固定对象，限速调整才能作用到已有连接。
func (x *Xray) NeedsStableSpeedLimiter() bool { return true }

// SetSpeedLimitFunc wires xray's patched bandwidth feature to the shared
// per-user limiter callback used by the service layer. Unlike the old no-op
// behavior, xray now consumes this callback to support dynamic speed updates.
func (x *Xray) SetSpeedLimitFunc(fn func(string) *rate.Limiter) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.mu.Lock()
	x.speedLimitFunc = fn
	x.mu.Unlock()
	x.updateBandwidthLimits(nil)
}

// SetDeviceLimitFunc is a no-op for xray — device limits are already
// gate-kept by LimitDispatcher.checkDeviceLimit at Dispatch time.
func (x *Xray) SetDeviceLimitFunc(_ func(string) (int, bool)) {}

func (x *Xray) SetDeviceGate(gate *devicegate.Manager) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.deviceGate = gate
	if x.limitDispatcher != nil {
		x.limitDispatcher.deviceGate.Store(gate)
	}
}

// SetConnLimiter 配置每用户的连接数与新建速率准入，传 nil 表示关闭。
func (x *Xray) SetConnLimiter(limiter model.ConnLimiter) {
	x.mu.Lock()
	x.connLimiter = limiter
	ld := x.limitDispatcher
	x.mu.Unlock()
	if ld != nil {
		ld.SetConnLimiter(limiter)
	}
}

// UpdateGlobalDevices 将面板的跨节点快照交给当前调度器，并保留到内核重载后。
func (x *Xray) UpdateGlobalDevices(users map[int][]string) {
	copyUsers := make(map[int][]string, len(users))
	for uid, ips := range users {
		copyUsers[uid] = append([]string(nil), ips...)
	}
	x.mu.Lock()
	x.globalDevices = copyUsers
	x.globalDeviceUpdate = time.Now()
	if x.limitDispatcher != nil {
		x.limitDispatcher.UpdateGlobalDevices(copyUsers, x.globalDeviceUpdate)
	}
	x.mu.Unlock()
}

func (x *Xray) ClearGlobalDevices() {
	x.mu.Lock()
	x.globalDevices = nil
	x.globalDeviceUpdate = time.Time{}
	if x.limitDispatcher != nil {
		x.limitDispatcher.UpdateGlobalDevices(nil, time.Time{})
	}
	x.mu.Unlock()
}

// ─── User management (non-disruptive where possible) ────────────────────────

// AddUsers adds new users to the running kernel via xray's UserManager API.
// For protocols that support UserManager (vmess, vless, trojan, shadowsocks),
// this is truly hitless — no restart, no connection disruption.
// For unsupported protocols (socks, http), performs a full rebuild.
//
// Delta "add" events also carry property updates (speed/device limits) for
// existing users, so this method always merges properties and refreshes the
// dispatcher limits — even when no brand-new users need to be added.
func (x *Xray) AddUsers(users []model.UserSpec) (int, error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}

	// Merge: overwrite existing users' properties, collect truly new ones.
	userMap := make(map[int]model.UserSpec, len(x.users))
	for _, u := range x.users {
		userMap[u.ID] = u
	}
	var toAdd []model.UserSpec
	credentialChanged := false
	for _, u := range users {
		current, exists := userMap[u.ID]
		if !exists {
			toAdd = append(toAdd, u)
		} else if current.UUID != u.UUID {
			credentialChanged = true
		}
		userMap[u.ID] = u // always overwrite properties
	}
	merged := make([]model.UserSpec, 0, len(userMap))
	for _, u := range userMap {
		merged = append(merged, u)
	}

	if credentialChanged {
		x.mu.Unlock()
		added, _, err := x.updateUsersLocked(merged)
		return added, err
	}

	if len(toAdd) == 0 {
		// No new kernel users, but properties (limits) may have changed.
		x.users = merged
		x.mu.Unlock()
		x.updateDispatcherLimits(merged)
		x.updateBandwidthLimits(merged)
		return 0, nil
	}

	um, err := x.getUserManager()
	if err != nil {
		// Protocol doesn't support UserManager → full restart
		nc, t := x.nodeConfig, x.tls
		x.mu.Unlock()
		x.logger().Debug("xray: AddUsers requires full rebuild", "reason", err)
		if err := x.startLocked(nc, merged, t); err != nil {
			return 0, err
		}
		return len(toAdd), nil
	}

	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()

	ctx := context.Background()
	x.updateDispatcherLimits(merged)
	x.updateBandwidthLimits(merged)
	added, err := addUsersToManager(ctx, um, proto, nc, toAdd)
	if err != nil {
		if _, rollbackErr := removeUsersFromManager(ctx, um, toAdd[:added]); rollbackErr != nil {
			x.stopLocked(true)
			return added, errors.Join(err, rollbackErr)
		}
		x.updateDispatcherLimits(x.users)
		x.updateBandwidthLimits(x.users)
		x.clearBandwidthLimits(toAdd)
		return added, err
	}

	// 只有运行时全部更新成功后才推进账面状态，避免后续同步被错误哈希跳过。
	x.mu.Lock()
	x.users = merged
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, merged)
	x.mu.Unlock()
	x.updateDispatcherLimits(merged)
	x.updateBandwidthLimits(merged)

	x.logger().Info("xray: users added via UserManager", "added", added, "total", len(merged))
	return added, nil
}

// RemoveUsers removes users from the running kernel via xray's UserManager API.
// Truly hitless for supported protocols — remaining connections unaffected.
func (x *Xray) RemoveUsers(users []model.UserSpec) (int, error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, fmt.Errorf("not running")
	}
	removeSet := make(map[int]struct{}, len(users))
	for _, u := range users {
		removeSet[u.ID] = struct{}{}
	}
	var kept []model.UserSpec
	var toRemove []model.UserSpec
	removed := 0
	for _, u := range x.users {
		if _, rm := removeSet[u.ID]; rm {
			removed++
			toRemove = append(toRemove, u)
		} else {
			kept = append(kept, u)
		}
	}
	if removed == 0 {
		x.mu.Unlock()
		return 0, nil
	}

	// A landing node has no panel users at all; its internal transit inbound must
	// keep listening even when the user set drains to empty.
	if len(kept) == 0 && !x.nodeConfig.IsRelayLanding() && x.nodeConfig.HealthProbeIdentity() == nil {
		x.mu.Unlock()
		x.stopLocked(false)
		return removed, nil
	}

	um, err := x.getUserManager()
	if err != nil {
		nc, t := x.nodeConfig, x.tls
		x.mu.Unlock()
		x.logger().Debug("xray: RemoveUsers requires full rebuild", "reason", err)
		if err := x.startLocked(nc, kept, t); err != nil {
			return 0, err
		}
		return removed, nil
	}
	x.mu.Unlock()

	ctx := context.Background()
	actualRemoved, err := removeUsersFromManager(ctx, um, toRemove)
	if err != nil {
		_, rollbackErr := addUsersToManager(ctx, um, x.protocol, x.nodeConfig, toRemove[:actualRemoved])
		if rollbackErr != nil {
			x.stopLocked(true)
		}
		return actualRemoved, errors.Join(err, rollbackErr)
	}

	// 只有运行时全部更新成功后才推进账面状态，失败时由 Service 完整重建内核。
	x.mu.Lock()
	x.users = kept
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, kept)
	x.mu.Unlock()
	x.updateDispatcherLimits(kept)
	x.clearBandwidthLimits(toRemove)

	x.logger().Info("xray: users removed via UserManager", "removed", actualRemoved, "total", len(kept))
	return actualRemoved, nil
}

// UpdateUsers replaces the entire user set. If only speed/device limits
// changed, updates the dispatcher without restarting. Otherwise uses
// UserManager for hitless add/remove where supported.
func (x *Xray) UpdateUsers(users []model.UserSpec) (added, removed int, err error) {
	x.lifecycleMu.Lock()
	defer x.lifecycleMu.Unlock()
	return x.updateUsersLocked(users)
}

func (x *Xray) updateUsersLocked(users []model.UserSpec) (added, removed int, err error) {
	x.mu.Lock()
	if x.instance == nil {
		x.mu.Unlock()
		return 0, 0, fmt.Errorf("not running")
	}
	toAdd, toRemove := kernel.UserDiff(x.users, users)

	if len(toAdd) == 0 && len(toRemove) == 0 {
		// 仅限制或线路权限变化时热更新，并记录摘要，避免重复快照重启内核。
		x.users = users
		x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, users)
		x.mu.Unlock()
		x.updateDispatcherLimits(users)
		x.updateBandwidthLimits(users)
		x.logger().Info("xray: limits updated, kernel unchanged")
		return 0, 0, nil
	}

	um, umErr := x.getUserManager()
	if umErr != nil {
		// Protocol doesn't support UserManager → full restart
		nc, t := x.nodeConfig, x.tls
		x.mu.Unlock()
		x.logger().Debug("xray: UpdateUsers requires full rebuild", "reason", umErr)
		if err = x.startLocked(nc, users, t); err != nil {
			return 0, 0, err
		}
		return len(toAdd), len(toRemove), nil
	}

	proto := x.protocol
	nc := x.nodeConfig
	x.mu.Unlock()

	ctx := context.Background()

	// Remove first, then add (order matters for UUID changes on same ID)
	removed, err = removeUsersFromManager(ctx, um, toRemove)
	if err != nil {
		_, rollbackErr := addUsersToManager(ctx, um, proto, nc, toRemove[:removed])
		if rollbackErr != nil {
			x.stopLocked(true)
		}
		return 0, removed, errors.Join(err, rollbackErr)
	}
	x.clearBandwidthLimits(toRemove)
	x.updateDispatcherLimits(users)
	x.updateBandwidthLimits(users)
	added, err = addUsersToManager(ctx, um, proto, nc, toAdd)
	if err != nil {
		if _, rollbackErr := removeUsersFromManager(ctx, um, toAdd[:added]); rollbackErr != nil {
			x.stopLocked(true)
			return added, removed, errors.Join(err, rollbackErr)
		}
		x.clearBandwidthLimits(toAdd)
		x.updateDispatcherLimits(x.users)
		x.updateBandwidthLimits(x.users)
		_, rollbackErr := addUsersToManager(ctx, um, proto, nc, toRemove)
		if rollbackErr != nil {
			x.stopLocked(true)
		}
		return added, removed, errors.Join(err, rollbackErr)
	}

	// 只有运行时完成删除和添加后才推进账面状态与限速映射。
	x.mu.Lock()
	x.users = users
	x.lastKernelHash = kernel.ComputeHash(x.nodeConfig, users)
	x.mu.Unlock()
	x.updateDispatcherLimits(users)
	x.updateBandwidthLimits(users)

	x.logger().Info("xray: users updated via UserManager", "added", added, "removed", removed, "total", len(users))
	return added, removed, nil
}

func addUsersToManager(
	ctx context.Context,
	manager xrayProxy.UserManager,
	protocolName string,
	nodeConfig *model.NodeSpec,
	users []model.UserSpec,
) (int, error) {
	added := 0
	for _, user := range users {
		memoryUser, err := toMemoryUser(protocolName, nodeConfig, user)
		if err != nil {
			return added, fmt.Errorf("build user %d account: %w", user.ID, err)
		}
		if err := manager.AddUser(ctx, memoryUser); err != nil {
			return added, fmt.Errorf("add user %d: %w", user.ID, err)
		}
		added++
	}
	return added, nil
}

func removeUsersFromManager(
	ctx context.Context,
	manager xrayProxy.UserManager,
	users []model.UserSpec,
) (int, error) {
	removed := 0
	for _, user := range users {
		if err := manager.RemoveUser(ctx, userEmail(user.ID)); err != nil {
			return removed, fmt.Errorf("remove user %d: %w", user.ID, err)
		}
		removed++
	}
	return removed, nil
}

var _ kernel.Kernel = (*Xray)(nil)

// ─── Internal helpers ───────────────────────────────────────────────────────

// getUserManager extracts the UserManager from the running xray instance's
// inbound handler. Must be called with x.mu held.
// Returns error for protocols that don't support UserManager (socks, http).
func (x *Xray) getUserManager() (xrayProxy.UserManager, error) {
	if x.instance == nil {
		return nil, fmt.Errorf("instance is nil")
	}

	im := x.instance.GetFeature(inbound.ManagerType())
	if im == nil {
		return nil, fmt.Errorf("inbound manager not available")
	}
	inboundMgr, ok := im.(inbound.Manager)
	if !ok {
		return nil, fmt.Errorf("inbound manager type assertion failed")
	}

	handler, err := inboundMgr.GetHandler(context.Background(), x.inboundTag)
	if err != nil {
		return nil, fmt.Errorf("get handler %q: %w", x.inboundTag, err)
	}

	gi, ok := handler.(xrayProxy.GetInbound)
	if !ok {
		return nil, fmt.Errorf("handler does not implement GetInbound")
	}

	um, ok := gi.GetInbound().(xrayProxy.UserManager)
	if !ok {
		return nil, fmt.Errorf("protocol %q does not support UserManager", x.protocol)
	}

	return um, nil
}

// toMemoryUser converts a model.UserSpec into an xray protocol.MemoryUser for the
// given protocol. Each protocol needs a different Account type.
func toMemoryUser(proto string, nc *model.NodeSpec, u model.UserSpec) (*protocol.MemoryUser, error) {
	email := userEmail(u.ID)
	mu := &protocol.MemoryUser{Email: email, Level: 0}

	switch proto {
	case "vmess":
		id, err := uuid.ParseString(u.UUID)
		if err != nil {
			return nil, fmt.Errorf("parse vmess UUID: %w", err)
		}
		mu.Account = &vmess.MemoryAccount{
			ID:       protocol.NewID(id),
			Security: protocol.SecurityType_AUTO,
		}

	case "vless":
		id, err := uuid.ParseString(u.UUID)
		if err != nil {
			return nil, fmt.Errorf("parse vless UUID: %w", err)
		}
		account := &vless.MemoryAccount{
			ID:         protocol.NewID(id),
			Encryption: "none",
		}
		if nc.Flow != "" {
			account.Flow = nc.Flow
		}
		mu.Account = account

	case "trojan":
		mu.Account = &trojan.MemoryAccount{
			Password: u.UUID,
			Key:      trojanHexSha224(u.UUID),
		}

	case "shadowsocks":
		if strings.HasPrefix(nc.Cipher, "2022-blake3-") {
			// 与静态配置使用同一密钥，通过核心的账户转换接口兼容内部表示变化。
			method, ok := ss2022Methods[nc.Cipher]
			if !ok {
				return nil, fmt.Errorf("unsupported shadowsocks 2022 cipher %q", nc.Cipher)
			}
			account, err := (&ss2022.Account{Key: ss2022UserKey(u.UUID, method.size)}).AsAccount()
			if err != nil {
				return nil, fmt.Errorf("build ss2022 account: %w", err)
			}
			mu.Account = account
		} else {
			// Traditional SS — build via getCipher path
			ct := parseCipherType(nc.Cipher)
			cipherObj, err := (&shadowsocks.Account{CipherType: ct, Password: u.UUID}).AsAccount()
			if err != nil {
				return nil, fmt.Errorf("build ss account: %w", err)
			}
			mu.Account = cipherObj
		}

	case "hysteria":
		mu.Account = &hysteriaaccount.MemoryAccount{Auth: u.UUID}

	default:
		return nil, fmt.Errorf("protocol %q does not support MemoryUser", proto)
	}

	return mu, nil
}

// parseCipherType maps a cipher name string to the xray CipherType enum.
func parseCipherType(cipher string) shadowsocks.CipherType {
	switch cipher {
	case "aes-128-gcm":
		return shadowsocks.CipherType_AES_128_GCM
	case "aes-256-gcm":
		return shadowsocks.CipherType_AES_256_GCM
	case "chacha20-ietf-poly1305", "chacha20-poly1305":
		return shadowsocks.CipherType_CHACHA20_POLY1305
	case "xchacha20-ietf-poly1305", "xchacha20-poly1305":
		return shadowsocks.CipherType_XCHACHA20_POLY1305
	case "none", "plain":
		// v26.7.11 已移除未加密 Shadowsocks，保留未知值让 AsAccount 显式失败。
		return shadowsocks.CipherType_UNKNOWN
	default:
		return shadowsocks.CipherType_AES_256_GCM
	}
}

// trojanHexSha224 computes the SHA-224 hex key used by trojan protocol.
func trojanHexSha224(password string) []byte {
	// Replicates the exact logic from xray-core/proxy/trojan/config.go hexSha224
	h := sha256.New224()
	h.Write([]byte(password))
	buf := make([]byte, 56)
	hexEncode(buf, h.Sum(nil))
	return buf
}

// hexEncode is a minimal hex encoder (avoids importing encoding/hex).
func hexEncode(dst, src []byte) {
	const hextable = "0123456789abcdef"
	for i, v := range src {
		dst[i*2] = hextable[v>>4]
		dst[i*2+1] = hextable[v&0x0f]
	}
}

var xrayAssetMu sync.Mutex
var xrayAssetDir string
var realityStartMu sync.Mutex

func (x *Xray) withAssets(data []byte, use func() error) error {
	return x.withAssetsContext(context.Background(), data, use)
}

func (x *Xray) withAssetsContext(ctx context.Context, data []byte, use func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Scan the generated configuration so disabled rules do not trigger downloads.
	needIP := bytes.Contains(data, []byte(`"geoip:`)) || bytes.Contains(data, []byte(`!geoip:`))
	needSite := bytes.Contains(data, []byte(`"geosite:`))
	usesAssets := needIP || needSite || bytes.Contains(data, []byte(`"ext:`)) ||
		bytes.Contains(data, []byte(`!ext:`)) || bytes.Contains(data, []byte(`"ext-`)) ||
		bytes.Contains(data, []byte(`!ext-`)) || bytes.Contains(data, []byte(`"geodata":`))
	if !usesAssets {
		return use()
	}
	dir := x.cfg.GeoDataDir
	if dir == "" {
		dir = platform.NewEnvFlag(platform.AssetLocation).GetValue(platform.GetExecutableDir)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if needIP || needSite {
		if err := geodata.EnsureContext(ctx, dir, needIP, needSite); err != nil {
			return fmt.Errorf("准备 Xray 地理数据库: %w", err)
		}
	}
	xrayAssetMu.Lock()
	defer xrayAssetMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if xrayAssetDir != "" && xrayAssetDir != dir {
		return fmt.Errorf("同一进程的 Xray 节点必须共用地理数据目录，当前目录为 %q，配置目录为 %q", xrayAssetDir, dir)
	}
	if xrayAssetDir == "" {
		// Xray 按文件名共用匹配器缓存，原生配置还能启动后台地理库重载。
		// 目录需在整个进程生命周期内固定，不能只覆盖 JSON 解析阶段。
		if err := os.Setenv(platform.AssetLocation, dir); err != nil {
			return err
		}
		xrayAssetDir = dir
	}
	return use()
}

// marshalConfig builds the xray JSON config and returns the raw bytes.
func marshalConfig(cfg config.KernelConfig, nc *model.NodeSpec, users []model.UserSpec, tls kernel.TLSCert) ([]byte, error) {
	if _, err := config.ResolveKernelLogLevel(cfg.LogLevel, nc.KernelLogLevel); err != nil {
		return nil, err
	}
	cfgMap := buildConfig(cfg, nc, users, tls)
	if err := validateHysteriaECHKeys(nc, cfgMap); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(cfgMap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	nlog.Scoped(cfg.LogScope, cfg.LogNodeID, "xray").Debug("xray config generated", "len", len(data))
	return data, nil
}

// startWithTimeout runs instance.Start() with a bounded deadline.
func startWithTimeout(inst *xrayCore.Instance, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- inst.Start() }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("start xray: %w", err)
		}
		return nil
	case <-time.After(timeout):
		go inst.Close()
		return fmt.Errorf("start xray: timeout after %v", timeout)
	}
}

// drainConns waits up to timeout for the dispatcher's active connections to
// reach zero. Used only during graceful Stop, not during hot-reload.
func drainConns(ld *LimitDispatcher, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ld.connCount.Load() == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// updateBandwidthLimits configures the patched xray-core bandwidth feature
// with per-user speed limits in bytes per second.
func (x *Xray) updateBandwidthLimits(users []model.UserSpec) {
	x.mu.Lock()
	inst := x.instance
	fn := x.speedLimitFunc
	currentUsers := x.users
	x.mu.Unlock()
	if users == nil {
		users = currentUsers
	}
	setBandwidthLimits(inst, fn, users)
}

func setBandwidthLimits(inst *xrayCore.Instance, fn func(string) *rate.Limiter, users []model.UserSpec) {
	if inst == nil {
		return
	}
	feat := inst.GetFeature(featurebandwidth.ManagerType())
	if feat == nil {
		return
	}
	bm, ok := feat.(featurebandwidth.Manager)
	if !ok {
		return
	}
	for _, u := range users {
		email := userEmail(u.ID)
		if fn != nil {
			bm.SetUserLimiter(email, fn(u.UUID))
			continue
		}
		bps := int64(u.SpeedLimit) * 1_000_000 / 8
		bm.SetUserLimit(email, bps)
	}
}

func (x *Xray) clearBandwidthLimits(users []model.UserSpec) {
	x.mu.Lock()
	inst := x.instance
	x.mu.Unlock()
	if inst == nil {
		return
	}
	if bm, ok := inst.GetFeature(featurebandwidth.ManagerType()).(featurebandwidth.Manager); ok {
		for _, user := range users {
			bm.SetUserLimiter(userEmail(user.ID), nil)
		}
	}
}

// updateDispatcherLimits configures the LimitDispatcher with per-user
// device-limit admission metadata only. Speed limits are enforced by the
// patched xray-core bandwidth feature.
func (x *Xray) updateDispatcherLimits(users []model.UserSpec) {
	x.mu.Lock()
	ld := x.limitDispatcher
	node := x.nodeConfig
	previous := make([]*LimitDispatcher, 0, len(x.retired))
	for _, instance := range x.retired {
		previous = append(previous, instance.dispatcher)
	}
	x.mu.Unlock()
	setDispatcherLimits(ld, users)
	if ld != nil {
		ld.SetRelayAccess(node, users)
	}
	for _, dispatcher := range previous {
		if dispatcher != nil {
			dispatcher.SetRelayAccess(node, users)
		}
	}
}

func setDispatcherLimits(ld *LimitDispatcher, users []model.UserSpec) {
	if ld == nil {
		return
	}

	emailToUID := make(map[string]int, len(users)*2)
	deviceLimits := make(map[string]int)

	for _, u := range users {
		email := userEmail(u.ID)
		emailToUID[email] = u.ID
		emailToUID[u.UUID] = u.ID
		if u.DeviceLimit > 0 {
			deviceLimits[email] = u.DeviceLimit
			deviceLimits[u.UUID] = u.DeviceLimit
		}
	}

	ld.UpdateLimits(emailToUID, deviceLimits, nil)
}

// xrayCreationMu serialises xrayCore.New() + globalLimitDispatcher capture
// so that concurrent Xray instances in multi-node mode each capture their
// own LimitDispatcher.
var xrayCreationMu sync.Mutex
