package llm

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
)

// Local reports whether the server is on a loopback, private or link-local
// address, so that a caller can warn before the diagnosis context leaves the
// network. It does not stop the request. A host name counts as local only when
// every address it resolves to is.
func (c *Client) Local(ctx context.Context) (bool, error) {
	u, err := url.Parse(c.cfg.BaseURL)
	if err != nil {
		return false, fmt.Errorf("failed to parse the server address: %w", err)
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		return localAddr(ip), nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return false, fmt.Errorf("failed to resolve %s: %w", host, err)
	}
	for _, a := range addrs {
		if !localAddr(a) {
			return false, nil
		}
	}
	return len(addrs) > 0, nil
}

func localAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}
