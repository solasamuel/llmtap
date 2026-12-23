package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TC-259, the store's half: a judge-check result is a row of the run
// store's calibrations table, keyed by judge identity and prompt hash;
// the latest one for an identity is found, and another identity or
// another prompt version has none (AC14.6.4).
func TestCalibrations(t *testing.T) {
	runs, err := OpenRuns(ctx, filepath.Join(t.TempDir(), "runs.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runs.Close() }()
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	first := Calibration{Kind: CalibrationJudgeCheck, JudgeIdentity: "route:local serving qwen3.5-4b (q4.gguf)", JudgePromptHash: "aaaa", LabelsSHA256: "ffff", N: 14, Agreement: 9, CreatedAt: at}
	second := first
	second.Agreement, second.CreatedAt = 11, at.Add(time.Hour)
	for _, c := range []Calibration{second, first} { // not in time order
		if err := runs.SaveCalibration(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := runs.LatestCalibration(ctx, CalibrationJudgeCheck, first.JudgeIdentity, "aaaa")
	if err != nil || got.Agreement != 11 || got.N != 14 || !got.CreatedAt.Equal(second.CreatedAt) || got.LabelsSHA256 != "ffff" {
		t.Errorf("latest: %+v, %v", got, err)
	}
	for _, miss := range [][3]string{
		{CalibrationJudgeCheck, "route:local serving qwen3.5-4b (q8.gguf)", "aaaa"},
		{CalibrationJudgeCheck, first.JudgeIdentity, "bbbb"},
		{"attack-judge-check", first.JudgeIdentity, "aaaa"},
	} {
		if c, err := runs.LatestCalibration(ctx, miss[0], miss[1], miss[2]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%v: %+v, %v; want not found", miss, c, err)
		}
	}
	var n int
	if err := runs.db.r.QueryRowContext(ctx, `SELECT count(*) FROM calibrations WHERE kind = 'judge-check' AND kappa_label IS NULL AND confusion IS NULL`).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d rows, %v", n, err)
	}

	ro, err := OpenRuns(ctx, runs.db.path, ReadOnly)
	if err == nil {
		defer func() { _ = ro.Close() }()
		if err := ro.SaveCalibration(ctx, first); err == nil {
			t.Error("a read-only store took a calibration")
		}
	}
}

// A run keeps the notes made when its judge was settled, so that the
// report rendered later says what the report printed then said.
func TestRunNotesCanBeAdded(t *testing.T) {
	runs, err := OpenRuns(ctx, filepath.Join(t.TempDir(), "runs.db"), ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runs.Close() }()
	run, err := runs.CreateRun(ctx, Run{CaseIDs: []int64{1}, Compat: Compat{Notes: []string{"first"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"second", "second"} { // a note is kept once
		if err := runs.AddNote(ctx, run.ID, note); err != nil {
			t.Fatal(err)
		}
	}
	got, err := runs.Run(ctx, run.ID)
	if err != nil || len(got.Compat.Notes) != 2 || got.Compat.Notes[0] != "first" || got.Compat.Notes[1] != "second" {
		t.Errorf("notes %v, %v", got.Compat.Notes, err)
	}
	if err := runs.AddNote(ctx, "no-such-run", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a note on no run: %v", err)
	}
}
