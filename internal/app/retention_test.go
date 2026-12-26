package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestOldBuildLogsAreRemoved(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{})
	ownerID := owner(t, s, pool, "owner-retention-logs")
	newApp := func(name string) uuid.UUID {
		t.Helper()
		a, err := s.Create(ctx, ownerID, CreateInput{Name: name, Image: "nginx:alpine", Replicas: 1, Port: 80})
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	// builds makes n finished builds of an app, days apart, the newest first.
	builds := func(app uuid.UUID, n int, newest, status string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			WITH d AS (INSERT INTO deployments (owner_id, app_id, image, status, revision)
			           VALUES ($1, $2, 'x', 'superseded', 'redeploy') RETURNING id)
			INSERT INTO builds (owner_id, app_id, deployment_id, repo_url, repo_ref, status, log, started_at, finished_at)
			SELECT $1, $2, d.id, 'https://example.test/r.git', 'main', $5, 'a long log',
			       now() - $4::interval - n * interval '1 day',
			       CASE WHEN $5 = 'running' THEN NULL ELSE now() - $4::interval - n * interval '1 day' END
			FROM d, generate_series(0, $3 - 1) n`, ownerID, app, n, newest, status); err != nil {
			t.Fatal(err)
		}
	}
	// left is how many of an app's builds still have a log, and how many say
	// theirs was removed.
	left := func(app uuid.UUID) (logs, removed int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE log <> ''),
			count(*) FILTER (WHERE log = '' AND log_pruned_at IS NOT NULL) FROM builds WHERE app_id = $1`,
			app).Scan(&logs, &removed); err != nil {
			t.Fatal(err)
		}
		return logs, removed
	}

	quiet, busy, both, stuck := newApp("quiet"), newApp("busy"), newApp("both"), newApp("stuck")
	builds(quiet, 10, "400 days", "succeeded") // old, and the last ten there are
	builds(busy, 25, "0 days", "failed")       // many, and none of them old
	builds(both, 620, "25 days", "succeeded")  // more than one batch of old ones
	builds(stuck, 12, "90 days", "running")    // nobody's to touch
	if err := s.retain(ctx); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		app           uuid.UUID
		logs, removed int
	}{
		"old, among the last ten": {quiet, 10, 0},
		"recent, and many":        {busy, 25, 0},
		"old, and many":           {both, 10, 610},
		"still running":           {stuck, 12, 0},
	} {
		if logs, removed := left(c.app); logs != c.logs || removed != c.removed {
			t.Errorf("%s: %d logs left and %d removed, want %d and %d", name, logs, removed, c.logs, c.removed)
		}
	}
}

// retentionUser is a member of a team, for a session or a token to belong to.
func retentionUser(t *testing.T, pool *pgxpool.Pool, teamID string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, email, username) VALUES ($1, $2, $2)`, id, id.String()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) }) //nolint:errcheck
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO memberships (owner_id, user_id, role) VALUES ($1, $2, 'member')`, teamID, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestExpiredCredentialsAreRemoved(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{})
	ownerID := owner(t, s, pool, "owner-retention-expired")
	user := retentionUser(t, pool, ownerID)
	for hash, expires := range map[string]string{"gone": "- interval '1 minute'", "live": "+ interval '1 day'"} {
		if _, err := pool.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
			VALUES ($1, $2, now() `+expires+`)`, []byte("retention-"+hash), user); err != nil {
			t.Fatal(err)
		}
	}
	// A token need not expire at all.
	if _, err := pool.Exec(ctx, `INSERT INTO api_tokens (owner_id, user_id, name, token_hash, expires_at) VALUES
		($1, $2, 'gone', 'retention-t1', now() - interval '1 minute'),
		($1, $2, 'live', 'retention-t2', now() + interval '1 day'),
		($1, $2, 'never', 'retention-t3', NULL)`, ownerID, user); err != nil {
		t.Fatal(err)
	}
	if err := s.retain(ctx); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := pool.QueryRow(ctx, `SELECT string_agg(name, ',' ORDER BY name) FROM api_tokens WHERE owner_id = $1`, ownerID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "live,never" {
		t.Errorf("tokens left: %q, want the two that have not expired", left)
	}
	if err := pool.QueryRow(ctx, `SELECT string_agg(convert_from(token_hash, 'UTF8'), ',') FROM sessions WHERE user_id = $1`, user).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "retention-live" {
		t.Errorf("sessions left: %q, want the live one alone", left)
	}
}

// Two replicas: the one that finds the other at work leaves it to it.
func TestOneReplicaDoesTheWork(t *testing.T) {
	ctx := context.Background()
	s, _, pool := testService(t, Options{})
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(retentionLock)); err != nil {
		t.Fatal(err)
	}
	ownerID := owner(t, s, pool, "owner-retention-replica")
	if _, err := pool.Exec(ctx, `INSERT INTO api_tokens (owner_id, user_id, name, token_hash, expires_at)
		VALUES ($1, $2, 'old', 'retention-replica', now() - interval '1 day')`, ownerID, retentionUser(t, pool, ownerID)); err != nil {
		t.Fatal(err)
	}
	tokens := func() (n int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id = $1`, ownerID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := s.retain(ctx); err != nil {
		t.Fatal(err)
	}
	if tokens() != 1 {
		t.Error("the work was done while another replica held the lock")
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", int64(retentionLock)); err != nil {
		t.Fatal(err)
	}
	// Twice, because a lock that is not given back shows on the second pass.
	for range 2 {
		if err := s.retain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if tokens() != 0 {
		t.Error("an expired token was kept")
	}
	var held int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND (classid::bigint << 32 | objid::bigint) = $1`, int64(retentionLock)).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Errorf("the lock is still held, %d times", held)
	}
}
