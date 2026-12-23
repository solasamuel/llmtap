package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// CalibrationJudgeCheck is the kind of a calibration made by
// `llmtap judge-check`: agreement with the labelled pairs.
const CalibrationJudgeCheck = "judge-check"

// Calibration is one measurement of a judge.
type Calibration struct {
	Kind string
	// JudgeIdentity is provider:model, or route:NAME with what the route
	// was serving when it was measured.
	JudgeIdentity   string
	JudgePromptHash string
	LabelsSHA256    string // the labels it was measured against
	N               int    // labelled items
	Agreement       int    // judge-check: items the judge agreed on
	CreatedAt       time.Time
}

// SaveCalibration adds a calibration. Nothing is replaced: the latest
// one for a judge and prompt version is the one in force.
func (r *Runs) SaveCalibration(ctx context.Context, c Calibration) error {
	if r.db.w == nil {
		return errReadOnly
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now()
	}
	_, err := r.db.w.ExecContext(ctx, `INSERT INTO calibrations (kind, judge_identity, judge_prompt_hash, labels_sha256, n, agreement, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`, c.Kind, c.JudgeIdentity, c.JudgePromptHash, c.LabelsSHA256, c.N, c.Agreement, formatTime(c.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: save the calibration of %s: %w", c.JudgeIdentity, err)
	}
	return nil
}

const selectCalibration = `SELECT kind, judge_identity, judge_prompt_hash, labels_sha256, n, coalesce(agreement, 0), created_at FROM calibrations`

func scanCalibration(s interface{ Scan(...any) error }) (Calibration, error) {
	var c Calibration
	var at string
	if err := s.Scan(&c.Kind, &c.JudgeIdentity, &c.JudgePromptHash, &c.LabelsSHA256, &c.N, &c.Agreement, &at); err != nil {
		return Calibration{}, err
	}
	var err error
	c.CreatedAt, err = parseTime(at)
	return c, err
}

// LatestCalibration returns the most recent calibration of a kind for a
// judge identity and prompt version, or ErrNotFound when it was never
// measured.
func (r *Runs) LatestCalibration(ctx context.Context, kind, identity, promptHash string) (Calibration, error) {
	c, err := scanCalibration(r.db.r.QueryRowContext(ctx, selectCalibration+
		` WHERE kind = ? AND judge_identity = ? AND judge_prompt_hash = ? ORDER BY created_at DESC LIMIT 1`, kind, identity, promptHash))
	if errors.Is(err, sql.ErrNoRows) {
		return Calibration{}, fmt.Errorf("calibration of %s: %w", identity, ErrNotFound)
	}
	return c, err
}

// Calibrations lists every calibration, oldest first.
func (r *Runs) Calibrations(ctx context.Context) ([]Calibration, error) {
	rows, err := r.db.r.QueryContext(ctx, selectCalibration+` ORDER BY created_at, judge_identity`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Calibration
	for rows.Next() {
		c, err := scanCalibration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddNote adds a note to a run: something about how it was carried out
// that its report should say whenever it is rendered. A note the run
// already has is not added again.
func (r *Runs) AddNote(ctx context.Context, id, note string) error {
	if r.db.w == nil {
		return errReadOnly
	}
	tx, err := r.db.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var stored string
	err = tx.QueryRowContext(ctx, `SELECT compat FROM runs WHERE id = ?`, id).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("run %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return err
	}
	var compat Compat
	if stored != "" {
		if err := json.Unmarshal([]byte(stored), &compat); err != nil {
			return fmt.Errorf("run %s: compat: %w", id, err)
		}
	}
	if slices.Contains(compat.Notes, note) {
		return nil
	}
	compat.Notes = append(compat.Notes, note)
	b, err := json.Marshal(compat)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET compat = ? WHERE id = ?`, string(b), id); err != nil {
		return fmt.Errorf("store: add a note to run %s: %w", id, err)
	}
	return tx.Commit()
}
