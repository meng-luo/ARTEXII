package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrMainSessionNotFound = errors.New("主 Agent 会话不存在或已删除")
	ErrMainTurnNotFound    = errors.New("没有可回退的对话")
	ErrMainTurnChanged     = errors.New("最新一轮已变化，请刷新后重试")
)

type MainSession struct {
	Seq             int       `json:"seq"`
	CreatedAt       time.Time `json:"created_at"`
	LastTurn        int64     `json:"last_turn,omitempty"`
	ContextRevision int64     `json:"-"`
}

const mainSessionsQuery = `SELECT seq, created_at, context_revision FROM main_sessions
WHERE exploration_id=$1 AND deleted_at IS NULL
UNION ALL
SELECT 0, '0001-01-01'::timestamptz, 0 WHERE NOT EXISTS
 (SELECT 1 FROM main_sessions WHERE exploration_id=$1 AND seq=0)`

func (s *ExplorationStore) CurrentMainSeg() (int, error) {
	m, err := s.MainSession(nil)
	return m.Seq, err
}

// MainSession resolves nil to the newest live session.
func (s *ExplorationStore) MainSession(seq *int) (MainSession, error) {
	var m MainSession
	err := s.db.QueryRow(`SELECT * FROM (`+mainSessionsQuery+`) sessions
WHERE ($2::integer IS NULL OR seq=$2) ORDER BY seq DESC LIMIT 1`, s.expID, seq).
		Scan(&m.Seq, &m.CreatedAt, &m.ContextRevision)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMainSessionNotFound
	}
	return m, err
}

type mainSessionQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func listMainSessions(ctx context.Context, q mainSessionQuerier, expID int64) ([]MainSession, error) {
	rows, err := q.QueryContext(ctx, `SELECT seq, sessions.created_at, context_revision, COALESCE(turn.id,0)
FROM (`+mainSessionsQuery+`) sessions LEFT JOIN LATERAL (
 SELECT id FROM activity WHERE exploration_id=$1 AND worker='mainagent' AND kind='user'
 AND (main_seg=sessions.seq OR (sessions.seq=0 AND main_seg IS NULL)) ORDER BY id DESC LIMIT 1
) turn ON true ORDER BY seq DESC`, expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MainSession{}
	for rows.Next() {
		var m MainSession
		if err := rows.Scan(&m.Seq, &m.CreatedAt, &m.ContextRevision, &m.LastTurn); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *ExplorationStore) ListMainSessions() ([]MainSession, error) {
	return listMainSessions(context.Background(), s.db, s.expID)
}

func insertMainSession(ctx context.Context, tx *sql.Tx, expID int64) (MainSession, error) {
	var m MainSession
	err := tx.QueryRowContext(ctx, `
INSERT INTO main_sessions(exploration_id, seq)
VALUES ($1, COALESCE((SELECT MAX(seq) FROM main_sessions WHERE exploration_id=$1),0)+1)
RETURNING seq, created_at`, expID).Scan(&m.Seq, &m.CreatedAt)
	return m, err
}

func (s *ExplorationStore) lockMainSessions(ctx context.Context, tx *sql.Tx) error {
	var id int64
	// FOR NO KEY UPDATE serializes edits without blocking other agents' FK inserts.
	return tx.QueryRowContext(ctx, `SELECT id FROM explorations WHERE id=$1 FOR NO KEY UPDATE`, s.expID).Scan(&id)
}

func (s *ExplorationStore) NewMainSession() (MainSession, error) {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MainSession{}, err
	}
	defer tx.Rollback()
	if err := s.lockMainSessions(ctx, tx); err != nil {
		return MainSession{}, err
	}
	m, err := insertMainSession(ctx, tx, s.expID)
	if err != nil {
		return m, err
	}
	return m, tx.Commit()
}

type MainTurn struct {
	ID        int64
	Summary   string
	CreatedAt time.Time
	Metadata  json.RawMessage
}

type MainSessionChange struct {
	Sessions    []MainSession `json:"sessions"`
	RemovedFrom int64         `json:"removed_from,omitempty"`
	RemovedTo   int64         `json:"removed_to,omitempty"`
}

// EditMainSession deletes a session or rewinds the last user turn and all of its
// steps. stage writes the replacement transcript under the new revision before
// it becomes visible to the model. The caller must keep chat admission closed.
func (s *ExplorationStore) EditMainSession(ctx context.Context, seq int, deleteSession bool, expectedTurn int64, sideKey string, stage func(MainSession, MainTurn) error) (MainSessionChange, error) {
	var change MainSessionChange
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return change, err
	}
	defer tx.Rollback()
	if err := s.lockMainSessions(ctx, tx); err != nil {
		return change, err
	}
	m := MainSession{Seq: seq}
	err = tx.QueryRowContext(ctx, `SELECT created_at, context_revision FROM (`+mainSessionsQuery+`) sessions WHERE seq=$2`,
		s.expID, seq).Scan(&m.CreatedAt, &m.ContextRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return change, ErrMainSessionNotFound
	}
	if err != nil {
		return change, err
	}
	const filter = `exploration_id=$1 AND worker='mainagent' AND COALESCE(main_seg,0)=$2`
	if deleteSession {
		_, err = tx.ExecContext(ctx, `INSERT INTO main_sessions(exploration_id, seq, deleted_at)
VALUES($1,$2,now()) ON CONFLICT(exploration_id,seq) DO UPDATE SET deleted_at=now()`, s.expID, seq)
	} else {
		var turn MainTurn
		err = tx.QueryRowContext(ctx, `SELECT id, COALESCE(summary,''), created_at, metadata FROM activity
WHERE `+filter+` AND kind='user' ORDER BY id DESC LIMIT 1`, s.expID, seq).
			Scan(&turn.ID, &turn.Summary, &turn.CreatedAt, &turn.Metadata)
		if errors.Is(err, sql.ErrNoRows) {
			return change, ErrMainTurnNotFound
		}
		if err != nil {
			return change, err
		}
		if expectedTurn > 0 && turn.ID != expectedTurn {
			return change, ErrMainTurnChanged
		}
		if err := stage(m, turn); err != nil {
			return change, err
		}
		change.RemovedFrom = turn.ID
		_, err = tx.ExecContext(ctx, `INSERT INTO main_sessions(exploration_id, seq, context_revision)
VALUES($1,$2,1) ON CONFLICT(exploration_id,seq) DO UPDATE SET context_revision=main_sessions.context_revision+1`, s.expID, seq)
	}
	if err != nil {
		return change, err
	}
	err = tx.QueryRowContext(ctx, `WITH removed AS (
 DELETE FROM activity WHERE `+filter+` AND id >= $3 RETURNING id
) SELECT COALESCE(MAX(id),0) FROM removed`, s.expID, seq, change.RemovedFrom).Scan(&change.RemovedTo)
	if err != nil {
		return change, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM side_question_sessions WHERE session_key=$1`, sideKey); err != nil {
		return change, err
	}
	change.Sessions, err = listMainSessions(ctx, tx, s.expID)
	if err != nil {
		return change, err
	}
	if len(change.Sessions) == 0 {
		replacement, err := insertMainSession(ctx, tx, s.expID)
		if err != nil {
			return change, err
		}
		change.Sessions = append(change.Sessions, replacement)
	}
	return change, tx.Commit()
}
