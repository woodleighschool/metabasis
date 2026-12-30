package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/woodleighschool/metabasis/internal/config"
	"github.com/woodleighschool/metabasis/internal/intent"
)

const (
	migrationLockID      int64 = 557901720260820001
	subjectLockNamespace       = "metabasis:subject"
	accountLockNamespace       = "metabasis:account"
	unlockTimeout              = 5 * time.Second
)

//go:embed migrations/*.sql
var migrations embed.FS

// State is the persisted operational outcome for one subject.
type State struct {
	Subject          string     `json:"subject"`
	ManagedIdentity  string     `json:"managed_identity,omitempty"`
	LastAttemptAt    *time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt    *time.Time `json:"last_success_at,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	NextTransitionAt *time.Time `json:"next_transition_at,omitempty"`
	NextRetryAt      *time.Time `json:"next_retry_at,omitempty"`
	RetryCount       int        `json:"retry_count"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// Store is the concrete PostgreSQL intent and reconciliation store.
type Store struct {
	pool *pgxpool.Pool
}

// MetricsSnapshot is the current persisted state exported to Prometheus.
type MetricsSnapshot struct {
	PendingIntentCount    int64
	ActiveIntentCount     int64
	EndedIntentCount      int64
	CancelledIntentCount  int64
	FailedSubjectCount    int64
	DueSubjectCount       int64
	ManualSettlementCount int64
}

// SubjectSession holds one subject's advisory lock and its owning PostgreSQL connection.
type SubjectSession struct {
	connection *pgxpool.Conn
	subject    string
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Open connects to PostgreSQL and optionally applies embedded migrations.
func Open(ctx context.Context, database config.Database, migrate bool) (*Store, error) {
	poolConfig, err := pgxpool.ParseConfig(database.URL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	poolConfig.MinConns = database.MinConnections
	poolConfig.MaxConns = database.MaxConnections
	poolConfig.MaxConnLifetime = database.MaxConnLifetime.Duration
	poolConfig.MaxConnIdleTime = database.MaxConnIdleTime.Duration
	poolConfig.HealthCheckPeriod = database.HealthCheckPeriod.Duration

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping PostgreSQL: %w", err)
	}
	store := &Store{pool: pool}
	if migrate {
		if err := store.Migrate(ctx); err != nil {
			pool.Close()
			return nil, err
		}
	}
	return store, nil
}

// Close closes the connection pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Migrate applies pending embedded migrations under a PostgreSQL advisory lock.
func (s *Store) Migrate(ctx context.Context) error {
	migrationFiles, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("open embedded migrations: %w", err)
	}
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(migrationLockID))
	if err != nil {
		return fmt.Errorf("create migration lock: %w", err)
	}
	sqlDB := stdlib.OpenDBFromPool(s.pool)
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		sqlDB,
		migrationFiles,
		goose.WithLogger(goose.NopLogger()),
		goose.WithSessionLocker(locker),
	)
	if err != nil {
		return fmt.Errorf("create migration provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}

// UpsertIntent durably replaces an intent and marks every affected subject due for reconciliation.
func (s *Store) UpsertIntent(ctx context.Context, accepted intent.Intent, now time.Time) error {
	_, err := s.changeIntent(ctx, accepted.Source, accepted.ID, &accepted, now)
	return err
}

// DeleteIntent removes an intent and schedules its previous subject in the same transaction.
func (s *Store) DeleteIntent(ctx context.Context, source, id string, now time.Time) (string, error) {
	return s.changeIntent(ctx, source, id, nil, now)
}

// Deliveries and operator corrections take the identity lock first, then
// subject locks in lexical order, including both sides of a reassignment.
func (s *Store) changeIntent(ctx context.Context, source, id string, replacement *intent.Intent, now time.Time) (string, error) {
	var previous string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		const acquire = "SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))"
		if _, err := tx.Exec(ctx, acquire, source, id); err != nil {
			return fmt.Errorf("lock intent identity: %w", err)
		}
		err := tx.QueryRow(ctx, "SELECT subject FROM intents WHERE source = $1 AND id = $2 FOR UPDATE", source, id).Scan(&previous)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load previous intent: %w", err)
		}
		if replacement == nil && errors.Is(err, pgx.ErrNoRows) {
			return intentNotFound(source, id)
		}
		var subjects []string
		if previous != "" {
			subjects = append(subjects, previous)
		}
		if replacement != nil && replacement.Subject != previous {
			subjects = append(subjects, replacement.Subject)
		}
		slices.Sort(subjects)
		for _, subject := range subjects {
			if _, err := tx.Exec(ctx, acquire, subjectLockNamespace, subject); err != nil {
				return fmt.Errorf("lock subject %q: %w", subject, err)
			}
		}
		if replacement == nil {
			if _, err := tx.Exec(ctx, "DELETE FROM intents WHERE source = $1 AND id = $2", source, id); err != nil {
				return fmt.Errorf("delete intent: %w", err)
			}
		} else {
			_, err := tx.Exec(ctx, `
INSERT INTO intents (source, id, subject, starts_at, ends_at, cancelled, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
ON CONFLICT (source, id) DO UPDATE SET
    subject = EXCLUDED.subject,
    starts_at = EXCLUDED.starts_at,
    ends_at = EXCLUDED.ends_at,
    cancelled = EXCLUDED.cancelled,
    updated_at = EXCLUDED.updated_at`, source, id, replacement.Subject, replacement.StartsAt, replacement.EndsAt, replacement.Cancelled, now)
			if err != nil {
				return fmt.Errorf("upsert intent: %w", err)
			}
		}
		for _, subject := range subjects {
			if _, err := tx.Exec(ctx, `
INSERT INTO reconciliation_state (subject, next_retry_at, updated_at)
VALUES ($1, $2, $2)
ON CONFLICT (subject) DO UPDATE SET
    next_retry_at = EXCLUDED.next_retry_at,
    updated_at = EXCLUDED.updated_at`, subject, now); err != nil {
				return fmt.Errorf("mark subject %q due: %w", subject, err)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return previous, nil
}

func intentNotFound(source, id string) error {
	return fmt.Errorf("intent %q not found", source+"/"+id)
}

// LockSubject acquires a session advisory lock on a dedicated pool connection.
func (s *Store) LockSubject(ctx context.Context, subject string) (*SubjectSession, error) {
	connection, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire subject connection: %w", err)
	}
	if _, err := connection.Exec(
		ctx,
		"SELECT pg_advisory_lock(hashtext($1), hashtext($2))",
		subjectLockNamespace,
		subject,
	); err != nil {
		return nil, errors.Join(fmt.Errorf("lock subject %q: %w", subject, err), discardConnection(connection))
	}
	return &SubjectSession{connection: connection, subject: subject}, nil
}

// LockAccount serializes membership checks and writes across aliases of an
// Entra object. The caller already holds its subject lock, never another alias's.
func (s *SubjectSession) LockAccount(ctx context.Context, id, upn string) ([]intent.Intent, error) {
	if _, err := s.connection.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1), hashtext($2))", accountLockNamespace, id); err != nil {
		return nil, fmt.Errorf("lock Entra account: %w", err)
	}
	// A just-moved intent may be waiting on the new UPN's first run.
	// Graph's current UPN and object ID identify it before either alias writes.
	rows, err := s.connection.Query(ctx, `
SELECT i.source, i.id, i.subject, i.starts_at, i.ends_at, i.cancelled, i.created_at, i.updated_at
FROM intents i JOIN reconciliation_state r USING (subject)
WHERE i.subject <> $2 AND (
    r.managed_identity = $1 OR
    (r.managed_identity = '' AND lower(i.subject) IN (lower($1), lower($3)))
)`, id, s.subject, upn)
	if err != nil {
		return nil, fmt.Errorf("list account intents: %w", err)
	}
	return scanIntents(rows)
}

// Close releases the subject and account locks on this dedicated connection.
func (s *SubjectSession) Close() error {
	if s == nil || s.connection == nil {
		return nil
	}
	connection := s.connection
	s.connection = nil
	ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
	defer cancel()
	if _, err := connection.Exec(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		return errors.Join(fmt.Errorf("unlock subject %q: %w", s.subject, err), discardConnection(connection))
	}
	connection.Release()
	return nil
}

func discardConnection(connection *pgxpool.Conn) error {
	rawConnection := connection.Hijack()
	ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
	defer cancel()
	return rawConnection.Close(ctx)
}

// ListIntents includes ended and cancelled intents.
func (s *SubjectSession) ListIntents(ctx context.Context) ([]intent.Intent, error) {
	rows, err := s.connection.Query(ctx, `
SELECT source, id, subject, starts_at, ends_at, cancelled, created_at, updated_at
FROM intents WHERE subject = $1 ORDER BY source, id`, s.subject)
	if err != nil {
		return nil, fmt.Errorf("list subject intents: %w", err)
	}
	return scanIntents(rows)
}

// ListAllIntents returns every accepted intent in stable order.
func (s *Store) ListAllIntents(ctx context.Context) ([]intent.Intent, error) {
	rows, err := s.pool.Query(ctx, `
SELECT source, id, subject, starts_at, ends_at, cancelled, created_at, updated_at
FROM intents ORDER BY source, id`)
	if err != nil {
		return nil, fmt.Errorf("list intents: %w", err)
	}
	return scanIntents(rows)
}

// GetIntent returns one accepted intent by its source-owned identity.
func (s *Store) GetIntent(ctx context.Context, source, id string) (intent.Intent, error) {
	var accepted intent.Intent
	err := s.pool.QueryRow(ctx, `
SELECT source, id, subject, starts_at, ends_at, cancelled, created_at, updated_at
FROM intents WHERE source = $1 AND id = $2`, source, id).Scan(
		&accepted.Source, &accepted.ID, &accepted.Subject, &accepted.StartsAt, &accepted.EndsAt,
		&accepted.Cancelled, &accepted.CreatedAt, &accepted.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return intent.Intent{}, intentNotFound(source, id)
	}
	if err != nil {
		return intent.Intent{}, fmt.Errorf("get intent: %w", err)
	}
	return accepted, nil
}

// ManualSettlement identifies an account still bound after its last scheduled action.
type ManualSettlement struct {
	Subject         string    `json:"subject"`
	ManagedIdentity string    `json:"managed_identity"`
	UpdatedAt       time.Time `json:"updated_at"`
}

const manualSettlement = "managed_identity <> '' AND next_transition_at IS NULL AND next_retry_at IS NULL"

// ListManualSettlements returns bindings without an automatic retry or transition.
func (s *Store) ListManualSettlements(ctx context.Context) ([]ManualSettlement, error) {
	rows, err := s.pool.Query(ctx, `SELECT subject, managed_identity, updated_at
FROM reconciliation_state WHERE `+manualSettlement+` ORDER BY subject`)
	if err != nil {
		return nil, fmt.Errorf("list manual settlements: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ManualSettlement])
}

// ListSubjects includes unfinished settlements and skips released accounts.
func (s *Store) ListSubjects(ctx context.Context) ([]string, error) {
	return s.listSubjectQuery(ctx, `
SELECT i.subject FROM intents i
LEFT JOIN reconciliation_state r USING (subject)
WHERE r.last_success_at IS NULL
UNION
SELECT subject FROM reconciliation_state
WHERE next_transition_at IS NOT NULL OR next_retry_at IS NOT NULL OR managed_identity <> ''
ORDER BY subject`)
}

// ListSubjectsDue returns subjects whose state is new, transitioning, or retryable at now.
func (s *Store) ListSubjectsDue(ctx context.Context, now time.Time) ([]string, error) {
	return s.listSubjectQuery(ctx, `
SELECT subject
FROM (
    SELECT i.subject
    FROM intents i
    LEFT JOIN reconciliation_state r ON r.subject = i.subject
    WHERE r.subject IS NULL
    UNION
    SELECT subject
    FROM reconciliation_state
    WHERE next_transition_at <= $1 OR next_retry_at <= $1
) AS due
ORDER BY subject`, now)
}

func (s *Store) listSubjectQuery(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list subjects: %w", err)
	}
	defer rows.Close()
	var subjects []string
	for rows.Next() {
		var subject string
		if err := rows.Scan(&subject); err != nil {
			return nil, fmt.Errorf("scan subject: %w", err)
		}
		subjects = append(subjects, subject)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read subjects: %w", err)
	}
	return subjects, nil
}

// GetState returns the operational state for a subject. A missing row yields zero state.
func (s *Store) GetState(ctx context.Context, subject string) (State, error) {
	return getState(ctx, s.pool, subject)
}

// GetState returns the subject state through the locked session.
func (s *SubjectSession) GetState(ctx context.Context) (State, error) {
	return getState(ctx, s.connection, s.subject)
}

func getState(ctx context.Context, database queryer, subject string) (State, error) {
	state := State{Subject: subject}
	err := database.QueryRow(ctx, `
SELECT last_attempt_at, last_success_at, last_error, next_transition_at, next_retry_at, retry_count, updated_at, managed_identity
FROM reconciliation_state WHERE subject = $1`, subject).Scan(
		&state.LastAttemptAt, &state.LastSuccessAt, &state.LastError, &state.NextTransitionAt,
		&state.NextRetryAt, &state.RetryCount, &state.UpdatedAt, &state.ManagedIdentity,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("get reconciliation state: %w", err)
	}
	return state, nil
}

// BindIdentity records which account must be reconciled even if its UPN
// changes or the last intent disappears after a partial Graph write.
func (s *SubjectSession) BindIdentity(ctx context.Context, id string, now time.Time) error {
	// When a new account takes over a released name, leave the missing
	// account's outstanding settlement addressable under its immutable ID.
	_, err := s.connection.Exec(ctx, `
WITH retired AS (
    INSERT INTO reconciliation_state (subject, managed_identity, updated_at)
    SELECT managed_identity, managed_identity, $3
    FROM reconciliation_state
    WHERE subject = $1 AND managed_identity NOT IN ('', $1, $2)
    ON CONFLICT (subject) DO UPDATE SET managed_identity = EXCLUDED.managed_identity
    WHERE reconciliation_state.managed_identity = ''
)
INSERT INTO reconciliation_state (subject, managed_identity, next_retry_at, updated_at)
VALUES ($1, $2, $3, $3)
ON CONFLICT (subject) DO UPDATE SET
    managed_identity = EXCLUDED.managed_identity,
    next_retry_at = EXCLUDED.next_retry_at,
    updated_at = EXCLUDED.updated_at`, s.subject, id, now)
	if err != nil {
		return fmt.Errorf("bind subject to directory account: %w", err)
	}
	return nil
}

// RecordSuccess clears errors and retains any outstanding account binding.
func (s *SubjectSession) RecordSuccess(ctx context.Context, attemptedAt time.Time, nextTransition *time.Time, identity string) error {
	_, err := s.connection.Exec(ctx, `
INSERT INTO reconciliation_state (
    subject, last_attempt_at, last_success_at, last_error, next_transition_at, next_retry_at, retry_count, updated_at, managed_identity
) VALUES ($1, $2, $2, '', $3, NULL, 0, $2, $4)
ON CONFLICT (subject) DO UPDATE SET
    last_attempt_at = EXCLUDED.last_attempt_at,
    last_success_at = EXCLUDED.last_success_at,
    last_error = '',
    next_transition_at = EXCLUDED.next_transition_at,
    next_retry_at = NULL,
    managed_identity = EXCLUDED.managed_identity,
    retry_count = 0,
    updated_at = EXCLUDED.updated_at`, s.subject, attemptedAt, nextTransition, identity)
	if err != nil {
		return fmt.Errorf("record reconciliation success: %w", err)
	}
	return nil
}

// RecordFailure writes a failed outcome through the locked session.
func (s *SubjectSession) RecordFailure(
	ctx context.Context,
	attemptedAt time.Time,
	message string,
	nextTransition *time.Time,
	nextRetry time.Time,
) error {
	_, err := s.connection.Exec(ctx, `
INSERT INTO reconciliation_state (
    subject, last_attempt_at, last_error, next_transition_at, next_retry_at, retry_count, updated_at
) VALUES ($1, $2, $3, $4, $5, 1, $2)
ON CONFLICT (subject) DO UPDATE SET
    last_attempt_at = EXCLUDED.last_attempt_at,
    last_error = EXCLUDED.last_error,
    next_transition_at = EXCLUDED.next_transition_at,
    next_retry_at = EXCLUDED.next_retry_at,
    retry_count = reconciliation_state.retry_count + 1,
    updated_at = EXCLUDED.updated_at`, s.subject, attemptedAt, message, nextTransition, nextRetry)
	if err != nil {
		return fmt.Errorf("record reconciliation failure: %w", err)
	}
	return nil
}

// CollectMetrics reads the durable intent and reconciliation state in one query.
func (s *Store) CollectMetrics(ctx context.Context, now time.Time) (MetricsSnapshot, error) {
	var snapshot MetricsSnapshot
	err := s.pool.QueryRow(ctx, `
SELECT
    COUNT(*) FILTER (WHERE NOT cancelled AND $1 < starts_at),
    COUNT(*) FILTER (WHERE NOT cancelled AND starts_at <= $1 AND $1 < ends_at),
    COUNT(*) FILTER (WHERE NOT cancelled AND ends_at <= $1),
    COUNT(*) FILTER (WHERE cancelled),
    (SELECT COUNT(*) FROM reconciliation_state WHERE last_error <> ''),
    (SELECT COUNT(*) FROM (
        SELECT i.subject
        FROM intents i
        LEFT JOIN reconciliation_state r ON r.subject = i.subject
        WHERE r.subject IS NULL
        UNION
        SELECT subject
        FROM reconciliation_state
        WHERE next_transition_at <= $1 OR next_retry_at <= $1
    ) AS due),
    (SELECT COUNT(*) FROM reconciliation_state WHERE `+manualSettlement+`)
FROM intents`, now).Scan(
		&snapshot.PendingIntentCount,
		&snapshot.ActiveIntentCount,
		&snapshot.EndedIntentCount,
		&snapshot.CancelledIntentCount,
		&snapshot.FailedSubjectCount,
		&snapshot.DueSubjectCount,
		&snapshot.ManualSettlementCount,
	)
	if err != nil {
		return MetricsSnapshot{}, fmt.Errorf("collect metrics state: %w", err)
	}
	return snapshot, nil
}

// NextWake returns the earliest persisted transition or retry after now.
func (s *Store) NextWake(ctx context.Context, now time.Time) (*time.Time, error) {
	var next *time.Time
	err := s.pool.QueryRow(ctx, `
SELECT MIN(wake_at)
FROM (
    SELECT next_transition_at AS wake_at FROM reconciliation_state WHERE next_transition_at > $1
    UNION ALL
    SELECT next_retry_at AS wake_at FROM reconciliation_state WHERE next_retry_at > $1
) AS wakes`, now).Scan(&next)
	if err != nil {
		return nil, fmt.Errorf("get next wake: %w", err)
	}
	return next, nil
}

func scanIntents(rows pgx.Rows) ([]intent.Intent, error) {
	defer rows.Close()
	var intents []intent.Intent
	for rows.Next() {
		var accepted intent.Intent
		if err := rows.Scan(
			&accepted.Source, &accepted.ID, &accepted.Subject, &accepted.StartsAt, &accepted.EndsAt,
			&accepted.Cancelled, &accepted.CreatedAt, &accepted.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan intent: %w", err)
		}
		intents = append(intents, accepted)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read intents: %w", err)
	}
	return intents, nil
}
