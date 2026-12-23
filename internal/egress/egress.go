// Package egress decides which addresses llmtap may connect to. An
// address is local (loopback, private, or inside a range the user has
// listed) or hosted (anything else), and in local-only mode a connection
// to a hosted address is refused where connections are made: in the
// dialler, on the address that is about to be dialled.
package egress

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Policy says what counts as local, and whether anything else may be
// connected to.
type Policy struct {
	// LocalOnly refuses every connection to an address that is not local.
	LocalOnly bool
	// Allow are extra ranges counted as local, such as a tailnet's.
	Allow []netip.Prefix
}

// private are the ranges that are local without being listed: RFC 1918
// and the IPv6 unique local addresses.
var private = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// ParseAllow reads the CIDRs of egress_allow.
func ParseAllow(cidrs []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, s := range cidrs {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("%q is not a CIDR such as 100.64.0.0/10", s)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// Local reports whether an address is local: loopback, private, or in a
// listed range. Link-local addresses are not: a cloud's metadata service
// lives there. An IPv4-mapped IPv6 address is what its IPv4 address is.
func (p Policy) Local(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	if addr.IsLoopback() {
		return true
	}
	for _, list := range [][]netip.Prefix{private, p.Allow} {
		for _, prefix := range list {
			if prefix.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// Refused is a connection that was not opened because its address is not
// local.
type Refused struct {
	Host string     // as it was named
	Addr netip.Addr // what it resolved to
}

func (e *Refused) Error() string {
	if e.Host == e.Addr.String() {
		return fmt.Sprintf("egress refused: %s is not a local address, and egress is local-only", e.Host)
	}
	return fmt.Sprintf("egress refused: %s resolves to %s, which is not a local address, and egress is local-only", e.Host, e.Addr)
}

// Dialer opens connections under a policy. In local-only mode it
// resolves the host itself, checks each address just before dialling it,
// and dials the address it checked, so that what was checked is what is
// connected to.
type Dialer struct {
	Policy Policy
	// Lookup resolves a host name. Nil: the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial opens a connection to an address. Nil: a net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// OnRefuse is told of each refusal. It gets the host as it was named
	// and the address it resolved to, and nothing of what was to be sent.
	OnRefuse func(host string, addr netip.Addr)
}

func (d *Dialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if d.Dial != nil {
		return d.Dial(ctx, network, address)
	}
	var nd net.Dialer
	return nd.DialContext(ctx, network, address)
}

// resolve gives the addresses of a host: itself when it is an address.
func (d *Dialer) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	if d.Lookup != nil {
		return d.Lookup(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// DialContext is the DialContext of a transport.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if !d.Policy.LocalOnly {
		return d.dial(ctx, network, address)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs, err := d.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("egress: %s could not be resolved, so it cannot be shown to be local: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("egress: %s resolves to no address", host)
	}
	// Every address the name has must be local: a name that is local
	// only some of the time is not one to send private traffic to.
	for _, addr := range addrs {
		if !d.Policy.Local(addr) {
			if d.OnRefuse != nil {
				d.OnRefuse(host, addr)
			}
			return nil, &Refused{Host: host, Addr: addr.Unmap()}
		}
	}
	var last error
	for _, addr := range addrs {
		conn, err := d.dial(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}

// Guard makes a transport connect through the dialler and ignore proxy
// settings, in local-only mode: a proxy would carry a request anywhere.
// In any other mode the transport is left as it is.
func (d *Dialer) Guard(t *http.Transport) {
	if !d.Policy.LocalOnly {
		return
	}
	t.Proxy = nil
	t.DialContext = d.DialContext
	t.DialTLSContext = nil
}

// HostLocal reports whether a host is local, for checks made before
// anything is sent: an address is classified as it stands, and a name by
// everything it resolves to. When it is not, why says what was found. A
// name that does not resolve is not local.
func (d *Dialer) HostLocal(ctx context.Context, host string) (local bool, why string) {
	addrs, err := d.resolve(ctx, host)
	if err != nil {
		return false, "it could not be resolved: " + err.Error()
	}
	if len(addrs) == 0 {
		return false, "it resolves to no address"
	}
	for _, addr := range addrs {
		if !d.Policy.Local(addr) {
			if host == addr.String() || strings.Trim(host, "[]") == addr.String() {
				return false, "it is not a loopback or private address, and not in egress_allow"
			}
			return false, fmt.Sprintf("it resolves to %s, which is not a loopback or private address, and not in egress_allow", addr.Unmap())
		}
	}
	return true, ""
}
