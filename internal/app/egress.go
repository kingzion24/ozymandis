package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/kingzion24/ozymandis/internal/backup"
	"github.com/kingzion24/ozymandis/internal/egress"
)

// A connection the network policy refuses is not refused where anybody can see
// it: the packets go nowhere and the caller times out. For a backup that is a
// job failing in the middle of the night, and for a build it is several minutes
// followed by an error about the network. Everything here exists to say it at
// the moment somebody is looking instead.

// checkBackupEgress refuses a destination the backup tasks could not reach.
//
// Only when apps are network-isolated at all, because the tasks run in the
// app's namespace and without isolation there is no policy on it.
func (s *Service) checkBackupEgress(ctx context.Context, d backup.Destination) error {
	if !s.opts.Isolated {
		return nil
	}
	err := s.egressTo(ctx, d.Endpoint)
	if err != nil {
		return fmt.Errorf("app: backups cannot reach %s: %w", d.Endpoint, err)
	}
	return nil
}

// egressTo returns an *egress.ErrBlocked for an address that is out of reach,
// and nil for everything else. A name that did not resolve is logged and let
// through: a DNS fault here says nothing about the cluster.
func (s *Service) egressTo(ctx context.Context, address string) error {
	host := hostOf(address)
	if host == "" {
		return nil
	}
	err := s.opts.Egress.Check(ctx, host)
	var blocked *egress.ErrBlocked
	if err != nil && !errors.As(err, &blocked) {
		s.log.Warn("could not tell whether an address is reachable from the cluster",
			slog.String("host", host), slog.String("error", err.Error()))
		return nil
	}
	return err
}

// checkBuildEgress looks at the two places a build connects to by name.
//
// An address that is out of reach is refused before the build starts. A name
// gets a line in the build log instead, because an install may resolve its own
// registry differently inside the cluster — to the ingress controller, which a
// build may reach — and this process sees only the answer the host gets.
func (s *Service) checkBuildEgress(ctx context.Context, a App, image string) (string, error) {
	var notes strings.Builder
	for _, t := range []struct{ what, address string }{
		{"the repository", a.Repo.URL}, {"the registry", image},
	} {
		err := s.egressTo(ctx, t.address)
		if err == nil {
			continue
		}
		if _, notIP := netip.ParseAddr(hostOf(t.address)); notIP == nil {
			return "", fmt.Errorf("app: the build cannot reach %s: %w", t.what, err)
		}
		fmt.Fprintf(&notes, "Warning: this build may not reach %s. %s.\n", t.what, err)
	}
	return notes.String(), nil
}

// WarnBlockedEgress says at startup what the network policy will cut off.
//
// An upgrade can put a policy in front of something that worked yesterday, and
// the log of the first start after it is where an operator is looking.
func (s *Service) WarnBlockedEgress(ctx context.Context, registryHost string) {
	warn := func(what, address, effect string) {
		err := s.egressTo(ctx, address)
		if err == nil {
			return
		}
		s.log.Warn("the network policy blocks "+what,
			slog.String("address", address), slog.String("effect", effect),
			slog.String("fix", err.Error()))
	}

	warn("the image registry", registryHost, "builds will fail when they push, "+
		"unless this name resolves to your ingress controller inside the cluster")

	apps, err := s.q.ListRepoURLs(ctx)
	if err != nil {
		s.log.Warn("could not check repository addresses", slog.String("error", err.Error()))
	}
	for _, repo := range apps {
		warn("a repository", repo, "builds from it will fail to clone")
	}

	if !s.opts.Isolated {
		return
	}
	dests, err := s.q.ListBackupEndpoints(ctx)
	if err != nil {
		s.log.Warn("could not check backup destinations", slog.String("error", err.Error()))
	}
	for _, endpoint := range dests {
		warn("a backup destination", endpoint, "backups to it stop as each app is next deployed")
	}
}

// hostOf is the host in a URL, an image reference, or a git@host:path address.
func hostOf(address string) string {
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil {
			return ""
		}
		return u.Hostname()
	}
	host, _, _ := strings.Cut(address, "/")
	if _, after, ok := strings.Cut(host, "@"); ok {
		host, _, _ = strings.Cut(after, ":")
		return host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Trim(host, "[]")
}
