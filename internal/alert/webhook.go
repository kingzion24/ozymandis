package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// errNotPublic is a webhook that points inside.
var errNotPublic = errors.New("that address is not on the public internet, and a webhook has to be")

// poster sends webhooks, to public addresses only.
//
// A person types the address and the control plane fetches it from inside the
// network, where the cluster's API, the cloud's metadata service and other
// people's machines answer. So the check is made on the address being connected
// to, after the name has been looked up and at every connection: a name that was
// public when it was saved can point anywhere by the time it is used.
type poster struct{ client *http.Client }

func newPoster() poster { return poster{client: newClient(publicOnly)} }

func newClient(control func(network, address string, _ syscall.RawConn) error) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: control}
	return &http.Client{
		Timeout: attemptTimeout,
		// No proxy from the environment: it would be the proxy's address that is
		// checked, and not the webhook's.
		Transport: &http.Transport{
			DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !public(ap.Addr()) {
		return errNotPublic
	}
	return nil
}

// notPublic is what netip's own methods do not cover.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared: Tailscale, carriers
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv6 that carries an IPv4 address inside it, which could be any of these.
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

func public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// checkWebhook refuses at once what could never be delivered. Connecting checks
// again, and that is the check that counts.
func checkWebhook(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" {
		return errors.New("that is not a web address")
	}
	if u.Scheme != "https" {
		return errors.New("a webhook's address has to start with https://, because the address is itself a password")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("%s could not be looked up", u.Hostname())
	}
	for _, a := range addrs {
		if !public(a) {
			return errNotPublic
		}
	}
	return nil
}

// slackText escapes the three characters Slack gives a meaning to. Without it a
// reason that quotes "<!channel>" would notify everybody in the room.
var slackText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// post sends a message. Slack reads text and Discord reads content.
//
// No error from here may carry the address, and the ones net/http returns do.
func (p poster) post(ctx context.Context, target string, m message) error {
	body, err := json.Marshal(map[string]any{
		"text":             slackText.Replace(m.body),
		"content":          m.body,
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("its address is not a web address")
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		switch {
		case errors.Is(err, errNotPublic):
			return errNotPublic
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("it did not answer in time")
		}
		return fmt.Errorf("could not connect: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // nothing in the body is read
	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode < 400:
		return fmt.Errorf("it answered %d, a redirect, which is not followed", resp.StatusCode)
	}
	return fmt.Errorf("it answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
}
