package app

import (
	"context"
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
