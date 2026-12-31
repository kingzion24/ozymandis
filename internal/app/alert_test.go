package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kingzion24/ozymandis/internal/alert"
	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

type heard struct {
	mu     sync.Mutex
	events []alert.Event
}

func (h *heard) Raise(e alert.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, e)
}

// take returns the kinds heard since the last call.
func (h *heard) take() []alert.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.events
	h.events = nil
	return out
}

func (h *heard) want(t *testing.T, when string, kinds ...alert.Kind) []alert.Event {
	t.Helper()
	events := h.take()
	got := make([]alert.Kind, 0, len(events))
	for _, e := range events {
		got = append(got, e.Kind)
	}
	if len(got) != len(kinds) {
		t.Fatalf("%s: heard %v, want %v", when, got, kinds)
	}
	for i := range got {
		if got[i] != kinds[i] {
			t.Fatalf("%s: heard %v, want %v", when, got, kinds)
		}
	}
	return events
}

func (h *heard) wait(t *testing.T, when string, kind alert.Kind) alert.Event {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		h.mu.Lock()
		n := len(h.events)
		h.mu.Unlock()
		if n > 0 {
			return h.want(t, when, kind)[0]
		}
	}
	t.Fatalf("%s: heard nothing, want %s", when, kind)
	return alert.Event{}
}

func TestDeploysSayWhenTheyFailAndWhenTheyWorkAgain(t *testing.T) {
	ctx := context.Background()
	ears := &heard{}
	s, _, pool := testService(t, Options{Alerter: ears})
	ownerID := owner(t, s, pool, "owner-alert-deploys")
	s.rolloutTimeout, s.rolloutPoll = 150*time.Millisecond, 20*time.Millisecond
	cluster := &stalledOrchestrator{Noop: orchestrator.NewNoop()}
	s.orch = cluster
	a, err := s.Create(ctx, ownerID, CreateInput{Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the first deploy's own rollout
	ears.take()

	id := s.beginDeployment(ctx, ownerID, a, "redeploy")
	s.finishDeployment(ctx, ownerID, id, a, errors.New("the cluster said no"))
	e := ears.want(t, "a deploy that failed", alert.DeployFailed)[0]
	if e.App != "web" || e.OwnerID != ownerID || e.Reason != "the cluster said no" ||
		e.Key != "deploy:"+a.ID.String() {
		t.Errorf("heard %+v", e)
	}

	// Accepted by the cluster and never started, which is found out later.
	cluster.stalled.Store(true)
	id = s.beginDeployment(ctx, ownerID, a, "redeploy")
	s.finishDeployment(ctx, ownerID, id, a, nil)
	ears.want(t, "a deploy that was only accepted")
	if e := ears.wait(t, "a rollout that never finished", alert.DeployFailed); !strings.Contains(e.Reason, "ImagePullBackOff") {
		t.Errorf("the reason does not say what the cluster said: %q", e.Reason)
	}

	cluster.stalled.Store(false)
	id = s.beginDeployment(ctx, ownerID, a, "redeploy")
	s.finishDeployment(ctx, ownerID, id, a, nil)
	ears.wait(t, "a rollout that finished", alert.DeployRecovered)

	// Replaced by a newer one, whose outcome is the one that matters.
	first := s.beginDeployment(ctx, ownerID, a, "redeploy")
	s.beginDeployment(ctx, ownerID, a, "redeploy")
	s.finishDeployment(ctx, ownerID, first, a, errors.New("cancelled"))
	ears.want(t, "a deploy that was replaced")
}

// Nobody is left to report a deploy whose process died, except whoever finds it.
func TestAnAbandonedDeployIsReported(t *testing.T) {
	ctx := context.Background()
	ears := &heard{}
	s, _, pool := testService(t, Options{Alerter: ears})
	ownerID := owner(t, s, pool, "owner-alert-abandoned")
	a, err := s.Create(ctx, ownerID, CreateInput{Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	id := s.beginDeployment(ctx, ownerID, a, "redeploy")
	if _, err := pool.Exec(ctx,
		"UPDATE deployments SET started_at = now() - interval '3 hours' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	ears.take()
	if err := s.ReconcileDeployments(ctx); err != nil {
		t.Fatal(err)
	}
	for _, e := range ears.take() {
		if e.OwnerID == ownerID && e.Kind == alert.DeployFailed && e.App == "web" {
			return
		}
	}
	t.Error("nobody was told")
}

func run(ago time.Duration, ok bool) orchestrator.RunInfo {
	return orchestrator.RunInfo{StartedAt: time.Now().Add(-ago), Succeeded: &ok}
}

func TestHowABackupIsJudged(t *testing.T) {
	const day = 24 * time.Hour
	going := orchestrator.RunInfo{StartedAt: time.Now()}
	for name, c := range map[string]struct {
		runs    []orchestrator.RunInfo
		changed time.Duration // how long ago the schedule was
		want    alert.Kind
	}{
		"last night's worked":                 {[]orchestrator.RunInfo{run(day/2, true), run(day, false)}, 9 * day, alert.BackupRecovered},
		"last night's failed":                 {[]orchestrator.RunInfo{run(day/2, false), run(day, true)}, 9 * day, alert.BackupFailed},
		"one is running after a failure":      {[]orchestrator.RunInfo{going, run(day, false)}, 9 * day, alert.BackupFailed},
		"one night was missed":                {[]orchestrator.RunInfo{run(day+day/2, true)}, 9 * day, alert.BackupRecovered},
		"several nights were missed":          {[]orchestrator.RunInfo{run(3*day, true)}, 9 * day, alert.BackupOverdue},
		"missed, and the schedule is new":     {[]orchestrator.RunInfo{run(3*day, true)}, day, alert.BackupRecovered},
		"scheduled today":                     {nil, time.Hour, ""},
		"scheduled long ago and has not run":  {nil, 3 * day, alert.BackupOverdue},
		"started today, scheduled long since": {[]orchestrator.RunInfo{going}, 3 * day, alert.BackupOverdue},
	} {
		got, reason := judgeBackup(c.runs, "17 3 * * *", time.Now().Add(-c.changed), time.Now())
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if (got == alert.BackupFailed || got == alert.BackupOverdue) && reason == "" {
			t.Errorf("%s: no reason", name)
		}
	}
	if got, _ := judgeBackup([]orchestrator.RunInfo{run(300*day, true)}, "0 0 30 2 *", time.Now(), time.Now()); got != alert.BackupRecovered {
		t.Errorf("a schedule nothing can be said about: %q", got)
	}
}

// scheduleOrchestrator answers for schedules.
type scheduleOrchestrator struct {
	*releaseOrchestrator
	runs []orchestrator.RunInfo
	err  error
}

func (o *scheduleOrchestrator) ScheduleRuns(
	context.Context, orchestrator.Ref, int,
) ([]orchestrator.RunInfo, error) {
	return o.runs, o.err
}

func TestBackupsAreLookedAt(t *testing.T) {
	ctx := context.Background()
	ears := &heard{}
	s, _, pool := testService(t, Options{Alerter: ears})
	cluster := &scheduleOrchestrator{releaseOrchestrator: newReleaseOrch()}
	s.orch = cluster
	ownerID := owner(t, s, pool, "owner-alert-backups")
	a, err := s.Create(ctx, ownerID, CreateInput{
		Name: "web", Image: "nginx:alpine", Replicas: 1, Port: 80,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AttachVolume(ctx, ownerID, a.Name,
		VolumeInput{Name: "data", MountPath: "/data", SizeBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		ears.take()
		if err := s.CheckBackups(ctx); err != nil {
			t.Fatal(err)
		}
		// Other tests' policies share the database.
		ears.mu.Lock()
		defer ears.mu.Unlock()
		var mine []alert.Event
		for _, e := range ears.events {
			if e.OwnerID == ownerID {
				mine = append(mine, e)
			}
		}
		ears.events = mine
	}
	exec(`INSERT INTO backup_policies (app_id, owner_id, schedule, updated_at)
	      VALUES ($1, $2, '17 3 * * *', now() - interval '9 days')`, a.ID, ownerID)
	cluster.runs = []orchestrator.RunInfo{run(time.Hour, false)}
	check()
	ears.want(t, "with nowhere to back up to")

	exec(`INSERT INTO backup_destinations (owner_id, endpoint, bucket, access_key_id, secret_access_key, repo_password)
	      VALUES ($1, 'https://s3.example.test', 'b', 'k', '\x00', '\x00')`, ownerID)
	check()
	e := ears.want(t, "a backup that failed", alert.BackupFailed)[0]
	if e.App != "web" || !strings.HasPrefix(e.Key, "backup:"+a.ID.String()+":") {
		t.Errorf("heard %+v", e)
	}
	cluster.runs = []orchestrator.RunInfo{run(time.Hour, true)}
	check()
	if again := ears.want(t, "one that worked", alert.BackupRecovered)[0]; again.Key != e.Key {
		t.Errorf("the recovery is of %s, and the failure was of %s", again.Key, e.Key)
	}

	// Not evidence of anything about the backups.
	cluster.runs, cluster.err = nil, errors.New("connection refused")
	check()
	ears.want(t, "a cluster that does not answer")

	cluster.err = orchestrator.ErrNotFound
	check()
	ears.want(t, "a schedule that is not there", alert.BackupOverdue)

	exec("UPDATE backup_policies SET enabled = false WHERE app_id = $1", a.ID)
	check()
	ears.want(t, "backups switched off")
}
