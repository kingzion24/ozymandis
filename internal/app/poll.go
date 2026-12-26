package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// PollInterval is how often the poller looks for new commits.
//
// Five minutes: often enough that somebody who cannot receive webhooks is not
// waiting long, and rare enough that a pod per pass is nothing. It is the
// fallback rather than the primary path — an install GitHub can reach uses the
// webhook and never notices this.
const PollInterval = 5 * time.Minute

// RunPoller checks auto-deploy repositories for new commits until ctx is done.
//
// For installs GitHub cannot reach — behind NAT, on a private network, or
// simply not configured with a webhook. A person who cannot receive a delivery
// should still get deploy-on-push, a few minutes later.
//
// # One task per pass, not one per app
//
// Every repository, of every team, is read by a SINGLE Job. A pod per app per
// five minutes would be twelve pods an hour for one app and rather a lot for
// twenty, on a cluster whose whole selling point is that it fits on a small
// machine.
//
// The control plane does not run git itself, deliberately. It has no git binary
// and no business gaining one — and the deploy key a private repository needs
// already has a path into the build namespace. Reusing that path means one way
// to authenticate to a git host rather than two.
func (s *Service) RunPoller(ctx context.Context) {
	if _, ok := s.orch.(orchestrator.RemoteReader); !ok {
		s.log.Info("polling for pushes is off — this orchestrator cannot read " +
			"repositories; webhooks still work")
		return
	}

	ticker := time.NewTicker(PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.pollOnce(ctx); err != nil {
				// Logged, never fatal. A poll that fails is a poll; the next one
				// is five minutes away and the webhook path is unaffected.
				s.log.Warn("poll for pushes failed", slog.String("error", err.Error()))
			}
		}
	}
}

// pollOnce runs one pass.
func (s *Service) pollOnce(ctx context.Context) error {
	reader, ok := s.orch.(orchestrator.RemoteReader)
	if !ok {
		return nil
	}
	rows, err := s.q.ListAutoDeployApps(ctx)
	if err != nil {
		return fmt.Errorf("app: list auto-deploy apps: %w", err)
	}

	// Keyed by id, not name: two teams may each have an app called "api".
	var apps []App
	var reqs []orchestrator.RemoteRequest
	for _, row := range rows {
		a := toApp(row)
		if !a.Repo.Set() {
			continue
		}
		apps = append(apps, a)
		reqs = append(reqs, orchestrator.RemoteRequest{
			Key: a.ID.String(), RepoURL: a.Repo.URL, Ref: a.Repo.Ref(),
			SSHKey: s.deployKeyFor(ctx, a.OwnerID, a),
		})
	}
	if len(reqs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, PollInterval)
	defer cancel()

	heads, err := reader.RemoteHeads(ctx, reqs)
	if err != nil {
		return err
	}
	for _, a := range apps {
		head, ok := heads[a.ID.String()]
		switch {
		case !ok:
			head.Err = "the check ended before reaching it"
			fallthrough
		case head.Err != "":
			s.log.Warn("could not read a repository, so new commits to it are not deployed",
				slog.String("app", a.Name), slog.String("owner", a.OwnerID),
				slog.String("reason", head.Err))
		default:
			s.sawHead(ctx, a, head.SHA)
		}
	}
	return nil
}

// sawHead decides what a poll does about the commit at the head of a branch.
//
// It deploys a head that is NEW, which is not the same as one that differs from
// what is live. This runs on every install, including those whose webhooks work
// and have already declined a commit for touching nothing in the app's
// directory. With nothing seen before, it only takes note: the first pass after
// an upgrade must not rebuild every app.
//
// The exception is a commit that was tried and failed. That one is not new, and
// is tried again, a limited number of times.
//
// One gap is left open. A poll that reads a head in the seconds before its
// webhook arrives deploys a monorepo app for a change that was not to it. The
// cost is one needless build.
func (s *Service) sawHead(ctx context.Context, a App, sha string) {
	if sha != a.SeenSHA {
		claimed, err := s.q.ClaimSeenSHA(ctx, dbgen.ClaimSeenSHAParams{
			OwnerID: a.OwnerID, ID: a.ID, PolledSha: sha, PreviousSha: a.SeenSHA,
		})
		if err != nil {
			s.log.Error("record the polled commit",
				slog.String("app", a.Name), slog.String("error", err.Error()))
			return
		}
		// Nothing claimed means another replica, or a webhook, got there first.
		if claimed == 0 || a.SeenSHA == "" {
			return
		}
	} else if sha != a.AttemptedSHA {
		return
	}
	if sha == a.LastDeployedSHA {
		return
	}
	s.deployFromPoll(ctx, a, sha)
}

// deployFromPoll starts a deploy for a commit the poll found.
//
// The poll has NO path information — ls-remote reports a head, not a diff — so
// a monorepo app deploys on any new commit to its branch. Said in the log
// rather than silently: somebody comparing webhook behaviour with poll
// behaviour would otherwise find them inconsistent with no explanation.
func (s *Service) deployFromPoll(ctx context.Context, a App, sha string) {
	refused, err := s.deployCommit(ctx, a, sha, true)
	if err != nil {
		s.log.Warn("deploy from poll failed",
			slog.String("app", a.Name), slog.String("error", err.Error()))
		return
	}
	if refused != "" {
		s.sayIfStopped(ctx, a, sha)
		return
	}

	msg := "deployed from a poll"
	if a.Repo.Subdir != "" {
		msg += " — a poll sees only the head, not which files changed, " +
			"so this deploys on any new commit to " + a.Repo.Ref()
	}
	s.log.Info(msg,
		slog.String("app", a.Name), slog.String("commit", sha))
}

// sayIfStopped logs that polling has given up on a commit, once.
func (s *Service) sayIfStopped(ctx context.Context, a App, sha string) {
	stopped, err := s.q.StopDeployAttempts(ctx, dbgen.StopDeployAttemptsParams{
		OwnerID: a.OwnerID, ID: a.ID, Sha: sha, MaxAttempts: maxPollAttempts,
	})
	if err != nil {
		s.log.Error("record that retries stopped",
			slog.String("app", a.Name), slog.String("error", err.Error()))
		return
	}
	if stopped > 0 {
		s.log.Warn("a commit failed to deploy every time, so polling has stopped trying it — "+
			"press Redeploy on the app to try again, or push a new commit",
			slog.String("app", a.Name), slog.String("owner", a.OwnerID),
			slog.String("commit", sha), slog.Int("attempts", maxPollAttempts))
	}
}
