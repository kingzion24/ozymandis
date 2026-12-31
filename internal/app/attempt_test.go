package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// scriptedBuilder builds whatever build says, and counts.
type scriptedBuilder struct {
	fakeBuilder
	mu     sync.Mutex
	builds int
	user   int64                                     // what the image it builds runs as
	build  func(ctx context.Context) (string, error) // the commit it built
}

func (b *scriptedBuilder) Build(
	ctx context.Context, _ orchestrator.BuildRequest,
) (orchestrator.BuildResult, error) {
	b.mu.Lock()
	b.builds++
	build, user := b.build, b.user
	b.mu.Unlock()
	sha, err := build(ctx)
	return orchestrator.BuildResult{CommitSHA: sha, RunAsUser: user}, err
}

func (b *scriptedBuilder) will(build func(context.Context) (string, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.build = build
}

func (b *scriptedBuilder) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.builds
}

func builds(sha string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return sha, nil }
}

func breaks(context.Context) (string, error) {
	return "", errors.New("the registry did not answer")
}

// logBuffer keeps what the service logs. A deploy writes its last line after it
// is recorded as finished, so one can still be writing while a test reads.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type attemptRig struct {
	t    *testing.T
	s    *Service
	b    *scriptedBuilder
	r    *remoteOrch
	a    App
	p    *pgxpool.Pool
	logs *logBuffer
}

// newAttemptRig is an app that deploys on push, with its first deploy done and
// not counted.
func newAttemptRig(t *testing.T) *attemptRig {
	t.Helper()
	s, r, pool, ownerID := pollService(t)
	b := &scriptedBuilder{build: breaks}
	s.builder = b
	// Before the first deploy, which reads the logger in the background.
	logs := &logBuffer{}
	s.log = slog.New(slog.NewTextHandler(logs, nil))
	rig := &attemptRig{t: t, s: s, b: b, r: r, p: pool, logs: logs}
	rig.a = autoDeployApp(t, s, ownerID, "api", "", "s")
	rig.settle()
	b.mu.Lock()
	b.builds = 0
	b.mu.Unlock()
	return rig
}

// settle waits for the deploys that are running in the background.
func (r *attemptRig) settle() {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if !r.s.deployInFlight(context.Background(), r.a.OwnerID, r.a.ID) {
			return
		}
	}
	r.t.Fatal("a deploy is still running")
}

func (r *attemptRig) push(sha string) WebhookResult {
	r.t.Helper()
	body := pushBody(r.t, sha, "x.go")
	res, err := r.s.HandlePush(context.Background(), body, sign([]byte("s"), body), "")
	if err != nil {
		r.t.Fatalf("push %s: %v", sha, err)
	}
	return res
}

func (r *attemptRig) poll(sha string) {
	r.t.Helper()
	poll(r.t, r.s, r.r, r.a, sha)
}

// age makes everything that has happened to the app look that much older.
func (r *attemptRig) age(d time.Duration) {
	r.t.Helper()
	for _, q := range []string{
		"UPDATE apps SET attempted_at = attempted_at - $2::interval WHERE id = $1",
		"UPDATE deployments SET started_at = started_at - $2::interval, finished_at = finished_at - $2::interval WHERE app_id = $1",
	} {
		if _, err := r.p.Exec(context.Background(), q, r.a.ID, d); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *attemptRig) live() string {
	r.t.Helper()
	a, err := r.s.Get(context.Background(), r.a.OwnerID, r.a.Name)
	if err != nil {
		r.t.Fatal(err)
	}
	return a.LastDeployedSHA
}

func (r *attemptRig) wantBuilds(want int, when string) {
	r.t.Helper()
	if got := r.b.count(); got != want {
		r.t.Fatalf("%s: %d builds, want %d", when, got, want)
	}
}

// The fault: the commit was written down as deployed before the build began, so
// one that failed for a passing reason could not be tried again.
func TestAFailedBuildCanBeTriedAgain(t *testing.T) {
	r := newAttemptRig(t)
	if res := r.push(shaA); !res.Deployed {
		t.Fatalf("the first delivery did not deploy: %s", res.Reason)
	}
	r.settle()
	if got := r.live(); got == shaA {
		t.Error("a commit whose build failed is recorded as live")
	}

	r.b.will(builds(shaA))
	if res := r.push(shaA); !res.Deployed {
		t.Fatalf("redelivered after a failure, and refused: %s", res.Reason)
	}
	r.settle()
	r.wantBuilds(2, "after a redelivery")
	if got := r.live(); got != shaA {
		t.Errorf("live = %q, want %s", got, shaA)
	}

	res := r.push(shaA)
	if res.Deployed || !strings.Contains(res.Reason, "already deployed") {
		t.Errorf("a commit that is live was taken again: %+v", res)
	}
}

func TestADeliveryDuringTheBuildStartsNothing(t *testing.T) {
	r := newAttemptRig(t)
	finish := make(chan struct{})
	r.b.will(func(context.Context) (string, error) { <-finish; return shaA, nil })
	r.push(shaA)
	r.age(2 * time.Minute) // past the minute that covers the gap before the row
	res := r.push(shaA)
	close(finish)
	if res.Deployed || !strings.Contains(res.Reason, "being deployed") {
		t.Errorf("a second build was started: %+v", res)
	}
	r.settle()
	r.wantBuilds(1, "after two deliveries")
}

// GitHub can send both at once. Run against the real database, because what
// decides it is a row lock.
func TestDeliveriesAtTheSameMomentStartOneBuild(t *testing.T) {
	r := newAttemptRig(t)
	r.b.will(builds(shaA))
	body := pushBody(t, shaA, "x.go")
	sig := sign([]byte("s"), body)

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	deployed := make(chan bool, n)
	for range n {
		wg.Go(func() {
			<-start
			res, err := r.s.HandlePush(context.Background(), body, sig, "")
			if err != nil {
				t.Error(err)
			}
			deployed <- res.Deployed
		})
	}
	close(start)
	wg.Wait()
	close(deployed)
	var yes int
	for d := range deployed {
		if d {
			yes++
		}
	}
	if yes != 1 {
		t.Errorf("%d of %d deliveries started a deploy, want 1", yes, n)
	}
	r.settle()
	r.wantBuilds(1, "after deliveries at the same moment")
}

// A build takes the head of the branch, which may be newer than the push said.
func TestTheCommitRecordedIsTheOneThatWasBuilt(t *testing.T) {
	r := newAttemptRig(t)
	r.b.will(builds(shaB))
	r.push(shaA)
	r.settle()
	if got := r.live(); got != shaB {
		t.Errorf("live = %q, want the built commit %s", got, shaB)
	}
	// Both have gone out, so neither is a reason to build.
	for _, sha := range []string{shaA, shaB} {
		if res := r.push(sha); res.Deployed {
			t.Errorf("a redelivery of %s built again", sha)
		}
	}
	r.poll(shaB)
	r.settle()
	r.wantBuilds(1, "after redeliveries and a poll")
}

func TestAPollRetriesAFailureAndThenStops(t *testing.T) {
	r := newAttemptRig(t)
	r.poll(shaA) // takes note
	r.poll(shaB)
	r.settle()
	r.wantBuilds(1, "a new head")

	r.poll(shaB)
	r.settle()
	r.wantBuilds(1, "straight after a failure")
	r.age(6 * time.Minute)
	r.poll(shaB)
	r.settle()
	r.wantBuilds(2, "five minutes after the first failure")
	r.age(6 * time.Minute)
	r.poll(shaB)
	r.settle()
	r.wantBuilds(2, "five minutes after the second failure")
	r.age(31 * time.Minute)
	r.poll(shaB)
	r.settle()
	r.wantBuilds(3, "half an hour after the second failure")
	for range 3 {
		r.age(24 * time.Hour)
		r.poll(shaB)
		r.settle()
	}
	r.wantBuilds(3, "after the third failure")
	if n := strings.Count(r.logs.String(), "polling has stopped"); n != 1 {
		t.Errorf("said it had stopped %d times, want once", n)
	}

	// A person asking is not a poll, and a new commit is a new start.
	if res := r.push(shaB); !res.Deployed {
		t.Errorf("a redelivery was refused after polling stopped: %s", res.Reason)
	}
	r.settle()
	const shaC = "cccccccccccccccccccccccccccccccccccccccc"
	r.poll(shaC)
	r.settle()
	r.age(6 * time.Minute)
	r.poll(shaC)
	r.settle()
	r.wantBuilds(6, "a new commit, and its first retry")
}

// The wait runs from the failure. A build that took ten minutes to fail would
// otherwise be tried again at once.
func TestTheWaitIsCountedFromTheFailure(t *testing.T) {
	r := newAttemptRig(t)
	r.poll(shaA)
	r.poll(shaB)
	r.settle()
	r.age(10 * time.Minute)
	if _, err := r.p.Exec(context.Background(),
		"UPDATE deployments SET finished_at = now() WHERE app_id = $1", r.a.ID); err != nil {
		t.Fatal(err)
	}
	r.poll(shaB)
	r.settle()
	r.wantBuilds(1, "a build that has only just failed")
}

// The process stops mid-build. The reconciler settles the build, and the next
// poll tries the commit again.
func TestAnInterruptedBuildIsRetried(t *testing.T) {
	r := newAttemptRig(t)
	r.poll(shaA)
	ctx := context.Background()
	// What a killed process leaves behind: a claim, and rows that say running.
	if _, err := r.p.Exec(ctx, `UPDATE apps SET polled_sha = $2, attempted_sha = $2,
		attempted_at = now() - interval '1 hour', attempt_count = 1 WHERE id = $1`, r.a.ID, shaB); err != nil {
		t.Fatal(err)
	}
	dep := r.s.beginDeployment(ctx, r.a.OwnerID, r.a, "redeploy")
	row, err := r.s.q.CreateBuild(ctx, dbgen.CreateBuildParams{
		OwnerID: r.a.OwnerID, AppID: r.a.ID, DeploymentID: dep, RepoUrl: r.a.Repo.URL, RepoRef: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.Exec(ctx, "UPDATE builds SET started_at = now() - interval '1 hour', job_name = 'gone' WHERE id = $1", row.ID); err != nil {
		t.Fatal(err)
	}

	r.poll(shaB)
	r.wantBuilds(0, "while the build still claims to run")
	if err := r.s.ReconcileBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	r.age(6 * time.Minute)
	r.b.will(builds(shaB))
	r.poll(shaB)
	r.settle()
	r.wantBuilds(1, "after it was settled as failed")
	if got := r.live(); got != shaB {
		t.Errorf("live = %q, want %s", got, shaB)
	}
}

// The older of two overlapping deploys finishes last, and must not say what is
// live.
func TestAReplacedDeployDoesNotRecordItsCommit(t *testing.T) {
	r := newAttemptRig(t)
	ctx := context.Background()
	old := r.s.beginDeployment(ctx, r.a.OwnerID, r.a, "redeploy")
	row, err := r.s.q.CreateBuild(ctx, dbgen.CreateBuildParams{
		OwnerID: r.a.OwnerID, AppID: r.a.ID, DeploymentID: old, RepoUrl: r.a.Repo.URL, RepoRef: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.q.FinishBuild(ctx, dbgen.FinishBuildParams{
		ID: row.ID, Status: BuildSucceeded, CommitSha: shaA,
	}); err != nil {
		t.Fatal(err)
	}
	r.b.will(builds(shaB))
	r.push(shaB)
	r.settle()
	r.s.recordDeployedCommit(ctx, r.a.OwnerID, r.a, old)
	if got := r.live(); got != shaB {
		t.Errorf("live = %q, want the newer deploy's %s", got, shaB)
	}
}
