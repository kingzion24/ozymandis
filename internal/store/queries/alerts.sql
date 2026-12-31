-- name: CreateAlertDestination :one
INSERT INTO alert_destinations (owner_id, kind, name, target_sealed, events)
VALUES (@owner_id, @kind, @name, @target_sealed, @events)
RETURNING *;

-- name: ListAlertDestinations :many
SELECT * FROM alert_destinations WHERE owner_id = @owner_id ORDER BY created_at, id;

-- name: GetAlertDestination :one
SELECT * FROM alert_destinations WHERE owner_id = @owner_id AND id = @id;

-- name: ListAlertDestinationsForEvent :many
SELECT * FROM alert_destinations
WHERE owner_id = @owner_id AND enabled AND @event::text = ANY (events)
ORDER BY created_at, id;

-- name: DeleteAlertDestination :execrows
DELETE FROM alert_destinations WHERE owner_id = @owner_id AND id = @id;

-- name: SetAlertDestinationError :exec
UPDATE alert_destinations SET last_error = @last_error, updated_at = now()
WHERE owner_id = @owner_id AND id = @id;

-- Records that something is failing, and returns a row when it should be said:
-- it was not failing in this way before, or a day has passed since it was last
-- said. One statement, so that two replicas noticing together say it once.
-- name: RecordAlertFailing :one
INSERT INTO alert_state AS s (owner_id, key, status)
VALUES (@owner_id, @key, @status)
ON CONFLICT (owner_id, key) DO UPDATE
SET status       = EXCLUDED.status,
    since        = CASE WHEN s.status = EXCLUDED.status THEN s.since ELSE now() END,
    last_sent_at = now()
WHERE s.status <> EXCLUDED.status OR s.last_sent_at < now() - interval '1 day'
RETURNING s.*;

-- Records that it works again, and returns a row when that is news.
-- name: RecordAlertRecovered :one
DELETE FROM alert_state WHERE owner_id = @owner_id AND key = @key
RETURNING *;
