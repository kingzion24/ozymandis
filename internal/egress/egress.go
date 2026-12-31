// Package egress says which addresses an app or a build may open a connection
// to, once "the internet, and nothing inside" is spelled out as ranges.
//
// It is its own package because three places have to agree on the answer: the
// network policy that enforces it, the configuration that adds to it, and the
// code that notices when a backup destination or a registry is on the wrong
// side of it. It knows nothing about Kubernetes.
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// Setting is the environment variable that allows an address.
const Setting = "OZYMANDIS_EGRESS_ALLOW"

// Private is every IPv4 range that is not the internet.
//
// Sorted, because it goes into a network policy as it stands.
var Private = []netip.Prefix{
	// Private networks. This one also holds K3s's pod and Service ranges,
	// 10.42.0.0/16 and 10.43.0.0/16, which keeps one tenant's pods out of reach
	// of another's.
	netip.MustParsePrefix("10.0.0.0/8"),
	// Shared address space: overlay networks such as Tailscale, and some
	// providers' internal ones.
	netip.MustParsePrefix("100.64.0.0/10"),
	// Link-local. Cloud providers serve instance metadata here, credentials
	// included, to anything on the machine that asks.
	netip.MustParsePrefix("169.254.0.0/16"),
	// Private networks. The second holds Docker's bridges.
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// cluster is what may never be allowed back: the pod and Service ranges.
var cluster = []netip.Prefix{
	netip.MustParsePrefix("10.42.0.0/16"),
	netip.MustParsePrefix("10.43.0.0/16"),
}

// ParseAllow reads the addresses and ranges an install lets its apps reach.
//
// An entry that touches the cluster's own ranges is refused, and so is one that
// allows everything. Either would quietly remove the wall between tenants,
// which is a much larger thing than the one address somebody meant to add.
func ParseAllow(entries []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	var errs []error
	for _, e := range entries {
		p, err := parsePrefix(e)
		if err != nil {
			errs = append(errs, fmt.Errorf(
				"%s entry %q is not an address or a range like 192.168.1.20 or 192.168.1.0/24", Setting, e))
			continue
		}
		if p.Bits() == 0 {
			errs = append(errs, fmt.Errorf(
				"%s entry %q allows every address — name the ones your apps need", Setting, e))
			continue
		}
		if c, ok := overlaps(p, cluster); ok {
			errs = append(errs, fmt.Errorf(
				"%s entry %q includes %s, where the cluster's own pods and services are: "+
					"allowing it would let one team's apps reach another's. Name a smaller range",
				Setting, e, c))
			continue
		}
		out = append(out, p)
	}
	return out, errors.Join(errs...)
}

func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	a = a.Unmap().WithZone("")
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func overlaps(p netip.Prefix, in []netip.Prefix) (netip.Prefix, bool) {
	for _, r := range in {
		if r.Overlaps(p) {
			return r, true
		}
	}
	return netip.Prefix{}, false
}

// Resolver looks a host name up. *net.Resolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Checker answers whether a host is on the wrong side of the policy.
type Checker struct {
	Allow    []netip.Prefix
	Resolver Resolver // nil uses the machine's own
}

// ErrBlocked is a host the network policy will not let an app or a build reach.
type ErrBlocked struct {
	Host string
	Addr netip.Addr
}

func (e *ErrBlocked) Error() string {
	at := e.Host
	if e.Host != e.Addr.String() {
		at = fmt.Sprintf("%s (%s)", e.Host, e.Addr)
	}
	return fmt.Sprintf("%s is a private address, which apps and builds may not reach. "+
		"To allow it, add %s to %s, restart Ozymandis, and redeploy the apps that use it",
		at, e.Addr, Setting)
}

// lookupTimeout bounds one name. This runs while somebody waits for a form.
const lookupTimeout = 5 * time.Second

// Check returns *ErrBlocked when a host will be unreachable, and another error
// when it could not find out — which is not evidence of anything, so a caller
// should carry on.
//
// Names that exist only inside the cluster are not looked up: this runs on the
// host, whose DNS has never heard of them.
func (c Checker) Check(ctx context.Context, host string) error {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if a, err := netip.ParseAddr(host); err == nil {
		return c.checkAddr(host, a.Unmap())
	}
	if !strings.Contains(host, ".") ||
		strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local") {
		return nil
	}

	r := c.Resolver
	if r == nil {
		r = net.DefaultResolver
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	addrs, err := r.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return fmt.Errorf("egress: look up %s: %w", host, err)
	}
	// Any one is enough. A client picks among them, so a name with one address
	// out of reach fails some of the time, which is harder to find than always.
	for _, a := range addrs {
		if err := c.checkAddr(host, a.Unmap()); err != nil {
			return err
		}
	}
	return nil
}

func (c Checker) checkAddr(host string, a netip.Addr) error {
	for _, p := range c.Allow {
		if p.Contains(a) {
			return nil
		}
	}
	for _, p := range Private {
		if p.Contains(a) {
			return &ErrBlocked{Host: host, Addr: a}
		}
	}
	return nil
}
