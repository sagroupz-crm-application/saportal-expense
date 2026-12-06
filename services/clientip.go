package services

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
)

type clientIPContextKey struct{}

// WithClientIP stores an already validated textual IP for audit writes.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPContextKey{}, ip)
}

// ClientIPFromContext returns an empty string for system/background activity.
func ClientIPFromContext(ctx context.Context) string {
	value, _ := ctx.Value(clientIPContextKey{}).(string)
	return value
}

func remoteIP(remote string) netip.Addr {
	if host, _, err := net.SplitHostPort(strings.TrimSpace(remote)); err == nil {
		value, _ := netip.ParseAddr(host)
		return value
	}
	value, _ := netip.ParseAddr(strings.TrimSpace(remote))
	return value
}

func trustedProxy(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	// Local development uses a loopback gateway. Non-loopback gateways must be
	// explicitly listed as an IP or CIDR, preventing arbitrary header spoofing.
	if ip.IsLoopback() {
		return true
	}
	for _, entry := range strings.Split(os.Getenv("TRUSTED_PROXY_IPS"), ",") {
		entry = strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix.Contains(ip) {
			return true
		}
		if trusted, err := netip.ParseAddr(entry); err == nil && trusted == ip {
			return true
		}
	}
	return false
}

// RequestClientIP uses the gateway header only from a trusted direct peer.
// The gateway always replaces this header; direct untrusted callers cannot
// choose the IP that appears in their audit rows.
func RequestClientIP(r *http.Request) string {
	direct := remoteIP(r.RemoteAddr)
	if trustedProxy(direct) {
		if forwarded, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-SA-Client-IP"))); err == nil {
			return forwarded.String()
		}
	}
	if direct.IsValid() {
		return direct.String()
	}
	return ""
}
