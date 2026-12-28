package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // register SQLite driver

	"github.com/minz1/mendarr/internal/incident/lifecycle"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = errors.New("not found")

// nullJSON is the literal string stored by [json.Marshal] for nil/empty values.
const nullJSON = "null"

const findByStatusLimit = 100

// readPoolSize bounds concurrent readers (dashboard pages, SSE streams, the
// live-check suite). SQLite's WAL mode lets any number of readers run
// alongside the single writer without blocking each other; this just caps
// how many physical connections the read pool opens for a single-user local
// admin tool where a handful is already generous headroom.
const readPoolSize = 4

// busyTimeoutMS is how long a connection waits on SQLITE_BUSY before
// returning an error, applied via the DSN so every physical connection in
// both pools gets it (see applyQueryParams in modernc.org/sqlite: pragmas
// passed via query params are re-applied on every new connection, not just
// the first).
const busyTimeoutMS = 5000

type DB struct {
	write  *sql.DB
	read   *sql.DB
	yearRE *regexp.Regexp
	lock   *os.File
	log    *slog.Logger
}

// dsn builds the SQLite connection string for path. _pragma values use
// modernc.org/sqlite's own syntax (`_pragma=name(value)`), not
// mattn/go-sqlite3's `?_journal_mode=...&_foreign_keys=...` — the two
// drivers' DSN query keys don't overlap, and unknown keys are silently
// ignored by modernc.org/sqlite rather than erroring, so a mismatch here
// fails silent, not loud. See applyQueryParams in the vendored driver.
// timeFormatParam pins how the driver writes a [time.Time].
//
// modernc.org/sqlite's default is [time.Time.String] — "2026-09-20 16:11:16
// -0400 EDT" — which is both timezone-bearing and unparseable by SQLite's own
// date functions. These columns are compared as text (`at < ?` in every
// staleness sweep), so a value written at one offset and one written at
// another compare by their digits rather than their instants. "sqlite" is the
// driver's ISO-8601 layout; combined with .UTC() on every bound time, every
// stored timestamp is then directly comparable and directly readable by
// strftime.
// _timezone=UTC is the load-bearing half: the driver applies it to every
// [time.Time] it binds and every one it parses back, so a caller that passes a
// local time still stores UTC. That makes it a single choke point rather than
// a .UTC() every call site has to remember — which is the shape the bug had.
const timeFormatParam = "&_time_format=sqlite&_timezone=UTC"

func dsn(path string) string {
	return path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(" +
		strconv.Itoa(busyTimeoutMS) + ")" + timeFormatParam
}

// Open creates or opens the SQLite database at path, applying the schema and
// running any migrations that haven't been applied yet.
func Open(path string) (*DB, error) {
	lock, err := takeLock(path)
	if err != nil {
		return nil, err
	}
	d, err := openLocked(path)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	d.lock = lock
	return d, nil
}

func openLocked(path string) (*DB, error) {
	ctx := context.Background()
	d := dsn(path)

	write, err := sql.Open("sqlite", d)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s (write): %w", path, err)
	}
	write.SetMaxOpenConns(1) // SQLite permits exactly one writer regardless of pool size

	read, err := sql.Open("sqlite", d)
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("open sqlite %s (read): %w", path, err)
	}
	read.SetMaxOpenConns(readPoolSize)

	if err = initOrVerifySchema(ctx, write); err != nil {
		_ = write.Close()
		_ = read.Close()
		return nil, fmt.Errorf("init schema %s: %w", path, err)
	}

	return &DB{
		write:  write,
		read:   read,
		yearRE: regexp.MustCompile(`\s*\(\d{4}\)\s*$`),
		log:    slog.Default(),
	}, nil
}

// Close closes both underlying connection pools.
func (d *DB) Close() error {
	writeErr := d.write.Close()
	readErr := d.read.Close()
	if d.lock != nil {
		_ = d.lock.Close()
	}
	if writeErr != nil {
		return writeErr
	}
	return readErr
}

// runTx runs fn inside a write transaction on conn, committing on success and
// rolling back on any error (including a panic, which is re-thrown after
// rollback). All multi-statement writes — a migration, or (from
// internal/journal) an event append plus its projection — go through this
// rather than issuing bare sequential ExecContext calls, so a crash or error
// mid-sequence can never leave the database in a state no single write ever
// asked for. A free function (not a *DB method) because migrate runs before
// a *DB exists — it only has the raw write pool.
func runTx(ctx context.Context, conn *sql.DB, fn func(ctx context.Context, tx *sql.Tx) error) (err error) {
	txn, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = txn.Rollback()
			panic(p)
		}
		if err != nil {
			_ = txn.Rollback()
			return
		}
		err = txn.Commit()
	}()
	err = fn(ctx, txn)
	return err
}

func (d *DB) normalizeTitle(title string) string {
	return strings.TrimSpace(d.yearRE.ReplaceAllString(title, ""))
}

type IncidentStatus = lifecycle.State

const (
	StatusOpen             = lifecycle.Open
	StatusInvestigating    = lifecycle.Investigating
	StatusAgentFixed       = lifecycle.AgentFixed
	StatusManualTestNeeded = lifecycle.ManualTestNeeded
	StatusResolved         = lifecycle.Resolved
	StatusReopened         = lifecycle.Reopened
	// StatusBlocked marks an incident the agent will not act on autonomously
	// (e.g. locked due to a suspected systemic failure) until the owner intervenes.
	StatusBlocked = lifecycle.Blocked
	// StatusVerifying marks an incident where a non-destructive fix was applied
	// and the system is waiting/re-checking whether it resolved the problem.
	StatusVerifying = lifecycle.Verifying

	StatusAwaitingDownload = lifecycle.AwaitingDownload
	StatusExecutingPlan    = lifecycle.ExecutingPlan
)

// Incident is a single tracked playback problem.
type Incident struct {
	ID                 string         `json:"id"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	Status             IncidentStatus `json:"status"`
	Source             string         `json:"source"`
	ReportedBy         string         `json:"reported_by"`
	What               string         `json:"what"`
	Title              string         `json:"title"`
	JellyfinItemID     string         `json:"jellyfin_item_id,omitempty"`
	Details            string         `json:"details,omitempty"`
	Finding            any            `json:"finding,omitempty"`
	RecommendedActions any            `json:"recommended_actions,omitempty"`
	ActionCount        int            `json:"action_count"`
	AutonomousLocked   bool           `json:"autonomous_locked"`
	Version            int64          `json:"version"`
	Generation         int64          `json:"generation"`
	Parked             bool           `json:"parked"`
	StuckReadReran     bool           `json:"stuck_read_reran"`
	Reason             string         `json:"reason,omitempty"`
	Media              *MediaInfo     `json:"media,omitempty"`
}

// GetIncident retrieves an incident by ID.
func (d *DB) GetIncident(ctx context.Context, id string) (*Incident, error) {
	inc, err := scanIncident(d.read.QueryRowContext(ctx, incidentQuery, id))
	if err != nil {
		return nil, err
	}
	if err = attachMedia(ctx, d.read, inc); err != nil {
		return nil, err
	}
	return inc, nil
}

const incidentQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents WHERE id = ?`

const discordReportersQuery = `SELECT discord_user_id FROM incident_reporters
		 WHERE incident_id = ? AND discord_user_id IS NOT NULL AND discord_user_id != ''
		 GROUP BY discord_user_id
		 ORDER BY MIN(reported_at)`

const seerrIssuesQuery = `SELECT issue_id FROM incident_seerr_issues WHERE incident_id = ? ORDER BY added_at, rowid`

// ActiveIncidentStatuses are the statuses in which an incident is still being
// worked on by the system itself. Deliberately excludes manual_test_needed and
// blocked: both mean "waiting for a human", so an incident sitting in either
// is making no progress and must not absorb new reports. It previously did —
// FindOpenByTitle excluded only resolved/reopened — so a single escalated
// incident silently swallowed every later report of the same title, with no
// time bound and no new investigation. Also excludes agent_fixed, so a report
// arriving after an autonomous fix starts fresh work rather than collapsing
// into a closed-out incident that nothing will revisit.
//
// reopened is included because a reopened incident IS active; its previous
// exclusion meant duplicate reports never collapsed into one.
func ActiveIncidentStatuses() []IncidentStatus {
	return statusesWhere(func(m lifecycle.StateMeta) bool { return m.Active })
}

func statusesWhere(pred func(lifecycle.StateMeta) bool) []IncidentStatus {
	return lifecycle.StatesWhere(pred)
}

// activeStatusesJSON is ActiveIncidentStatuses as one JSON-array bind
// parameter, for `status IN (SELECT value FROM json_each(?))`, so no query below has to
// concatenate a placeholder list into its SQL.
func activeStatusesJSON() (string, error) {
	b, err := json.Marshal(ActiveIncidentStatuses())
	return string(b), err
}

// FindOpenByTitle returns the first actively-worked incident for this title so
// duplicate reports collapse into it (see ActiveIncidentStatuses for what
// counts as active, and why an escalated incident deliberately does not).
// Comparison is case-insensitive and ignores trailing year suffixes like
// " (2024)". Returns ErrNotFound when no matching active incident exists.
func (d *DB) FindOpenByTitle(ctx context.Context, title string) (*Incident, error) {
	return d.findByTitle(ctx, title, ActiveIncidentStatuses())
}

// FindUnresolvedByTitle is FindOpenByTitle over every status except resolved.
func (d *DB) FindUnresolvedByTitle(ctx context.Context, title string) (*Incident, error) {
	return d.findByTitle(ctx, title, statusesWhere(func(m lifecycle.StateMeta) bool { return !m.Terminal }))
}

func (d *DB) findByTitle(ctx context.Context, title string, in []IncidentStatus) (*Incident, error) {
	norm := d.normalizeTitle(title)
	statuses, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	// ESCAPE '\': norm is caller-supplied, so an unescaped % or _ in a title
	// ("50% Off") would act as a LIKE wildcard and collapse the report into an
	// unrelated incident.
	row := d.read.QueryRowContext(ctx, findOpenByTitleQuery, norm, likeEscape(norm), string(statuses))
	inc, err := scanIncident(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return inc, err
}

// ListIncidents returns paginated incidents, optionally filtered by status.
func (d *DB) ListIncidents(ctx context.Context, statusFilter string, limit, offset int) ([]*Incident, error) {
	q := `SELECT id, created_at, updated_at, status, source, reported_by, what, title,
	             COALESCE(jellyfin_item_id,''), COALESCE(details,''),
	             COALESCE(finding,''), COALESCE(recommended_actions,''),
	             action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
	      FROM incidents`
	args := []any{}
	if statusFilter != "" {
		q += " WHERE status = ?"
		args = append(args, statusFilter)
	}
	q += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	out, err := queryIncidents(ctx, d.read, q, args...)
	if err != nil {
		return nil, err
	}
	if err = attachMedia(ctx, d.read, out...); err != nil {
		return nil, err
	}
	return out, nil
}

// ListWorkbenchIncidents returns all non-settled incidents plus up to
// settledLimit of the most recent settled incidents, ordered newest-first.
// When whatFilter is non-empty, both halves are filtered by what before
// applying settledLimit.
func (d *DB) ListWorkbenchIncidents(ctx context.Context, whatFilter string, settledLimit int) ([]*Incident, error) {
	const cols = `id, created_at, updated_at, status, source, reported_by, what, title,
	             COALESCE(jellyfin_item_id,''), COALESCE(details,''),
	             COALESCE(finding,''), COALESCE(recommended_actions,''),
	             action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran`
	var (
		q    string
		args []any
	)
	if whatFilter != "" {
		q = `SELECT ` + cols + ` FROM incidents
		     WHERE (status NOT IN (?, ?) AND what = ?)
		        OR id IN (
		            SELECT id FROM incidents WHERE status IN (?, ?) AND what = ?
		            ORDER BY created_at DESC LIMIT ?
		        )
		     ORDER BY created_at DESC`
		args = []any{
			StatusResolved,
			StatusAgentFixed,
			whatFilter,
			StatusResolved,
			StatusAgentFixed,
			whatFilter,
			settledLimit,
		}
	} else {
		q = `SELECT ` + cols + ` FROM incidents
		     WHERE status NOT IN (?, ?)
		        OR id IN (
		            SELECT id FROM incidents WHERE status IN (?, ?)
		            ORDER BY created_at DESC LIMIT ?
		        )
		     ORDER BY created_at DESC`
		args = []any{StatusResolved, StatusAgentFixed, StatusResolved, StatusAgentFixed, settledLimit}
	}
	out, err := queryIncidents(ctx, d.read, q, args...)
	if err != nil {
		return nil, err
	}
	if err = attachMedia(ctx, d.read, out...); err != nil {
		return nil, err
	}
	return out, nil
}

func queryIncidents(ctx context.Context, q rowsQuerier, query string, args ...any) ([]*Incident, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Incident
	for rows.Next() {
		inc, scanErr := scanIncident(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}

const findBySeerrIssueQuery = `
	SELECT s.incident_id FROM incident_seerr_issues s JOIN incidents i ON i.id = s.incident_id
	WHERE s.issue_id = ?
	ORDER BY CASE WHEN i.status IN ('resolved', 'agent_fixed') THEN 1 ELSE 0 END, s.added_at DESC, s.rowid DESC
	LIMIT 1`

func (d *DB) FindIncidentIDBySeerrIssue(ctx context.Context, issueID string) (string, error) {
	var id string
	err := d.read.QueryRowContext(ctx, findBySeerrIssueQuery, issueID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// CountOpenIncidents returns the number of incidents currently being worked on
// (see ActiveIncidentStatuses). It backs the "several things are broken at
// once, stop acting autonomously" guard, so it must count incidents that are
// actively failing right now — not every incident that was ever escalated.
// Counting all non-resolved rows made the guard latch permanently: escalated
// incidents never self-resolve, so once five accumulated, every new incident
// was force-blocked forever.
func (d *DB) CountOpenIncidents(ctx context.Context) (int, error) {
	statuses, err := activeStatusesJSON()
	if err != nil {
		return 0, err
	}
	var n int
	err = d.read.QueryRowContext(ctx, countOpenIncidentsQuery, statuses).Scan(&n)
	return n, err
}

// findOpenByTitleQuery and countOpenIncidentsQuery are fixed query text; the
// active-status set travels as one JSON-array bind parameter (see
// activeStatusesJSON).
const (
	findOpenByTitleQuery = `
		SELECT id, created_at, updated_at, status, source, reported_by, what, title,
		       COALESCE(jellyfin_item_id,''), COALESCE(details,''),
		       COALESCE(finding,''), COALESCE(recommended_actions,''),
		       action_count, autonomous_locked, version, generation, parked, COALESCE(reason, ''), stuck_read_reran
		FROM incidents
		WHERE (LOWER(title) = LOWER(?) OR LOWER(title) LIKE LOWER(?) || ' (%)' ESCAPE '\')
		  AND status IN (SELECT value FROM json_each(?))
		ORDER BY created_at DESC LIMIT 1`

	countOpenIncidentsQuery = `
		SELECT COUNT(*) FROM incidents WHERE status IN (SELECT value FROM json_each(?))`
)

// likeEscape escapes LIKE's wildcards so a caller-supplied string is matched
// literally. Pairs with `ESCAPE '\'` on the query.
func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)
	return r.Replace(s)
}

// --- Reporters ---

// AddReporter records a reporter for an incident (INSERT OR IGNORE).
func (d *DB) AddReporter(ctx context.Context, incidentID, reporter, source, discordUserID string) error {
	_, err := d.write.ExecContext(ctx,
		`INSERT OR IGNORE INTO incident_reporters (incident_id, reporter, source, discord_user_id, reported_at)
		 VALUES (?, ?, ?, ?, ?)`,
		incidentID, reporter, source, nullStr(discordUserID), time.Now())
	return err
}

// ListReporters returns all reporter names for an incident.
func (d *DB) ListReporters(ctx context.Context, incidentID string) ([]string, error) {
	rows, err := d.read.QueryContext(ctx,
		`SELECT reporter FROM incident_reporters WHERE incident_id = ? ORDER BY reported_at`,
		incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		out []string
		r   string
	)
	for rows.Next() {
		err = rows.Scan(&r)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListDiscordReporterIDs returns the distinct Discord user IDs for an incident.
// A single user can end up with multiple incident_reporters rows (their
// display name/nickname differs between reports, or a retried /report
// interaction), so this groups by discord_user_id to guarantee each person
// is notified exactly once.
func (d *DB) ListDiscordReporterIDs(ctx context.Context, incidentID string) ([]string, error) {
	rows, err := d.read.QueryContext(ctx, discordReportersQuery, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		out []string
		id  string
	)
	for rows.Next() {
		err = rows.Scan(&id)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (d *DB) ReporterNameByDiscordID(ctx context.Context, incidentID, discordUserID string) (string, error) {
	var name string
	err := d.read.QueryRowContext(ctx,
		`SELECT reporter FROM incident_reporters WHERE incident_id = ? AND discord_user_id = ?`,
		incidentID, discordUserID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

func (d *DB) AddSeerrIssue(ctx context.Context, incidentID, issueID string) (bool, error) {
	res, err := d.write.ExecContext(ctx,
		`INSERT OR IGNORE INTO incident_seerr_issues (incident_id, issue_id, added_at) VALUES (?, ?, ?)`,
		incidentID, issueID, time.Now())
	return rowChanged(res, err)
}

func (d *DB) LastReporterNoteAt(ctx context.Context, id string) (time.Time, error) {
	var t sql.NullTime
	err := d.read.QueryRowContext(ctx, `SELECT last_reporter_note_at FROM incidents WHERE id = ?`, id).Scan(&t)
	return t.Time, err
}

func rowChanged(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (d *DB) ListSeerrIssueIDs(ctx context.Context, incidentID string) ([]string, error) {
	rows, err := d.read.QueryContext(ctx, seerrIssuesQuery, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		out []string
		id  string
	)
	for rows.Next() {
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- Actions ---

// ActionStatus is the lifecycle state of a logged action.
type ActionStatus string

const (
	ActionApplied ActionStatus = "applied"
	ActionFailed  ActionStatus = "failed"
	ActionRefused ActionStatus = "refused"
)

// ActionLog records a single action taken for an incident.
type ActionLog struct {
	ID          string       `json:"id"`
	IncidentID  string       `json:"incident_id"`
	Action      string       `json:"action"`
	Params      any          `json:"params,omitempty"`
	TriggeredBy string       `json:"triggered_by"`
	Status      ActionStatus `json:"status"`
	AppliedAt   *time.Time   `json:"applied_at,omitempty"`
	Result      string       `json:"result,omitempty"`
	Error       string       `json:"error,omitempty"`
}

// LogAction inserts an action record, generating an ID if absent. There is no separate "pending" phase
// in this codebase's usage, unlike the applied_at pair the
// schema was originally built for. Production code now writes actions_log
// exclusively via internal/journal (an action_applied event's projection,
// written atomically with the event via insertActionLog below) — this
// remains for direct/test use as a plain standalone write.
func (d *DB) LogAction(ctx context.Context, a *ActionLog) error {
	return runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error {
		return insertActionLog(ctx, tx, a)
	})
}

// insertActionLog inserts one actions_log row within tx, generating an ID and
// applied_at if absent.
func insertActionLog(ctx context.Context, tx *sql.Tx, a *ActionLog) error {
	if a.ID == "" {
		a.ID = uuid.New().String()
	}
	if a.AppliedAt == nil {
		now := time.Now()
		a.AppliedAt = &now
	}
	pb, _ := json.Marshal(a.Params)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO actions_log (id, incident_id, action, params, triggered_by, status, applied_at, result, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.IncidentID, a.Action, string(pb), a.TriggeredBy, a.Status, a.AppliedAt, a.Result, a.Error)
	return err
}

// ListActions returns all logged actions for an incident ordered by insertion.
func (d *DB) ListActions(ctx context.Context, incidentID string) ([]*ActionLog, error) {
	rows, err := d.read.QueryContext(ctx, `
		SELECT id, incident_id, action, COALESCE(params,''), triggered_by, status,
		       applied_at, COALESCE(result,''), COALESCE(error,'')
		FROM actions_log WHERE incident_id = ? ORDER BY rowid`, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		out       []*ActionLog
		paramsStr string
		appliedAt sql.NullTime
	)
	for rows.Next() {
		a := &ActionLog{}
		err = rows.Scan(&a.ID, &a.IncidentID, &a.Action, &paramsStr,
			&a.TriggeredBy, &a.Status, &appliedAt, &a.Result, &a.Error)
		if err != nil {
			return nil, err
		}
		if paramsStr != "" && paramsStr != nullJSON {
			_ = json.Unmarshal([]byte(paramsStr), &a.Params)
		}
		if appliedAt.Valid {
			at := appliedAt.Time
			a.AppliedAt = &at
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- Settings ---

// GetSetting retrieves a settings value by key.
func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := d.read.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v, err
}

// SetSetting upserts a settings key/value pair.
func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := d.write.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

// UpdateSetting rewrites key with fn's result in one write transaction; fn's error writes nothing.
func (d *DB) UpdateSetting(ctx context.Context, key string, fn func(raw string, found bool) (string, error)) error {
	return runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v, err := fn(raw, err == nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, v)
		return err
	})
}

// IsAutonomousPaused returns true when the autonomous_paused setting is "true".
func (d *DB) IsAutonomousPaused(ctx context.Context) (bool, error) {
	v, err := d.GetSetting(ctx, "autonomous_paused")
	if err != nil {
		return false, err
	}
	return v == "true", nil
}

const silentReportersSettingKey = "silent_reporter_incidents"

func (d *DB) SetIncidentSilent(ctx context.Context, id string, silent bool) error {
	return d.UpdateSetting(ctx, silentReportersSettingKey, func(raw string, found bool) (string, error) {
		m := map[string]bool{}
		if found && raw != "" {
			_ = json.Unmarshal([]byte(raw), &m)
		}
		if silent {
			m[id] = true
		} else {
			delete(m, id)
		}
		b, err := json.Marshal(m)
		if err != nil {
			return "", err
		}
		return string(b), nil
	})
}

func (d *DB) IsIncidentSilent(ctx context.Context, id string) bool {
	raw, err := d.GetSetting(ctx, silentReportersSettingKey)
	if err != nil || raw == "" {
		return false
	}
	var m map[string]bool
	if json.Unmarshal([]byte(raw), &m) != nil {
		return false
	}
	return m[id]
}

// FindByStatus returns all incidents in the given status (up to findByStatusLimit).
func (d *DB) FindByStatus(ctx context.Context, status IncidentStatus) ([]*Incident, error) {
	return d.ListIncidents(ctx, string(status), findByStatusLimit, 0)
}

// --- Pending outcome tracking (async fixes, e.g. arr_search_missing) ---

// PendingOutcome tracks an asynchronous fix from trigger through resolution.
// Currently only produced for arr_search_missing (a triggered
// search+download can take minutes to hours), but the shape isn't
// arr-specific. Season/Episode of -1 mean "not applicable" (movie, or a
// whole-series search), matching the sentinel used throughout the client/
// agent packages for the same reason.
type PendingOutcome struct {
	MediaType string `json:"media_type"`
	Title     string `json:"title"`
	Season    int    `json:"season"`
	Episode   int    `json:"episode"`

	StartedAt       time.Time `json:"started_at"`
	LastStage       string    `json:"last_stage,omitempty"`
	QueueStatus     string    `json:"queue_status,omitempty"`
	LastProgressAt  time.Time `json:"last_progress_at"`
	LastProgressPct float64   `json:"last_progress_pct"`

	// GrabNotified is set once the reporter has been told "found it,
	// downloading" — a one-time milestone DM, not a per-check spam.
	GrabNotified bool `json:"grab_notified"`
	// KeepSearching/KeepSearchingUntil are set by Service.KeepSearching after
	// an owner explicitly opts to keep watching for a release past the
	// initial grace period (e.g. brand-new content with no release yet).
	KeepSearching bool `json:"keep_searching"`
	// KeepSearchingUntil's zero value ("0001-01-01...") is emitted as-is when
	// KeepSearching is false — encoding/json's omitempty has no effect on a
	// struct-typed field (time.Time is never considered "empty"), so it's
	// omitted here rather than left in place implying an effect it doesn't have.
	KeepSearchingUntil time.Time `json:"keep_searching_until"`
}

// GetPendingOutcome returns the current pending-outcome state for an
// incident, or ErrNotFound if it has none.
func (d *DB) GetPendingOutcome(ctx context.Context, id string) (*PendingOutcome, error) {
	var s sql.NullString
	err := d.read.QueryRowContext(ctx,
		`SELECT pending_outcome FROM incidents WHERE id = ?`, id,
	).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !s.Valid) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var po PendingOutcome
	if unmarshalErr := json.Unmarshal([]byte(s.String), &po); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	return &po, nil
}

// --- Escalation plans ---

// ErrNoEscalationPlan is returned when an incident has no previewed plan
// stored (or it was already consumed).
var (
	ErrNoEscalationPlan = errors.New("no previewed escalation plan")
	ErrPlanNotStored    = errors.New("escalation plan not stored: the incident is not awaiting a decision")
)

// GetEscalationPlan returns the stored plan and when it was previewed, or
// ErrNoEscalationPlan if none is stored.
func (d *DB) GetEscalationPlan(ctx context.Context, id string) ([]byte, time.Time, error) {
	var (
		plan sql.NullString
		at   sql.NullTime
	)
	err := d.read.QueryRowContext(ctx,
		`SELECT escalation_plan, escalation_plan_at FROM incidents WHERE id = ?`, id).Scan(&plan, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if !plan.Valid || plan.String == "" {
		return nil, time.Time{}, ErrNoEscalationPlan
	}
	return []byte(plan.String), at.Time, nil
}

// --- Events (append-only incident_events log; see internal/journal) ---
//
// db only stores and retrieves event rows — internal/journal owns what each
// Kind means, how its payload is shaped, and what projection (if any) an
// append also writes (e.g. an action_applied event's actions_log row). This
// table replaces last_disruption, last_heartbeat, and conversation_history;
// see the migBackfillIncidentEvents migration above for how existing data
// carried over.

// Event is one row of incident_events.
type Event struct {
	Seq        int64           `json:"seq"`
	IncidentID string          `json:"incident_id"`
	At         time.Time       `json:"at"`
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	Source     string          `json:"source"`
	ActionLog  *ActionLog      `json:"-"`
}

func (d *DB) AppendEvents(ctx context.Context, events ...*Event) error {
	seqs := make([]int64, len(events))
	err := runTx(ctx, d.write, func(ctx context.Context, tx *sql.Tx) error {
		for i, e := range events {
			seq, err := appendEvent(ctx, tx, e)
			if err != nil {
				return err
			}
			seqs[i] = seq
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, e := range events {
		e.Seq = seqs[i]
	}
	return nil
}

// appendEvent inserts one event row within tx. A free function, not a *DB
// method, so a caller composing an event insert with a projection write (both
// must land in the same transaction) isn't tempted to reach for a second,
// unrelated *DB write pool mid-transaction.
func appendEvent(ctx context.Context, tx *sql.Tx, e *Event) (int64, error) {
	if e.Source == "" {
		e.Source = "live"
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO incident_events (incident_id, at, kind, payload, source) VALUES (?, ?, ?, ?, ?)`,
		e.IncidentID, e.At, e.Kind, string(e.Payload), e.Source)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if e.ActionLog != nil {
		if err = insertActionLog(ctx, tx, e.ActionLog); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

// EventsSince returns every event for incidentID with seq > afterSeq, in seq
// order — the full history when afterSeq is 0. Backs both the live SSE
// stream's replay-on-reconnect (afterSeq = the client's Last-Event-ID) and a
// full-history read (the transcript page, the JSON export).
func (d *DB) EventsSince(ctx context.Context, incidentID string, afterSeq int64) ([]*Event, error) {
	rows, err := d.read.QueryContext(ctx, `
		SELECT seq, incident_id, at, kind, payload, source
		FROM incident_events WHERE incident_id = ? AND seq > ? ORDER BY seq`,
		incidentID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

// EventsByKind returns the most recent events of a given kind across every
// incident, newest first, up to limit. Used for queries that aren't scoped to
// one incident — e.g. journal.LastDisruption, which needs the latest
// disruptive action_applied event regardless of which incident logged it.
// Filtering on anything inside payload (e.g. "was this one disruptive") is
// left to the caller — db has no opinion on what a kind's payload means.
func (d *DB) EventsByKind(ctx context.Context, kind string, limit int) ([]*Event, error) {
	rows, err := d.read.QueryContext(ctx, `
		SELECT seq, incident_id, at, kind, payload, source
		FROM incident_events WHERE kind = ? ORDER BY seq DESC LIMIT ?`,
		kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func (d *DB) EventsOfKindSince(ctx context.Context, kind string, since time.Time) ([]*Event, error) {
	rows, err := d.read.QueryContext(ctx, `
		SELECT seq, incident_id, at, kind, payload, source
		FROM incident_events WHERE kind = ? AND at >= ? ORDER BY seq`,
		kind, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func (d *DB) EventsByKinds(ctx context.Context, incidentID string, kinds ...string) ([]*Event, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	rawKinds, err := json.Marshal(kinds)
	if err != nil {
		return nil, err
	}
	rows, err := d.read.QueryContext(ctx, `
		SELECT seq, incident_id, at, kind, payload, source
		FROM incident_events
		WHERE incident_id = ? AND kind IN (SELECT value FROM json_each(?))
		ORDER BY seq`,
		incidentID, string(rawKinds))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func (d *DB) EventsFromLatestKind(
	ctx context.Context, incidentID string, anchorKinds, includeKinds []string,
) ([]*Event, error) {
	if len(includeKinds) == 0 {
		return nil, nil
	}
	rawAnchors, err := json.Marshal(anchorKinds)
	if err != nil {
		return nil, err
	}
	rawIncludes, err := json.Marshal(includeKinds)
	if err != nil {
		return nil, err
	}
	rows, err := d.read.QueryContext(ctx, `
		SELECT seq, incident_id, at, kind, payload, source
		FROM incident_events
		WHERE incident_id = ?
		  AND seq >= COALESCE((
		      SELECT MAX(seq) FROM incident_events
		      WHERE incident_id = ? AND kind IN (SELECT value FROM json_each(?))
		  ), 0)
		  AND kind IN (SELECT value FROM json_each(?))
		ORDER BY seq`,
		incidentID, incidentID, string(rawAnchors), string(rawIncludes))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows)
}

func scanEvents(rows *sql.Rows) ([]*Event, error) {
	var out []*Event
	for rows.Next() {
		e := &Event{}
		var payload string
		if err := rows.Scan(&e.Seq, &e.IncidentID, &e.At, &e.Kind, &payload, &e.Source); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(payload)
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- helpers ---

type scanner interface {
	Scan(dest ...any) error
}

func scanIncident(s scanner) (*Incident, error) {
	inc := &Incident{}
	var findingStr, actionsStr string
	var locked, parked, reran int
	err := s.Scan(
		&inc.ID, &inc.CreatedAt, &inc.UpdatedAt, &inc.Status,
		&inc.Source, &inc.ReportedBy, &inc.What, &inc.Title,
		&inc.JellyfinItemID, &inc.Details,
		&findingStr, &actionsStr,
		&inc.ActionCount, &locked, &inc.Version, &inc.Generation, &parked, &inc.Reason, &reran,
	)
	if err != nil {
		return nil, err
	}
	inc.AutonomousLocked = locked == 1
	inc.Parked = parked == 1
	inc.StuckReadReran = reran == 1
	if findingStr != "" && findingStr != nullJSON {
		_ = json.Unmarshal([]byte(findingStr), &inc.Finding)
	}
	if actionsStr != "" && actionsStr != nullJSON {
		_ = json.Unmarshal([]byte(actionsStr), &inc.RecommendedActions)
	}
	return inc, nil
}

func nullStr(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// ShortID is the first 8 characters of the id, as shown to people.
func (i *Incident) ShortID() string { return i.ID[:min(shortIDLen, len(i.ID))] }

const shortIDLen = 8
