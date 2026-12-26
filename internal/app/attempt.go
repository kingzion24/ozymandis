package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// How a poll retries a commit that failed. A passing fault, a registry that was
// restarting, is usually over in five minutes and nearly always in thirty. A
// commit that does not compile never is, and without a limit it would be built
// every five minutes for as long as it is the newest.
const (
	maxPollAttempts     = 3
	firstPollRetryWait  = 5 * time.Minute
	secondPollRetryWait = 30 * time.Minute
)

// deployCommit starts a deploy of a commit that a push or a poll announced.
//
// It returns why not when there is nothing to do. The decision is
// ClaimDeployAttempt's, in one statement; the reason is worked out afterwards
// and is only for people to read.
func (s *Service) deployCommit(
	ctx context.Context, a App, sha string, polling bool,
) (refused string, err error) {
	_, err = s.q.ClaimDeployAttempt(ctx, dbgen.ClaimDeployAttemptParams{
		OwnerID: a.OwnerID, ID: a.ID, Sha: sha,
		Polling: polling, MaxAttempts: maxPollAttempts,
		FirstWaitMinutes: int32(firstPollRetryWait / time.Minute),
		LaterWaitMinutes: int32(secondPollRetryWait / time.Minute),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.whyRefused(ctx, a, sha), nil
	}
	if err != nil {
		return "", fmt.Errorf("app: claim the commit to deploy: %w", err)
	}

	if err := s.Redeploy(ctx, a.OwnerID, a.Name); err != nil {
		if releaseErr := s.q.ReleaseDeployAttempt(ctx, dbgen.ReleaseDeployAttemptParams{
			OwnerID: a.OwnerID, ID: a.ID, Sha: sha,
		}); releaseErr != nil {
			s.log.Warn("could not release a deploy that never started",
				slog.String("app", a.Name), slog.String("error", releaseErr.Error()))
		}
		return "", err
	}
	return "", nil
}

// whyRefused words a refused claim.
func (s *Service) whyRefused(ctx context.Context, a App, sha string) string {
	fresh, err := s.Get(ctx, a.OwnerID, a.Name)
	if err != nil {
		return "this commit has already been dealt with"
	}
	switch {
	case fresh.LastDeployedSHA == sha:
		return "this commit is already deployed"
	case fresh.AttemptedSHA == sha && fresh.AttemptCount == 0:
		return "this commit is already deployed, as part of a newer one"
	case s.deployInFlight(ctx, a.OwnerID, a.ID):
		return "this commit is already being deployed"
	default:
		return "this commit failed to deploy, and is waiting to be tried again"
	}
}

// recordDeployedCommit writes down which commit is now live.
//
// On a context of its own: the apply has happened whatever became of the
// deploy's. Logged and not returned, because the app is running the new version
// and calling that a failed deploy would be false. What is lost is that the next
// delivery of the same commit builds it again.
func (s *Service) recordDeployedCommit(
	ctx context.Context, ownerID string, a App, deployID uuid.UUID,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.q.SetAppDeployedSHA(ctx, dbgen.SetAppDeployedSHAParams{
		OwnerID: ownerID, ID: a.ID, DeploymentID: deployID,
	}); err != nil {
		s.log.Warn("could not record the deployed commit",
			slog.String("app", a.Name), slog.String("error", err.Error()))
	}
}
