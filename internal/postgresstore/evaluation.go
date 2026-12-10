package postgresstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/thebigblender/leeway/internal/rollout"
)

// SaveDecision records evidence and any ensuing route intent together.
func (s *Store) SaveDecision(ctx context.Context, decision rollout.Decision, next *rollout.Plan) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var revision int64
	err = tx.QueryRowContext(ctx, `
		SELECT revision FROM rollout_state
		WHERE singleton AND revision = $1 AND (confirmed->>'revision')::bigint = $2
		FOR UPDATE`, decision.Revision, decision.ConfirmedRevision).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return rollout.ErrConflict
	}
	if err != nil {
		return err
	}
	record, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO rollout_decisions (revision, decision) VALUES ($1, $2::jsonb)
	`, revision, record); err != nil {
		return err
	}
	if next != nil {
		desired, err := json.Marshal(next)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE rollout_state SET revision = $2, desired = $3::jsonb
			WHERE singleton AND revision = $1`, revision, next.Revision, desired)
		if err := checkUpdate(result, err); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.report != nil {
		s.report(Event{At: decision.At, RolloutID: decision.RolloutID, Revision: decision.Revision,
			Kind: "decision", Actor: "controller", Action: string(decision.Action), Reason: decision.Reason})
	}
	return nil
}
