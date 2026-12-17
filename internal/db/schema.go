package db

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	previousSchemaVersion = 26
	currentSchemaVersion  = 27
)

const incidentsDDL = `CREATE TABLE incidents (
	id                         TEXT PRIMARY KEY,
	created_at                 DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at                 DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	status                     TEXT NOT NULL DEFAULT 'open',
	source                     TEXT NOT NULL,
	reported_by                TEXT NOT NULL,
	what                       TEXT NOT NULL,
	title                      TEXT NOT NULL,
	jellyfin_item_id           TEXT,
	details                    TEXT,
	finding                    TEXT,
	recommended_actions        TEXT,
	action_count               INTEGER NOT NULL DEFAULT 0,
	autonomous_locked          INTEGER NOT NULL DEFAULT 0,
	pending_outcome       TEXT,
	escalation_plan       TEXT,
	escalation_plan_at    DATETIME,
	last_reporter_note_at DATETIME,
	version                    INTEGER NOT NULL DEFAULT 0,
	generation                 INTEGER NOT NULL DEFAULT 0,
	parked                     INTEGER NOT NULL DEFAULT 0,
	reason                     TEXT,
	verify_next_check          DATETIME,
	verify_checks_left         INTEGER,
	verify_spec                TEXT,
	stuck_read_reran           INTEGER NOT NULL DEFAULT 0
		CONSTRAINT incident_stuck_read_reran CHECK (stuck_read_reran IN (0, 1)),
	last_seerr_note_at         DATETIME,
	CONSTRAINT incident_status CHECK (status IN ('open', 'reopened', 'investigating', 'verifying',
		'awaiting_download', 'manual_test_needed', 'executing_plan', 'agent_fixed', 'blocked', 'resolved')),
	CONSTRAINT incident_flags CHECK (autonomous_locked IN (0, 1) AND parked IN (0, 1)),
	CONSTRAINT incident_blocked_locked CHECK (status <> 'blocked' OR autonomous_locked = 1),
	CONSTRAINT incident_pending_outcome_owner CHECK (pending_outcome IS NULL
		OR status = 'awaiting_download' OR (status = 'manual_test_needed' AND reason = 'no_release')),
	CONSTRAINT incident_download_has_outcome CHECK (status <> 'awaiting_download' OR pending_outcome IS NOT NULL),
	CONSTRAINT incident_plan_owner CHECK (escalation_plan IS NULL
		OR status IN ('manual_test_needed', 'executing_plan')),
	CONSTRAINT incident_plan_claimed CHECK (status <> 'executing_plan' OR escalation_plan IS NOT NULL),
	CONSTRAINT incident_reason_owner CHECK (reason IS NULL OR status = 'manual_test_needed'),
	CONSTRAINT incident_parked_owner CHECK (parked = 0 OR status IN ('open', 'reopened')),
	CONSTRAINT incident_counters CHECK (version >= 0 AND generation >= 0 AND action_count >= 0),
	CONSTRAINT incident_verify_schedule CHECK (status NOT IN ('verifying', 'awaiting_download')
		OR verify_next_check IS NOT NULL),
	CONSTRAINT incident_verify_spec CHECK (verify_spec IS NULL
		OR (status = 'verifying' AND json_valid(verify_spec)))
);`

const schemaV27 = `
CREATE TABLE schema_version (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

` + incidentsDDL + `
CREATE INDEX idx_incidents_status ON incidents(status);
CREATE INDEX idx_incidents_title ON incidents(title);
CREATE INDEX idx_incidents_jellyfin_item_id
	ON incidents(LOWER(jellyfin_item_id))
	WHERE jellyfin_item_id IS NOT NULL AND jellyfin_item_id != '';

CREATE TABLE incident_reporters (
	incident_id     TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	reporter        TEXT NOT NULL,
	source          TEXT NOT NULL,
	discord_user_id TEXT,
	reported_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (incident_id, reporter)
);
CREATE UNIQUE INDEX idx_reporters_discord
ON incident_reporters(incident_id, discord_user_id)
WHERE discord_user_id IS NOT NULL AND discord_user_id != '';

CREATE TABLE actions_log (
	id           TEXT PRIMARY KEY,
	incident_id  TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	action       TEXT NOT NULL,
	params       TEXT,
	triggered_by TEXT NOT NULL,
	status       TEXT NOT NULL DEFAULT 'pending',
	applied_at   DATETIME,
	result       TEXT,
	error        TEXT
);
CREATE INDEX idx_actions_incident ON actions_log(incident_id);

CREATE TABLE settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
INSERT INTO settings (key, value) VALUES ('autonomous_paused', 'false');

CREATE TABLE incident_events (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	at          DATETIME NOT NULL,
	kind        TEXT NOT NULL,
	payload     TEXT NOT NULL,
	source      TEXT NOT NULL DEFAULT 'live'
);
CREATE INDEX idx_events_incident_seq ON incident_events(incident_id, seq);
CREATE INDEX idx_events_kind_at ON incident_events(kind, at);

CREATE TABLE incident_seerr_issues (
	incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
	issue_id    TEXT NOT NULL,
	added_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (incident_id, issue_id)
);

CREATE TABLE sweep_runs (
	id          INTEGER PRIMARY KEY,
	trigger     TEXT NOT NULL,
	dry         INTEGER NOT NULL,
	started_at  DATETIME NOT NULL,
	finished_at DATETIME,
	status      TEXT NOT NULL,
	reason      TEXT,
	counts      TEXT
);

CREATE TABLE sweep_items (
	id             INTEGER PRIMARY KEY,
	run_id         INTEGER NOT NULL REFERENCES sweep_runs(id) ON DELETE CASCADE,
	target         TEXT NOT NULL,
	series_id      INTEGER NOT NULL,
	series_title   TEXT NOT NULL,
	season         INTEGER,
	episodes       TEXT,
	release_title  TEXT,
	indexer        TEXT,
	download_id    TEXT,
	result         TEXT NOT NULL,
	lookup_results INTEGER,
	lookup_ms      INTEGER,
	at             DATETIME NOT NULL
);
CREATE INDEX sweep_items_run ON sweep_items(run_id);
CREATE INDEX sweep_items_target ON sweep_items(target, at);

CREATE TABLE sweep_refused (
	id            INTEGER PRIMARY KEY,
	title_key     TEXT NOT NULL,
	release_title TEXT NOT NULL,
	indexer       TEXT NOT NULL,
	refused_at    DATETIME NOT NULL,
	reason        TEXT NOT NULL,
	code          TEXT CHECK (code IS NULL OR code IN ('torrent_blocked', 'provider_error', 'other'))
);
CREATE INDEX sweep_refused_key ON sweep_refused(title_key, refused_at);

CREATE TABLE stuck_downloads (
	app               TEXT NOT NULL,
	download_id       TEXT NOT NULL,
	state             TEXT NOT NULL,
	first_seen        DATETIME NOT NULL,
	notified_at       DATETIME,
	misses            INTEGER NOT NULL DEFAULT 0,
	targets_fp        TEXT NOT NULL DEFAULT '',
	offered           TEXT NOT NULL DEFAULT '',
	acted_action      TEXT,
	acted_at          DATETIME,
	acted_result      TEXT,
	acted_op_id       INTEGER CHECK (acted_op_id IS NULL OR acted_op_id > 0),
	import_command_id INTEGER,
	import_started_at DATETIME,
	import_files      INTEGER,
	import_total      INTEGER,
	PRIMARY KEY (app, download_id),
	CONSTRAINT stuck_app CHECK (app IN ('sonarr', 'radarr')),
	CONSTRAINT stuck_state CHECK (state IN
		('waiting', 'due', 'held', 'notified', 'import_inflight', 'acted', 'cleared')),
	CONSTRAINT stuck_misses CHECK (misses IN (0, 1)
		AND (misses = 0 OR state NOT IN ('import_inflight', 'acted'))),
	CONSTRAINT stuck_offered CHECK (offered IN ('', 'remove', 'regrab remove', 'import regrab remove')
		AND (state <> 'waiting' OR offered = 'remove')
		AND (state NOT IN ('import_inflight', 'acted') OR offered = '')),
	CONSTRAINT stuck_notified CHECK ((state <> 'notified' OR notified_at IS NOT NULL)
		AND (state <> 'due' OR notified_at IS NULL)),
	CONSTRAINT stuck_import CHECK ((state = 'import_inflight') = (import_command_id IS NOT NULL)
		AND (import_command_id IS NULL) = (import_started_at IS NULL)
		AND (import_command_id IS NULL OR import_command_id > 0)),
	CONSTRAINT stuck_import_files CHECK ((import_files IS NULL) = (import_total IS NULL)
		AND (import_files IS NULL OR (import_files > 0 AND import_files <= import_total))
		AND (import_files IS NOT NULL) = (state = 'import_inflight' OR acted_action IS 'import')),
	CONSTRAINT stuck_acted_whole CHECK ((acted_action IS NULL) = (acted_at IS NULL)
		AND (acted_at IS NULL) = (acted_result IS NULL)),
	CONSTRAINT stuck_acted_values CHECK (acted_action IS NULL OR (acted_action IN ('import', 'regrab', 'remove')
		AND acted_result IN ('ok', 'unfinished', 'import_failed', 'import_timeout', 'import_unconfirmed',
			'partial'))),
	CONSTRAINT stuck_acted_owner CHECK (CASE state
		WHEN 'acted' THEN acted_result IS NOT NULL AND acted_result IN ('ok', 'unfinished')
		WHEN 'notified' THEN acted_result IS NULL OR (acted_action = 'import'
			AND acted_result IN ('import_failed', 'import_timeout', 'import_unconfirmed', 'partial'))
		ELSE acted_action IS NULL END),
	CONSTRAINT stuck_unfinished_regrab CHECK (acted_result IS NOT 'unfinished' OR acted_action IS 'regrab'),
	CONSTRAINT stuck_unfinished_op CHECK (acted_result IS NOT 'unfinished' OR acted_op_id IS NOT NULL),
	CONSTRAINT stuck_op_regrab CHECK (acted_op_id IS NULL OR acted_action IS 'regrab')
);

CREATE TABLE discord_cards (
	id          INTEGER PRIMARY KEY,
	subject     TEXT NOT NULL,
	channel_id  TEXT NOT NULL,
	message_id  TEXT NOT NULL,
	card        TEXT NOT NULL,
	hash        TEXT NOT NULL DEFAULT '',
	sent_at     DATETIME NOT NULL,
	state       TEXT NOT NULL DEFAULT 'tracked' CHECK (state IN ('tracked', 'gone')),
	last_update TEXT CHECK (last_update IS NULL OR json_valid(last_update))
);
CREATE INDEX discord_cards_subject ON discord_cards(subject);
CREATE INDEX discord_cards_message ON discord_cards(message_id);

CREATE TABLE sweep_targets (
	target        TEXT PRIMARY KEY,
	series_id     INTEGER NOT NULL,
	series_title  TEXT NOT NULL DEFAULT '',
	season        INTEGER NOT NULL,
	streak        INTEGER NOT NULL DEFAULT 0,
	missing       INTEGER NOT NULL,
	attempts      INTEGER NOT NULL DEFAULT 0,
	last_attempt  DATETIME NOT NULL,
	next_eligible DATETIME NOT NULL
);

CREATE TABLE babysit_explanations (
	series_id   INTEGER PRIMARY KEY,
	fingerprint TEXT NOT NULL,
	text        TEXT NOT NULL,
	model       TEXT NOT NULL,
	created_at  DATETIME NOT NULL
);

CREATE TABLE operations (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	subject_kind TEXT     NOT NULL CHECK (subject_kind IN ('incident', 'download')),
	subject_id   TEXT     NOT NULL CHECK (length(subject_id) BETWEEN 1 AND 200),
	kind         TEXT     NOT NULL CHECK (kind IN ('replace', 'regrab')),
	title        TEXT     NOT NULL DEFAULT '',
	source       TEXT     NOT NULL CHECK (json_valid(source)),
	steps        TEXT     NOT NULL CHECK (json_valid(steps) AND json_type(steps) = 'array'
	                                      AND json_array_length(steps) BETWEEN 1 AND 2000),
	results      TEXT     NOT NULL CHECK (json_valid(results) AND json_type(results) = 'array'),
	step_index   INTEGER  NOT NULL CHECK (step_index >= 0),
	status       TEXT     NOT NULL CHECK (status IN ('running', 'done', 'failed_at_step')),
	cause        TEXT     NOT NULL DEFAULT '' CHECK (cause IN ('', 'error', 'restart', 'store')),
	version      INTEGER  NOT NULL DEFAULT 0 CHECK (version >= 0),
	created_at   DATETIME NOT NULL,
	updated_at   DATETIME NOT NULL,
	CONSTRAINT operations_results_len CHECK (json_array_length(results) = json_array_length(steps)),
	CONSTRAINT operations_index_range CHECK (step_index < json_array_length(steps)),
	CONSTRAINT operations_cause_iff_failed CHECK ((status = 'failed_at_step') = (cause <> '')),
	CONSTRAINT operations_done_at_last CHECK (status <> 'done' OR step_index = json_array_length(steps) - 1),
	CONSTRAINT operations_regrab_download CHECK ((kind = 'regrab') = (subject_kind = 'download'))
);
CREATE INDEX operations_subject ON operations (subject_kind, subject_id, id);
CREATE UNIQUE INDEX operations_one_running
	ON operations (subject_kind, subject_id) WHERE status = 'running';

CREATE TABLE notify_outbox (
	id          INTEGER PRIMARY KEY,
	key         TEXT NOT NULL UNIQUE,
	incident_id TEXT,
	target      TEXT NOT NULL,
	kind        TEXT NOT NULL,
	body        TEXT NOT NULL,
	created_at  DATETIME NOT NULL,
	next_at     DATETIME NOT NULL,
	attempts    INTEGER NOT NULL DEFAULT 0,
	sent_at     DATETIME,
	gave_up_at  DATETIME,
	last_error  TEXT
);
CREATE INDEX notify_outbox_due ON notify_outbox(next_at) WHERE sent_at IS NULL AND gave_up_at IS NULL;
`

func initOrVerifySchema(ctx context.Context, write *sql.DB) error {
	hasTables, hasVersion, err := inspectSchemaTables(ctx, write)
	if err != nil {
		return err
	}
	if !hasTables {
		return initFreshSchema(ctx, write)
	}
	if !hasVersion {
		return fmt.Errorf(
			"unsupported database schema: missing schema_version table; only schema version %d is supported",
			currentSchemaVersion,
		)
	}
	var maxVer sql.NullInt64
	if err = write.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&maxVer); err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	if !maxVer.Valid {
		return fmt.Errorf(
			"unsupported database schema: empty schema_version table; only schema version %d is supported",
			currentSchemaVersion,
		)
	}
	if maxVer.Int64 == previousSchemaVersion {
		return migrateV26ToV27(ctx, write)
	}
	if maxVer.Int64 != currentSchemaVersion {
		return fmt.Errorf(
			"unsupported schema version %d: only schema version %d (or migration from %d) is supported",
			maxVer.Int64, currentSchemaVersion, previousSchemaVersion,
		)
	}
	return nil
}

const migrateV26ToV27SQL = `
CREATE INDEX IF NOT EXISTS idx_incidents_jellyfin_item_id
	ON incidents(LOWER(jellyfin_item_id))
	WHERE jellyfin_item_id IS NOT NULL AND jellyfin_item_id != '';
DROP TABLE IF EXISTS stuck_queue_downloads;
CREATE TABLE operations_v27 (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	subject_kind TEXT     NOT NULL CHECK (subject_kind IN ('incident', 'download')),
	subject_id   TEXT     NOT NULL CHECK (length(subject_id) BETWEEN 1 AND 200),
	kind         TEXT     NOT NULL CHECK (kind IN ('replace', 'regrab')),
	title        TEXT     NOT NULL DEFAULT '',
	source       TEXT     NOT NULL CHECK (json_valid(source)),
	steps        TEXT     NOT NULL CHECK (json_valid(steps) AND json_type(steps) = 'array'
	                                      AND json_array_length(steps) BETWEEN 1 AND 2000),
	results      TEXT     NOT NULL CHECK (json_valid(results) AND json_type(results) = 'array'),
	step_index   INTEGER  NOT NULL CHECK (step_index >= 0),
	status       TEXT     NOT NULL CHECK (status IN ('running', 'done', 'failed_at_step')),
	cause        TEXT     NOT NULL DEFAULT '' CHECK (cause IN ('', 'error', 'restart', 'store')),
	version      INTEGER  NOT NULL DEFAULT 0 CHECK (version >= 0),
	created_at   DATETIME NOT NULL,
	updated_at   DATETIME NOT NULL,
	CONSTRAINT operations_results_len CHECK (json_array_length(results) = json_array_length(steps)),
	CONSTRAINT operations_index_range CHECK (step_index < json_array_length(steps)),
	CONSTRAINT operations_cause_iff_failed CHECK ((status = 'failed_at_step') = (cause <> '')),
	CONSTRAINT operations_done_at_last CHECK (status <> 'done' OR step_index = json_array_length(steps) - 1),
	CONSTRAINT operations_regrab_download CHECK ((kind = 'regrab') = (subject_kind = 'download'))
);
INSERT INTO operations_v27 (
	id, subject_kind, subject_id, kind, title, source, steps, results,
	step_index, status, cause, version, created_at, updated_at
)
SELECT id, subject_kind, subject_id, kind, title, source, steps, results,
	step_index, status, cause, version, created_at, updated_at
FROM operations
WHERE kind IN ('replace', 'regrab');
DROP TABLE operations;
ALTER TABLE operations_v27 RENAME TO operations;
CREATE INDEX operations_subject ON operations (subject_kind, subject_id, id);
CREATE UNIQUE INDEX operations_one_running
	ON operations (subject_kind, subject_id) WHERE status = 'running';
`

func migrateV26ToV27(ctx context.Context, write *sql.DB) error {
	return runTx(ctx, write, func(ctx context.Context, tx *sql.Tx) error {
		hasCol, err := tableHasColumn(ctx, tx, "incidents", "pending_outcome_next_check")
		if err != nil {
			return err
		}
		if hasCol {
			const dropColSQL = `ALTER TABLE incidents DROP COLUMN pending_outcome_next_check`
			if _, err = tx.ExecContext(ctx, dropColSQL); err != nil {
				return fmt.Errorf("drop pending_outcome_next_check: %w", err)
			}
		}
		if _, err = tx.ExecContext(ctx, migrateV26ToV27SQL); err != nil {
			return fmt.Errorf("migrate v26 to v27: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO schema_version (version, name) VALUES (?, ?)`, currentSchemaVersion, "schema_v27")
		return err
	})
}

func tableHasColumn(ctx context.Context, tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			return false, scanErr
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

func inspectSchemaTables(ctx context.Context, write *sql.DB) (bool, bool, error) {
	rows, err := write.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return false, false, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	defer rows.Close()
	var hasTables, hasVersion bool
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			return false, false, scanErr
		}
		hasTables = true
		if name == "schema_version" {
			hasVersion = true
		}
	}
	return hasTables, hasVersion, rows.Err()
}

func initFreshSchema(ctx context.Context, write *sql.DB) error {
	return runTx(ctx, write, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schemaV27); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO schema_version (version, name) VALUES (?, ?)`, currentSchemaVersion, "schema_v27")
		return err
	})
}
