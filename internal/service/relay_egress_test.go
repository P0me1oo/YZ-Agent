package service

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/P0me1oo/YZ-Agent/internal/model"
	"github.com/P0me1oo/YZ-Agent/internal/panel"
)

func TestRelayEgressRequiresCompleteDualStackRoute(t *testing.T) {
	for _, test := range []struct {
		name                    string
		failed, custom, private bool
		confirmed, privateIPv6  bool
		wantSources             []string
		wantPrivateLookup       bool
	}{
		{name: "both families", wantSources: []string{"192.0.2.1", "2001:db8::1"}},
		{name: "IPv6 route failed", failed: true},
		{name: "custom outbound", custom: true, private: true, confirmed: true},
		{name: "private IPv6", privateIPv6: true},
		{name: "unconfirmed NAT source", private: true, wantPrivateLookup: true},
		{
			name: "confirmed NAT with IPv6", private: true, confirmed: true, wantPrivateLookup: true,
			wantSources: []string{"198.51.100.2", "2001:db8::1"},
		},
		{name: "confirmed NAT with failed IPv6", private: true, confirmed: true, failed: true, wantPrivateLookup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &model.NodeSpec{RelayEgressTargets: []panel.RelayEgressTarget{
				{NodeID: 1, Address: "landing.invalid", Port: 443, Token: strings.Repeat("a", 64)},
			}}
			if test.custom {
				node.CustomOutbounds = []model.OutboundConfig{{Tag: "custom"}}
			}
			lookup := func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}, nil
			}
			route := func(_ context.Context, addr netip.Addr, _ int) (string, error) {
				if addr.Is6() && test.failed {
					return "", errors.New("no IPv6 route")
				}
				if addr.Is6() && test.privateIPv6 {
					return "fd00::1", nil
				}
				if addr.Is4() && test.private {
					return "10.0.0.1", nil
				}
				return addr.String(), nil
			}
			called := false
			privateIPv4 := func(_ context.Context, destination, source netip.Addr) netip.Addr {
				called = true
				if destination.String() != "192.0.2.1" || source.String() != "10.0.0.1" {
					t.Fatalf("unexpected fallback destination %s or source %s", destination, source)
				}
				if test.confirmed {
					return netip.MustParseAddr("198.51.100.2")
				}
				return netip.Addr{}
			}
			report := collectRelayEgress(t.Context(), node, relayEgressChecks{
				lookup: lookup, route: route, privateIPv4: privateIPv4,
			})
			complete := len(test.wantSources) > 0
			if len(report.Children) != 1 || report.Children[0].Complete != complete {
				t.Fatalf("%+v", report)
			}
			if got := report.Children[0].Sources; !slices.Equal(got, test.wantSources) {
				t.Fatalf("sources = %v, want %v", got, test.wantSources)
			}
			if called != test.wantPrivateLookup {
				t.Fatalf("private IPv4 lookup called = %t, want %t", called, test.wantPrivateLookup)
			}
		})
	}
}

func TestPoolLandingFirewallFailureDoesNotRestartOrRelease(t *testing.T) {
	k := &fakeKernel{protocols: []string{"shadowsocks"}}
	s := newTestService(k)
	fw := &lifecycleFirewall{kernel: k}
	s.SetFirewallController(fw)
	s.lastConfig = landingConfig()
	s.lastConfig.Relay.EntryNodeID = 0
	s.lastConfig.Relay.Firewall = &panel.RelayFirewallConfig{Version: 1, Status: "ready", Sources: []string{"192.0.2.1"}, ValidUntil: time.Now().Add(time.Minute).Unix()}
	if !s.applyChanges(context.Background(), true, false) || !k.running {
		t.Fatal("start failed")
	}
	config := *s.lastConfig
	relay := *config.Relay
	relay.Firewall = &panel.RelayFirewallConfig{Version: 1, Status: "pending"}
	config.Relay = &relay
	fw.err = errors.New("cannot verify full pool")
	if !s.applyConfigUpdate(context.Background(), &config, computeConfigHash(&config)) {
		t.Fatal("update rejected")
	}
	if !k.running || fw.releases != 0 || k.reloadCalls != 0 || s.firewallNotice.Load() == nil {
		t.Fatal("failed policy changed runtime")
	}
	fw.err = nil
	if !s.applyFirewall(context.Background(), &config, nil) || s.firewallNotice.Load() != nil {
		t.Fatal("recovery not reported")
	}
}

func TestRelayMeasurementTargetChangesUpdateSnapshotWithoutKernelReload(t *testing.T) {
	before := &model.NodeSpec{Protocol: "vless", ServerPort: 443,
		RelayEgressTargets: []panel.RelayEgressTarget{{NodeID: 1, Address: "old.invalid", Port: 443, Token: strings.Repeat("a", 64)}}}
	after := *before
	after.RelayEgressTargets = []panel.RelayEgressTarget{{NodeID: 1, Address: "new.invalid", Port: 443, Token: strings.Repeat("b", 64)}}
	if computeConfigHash(before) == computeConfigHash(&after) {
		t.Fatal("target-only update would be discarded")
	}
	if computeKernelConfigHash(before) != computeKernelConfigHash(&after) {
		t.Fatal("target-only update would restart core")
	}
}
