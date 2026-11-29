//go:build !linux

package service

import (
	"context"
	"net/netip"
)

func aliyunRelayPublicIPv4(context.Context, netip.Addr, netip.Addr) netip.Addr {
	return netip.Addr{}
}
