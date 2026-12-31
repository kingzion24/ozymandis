package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"

	"github.com/kingzion24/ozymandis/internal/backup"
	"github.com/kingzion24/ozymandis/internal/egress"
)

func privateDestination() backup.Destination {
	return backup.Destination{
		Endpoint: "http://192.168.1.20:9000", Bucket: "backups",
		AccessKeyID: "id", SecretAccessKey: "secret", RepoPassword: "long enough to pass",
	}
}

// Without this a backup to a private address saves, schedules, and then times
// out every night.
func TestAPrivateBackupDestinationIsRefusedUntilAllowed(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{Keeper: testKeeper(t), Isolated: true})
	ownerID := owner(t, s, pool, "owner-egress-backup")

	err := s.SetBackupDestination(ctx, ownerID, privateDestination())
	if err == nil {
		t.Fatal("a destination the network policy blocks was accepted")
	}
	for _, want := range []string{"192.168.1.20", egress.Setting} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %s: %v", want, err)
		}
	}
	if _, saved, _ := s.BackupDestination(ctx, ownerID); saved {
		t.Error("the refused destination was saved anyway")
	}

	allow, err := egress.ParseAllow([]string{"192.168.1.20"})
	if err != nil {
		t.Fatal(err)
	}
	s.opts.Egress.Allow = allow
	if err := s.SetBackupDestination(ctx, ownerID, privateDestination()); err != nil {
		t.Errorf("an allowed destination was refused: %v", err)
	}
}

// No isolation means no policy on the app's namespace, so nothing is blocked
// and nothing should be refused.
func TestAPrivateBackupDestinationIsFineWithoutIsolation(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{Keeper: testKeeper(t)})
	ownerID := owner(t, s, pool, "owner-egress-open")
	if err := s.SetBackupDestination(ctx, ownerID, privateDestination()); err != nil {
		t.Errorf("refused with no policy in place: %v", err)
	}
}

func TestHostOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://git.example.com:8443/a/b.git": "git.example.com",
		"ssh://git@10.0.0.4:22/a/b.git":        "10.0.0.4",
		"git@10.0.0.4:a/b.git":                 "10.0.0.4",
		"192.168.1.5:5000/team/app:tag":        "192.168.1.5",
		"registry.example.com/team/app:tag":    "registry.example.com",
		"registry.example.com":                 "registry.example.com",
		"":                                     "",
	} {
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// namedResolver answers every name with one private address.
type namedResolver struct{}

func (namedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("192.168.1.5")}, nil
}

// An address is certain, so the build is refused. A name may resolve to
// something else inside the cluster, so refusing it would break an install that
// works: the build log says it might not.
func TestABuildSaysWhatItCannotReach(t *testing.T) {
	allow, err := egress.ParseAllow([]string{"192.168.1.5"})
	if err != nil {
		t.Fatal(err)
	}
	blocked := egress.Checker{Resolver: namedResolver{}}
	allowed := egress.Checker{Resolver: namedResolver{}, Allow: allow}

	for name, c := range map[string]struct {
		checker           egress.Checker
		repo, image       string
		refused, mentions string
	}{
		"registry address":   {blocked, "https://140.82.112.3/a.git", "192.168.1.5:5000/a:1", "the registry", ""},
		"repository address": {blocked, "ssh://git@192.168.1.5/a.git", "140.82.112.3/a:1", "the repository", ""},
		"registry name":      {blocked, "https://140.82.112.3/a.git", "registry.test/a:1", "", "the registry"},
		"allowed":            {allowed, "ssh://git@192.168.1.5/a.git", "registry.test/a:1", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Service{opts: Options{Egress: c.checker}, log: slog.New(slog.DiscardHandler)}
			notes, err := s.checkBuildEgress(context.Background(), App{Repo: Repo{URL: c.repo}}, c.image)
			if (err != nil) != (c.refused != "") || (err != nil && !strings.Contains(err.Error(), c.refused)) {
				t.Errorf("err = %v, want a refusal about %q", err, c.refused)
			}
			if (notes != "") != (c.mentions != "") || !strings.Contains(notes, c.mentions) {
				t.Errorf("notes = %q, want a mention of %q", notes, c.mentions)
			}
		})
	}
}

// An upgrade cuts off a destination that was saved when nothing was blocked, and
// the startup log is the only place that can say so before the night's backup.
func TestStartupNamesASavedDestinationThatIsBlocked(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{Keeper: testKeeper(t)})
	ownerID := owner(t, s, pool, "owner-egress-startup")
	if err := s.SetBackupDestination(ctx, ownerID, privateDestination()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&out, nil))

	s.WarnBlockedEgress(ctx, "")
	if strings.Contains(out.String(), "192.168.1.20") {
		t.Error("warned about a destination that no policy blocks")
	}
	s.opts.Isolated = true
	s.WarnBlockedEgress(ctx, "")
	for _, want := range []string{"192.168.1.20", egress.Setting} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the startup log does not mention %s:\n%s", want, out.String())
		}
	}
}
