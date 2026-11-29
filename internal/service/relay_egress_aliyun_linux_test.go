//go:build linux

package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestAliyunIPv4CacheReusesFreshBinding(t *testing.T) {
	cache := aliyunIPv4Cache{gate: make(chan struct{}, 1)}
	ip := netip.MustParseAddr("8.210.0.1")
	var reads atomic.Int32
	read := func(context.Context) aliyunIPv4Binding {
		reads.Add(1)
		return aliyunIPv4Binding{publicIP: ip}
	}
	var callers sync.WaitGroup
	for range 10 {
		callers.Go(func() {
			if got := cache.get(t.Context(), read).publicIP; got != ip {
				t.Errorf("binding = %v, want %v", got, ip)
			}
		})
	}
	callers.Wait()
	if got := reads.Load(); got != 1 {
		t.Fatalf("queries = %d, want 1", got)
	}
	cache.validUntil = time.Now()
	cache.get(t.Context(), read)
	if got := reads.Load(); got != 2 {
		t.Fatalf("queries after expiry = %d, want 2", got)
	}
}

func TestAliyunIPv4BindingRequiresMatchingPrimaryNIC(t *testing.T) {
	private := netip.MustParseAddr("172.29.164.243")
	public := netip.MustParseAddr("8.210.0.1")
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	binding := aliyunIPv4Binding{mac: mac, privateIP: private, publicIP: public}
	if got := binding.publicFor(mac, private); got != public {
		t.Fatalf("matching route = %v, want %v", got, public)
	}
	if binding.publicFor(mac, netip.MustParseAddr("172.29.164.244")).IsValid() {
		t.Fatal("accepted a different private IPv4 address")
	}
	if binding.publicFor(net.HardwareAddr{2, 0, 0, 0, 0, 2}, private).IsValid() {
		t.Fatal("accepted a different interface")
	}
}

func TestAliyunDefaultRouteRejectsSpecificRoutesAndPolicy(t *testing.T) {
	rules := make([]netlink.Rule, 0, 3)
	for i, table := range []int{unix.RT_TABLE_LOCAL, unix.RT_TABLE_MAIN, unix.RT_TABLE_DEFAULT} {
		rule := netlink.NewRule()
		rule.Table = table
		rule.Priority = []int{0, 32766, 32767}[i]
		rule.Family = netlink.FAMILY_V4
		rules = append(rules, *rule)
	}
	if !onlyDefaultIPv4Rules(rules) {
		t.Fatal("rejected plain Linux IPv4 routing rules")
	}
	rules[1].Mark = 1
	if onlyDefaultIPv4Rules(rules) {
		t.Fatal("accepted marked routing policy")
	}
	_, network, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		t.Fatal(err)
	}
	route := netlink.Route{
		Dst: network, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST,
		Gw: net.ParseIP("172.29.175.253"), LinkIndex: 2,
	}
	if !isAliyunDefaultIPv4Route(route) {
		t.Fatal("rejected plain IPv4 default route")
	}
	route.Dst.Mask = net.CIDRMask(24, 32)
	if isAliyunDefaultIPv4Route(route) {
		t.Fatal("accepted a destination-specific route")
	}
}

func TestReadAliyunIPv4Binding(t *testing.T) {
	for _, test := range []struct {
		name       string
		public     string
		wantPublic string
		redirect   bool
	}{
		{name: "primary address", public: "8.210.0.1\n", wantPublic: "8.210.0.1"},
		{name: "private response", public: "172.29.1.1"},
		{name: "shared address", public: "100.100.0.1"},
		{name: "oversized response", public: strings.Repeat("x", 2049)},
		{name: "redirect", redirect: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var forwarded atomic.Bool
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded.Store(true)
				_, _ = io.WriteString(w, "8.210.0.1")
			}))
			defer remote.Close()
			metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/latest/api/token" {
					if r.Method != http.MethodPut || r.Header.Get("X-aliyun-ecs-metadata-token-ttl-seconds") != "10" {
						t.Error("unexpected metadata token request")
					}
					_, _ = io.WriteString(w, "test-metadata-session")
					return
				}
				if r.Method != http.MethodGet || r.Header.Get("X-aliyun-ecs-metadata-token") != "test-metadata-session" {
					t.Error("request missing metadata session")
				}
				switch r.URL.Path {
				case "/latest/meta-data/private-ipv4":
					_, _ = io.WriteString(w, "172.29.164.243")
				case "/latest/meta-data/eipv4":
					if test.redirect {
						http.Redirect(w, r, remote.URL, http.StatusTemporaryRedirect)
						return
					}
					_, _ = io.WriteString(w, test.public)
				case "/latest/meta-data/mac":
					_, _ = io.WriteString(w, "02:00:00:00:00:01")
				default:
					t.Errorf("unexpected metadata path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer metadata.Close()
			client := newAliyunMetadataClient()
			defer client.CloseIdleConnections()
			client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address == "100.100.100.200:80" {
					address = metadata.Listener.Addr().String()
				}
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
			got := readAliyunIPv4Binding(t.Context(), client).publicIP
			want, _ := netip.ParseAddr(test.wantPublic)
			if got != want || forwarded.Load() {
				t.Fatalf("public = %v, want %v, followed redirect = %t", got, want, forwarded.Load())
			}
		})
	}
}
