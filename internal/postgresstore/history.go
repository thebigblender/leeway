package postgresstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/thebigblender/leeway/internal/rollout"
)

type Event struct {
	At        time.Time       `json:"at"`
	RolloutID string          `json:"rollout_id"`
	Revision  int64           `json:"revision"`
	Kind      string          `json:"kind"`
	Actor     string          `json:"actor"`
	Action    string          `json:"action"`
	Reason    string          `json:"reason,omitempty"`
	Detail    json.RawMessage `json:"detail,omitempty"`
}

// SetEventReporter is called once at startup. The reporter is best-effort
// observability. Postgres remains the authoritative audit log.
func (s *Store) SetEventReporter(report func(Event)) { s.report = report }

func (s *Store) transition(ctx context.Context, event Event, query string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, query, args...).Scan(&event.RolloutID, &event.At, &event.Detail)
	if errors.Is(err, sql.ErrNoRows) {
		return rollout.ErrConflict
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO rollout_events (at, rollout_id, revision, kind, actor, action, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)
	`, event.At, event.RolloutID, event.Revision, event.Kind, event.Actor, event.Action, event.Detail); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.report != nil {
		s.report(event)
	}
	return nil
}

// History combines earlier automatic decisions with the newer transition
// audit records. Results are bounded and ordered most recent first.
func (s *Store) History(ctx context.Context, rolloutID string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT at, rollout_id, revision, kind, actor, action, reason, detail FROM (
			SELECT at, rollout_id, revision, kind, actor, action, '' AS reason, detail
			FROM rollout_events WHERE $1 = '' OR rollout_id = $1
			UNION ALL
			SELECT (decision->>'at')::timestamptz, decision->>'rollout_id', revision,
				'decision', 'controller', decision->>'action', decision->>'reason', decision
			FROM rollout_decisions WHERE $1 = '' OR decision->>'rollout_id' = $1
		) AS events ORDER BY at DESC, revision DESC, kind DESC LIMIT 100
	`, rolloutID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.At, &e.RolloutID, &e.Revision, &e.Kind, &e.Actor, &e.Action, &e.Reason, &e.Detail); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}
