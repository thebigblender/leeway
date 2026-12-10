package postgresstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/thebigblender/leeway/internal/rollout"
)

type Store struct {
	db     *sql.DB
	report func(Event)
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	store := &Store{db: db}
	if err := store.initialize(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) initialize(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS rollout_state (
			singleton boolean PRIMARY KEY CHECK (singleton),
			revision bigint NOT NULL CHECK (revision > 0),
			desired jsonb NOT NULL,
			confirmed jsonb,
			confirmed_at timestamptz,
			CHECK ((confirmed IS NULL) = (confirmed_at IS NULL))
		)`)
	if err != nil {
		return fmt.Errorf("initialize rollout state: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE rollout_state ADD COLUMN IF NOT EXISTS drain jsonb`); err != nil {
		return fmt.Errorf("initialize drain state: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS rollout_decisions (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			revision bigint NOT NULL,
			decision jsonb NOT NULL
		)`); err != nil {
		return fmt.Errorf("initialize decision history: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS rollout_events (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			at timestamptz NOT NULL, rollout_id text NOT NULL, revision bigint NOT NULL,
			kind text NOT NULL, actor text NOT NULL, action text NOT NULL, detail jsonb NOT NULL
		)`); err != nil {
		return fmt.Errorf("initialize rollout history: %w", err)
	}
	initial := rollout.Plan{Revision: 1, Phase: rollout.Idle, Stable: rollout.Backend{Name: "stable", Version: "v1"}, Weights: rollout.Weights{Stable: 100}}
	desired, err := json.Marshal(initial)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO rollout_state (singleton, revision, desired)
		VALUES (true, $1, $2::jsonb) ON CONFLICT (singleton) DO NOTHING`, initial.Revision, desired)
	return err
}

func (s *Store) Load(ctx context.Context) (rollout.State, error) {
	var state rollout.State
	var desired, confirmed, drain, decision []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT desired, confirmed, confirmed_at, drain,
			(SELECT decision FROM rollout_decisions ORDER BY id DESC LIMIT 1)
		FROM rollout_state WHERE singleton
	`).Scan(&desired, &confirmed, &state.ConfirmedAt, &drain, &decision)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(desired, &state.Desired); err != nil {
		return state, err
	}
	if confirmed != nil {
		if err := json.Unmarshal(confirmed, &state.Confirmed); err != nil {
			return state, err
		}
	}
	if drain != nil {
		if err := json.Unmarshal(drain, &state.Drain); err != nil {
			return state, err
		}
	}
	if decision != nil {
		err = json.Unmarshal(decision, &state.Decision)
	}
	return state, err
}

func (s *Store) SaveDesired(ctx context.Context, previous int64, plan rollout.Plan, action string) error {
	desired, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	event := Event{Revision: plan.Revision, Kind: "command", Actor: "maintainer", Action: action}
	return s.transition(ctx, event, `
		UPDATE rollout_state SET revision = $2, desired = $3::jsonb
		WHERE singleton AND revision = $1
		RETURNING desired->>'rollout_id', statement_timestamp(), desired
	`, previous, plan.Revision, desired)
}

func (s *Store) Confirm(ctx context.Context, plan rollout.Plan, drainTimeout time.Duration) error {
	var retired []byte
	if backend, ok := plan.RetiredBackend(); ok {
		var err error
		retired, err = json.Marshal(backend)
		if err != nil {
			return err
		}
	}
	event := Event{Revision: plan.Revision, Kind: "route_confirmed", Actor: "controller", Action: string(plan.Phase)}
	return s.transition(ctx, event, `
		UPDATE rollout_state SET confirmed = desired, confirmed_at = statement_timestamp(),
			drain = CASE WHEN $2::jsonb IS NULL THEN drain ELSE jsonb_build_object(
				'revision', revision, 'backend', $2::jsonb,
				'deadline', statement_timestamp() + $3::bigint * interval '1 microsecond'
			) END
		WHERE singleton AND revision = $1 AND (confirmed->>'revision')::bigint IS DISTINCT FROM revision
	RETURNING COALESCE(desired->>'rollout_id', ''), confirmed_at, confirmed
	`, plan.Revision, retired, drainTimeout.Microseconds())
}

func (s *Store) CompleteDrain(ctx context.Context, revision int64, outcome rollout.DrainOutcome) error {
	event := Event{Revision: revision, Kind: "drain_completed", Actor: "controller", Action: string(outcome)}
	return s.transition(ctx, event, `
		UPDATE rollout_state SET drain = drain || jsonb_build_object(
			'completed_at', statement_timestamp(), 'outcome', $2::text
		) WHERE singleton AND revision = $1
			AND (drain->>'revision')::bigint = $1 AND drain->>'completed_at' IS NULL
	RETURNING desired->>'rollout_id', statement_timestamp(), drain
	`, revision, outcome)
}

func checkUpdate(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("%w: desired revision changed", rollout.ErrConflict)
	}
	return nil
}
