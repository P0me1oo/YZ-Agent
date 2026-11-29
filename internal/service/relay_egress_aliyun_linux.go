//go:build linux

package service

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/P0me1oo/YZ-Agent/internal/deviceip"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const aliyunMetadataURL = "http://100.100.100.200/latest"

var (
	isAliyunECS = sync.OnceValue(func() bool {
		vendor, err := os.ReadFile("/sys/class/dmi/id/sys_vendor")
		return err == nil && strings.TrimSpace(string(vendor)) == "Alibaba Cloud"
	})
	aliyunRelayBinding = aliyunIPv4Cache{gate: make(chan struct{}, 1)}
)

type aliyunIPv4Binding struct {
	mac       net.HardwareAddr
	privateIP netip.Addr
	publicIP  netip.Addr
}

func (b aliyunIPv4Binding) publicFor(mac net.HardwareAddr, source netip.Addr) netip.Addr {
	if source != b.privateIP || !bytes.Equal(mac, b.mac) {
		return netip.Addr{}
	}
	return b.publicIP
}

type aliyunIPv4Cache struct {
	gate       chan struct{}
	binding    aliyunIPv4Binding
	validUntil time.Time
}

func (c *aliyunIPv4Cache) get(ctx context.Context, read func(context.Context) aliyunIPv4Binding) aliyunIPv4Binding {
	// 同一进程的多个前置共用一次查询，等待者可随本轮核对取消。
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return aliyunIPv4Binding{}
	}
	if ctx.Err() != nil {
		return aliyunIPv4Binding{}
	}
	if time.Now().Before(c.validUntil) {
		return c.binding
	}
	binding := read(ctx)
	if ctx.Err() == nil {
		c.binding = binding
		c.validUntil = time.Now().Add(30 * time.Second)
	}
	return binding
}

func aliyunRelayPublicIPv4(ctx context.Context, destination, source netip.Addr) netip.Addr {
	if ctx.Err() != nil || !isAliyunECS() {
		return netip.Addr{}
	}
	mac := aliyunDefaultRouteMAC(destination)
	if len(mac) == 0 {
		return netip.Addr{}
	}
	binding := aliyunRelayBinding.get(ctx, func(ctx context.Context) aliyunIPv4Binding {
		client := newAliyunMetadataClient()
		defer client.CloseIdleConnections()
		return readAliyunIPv4Binding(ctx, client)
	})
	// 面板仍会逐个比对本次报告与该前置经过认证的近期公网来源。
	return binding.publicFor(mac, source)
}

func aliyunDefaultRouteMAC(destination netip.Addr) net.HardwareAddr {
	handle, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return nil
	}
	defer handle.Close()
	if err := handle.SetSocketTimeout(500 * time.Millisecond); err != nil {
		return nil
	}
	rules, err := handle.RuleList(netlink.FAMILY_V4)
	if err != nil || !onlyDefaultIPv4Rules(rules) {
		return nil
	}
	routes, err := handle.RouteGetWithOptions(destination.AsSlice(), &netlink.RouteGetOptions{FIBMatch: true})
	if err != nil || len(routes) != 1 || !isAliyunDefaultIPv4Route(routes[0]) {
		return nil
	}
	link, err := handle.LinkByIndex(routes[0].LinkIndex)
	if err != nil || link.Attrs().MasterIndex != 0 {
		return nil
	}
	return link.Attrs().HardwareAddr
}

func onlyDefaultIPv4Rules(rules []netlink.Rule) bool {
	tables := [...]int{unix.RT_TABLE_LOCAL, unix.RT_TABLE_MAIN, unix.RT_TABLE_DEFAULT}
	priorities := [...]int{0, 32766, 32767}
	if len(rules) != len(tables) {
		return false
	}
	for i, rule := range rules {
		expected := netlink.NewRule()
		expected.Table = tables[i]
		expected.Priority = priorities[i]
		expected.Family = netlink.FAMILY_V4
		expected.Protocol = rule.Protocol
		if rule != *expected {
			return false
		}
	}
	return true
}

func isAliyunDefaultIPv4Route(route netlink.Route) bool {
	if route.Table != unix.RT_TABLE_MAIN || route.Type != unix.RTN_UNICAST || route.LinkIndex <= 0 {
		return false
	}
	hasIPv4Gateway := route.Gw.To4() != nil && !route.Gw.IsUnspecified()
	singleGateway := len(route.MultiPath) == 0 && route.Encap == nil && route.Via == nil
	if route.Dst == nil || !hasIPv4Gateway || !singleGateway {
		return false
	}
	bits, total := route.Dst.Mask.Size()
	return bits == 0 && total == 32
}

func newAliyunMetadataClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{MaxResponseHeaderBytes: 4096},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func readAliyunIPv4Binding(ctx context.Context, client *http.Client) aliyunIPv4Binding {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// 元数据 URL 和字段固定，只访问网卡地址，不发送面板凭据。
	header := http.Header{}
	header.Set("X-aliyun-ecs-metadata-token-ttl-seconds", "10")
	token := readAliyunMetadata(ctx, client, http.MethodPut, "/api/token", header)
	if token == "" {
		return aliyunIPv4Binding{}
	}
	read := func(field string) string {
		header := http.Header{}
		header.Set("X-aliyun-ecs-metadata-token", token)
		return readAliyunMetadata(ctx, client, http.MethodGet, "/meta-data/"+field, header)
	}
	privateIP, err := netip.ParseAddr(read("private-ipv4"))
	if err != nil || !privateIP.Is4() || !privateIP.IsPrivate() {
		return aliyunIPv4Binding{}
	}
	publicIP, err := netip.ParseAddr(deviceip.PublicAddress(read("eipv4")))
	if err != nil || !publicIP.Is4() {
		return aliyunIPv4Binding{}
	}
	mac, err := net.ParseMAC(read("mac"))
	if err != nil || len(mac) != 6 {
		return aliyunIPv4Binding{}
	}
	return aliyunIPv4Binding{privateIP: privateIP, publicIP: publicIP, mac: mac}
}

func readAliyunMetadata(ctx context.Context, client *http.Client, method, path string, header http.Header) string {
	req, err := http.NewRequestWithContext(ctx, method, aliyunMetadataURL+path, nil)
	if err != nil {
		return ""
	}
	req.Header = header
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	const maxBytes = 2048
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return ""
	}
	return strings.TrimSpace(string(body))
}
