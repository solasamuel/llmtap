package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func allow(t *testing.T, cidrs ...string) []netip.Prefix {
	t.Helper()
	p, err := ParseAllow(cidrs)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TC-261: an address is local when it is loopback, private (RFC 1918 or
// fc00::/7) or inside a CIDR of egress_allow; anything else is hosted,
// link-local and IPv4-mapped public addresses included (AC14.7.1).
func TestAddressClassification(t *testing.T) {
	tailnet := Policy{Allow: allow(t, "100.64.0.0/10")}
	for addr, want := range map[string]bool{
		"127.0.0.1":            true,
		"127.8.9.10":           true,
		"::1":                  true,
		"10.1.2.3":             true,
		"172.16.0.1":           true,
		"172.31.255.254":       true,
		"192.168.1.10":         true,
		"fd00::1":              true,
		"fc00::1":              true,
		"::ffff:10.1.2.3":      true, // a private address, IPv4-mapped
		"100.100.1.1":          false,
		"169.254.169.254":      false, // link-local: a cloud metadata service
		"fe80::1":              false,
		"8.8.8.8":              false,
		"172.32.0.1":           false,
		"::ffff:8.8.8.8":       false, // a public address, IPv4-mapped
		"2001:4860:4860::8888": false,
		"0.0.0.0":              false,
		"::":                   false,
	} {
		if got := (Policy{}).Local(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: local = %v, want %v", addr, got, want)
		}
	}
	if !tailnet.Local(netip.MustParseAddr("100.100.1.1")) || tailnet.Local(netip.MustParseAddr("100.128.0.1")) || tailnet.Local(netip.MustParseAddr("8.8.8.8")) {
		t.Error("egress_allow 100.64.0.0/10 does not cover exactly its range")
	}
	if !tailnet.Local(netip.MustParseAddr("::ffff:100.100.1.1")) {
		t.Error("an allowed address is not allowed when IPv4-mapped")
	}
	for _, bad := range []string{"100.64.0.0", "not-a-cidr", "10.0.0.0/33", ""} {
		if _, err := ParseAllow([]string{bad}); err == nil {
			t.Errorf("egress_allow %q was accepted", bad)
		}
	}
}

// resolver is a test resolver: a host name to the addresses it has now.
type resolver struct {
	hosts   map[string]string
	lookups atomic.Int32
}

func (r *resolver) lookup(_ context.Context, host string) ([]netip.Addr, error) {
	r.lookups.Add(1)
	if ip, ok := r.hosts[host]; ok {
		return []netip.Addr{netip.MustParseAddr(ip)}, nil
	}
	return nil, errors.New("no such host")
}

// counted wraps the real dial and counts the addresses it was asked for.
type counted struct {
	dialled []string
}

func (c *counted) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c.dialled = append(c.dialled, address)
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// TC-262: in local-only mode the check is made on the address about to
// be dialled. A host name that resolves to a hosted address is refused
// before any connection is opened; the same name is refused later when
// it comes to resolve to a hosted address; a local one is dialled at the
// address that was checked (AC14.7.1).
func TestDialerChecksTheDialledAddress(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer up.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(up.URL, "http://"))

	res := &resolver{hosts: map[string]string{"box.test": "127.0.0.1", "cloud.test": "203.0.113.9"}}
	var base counted
	var refusedHost, refusedAddr string
	d := &Dialer{Policy: Policy{LocalOnly: true}, Lookup: res.lookup, Dial: base.dial, OnRefuse: func(host string, addr netip.Addr) {
		refusedHost, refusedAddr = host, addr.String()
	}}

	conn, err := d.DialContext(context.Background(), "tcp", "cloud.test:443")
	var refused *Refused
	if err == nil || !errors.As(err, &refused) || refused.Host != "cloud.test" || refused.Addr.String() != "203.0.113.9" {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("a hosted address: %v", err)
	}
	if len(base.dialled) != 0 || refusedHost != "cloud.test" || refusedAddr != "203.0.113.9" {
		t.Errorf("dialled %v; refusal reported for %q %q", base.dialled, refusedHost, refusedAddr)
	}
	if !strings.Contains(err.Error(), "cloud.test") || !strings.Contains(err.Error(), "local-only") {
		t.Errorf("the refusal does not explain itself: %v", err)
	}

	conn, err = d.DialContext(context.Background(), "tcp", "box.test:"+port)
	if err != nil {
		t.Fatalf("a local address: %v", err)
	}
	_ = conn.Close()
	if len(base.dialled) != 1 || base.dialled[0] != "127.0.0.1:"+port {
		t.Errorf("dialled %v, want the checked address", base.dialled)
	}

	// The name now resolves elsewhere: the next connection is refused.
	res.hosts["box.test"] = "198.51.100.7"
	if _, err := d.DialContext(context.Background(), "tcp", "box.test:"+port); !errors.As(err, &refused) || len(base.dialled) != 1 {
		t.Errorf("a remapped name: %v, dialled %v", err, base.dialled)
	}
	// An address literal needs no resolver.
	before := res.lookups.Load()
	if _, err := d.DialContext(context.Background(), "tcp", "8.8.8.8:443"); !errors.As(err, &refused) || res.lookups.Load() != before {
		t.Errorf("a hosted literal: %v", err)
	}
	// A name that cannot be resolved cannot be shown to be local.
	if _, err := d.DialContext(context.Background(), "tcp", "nowhere.test:443"); err == nil || len(base.dialled) != 1 {
		t.Errorf("an unresolvable name: %v", err)
	}

	// Without the mode nothing is checked and nothing is resolved here.
	open := &Dialer{Lookup: res.lookup, Dial: base.dial}
	before = res.lookups.Load()
	conn, err = open.DialContext(context.Background(), "tcp", "127.0.0.1:"+port)
	if err != nil || res.lookups.Load() != before {
		t.Fatalf("mode any: %v", err)
	}
	_ = conn.Close()
}

// TC-262: a guarded transport ignores proxy settings. The proxy that the
// transport was set up with receives nothing, and the local upstream is
// reached directly (AC14.7.1).
func TestGuardedTransportIgnoresProxies(t *testing.T) {
	var viaProxy atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		viaProxy.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "direct") }))
	defer up.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(up.URL, "http://"))
	proxyURL, _ := url.Parse(proxy.URL)

	res := &resolver{hosts: map[string]string{"box.test": "127.0.0.1"}}
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	(&Dialer{Policy: Policy{LocalOnly: true}, Lookup: res.lookup}).Guard(tr)
	resp, err := (&http.Client{Transport: tr}).Get("http://box.test:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "direct" || viaProxy.Load() != 0 {
		t.Errorf("body %q, %d requests through the proxy", body, viaProxy.Load())
	}

	// In mode any the transport is left as it was.
	plain := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	(&Dialer{}).Guard(plain)
	if plain.Proxy == nil || plain.DialContext != nil {
		t.Error("mode any changed the transport")
	}
}

// What a host is, for the checks made before anything is sent: an
// address literal is classified as it stands, a name by everything it
// resolves to, and a name that does not resolve is not local.
func TestHostClassification(t *testing.T) {
	res := &resolver{hosts: map[string]string{"box.test": "10.0.0.5", "cloud.test": "203.0.113.9"}}
	d := &Dialer{Policy: Policy{LocalOnly: true}, Lookup: res.lookup}
	for host, want := range map[string]bool{"127.0.0.1": true, "[::1]": true, "box.test": true, "cloud.test": false, "8.8.8.8": false, "nowhere.test": false} {
		local, _ := d.HostLocal(context.Background(), host)
		if local != want {
			t.Errorf("%s: local = %v, want %v", host, local, want)
		}
	}
	if _, why := d.HostLocal(context.Background(), "cloud.test"); !strings.Contains(why, "203.0.113.9") {
		t.Errorf("why cloud.test is hosted: %q", why)
	}
}
