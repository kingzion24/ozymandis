package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kingzion24/ozymandis/internal/alert"
	"github.com/kingzion24/ozymandis/internal/backup"
	"github.com/kingzion24/ozymandis/internal/orchestrator"
	"github.com/kingzion24/ozymandis/internal/store/dbgen"
)

// Alerter tells people that something failed. Raise returns at once and has
// nothing to report: a deploy neither waits for a message nor fails over one.
type Alerter interface {
	Raise(alert.Event)
}

func (s *Service) alertDeploy(kind alert.Kind, ownerID string, appID uuid.UUID, app, reason string) {
	if s.opts.Alerter == nil {
		return
	}
	s.opts.Alerter.Raise(alert.Event{
		OwnerID: ownerID, Kind: kind, App: app, Key: "deploy:" + appID.String(), Reason: reason,
	})
}

// alertDeployByID is for the reconciler, which has the app's id and not its name.
func (s *Service) alertDeployByID(ctx context.Context, ownerID string, appID uuid.UUID, reason string) {
	if s.opts.Alerter == nil {
		return
	}
	a, err := s.q.GetAppByID(ctx, dbgen.GetAppByIDParams{OwnerID: ownerID, ID: appID})
	if err != nil {
		s.log.Warn("could not name the app of a failed deploy, so nobody was told",
			slog.String("app_id", appID.String()), slog.String("error", err.Error()))
		return
	}
	s.alertDeploy(alert.DeployFailed, ownerID, appID, a.Name, reason)
}

// backupCheckInterval is how often backups are looked at, and backupCheckTimeout
// how long that may hold up the reconciler, which has builds to settle.
const (
	backupCheckInterval = 15 * time.Minute
	backupCheckTimeout  = time.Minute
)

// CheckBackups raises an alert for each scheduled backup that failed or is late.
//
// The runs are in the cluster, so this has to go and look: a backup that never
// started has nobody to report it. A cluster that does not answer is no evidence
// about a backup, and raises nothing.
func (s *Service) CheckBackups(ctx context.Context) error {
	runner, ok := s.runner()
	if s.opts.Alerter == nil || !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, backupCheckTimeout)
	defer cancel()

	rows, err := s.q.ListBackupPoliciesForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("app: list backup policies: %w", err)
	}
	stored := map[string]bool{} // owners that have somewhere to back up to
	for _, row := range rows {
		p := row.BackupPolicy
		if !p.Enabled {
			continue
		}
		has, known := stored[p.OwnerID]
		if !known {
			_, err := s.q.GetBackupDestination(ctx, p.OwnerID)
			has = err == nil
			stored[p.OwnerID] = has
		}
		if !has {
			// Its schedules went with the destination, on purpose.
			continue
		}
		if err := s.checkBackup(ctx, runner, p, row.AppName); err != nil {
			s.log.Warn("could not check an app's backups",
				slog.String("app", row.AppName), slog.String("error", err.Error()))
		}
	}
	return ctx.Err()
}

func (s *Service) checkBackup(
	ctx context.Context, runner backup.Runner, p dbgen.BackupPolicy, name string,
) error {
	a, err := s.Get(ctx, p.OwnerID, name)
	if err != nil {
		return err
	}
	ba, err := s.backupApp(ctx, a)
	if err != nil {
		return err
	}
	for _, t := range ba.Targets() {
		runs, err := runner.ScheduleRuns(ctx, s.scheduleRef(a, ba, t), 10)
		if err != nil && !errors.Is(err, orchestrator.ErrNotFound) {
			return err
		}
		kind, reason := judgeBackup(runs, p.Schedule, p.UpdatedAt, time.Now())
		if kind == "" {
			continue
		}
		s.opts.Alerter.Raise(alert.Event{
			OwnerID: p.OwnerID, Kind: kind, App: a.Name, Reason: reason,
			Key: "backup:" + a.ID.String() + ":" + t.Name,
		})
	}
	return nil
}

// judgeBackup says how a schedule is doing from its recent runs, or nothing when
// it is too early to tell. since is when the schedule was last changed.
//
// The last finished run decides. After that, lateness: twice the longest gap
// between runs, so that one missed night is not an alert and two are.
func judgeBackup(
	runs []orchestrator.RunInfo, schedule string, since, now time.Time,
) (alert.Kind, string) {
	succeeded := false
	for _, r := range runs { // newest first
		if !r.Finished() {
			continue
		}
		if !*r.Succeeded {
			return alert.BackupFailed, "The backup that started " +
				r.StartedAt.UTC().Format("2 January at 15:04 UTC") +
				" failed. The app's Backups page shows its runs, and backing up from there shows why."
		}
		succeeded = true
		if r.StartedAt.After(since) {
			since = r.StartedAt
		}
		break
	}
	gap, err := backup.LongestGap(schedule)
	if err == nil && now.Sub(since) > 2*gap {
		if succeeded {
			return alert.BackupOverdue, "The last one that succeeded started " +
				since.UTC().Format("2 January at 15:04 UTC") + "."
		}
		return alert.BackupOverdue, "It is scheduled, and none has succeeded yet."
	}
	if succeeded {
		return alert.BackupRecovered, ""
	}
	return "", ""
}
