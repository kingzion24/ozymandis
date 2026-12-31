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

// ErrCannotRollBack means there is no earlier version to put back, or that the
// one named is not one.
var ErrCannotRollBack = errors.New("app: cannot roll back")

// errImagePruned is a version too old to still be in the registry.
var errImagePruned = fmt.Errorf("%w: that version's image has been removed from the registry "+
	"for its age. To have it back, deploy its commit again", ErrCannotRollBack)

// applyDeployment applies an app and records that its image went live under this
// deployment, which is what makes it something to roll back to.
func (s *Service) applyDeployment(ctx context.Context, a App, deployID uuid.UUID) error {
	if err := s.apply(ctx, s.q, a); err != nil {
		return err
	}
	// apply leaves an app with no image yet alone, so nothing went live.
	if deployID == uuid.Nil || a.Image == PendingImage {
		return nil
	}

	// A context of its own, and logged, not returned: the cluster has the new
	// version whatever happens to this row.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.q.MarkDeploymentApplied(writeCtx, dbgen.MarkDeploymentAppliedParams{
		OwnerID: a.OwnerID, ID: deployID, RunAsUser: a.RunAsUser,
	}); err != nil {
		s.log.Warn("could not record that a deployment went live, so it cannot be rolled back to",
			slog.String("app", a.Name), slog.String("error", err.Error()))
	}
	return nil
}

// Rollback puts an image that was live before back, as a new deployment. It
// builds nothing, so it takes as long as a pod takes to start.
//
// With no target it goes back to the last deployment that ran a different image,
// which means that doing it twice returns to where it started.
//
// Only the image goes back. Variables, storage and databases stay as they are,
// and the release command is not run: it usually migrates a database forward, and
// the older image has the older migrations.
//
// last_deployed_sha is left alone too. Polling compares it with the head of the
// branch, and changing it would have the next poll deploy the bad commit again.
func (s *Service) Rollback(
	ctx context.Context, ownerID, name string, target uuid.UUID,
) (Deployment, error) {
	a, err := s.Get(ctx, ownerID, name)
	if err != nil {
		return Deployment{}, err
	}
	to, err := s.rollbackTarget(ctx, a, target)
	if err != nil {
		return Deployment{}, err
	}

	id := s.beginDeployment(ctx, ownerID, a, "rollback:"+to.ID.String()[:8])
	if id == uuid.Nil {
		// Elsewhere a deploy goes ahead without its row. Not here: the row is
		// also what stops a build that is still running from going live next.
		return Deployment{}, errors.New("app: could not open a deployment to roll back with")
	}
	// Stops that build as well, which would otherwise hold the only slot for an
	// image nobody can use.
	s.claimBuild(a.ID, func() {})()

	a, err = s.adoptImage(ctx, a, to, id)
	if err == nil {
		s.recordRelease(ctx, ownerID, id, ReleaseSkipped,
			"A rollback does not run the release command. It is meant for the newer version, "+
				"and the database stays as that version left it.")
		err = s.applyDeployment(ctx, a, id)
	}
	if errors.Is(err, ErrSuperseded) {
		return Deployment{}, err
	}
	s.finishDeployment(ctx, ownerID, id, a, err)
	if err != nil {
		return Deployment{}, err
	}
	s.log.Info("rolled back",
		slog.String("owner", ownerID), slog.String("app", name), slog.String("image", a.Image))

	deps, err := s.Deployments(ctx, ownerID, a.ID, 20)
	if err != nil {
		return Deployment{}, err
	}
	for _, d := range deps {
		if d.ID == id {
			return d, nil
		}
	}
	return Deployment{ID: id, AppID: a.ID, Image: a.Image, Status: DeployActive, StartedAt: time.Now()}, nil
}

// rollbackTarget finds the deployment to go back to and refuses one that was
// never live. Its status does not say: a deployment replaced while it was still
// building is superseded like any other, and its row names the image before it.
func (s *Service) rollbackTarget(
	ctx context.Context, a App, target uuid.UUID,
) (dbgen.Deployment, error) {
	if target == uuid.Nil {
		to, err := s.q.PreviousDeployment(ctx, dbgen.PreviousDeploymentParams{
			OwnerID: a.OwnerID, AppID: a.ID, CurrentImage: a.Image,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return to, fmt.Errorf("%w: no other version of %s has been live", ErrCannotRollBack, a.Name)
		}
		if err != nil {
			return to, fmt.Errorf("app: find the previous version: %w", err)
		}
		return to, nil
	}

	to, err := s.q.GetDeployment(ctx, dbgen.GetDeploymentParams{OwnerID: a.OwnerID, ID: target})
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && to.AppID != a.ID:
		return to, ErrNotFound
	case err != nil:
		return to, fmt.Errorf("app: read deployment: %w", err)
	case !to.AppliedAt.Valid || to.Image == PendingImage:
		return to, fmt.Errorf("%w: that deployment never went live", ErrCannotRollBack)
	case to.ImagePrunedAt.Valid:
		return to, errImagePruned
	case to.Image == a.Image:
		return to, fmt.Errorf("%w: that version is the current one", ErrCannotRollBack)
	}
	return to, nil
}

// adoptImage makes an earlier deployment's image the app's own, so that the next
// change to a setting applies it and not the version that was rolled back.
func (s *Service) adoptImage(
	ctx context.Context, a App, to dbgen.Deployment, id uuid.UUID,
) (App, error) {
	if err := s.claimImage(ctx, a, to, id); err != nil {
		return a, err
	}
	if err := s.q.SetAppRunAsUser(ctx, dbgen.SetAppRunAsUserParams{
		OwnerID: a.OwnerID, ID: a.ID, RunAsUser: to.RunAsUser, DeploymentID: id,
	}); err != nil {
		return a, fmt.Errorf("app: record the image's user: %w", err)
	}
	a.Image, a.RunAsUser = to.Image, to.RunAsUser

	if _, err := s.q.SetDeploymentImage(ctx, dbgen.SetDeploymentImageParams{
		OwnerID: a.OwnerID, ID: id, Image: to.Image,
	}); err != nil {
		return a, fmt.Errorf("app: record the image to go back to: %w", err)
	}
	if err := s.q.HoldDeployAttempts(ctx, dbgen.HoldDeployAttemptsParams{
		OwnerID: a.OwnerID, ID: a.ID, MaxAttempts: maxPollAttempts,
	}); err != nil {
		return a, fmt.Errorf("app: hold automatic retries: %w", err)
	}
	return a, nil
}

// claimImage makes the image the app's, which is what keeps it from being removed.
// It looks again whether it has been: that may have happened since the target was
// chosen, and cannot happen while this holds the lock.
func (s *Service) claimImage(ctx context.Context, a App, to dbgen.Deployment, id uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("app: record the image to go back to: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // does nothing once committed
	if err := lockImages(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	now, err := q.GetDeployment(ctx, dbgen.GetDeploymentParams{OwnerID: a.OwnerID, ID: to.ID})
	if err != nil {
		return fmt.Errorf("app: read deployment: %w", err)
	}
	if now.ImagePrunedAt.Valid {
		return errImagePruned
	}
	switch _, err := q.SetBuiltImage(ctx, dbgen.SetBuiltImageParams{
		OwnerID: a.OwnerID, ID: a.ID, Image: to.Image, DeploymentID: id,
	}); {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrSuperseded
	case err != nil:
		return fmt.Errorf("app: record the image to go back to: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("app: record the image to go back to: %w", err)
	}
	return nil
}
