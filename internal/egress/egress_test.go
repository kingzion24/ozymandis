package egress

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestParseAllow(t *testing.T) {
	got, err := ParseAllow([]string{"192.168.1.20", " 100.64.0.0/16 ", "172.16.5.9/24"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.168.1.20/32", "100.64.0.0/16", "172.16.5.0/24"}
	for i, w := range want {
		if got[i].String() != w {
			t.Errorf("entry %d = %s, want %s", i, got[i], w)
		}
	}
}

// Each of these would open more than the person typing it meant to. The error
// has to name the entry, because the list may be long and the process will not
// start until it is right.
func TestParseAllowRefuses(t *testing.T) {
	for entry, why := range map[string]string{
		"nas.local":     "not an address",
		"192.168.1.0/x": "not an address",
		"0.0.0.0/0":     "every address",
		"::/0":          "every address",
		"10.0.0.0/8":    "the cluster's own pods",
		"10.42.7.1":     "the cluster's own pods",
		"10.43.0.0/24":  "the cluster's own pods",
	} {
		_, err := ParseAllow([]string{"192.168.1.20", entry})
		if err == nil {
			t.Errorf("%q was accepted", entry)
			continue
		}
		if !strings.Contains(err.Error(), entry) || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: %v — want it to name the entry and say %q", entry, err, why)
		}
	}
}

type fakeDNS map[string]string

func (f fakeDNS) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return []netip.Addr{netip.MustParseAddr(a)}, nil
	}
	return nil, errors.New("no such host")
}

func TestCheck(t *testing.T) {
	c := Checker{
		Allow:    []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		Resolver: fakeDNS{"nas.example.com": "10.1.2.3", "s3.example.com": "203.0.113.9", "ok.example.com": "192.168.1.4"},
	}
	for host, blocked := range map[string]bool{
		"10.1.2.3":               true,
		"169.254.169.254":        true,
		"100.100.1.1":            true,
		"172.20.0.5":             true,
		"192.168.2.1":            true,
		"nas.example.com":        true,
		"192.168.1.9":            false,
		"ok.example.com":         false,
		"8.8.8.8":                false,
		"s3.example.com":         false,
		"minio.ns.svc":           false,
		"m.ns.svc.cluster.local": false,
		"minio":                  false,
	} {
		err := c.Check(context.Background(), host)
		var b *ErrBlocked
		if errors.As(err, &b) != blocked {
			t.Errorf("Check(%s) = %v, want blocked=%v", host, err, blocked)
		}
		if blocked && !strings.Contains(err.Error(), Setting) {
			t.Errorf("Check(%s) does not name the setting: %v", host, err)
		}
	}

	// Not knowing is an error of another kind, so nobody mistakes a DNS fault
	// for an answer.
	err := c.Check(context.Background(), "gone.example.com")
	var b *ErrBlocked
	if err == nil || errors.As(err, &b) {
		t.Errorf("an unresolvable name = %v, want an error that is not ErrBlocked", err)
	}
}
