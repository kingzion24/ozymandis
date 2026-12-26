package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

const (
	retentionInterval = 24 * time.Hour

	// retentionLock names the advisory lock. Any number will do that nothing
	// else on this database uses.
	retentionLock = 0x6f7a796d_72657400 // "ozymret"

	// A build's log is kept while it is among its app's last buildLogsKept, or
	// newer than buildLogAge.
	buildLogsKept = 10
	buildLogAge   = 30 * 24 * time.Hour

	// pruneBatch bounds how many rows one statement holds locked.
	pruneBatch = 500
)

// RunRetention removes what nobody will look at again, once a day, until ctx is
// done.
//
// The first pass is a few minutes after startup and not at it, at a random moment:
// a control plane that has just started has builds to settle, and several replicas
// start together.
func (s *Service) RunRetention(ctx context.Context) {
	wait := 2*time.Minute + rand.N(8*time.Minute)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = retentionInterval
		if err := s.retain(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("remove what is past keeping", slog.String("error", err.Error()))
		}
	}
}

// retain does one pass, unless another replica is doing it.
func (s *Service) retain(ctx context.Context) error {
	// The lock belongs to a connection and goes with it, so a process that dies
	// in the middle does not hold it for ever.
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("app: retention: %w", err)
	}
	defer conn.Release()
	var mine bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(retentionLock)).Scan(&mine); err != nil {
		return fmt.Errorf("app: retention: %w", err)
	}
	if !mine {
		return nil
	}
	defer func() {
		// Its own context: a connection goes back to the pool with its locks.
		done, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(done, "SELECT pg_advisory_unlock($1)", int64(retentionLock)); err != nil {
			s.log.Warn("release the retention lock", slog.String("error", err.Error()))
			_ = conn.Conn().Close(done) // which releases it
		}
	}()

	// Each on its own, so that one that fails does not keep the others from
	// running for as long as it goes on failing.
	return errors.Join(
		s.pruneBuildLogs(ctx),
		s.pruneImages(ctx),
		s.q.DeleteExpiredSessions(ctx),
		s.q.DeleteExpiredAPITokens(ctx),
	)
}

func (s *Service) pruneBuildLogs(ctx context.Context) error {
	var total int64
	for {
		n, err := s.q.PruneBuildLogs(ctx, dbgen.PruneBuildLogsParams{
			Keep: buildLogsKept, EndedBefore: time.Now().Add(-buildLogAge), Batch: pruneBatch,
		})
		if err != nil {
			return fmt.Errorf("app: remove old build logs: %w", err)
		}
		if total += n; n < pruneBatch {
			break
		}
	}
	if total > 0 {
		s.log.Info("removed old build logs", slog.Int64("builds", total))
	}
	return nil
}
