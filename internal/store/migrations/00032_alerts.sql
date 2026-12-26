-- +goose Up
-- +goose StatementBegin

-- Where a team is told that something failed.
--
-- target_sealed is sealed even for an email address, because a chat webhook's
-- address is a credential: whoever has it can post to the channel. One rule for
-- the column is easier to keep than two.
CREATE TABLE alert_destinations (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id      text        NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    kind          text        NOT NULL CHECK (kind IN ('email', 'webhook')),
    name          text        NOT NULL CHECK (name <> ''),
    target_sealed bytea       NOT NULL,
    events        text[]      NOT NULL DEFAULT '{}',
    enabled       boolean     NOT NULL DEFAULT true,

    -- The last delivery's problem, empty when it went through.
    last_error    text        NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX alert_destinations_owner_id_idx ON alert_destinations (owner_id);

-- What is failing now, so that it is said once and not every time it is noticed.
-- In the database, because a restart or a second replica would otherwise say it
-- again. key names the thing, such as one app's deploys.
CREATE TABLE alert_state (
    owner_id     text        NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    key          text        NOT NULL,
    status       text        NOT NULL,
    since        timestamptz NOT NULL DEFAULT now(),
    last_sent_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_id, key)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE alert_state;
DROP TABLE alert_destinations;
-- +goose StatementEnd
