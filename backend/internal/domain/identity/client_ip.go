package identity

import (
	"fmt"
	"net/netip"
	"strings"
)

// ParseTrustedNets 解析可信代理 CIDR（或单个 IP）列表。
func ParseTrustedNets(entries []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			pfx, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("无效代理 CIDR %q: %w", s, err)
			}
			out = append(out, netip.PrefixFrom(pfx.Addr().Unmap(), pfx.Bits()))
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("无效代理 IP %q: %w", s, err)
		}
		unmapped := addr.Unmap()
		out = append(out, netip.PrefixFrom(unmapped, unmapped.BitLen()))
	}
	return out, nil
}

// ClientIP 仅当直接对端属于 trusted 代理网段时，才按从右向左跳过受信代理的规则提取 X-Forwarded-For / X-Real-IP。
func ClientIP(remoteAddr, xForwardedFor, xRealIP string, trusted []netip.Prefix) netip.Addr {
	peer := parsePeerAddr(remoteAddr)
	if !peer.IsValid() || !isTrusted(peer, trusted) {
		return peer
	}
	for _, headerVal := range []string{xForwardedFor, xRealIP} {
		if strings.TrimSpace(headerVal) == "" {
			continue
		}
		parts := strings.Split(headerVal, ",")
		var leftmost netip.Addr
		validAll := true
		for i := len(parts) - 1; i >= 0; i-- {
			addr, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
			if err != nil {
				validAll = false
				break
			}
			unmapped := addr.Unmap()
			if !isTrusted(unmapped, trusted) {
				return unmapped
			}
			leftmost = unmapped
		}
		if validAll && leftmost.IsValid() {
			return leftmost
		}
	}
	return peer
}

func parsePeerAddr(remoteAddr string) netip.Addr {
	trimmed := strings.TrimSpace(remoteAddr)
	if ap, err := netip.ParseAddrPort(trimmed); err == nil {
		return ap.Addr().Unmap()
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return addr.Unmap()
	}
	return netip.Addr{}
}

func isTrusted(ip netip.Addr, trusted []netip.Prefix) bool {
	for _, net := range trusted {
		if net.Contains(ip) {
			return true
		}
	}
	return false
}
