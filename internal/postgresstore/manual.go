package postgresstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/thebigblender/leeway/internal/rollout"
)

type Store struct {
	db *sql.DB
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
	var desired, confirmed []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT desired, confirmed, confirmed_at FROM rollout_state WHERE singleton
	`).Scan(&desired, &confirmed, &state.ConfirmedAt)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(desired, &state.Desired); err != nil {
		return state, err
	}
	if confirmed != nil {
		err = json.Unmarshal(confirmed, &state.Confirmed)
	}
	return state, err
}

func (s *Store) SaveDesired(ctx context.Context, previous int64, plan rollout.Plan) error {
	desired, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE rollout_state SET revision = $2, desired = $3::jsonb
		WHERE singleton AND revision = $1`, previous, plan.Revision, desired)
	return checkUpdate(result, err)
}

func (s *Store) Confirm(ctx context.Context, plan rollout.Plan) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE rollout_state SET confirmed = desired, confirmed_at = clock_timestamp()
		WHERE singleton AND revision = $1`, plan.Revision)
	return checkUpdate(result, err)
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
