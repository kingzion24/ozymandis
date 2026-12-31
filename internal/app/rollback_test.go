package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// rollbackOrch records what is applied and which release commands run, and
// answers polls.
type rollbackOrch struct {
	*releaseOrchestrator
	remote *remoteOrch
}

func (r rollbackOrch) RemoteHeads(
	ctx context.Context, reqs []orchestrator.RemoteRequest,
) (map[string]orchestrator.RemoteHead, error) {
	return r.remote.RemoteHeads(ctx, reqs)
}

func (r rollbackOrch) last() orchestrator.AppSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.applied) == 0 {
		return orchestrator.AppSpec{}
	}
	return r.applied[len(r.applied)-1]
}

type rollbackRig struct {
	*attemptRig
	orch rollbackOrch
}

func newRollbackRig(t *testing.T) *rollbackRig {
	r := newAttemptRig(t)
	o := rollbackOrch{releaseOrchestrator: newReleaseOrch(), remote: r.r}
	r.s.orch = o
	return &rollbackRig{r, o}
}

// ship pushes a commit and returns the image it put live.
func (r *rollbackRig) ship(sha string, user int64) string {
	r.t.Helper()
	r.b.will(builds(sha))
	r.b.mu.Lock()
	r.b.user = user
	r.b.mu.Unlock()
	if res := r.push(sha); !res.Deployed {
		r.t.Fatalf("push %s: %s", sha, res.Reason)
	}
	r.settle()
	return r.orch.last().Image
}

func (r *rollbackRig) rollback(target uuid.UUID) (Deployment, error) {
	return r.s.Rollback(context.Background(), r.a.OwnerID, r.a.Name, target)
}

func (r *rollbackRig) history() []Deployment {
	r.t.Helper()
	deps, err := r.s.Deployments(context.Background(), r.a.OwnerID, r.a.ID, 50)
	if err != nil {
		r.t.Fatal(err)
	}
	return deps
}

func TestRollbackPutsThePreviousVersionBack(t *testing.T) {
	r := newRollbackRig(t)
	a, b := r.ship(shaA, 1001), r.ship(shaB, 1002)
	if a == b {
		t.Fatal("two builds gave one image")
	}
	if err := r.s.SetReleaseCommand(context.Background(), r.a.OwnerID, r.a.Name, "./migrate"); err != nil {
		t.Fatal(err)
	}

	d, err := r.rollback(uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.orch.last(); got.Image != a || got.RunAsUser != 1001 {
		t.Errorf("applied %s as user %d, want %s as 1001", got.Image, got.RunAsUser, a)
	}
	if d.Image != a || d.Status != DeployActive || !strings.HasPrefix(d.Revision, "rollback:") {
		t.Errorf("deployment = %+v", d)
	}
	r.wantBuilds(2, "after a rollback")
	if r.orch.tasks != nil {
		t.Error("the release command ran, with the older image's migrations")
	}
	if d.ReleaseStatus != ReleaseSkipped || d.ReleaseLog == "" {
		t.Errorf("release = %q %q, want skipped with the reason", d.ReleaseStatus, d.ReleaseLog)
	}

	// The next change to a setting has to keep the older image.
	if _, err := r.s.Scale(context.Background(), r.a.OwnerID, r.a.Name, 2); err != nil {
		t.Fatal(err)
	}
	if got := r.orch.last(); got.Image != a || got.RunAsUser != 1001 {
		t.Errorf("scaling applied %s as %d, want the version rolled back to", got.Image, got.RunAsUser)
	}

	// A second rollback undoes the first.
	if _, err := r.rollback(uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if got := r.orch.last(); got.Image != b || got.RunAsUser != 1002 {
		t.Errorf("applied %s as %d, want %s as 1002", got.Image, got.RunAsUser, b)
	}
}

// The one that matters most. A deployment replaced while it was building is
// superseded, as one that served for a month is, and its row names an image that
// it never ran.
func TestADeploymentReplacedDuringItsBuildIsRefused(t *testing.T) {
	r := newRollbackRig(t)
	a := r.ship(shaA, 0)
	building := make(chan struct{})
	r.b.will(func(ctx context.Context) (string, error) {
		close(building)
		<-ctx.Done()
		return "", ctx.Err()
	})
	r.push(shaB)
	<-building
	const shaC = "cccccccccccccccccccccccccccccccccccccccc"
	c := r.ship(shaC, 0)

	var replaced, applied int
	for _, d := range r.history() {
		if d.Status != DeploySuperseded {
			continue
		}
		_, err := r.rollback(d.ID)
		if d.CanRollback != (err == nil) {
			t.Errorf("%s: offered = %t, and the answer is %v", d.Image, d.CanRollback, err)
		}
		if err == nil {
			applied++
			if d.Image != a {
				t.Errorf("rolled back to %s, which was never live", d.Image)
			}
			if _, err := r.rollback(uuid.Nil); err != nil || r.orch.last().Image != c {
				t.Fatalf("could not return to the newest: %v", err)
			}
			continue
		}
		if !errors.Is(err, ErrCannotRollBack) {
			t.Errorf("err = %v, want ErrCannotRollBack", err)
		}
		if d.Image == a {
			replaced++
		}
	}
	if replaced != 1 || applied != 1 {
		t.Errorf("refused %d and accepted %d of the deployments naming the first image, want 1 and 1",
			replaced, applied)
	}
}

func TestRollbackRefusals(t *testing.T) {
	r := newRollbackRig(t)
	if _, err := r.rollback(uuid.Nil); !errors.Is(err, ErrCannotRollBack) {
		t.Errorf("nothing was ever live: err = %v", err)
	}
	r.ship(shaA, 0)
	if _, err := r.rollback(uuid.Nil); !errors.Is(err, ErrCannotRollBack) {
		t.Errorf("only one version was ever live: err = %v", err)
	}
	if _, err := r.rollback(r.history()[0].ID); !errors.Is(err, ErrCannotRollBack) {
		t.Errorf("the current version: err = %v", err)
	}
	r.ship(shaB, 0)
	target := r.history()[1].ID

	ctx := context.Background()
	other := owner(t, r.s, r.p, "rollback-other-team")
	for _, ownerID := range []string{r.a.OwnerID, other} {
		if _, err := r.s.Create(ctx, ownerID, CreateInput{
			Name: "second", Source: SourceImage, Image: "nginx:1", Replicas: 1, Port: 80,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.Rollback(ctx, ownerID, "second", target); !errors.Is(err, ErrNotFound) {
			t.Errorf("another app's deployment, as %s: err = %v, want not found", ownerID, err)
		}
	}
}

// Rolled back while the next version builds. What that build makes must not go
// live, whether it stops or, being in another replica, is never told to.
func TestARollbackOvertakesARunningBuild(t *testing.T) {
	for name, elsewhere := range map[string]bool{"in this process": false, "in another": true} {
		t.Run(name, func(t *testing.T) {
			r := newRollbackRig(t)
			a := r.ship(shaA, 1001)
			r.ship(shaB, 1002)
			const shaC = "cccccccccccccccccccccccccccccccccccccccc"
			building, finish := make(chan struct{}), make(chan struct{})
			r.b.will(func(ctx context.Context) (string, error) {
				close(building)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-finish:
					return shaC, nil
				}
			})
			r.b.mu.Lock()
			r.b.user = 1003
			r.b.mu.Unlock()
			r.push(shaC)
			<-building
			if elsewhere {
				r.s.buildMu.Lock()
				delete(r.s.building, r.a.ID)
				r.s.buildMu.Unlock()
			}

			if _, err := r.rollback(uuid.Nil); err != nil {
				t.Fatal(err)
			}
			close(finish)
			// The build has let go of the slot once it has written all it will.
			r.s.buildSlot <- struct{}{}
			<-r.s.buildSlot
			// Anything late would show in the next apply, which reads the app.
			if _, err := r.s.Scale(context.Background(), r.a.OwnerID, r.a.Name, 2); err != nil {
				t.Fatal(err)
			}
			if got := r.orch.last(); got.Image != a || got.RunAsUser != 1001 {
				t.Errorf("running %s as %d, want %s as 1001", got.Image, got.RunAsUser, a)
			}

			// The commit that was overtaken is the head of the branch. Trying it
			// again would undo the rollback five minutes later.
			r.age(24 * time.Hour)
			r.b.will(breaks)
			before := r.b.count()
			r.poll(shaC)
			r.poll(shaC)
			r.settle()
			r.wantBuilds(before, "polling after the rollback")
		})
	}
}

func TestAPollAfterARollbackStartsNothing(t *testing.T) {
	r := newRollbackRig(t)
	a := r.ship(shaA, 0)
	r.poll(shaA)
	r.ship(shaB, 0)
	if _, err := r.rollback(uuid.Nil); err != nil {
		t.Fatal(err)
	}
	before := r.b.count()
	for range 3 {
		r.age(time.Hour)
		r.poll(shaB)
		r.settle()
	}
	r.wantBuilds(before, "polling the commit that was rolled back")
	if got := r.orch.last().Image; got != a {
		t.Errorf("running %s, want %s", got, a)
	}
	// The next push is a new version, and deploys.
	r.b.will(builds("cccccccccccccccccccccccccccccccccccccccc"))
	r.poll("cccccccccccccccccccccccccccccccccccccccc")
	r.settle()
	r.wantBuilds(before+1, "the next push")
}

// Applied and then found not to start is not a version to go back to.
func TestAVersionThatNeverCameUpIsNotOffered(t *testing.T) {
	r := newRollbackRig(t)
	a := r.ship(shaA, 0)
	r.ship(shaB, 0)
	if _, err := r.p.Exec(context.Background(),
		"UPDATE deployments SET status = 'failed' WHERE id = $1", r.history()[0].ID); err != nil {
		t.Fatal(err)
	}
	r.ship("cccccccccccccccccccccccccccccccccccccccc", 0)
	d, err := r.rollback(uuid.Nil)
	if err != nil || d.Image != a {
		t.Errorf("went back to %s (%v), want the last version that ran, %s", d.Image, err, a)
	}
}
