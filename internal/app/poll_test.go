package app

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// remoteOrch answers polls from a map keyed by app id.
type remoteOrch struct {
	orchestrator.Orchestrator
	heads map[string]orchestrator.RemoteHead
	calls [][]orchestrator.RemoteRequest
}

func (r *remoteOrch) RemoteHeads(
	_ context.Context, reqs []orchestrator.RemoteRequest,
) (map[string]orchestrator.RemoteHead, error) {
	r.calls = append(r.calls, reqs)
	return r.heads, nil
}

func pollService(t *testing.T) (*Service, *remoteOrch, *pgxpool.Pool, string) {
	t.Helper()
	s, pool, ownerID := webhookService(t)
	r := &remoteOrch{Orchestrator: s.orch, heads: map[string]orchestrator.RemoteHead{}}
	s.orch = r
	return s, r, pool, ownerID
}

func poll(t *testing.T, s *Service, r *remoteOrch, a App, sha string) {
	t.Helper()
	r.heads[a.ID.String()] = orchestrator.RemoteHead{SHA: sha}
	if err := s.pollOnce(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
}

func deployments(t *testing.T, pool *pgxpool.Pool, a App) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM deployments WHERE app_id = $1", a.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// Every app has a namespace of its own, so grouping by namespace made a Job for
// each. One call, whoever the apps belong to, and two teams' apps of the same
// name are two entries.
func TestAPollAsksOnceForEveryApp(t *testing.T) {
	s, r, pool, one := pollService(t)
	two := owner(t, s, pool, "owner-poll-two")
	apps := []App{
		autoDeployApp(t, s, one, "api", "", "s1"),
		autoDeployApp(t, s, one, "web", "", "s2"),
		autoDeployApp(t, s, two, "api", "", "s3"),
	}
	if _, err := s.GenerateDeployKey(context.Background(), two, "api"); err != nil {
		t.Fatal(err)
	}
	if err := s.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(r.calls) != 1 {
		t.Fatalf("a pass over three apps made %d calls, want 1", len(r.calls))
	}
	byKey := map[string]orchestrator.RemoteRequest{}
	for _, req := range r.calls[0] {
		byKey[req.Key] = req
	}
	for _, a := range apps {
		if _, ok := byKey[a.ID.String()]; !ok {
			t.Errorf("%s of %s was not asked about", a.Name, a.OwnerID)
		}
	}
	if len(byKey[apps[0].ID.String()].SSHKey) != 0 {
		t.Error("an app with no deploy key was given one")
	}
	if !strings.Contains(string(byKey[apps[2].ID.String()].SSHKey), "PRIVATE KEY") {
		t.Error("the private app's deploy key was not passed, so it cannot be read")
	}
}

// An upgrade must not rebuild every app on the install.
func TestTheFirstPollOnlyTakesNote(t *testing.T) {
	s, r, pool, ownerID := pollService(t)
	a := autoDeployApp(t, s, ownerID, "api", "", "s")
	before := deployments(t, pool, a)

	poll(t, s, r, a, shaA)
	if n := deployments(t, pool, a); n != before {
		t.Fatalf("the first poll started %d deploys", n-before)
	}
	poll(t, s, r, a, shaA)
	if n := deployments(t, pool, a); n != before {
		t.Fatal("a head already seen was deployed")
	}
	poll(t, s, r, a, shaB)
	if n := deployments(t, pool, a); n != before+1 {
		t.Fatalf("a new head started %d deploys, want 1", n-before)
	}
	poll(t, s, r, a, shaB)
	if n := deployments(t, pool, a); n != before+1 {
		t.Fatal("the same head was deployed twice")
	}
}

// The poller runs beside working webhooks. A commit the webhook declined, for
// touching nothing the app is built from, is not news to it.
func TestAPollDoesNotDeployWhatTheWebhookDeclined(t *testing.T) {
	s, r, pool, ownerID := pollService(t)
	a := autoDeployApp(t, s, ownerID, "api", "services/api", "s")
	poll(t, s, r, a, shaA)
	before := deployments(t, pool, a)

	body := pushBody(t, shaB, "docs/readme.md")
	res, err := s.HandlePush(context.Background(), body, sign([]byte("s"), body), "")
	if err != nil || res.Deployed {
		t.Fatalf("the push should have been declined: %+v, %v", res, err)
	}
	poll(t, s, r, a, shaB)
	if n := deployments(t, pool, a); n != before {
		t.Error("the poll deployed a commit the webhook had declined")
	}
}

// Whatever was pushed while auto-deploy was off was not asked for.
func TestSwitchingAutoDeployBackOnDeploysNothingByItself(t *testing.T) {
	ctx := context.Background()
	s, r, pool, ownerID := pollService(t)
	a := autoDeployApp(t, s, ownerID, "api", "", "s")
	poll(t, s, r, a, shaA)
	before := deployments(t, pool, a)

	for _, on := range []bool{false, true} {
		if _, err := s.SetAutoDeploy(ctx, ownerID, "api", on); err != nil {
			t.Fatal(err)
		}
	}
	poll(t, s, r, a, shaB)
	if n := deployments(t, pool, a); n != before {
		t.Error("commits pushed while auto-deploy was off were deployed when it came back")
	}
}

func TestOneUnreadableRepositoryDoesNotStopTheRest(t *testing.T) {
	s, r, pool, ownerID := pollService(t)
	bad := autoDeployApp(t, s, ownerID, "bad", "", "s1")
	good := autoDeployApp(t, s, ownerID, "good", "", "s2")
	poll(t, s, r, good, shaA)
	before := deployments(t, pool, good)

	r.heads[bad.ID.String()] = orchestrator.RemoteHead{Err: "Permission denied (publickey)."}
	poll(t, s, r, good, shaB)
	if n := deployments(t, pool, good); n != before+1 {
		t.Errorf("the readable app started %d deploys, want 1", n-before)
	}
}
