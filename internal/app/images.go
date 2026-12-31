package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kingzion24/ozymandis/internal/registry"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// ImageRemover is a registry that images can be removed from. A separate
// interface because an install can do without it and still build.
type ImageRemover interface {
	// Settings says which registry it is.
	Settings(ctx context.Context) (registry.Settings, error)
	Digest(ctx context.Context, image string) (string, error)
	DeleteImage(ctx context.Context, image, digest string) error
}

const (
	// imagesKept is how many of each app's versions stay to be rolled back to.
	imagesKept = 10

	// imagesLock is taken by whatever decides that an image is unwanted, and by
	// whatever makes an old one wanted again.
	imagesLock = 0x6f7a796d_696d6700 // "ozymimg"

	// removeTimeout bounds one image, and with it how long a rollback can wait.
	removeTimeout = 30 * time.Second
)

// lockImages holds imagesLock until the transaction ends.
func lockImages(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(imagesLock)); err != nil {
		return fmt.Errorf("app: wait for the images: %w", err)
	}
	return nil
}

// pruneImages removes images that nothing uses and nobody can roll back to. With
// Options.PruneImages off it says which those are and removes nothing.
//
// The candidates are images this install recorded pushing. Never "whatever is in
// the registry that we do not know": an account is shared, and that would remove
// other people's.
func (s *Service) pruneImages(ctx context.Context) error {
	remover, ok := s.images.(ImageRemover)
	if !ok {
		return nil
	}
	set, err := remover.Settings(ctx)
	if err != nil {
		return err
	}
	if !set.Configured() {
		return nil
	}
	pushed, err := s.q.ListPushedImages(ctx)
	if err != nil {
		return fmt.Errorf("app: list images: %w", err)
	}
	kept, err := s.q.ListKeptImages(ctx, imagesKept)
	if err != nil {
		return fmt.Errorf("app: list images in use: %w", err)
	}
	unwanted := slices.DeleteFunc(pushed, func(image string) bool {
		// Another host is a registry this install used to have. Its credential
		// is gone.
		return slices.Contains(kept, image) || !strings.HasPrefix(image, set.Host+"/")
	})
	if len(unwanted) == 0 {
		return nil
	}
	if !s.opts.PruneImages {
		s.log.Info("old images could be removed from the registry; set OZYMANDIS_PRUNE_IMAGES=true to do that",
			slog.Int("images", len(unwanted)), slog.Any("first", unwanted[:min(len(unwanted), 20)]))
		return nil
	}

	var removed int
	var failed []error
	digests := map[string]string{}
	for _, image := range unwanted {
		done, err := s.removeImage(ctx, remover, image, digests)
		if errors.Is(err, registry.ErrDeleteUnsupported) {
			s.log.Warn("this registry does not support deleting images, so old ones stay",
				slog.String("registry", set.Host))
			break
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("app: remove %s: %w", image, err))
			if len(failed) == 3 {
				break // the registry is in trouble, and there is a tomorrow
			}
		}
		if done {
			removed++
		}
	}
	if removed > 0 {
		s.log.Info("removed old images from the registry", slog.Int("images", removed))
	}
	return errors.Join(failed...)
}

// removeImage removes one image, unless something wants it after all.
//
// What is wanted is read again here, with the lock held until the image is gone
// and recorded as gone. A rollback takes the same lock before it makes an image
// its app's own, so it finds the image either still there and now wanted, or
// recorded as removed.
//
// The lock is held across requests to the registry. They have a time limit, and
// the only thing that can wait on it is a rollback.
//
// digests remembers what each kept image is, for one pass: a tag names a
// deployment, and is pushed once.
func (s *Service) removeImage(
	ctx context.Context, remover ImageRemover, image string, digests map[string]string,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // does nothing once committed
	if err := lockImages(ctx, tx); err != nil {
		return false, err
	}
	q := s.q.WithTx(tx)

	kept, err := q.ListKeptImages(ctx, imagesKept)
	if err != nil {
		return false, err
	}
	if slices.Contains(kept, image) {
		return false, nil
	}
	if building, err := q.ImageHasBuildRunning(ctx, image); err != nil || building {
		return false, err
	}

	switch digest, err := remover.Digest(ctx, image); {
	case errors.Is(err, registry.ErrImageGone):
		// Somebody else's doing, or this one's under another of its tags. Either
		// way there is nothing left to roll back to.
	case err != nil:
		return false, err
	default:
		shared, err := sharesDigest(ctx, remover, image, digest, kept, digests)
		if err != nil || shared {
			return false, err
		}
		if err := remover.DeleteImage(ctx, image, digest); err != nil {
			return false, err
		}
	}

	if err := q.MarkImagePruned(ctx, image); err != nil {
		return false, err
	}
	if err := q.DropPendingImageDeletion(ctx, image); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// sharesDigest reports whether an image that is kept is this same one under
// another tag. The registry deletes by digest, so removing the one removes both.
//
// Anything short of a clear answer about any of them is an error: not knowing is
// not a reason to delete.
func sharesDigest(
	ctx context.Context, remover ImageRemover, image, digest string,
	kept []string, digests map[string]string,
) (bool, error) {
	host, repo, _, _ := registry.SplitRef(image)
	for _, k := range kept {
		h, r, _, ok := registry.SplitRef(k)
		if !ok || h != host || r != repo {
			continue
		}
		known, have := digests[k]
		if !have {
			var err error
			known, err = remover.Digest(ctx, k)
			if errors.Is(err, registry.ErrImageGone) {
				known = "" // nothing there to lose
			} else if err != nil {
				return false, err
			}
			digests[k] = known
		}
		if known == digest {
			return true, nil
		}
	}
	return false, nil
}

// deleteAppRow deletes an app's record and remembers the images it leaves behind,
// which nothing else would know of once its builds have gone with it.
func (s *Service) deleteAppRow(ctx context.Context, a App) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // does nothing once committed
	q := s.q.WithTx(tx)
	if err := q.QueueAppImageDeletions(ctx, dbgen.QueueAppImageDeletionsParams{
		OwnerID: a.OwnerID, AppID: a.ID,
	}); err != nil {
		return err
	}
	if err := q.DeleteApp(ctx, dbgen.DeleteAppParams{OwnerID: a.OwnerID, ID: a.ID}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
