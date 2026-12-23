package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/model"
	"github.com/solasamuel/llmtap/internal/redact"
	"github.com/solasamuel/llmtap/internal/store"
)

func (a *app) exportCmd() *cobra.Command {
	var output string
	var filters []string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export a store as deterministic JSONL fixtures",
		Long: `Export writes every case in the store, or with --filter every case that
matches, as one line of JSON, sorted so that two stores holding the same
cases produce the same file. The file is text:
it can be reviewed, diffed and merged, and ` + "`llmtap import`" + ` turns it back
into a store.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			var f store.Filter
			if err := applyFilters(&f, filters, time.Now()); err != nil {
				return err
			}
			g, err := a.readGolden(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = g.Close() }()
			if output == "" {
				w := bufio.NewWriter(a.stdout)
				if _, err := g.ExportOf(cmd.Context(), w, f); err != nil {
					return err
				}
				return w.Flush()
			}
			// Write beside the target and rename, so a failed export never
			// leaves half a fixture file where a whole one was.
			tmp, err := os.CreateTemp(filepath.Dir(output), ".llmtap-export-*")
			if err != nil {
				return exit.Usagef("--output: %v", cause(err))
			}
			defer func() { _ = os.Remove(tmp.Name()) }()
			w := bufio.NewWriter(tmp)
			n, err := g.ExportOf(cmd.Context(), w, f)
			if err == nil {
				err = w.Flush()
			}
			if cerr := tmp.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = os.Chmod(tmp.Name(), 0o644) //nolint:gosec // fixtures are meant to be committed and read
			}
			if err == nil {
				err = os.Rename(tmp.Name(), output)
			}
			if err != nil {
				return fmt.Errorf("export to %s: %w", output, err)
			}
			fmt.Fprintf(a.stderr, "llmtap: exported %d cases from %s to %s\n", n, a.cfg.Store, output)
			return nil
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to export")
	filterFlag(cmd.Flags(), &filters)
	cmd.Flags().StringVarP(&output, "output", "o", "", "file to write (default: standard output)")
	return cmd
}

// cause strips the operation and path from a file error, which the caller
// names itself.
func cause(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func (a *app) importCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import FILE",
		Short: "Import JSONL fixtures into a store",
		Long: `Import reads a file written by ` + "`llmtap export`" + ` into a store, creating the
store if there is none. Cases already in the store are left as they are, so
importing a file twice changes nothing the second time.

Every case goes through redaction again on the way in, with the rules in
force now. A file is text and someone may have edited it; nothing in it is
trusted to be redacted already.

A file that cannot be read in full imports nothing.`,
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if a.cfg.Store == "" {
				return errRequired("store")
			}
			f, err := os.Open(args[0])
			if err != nil {
				return exit.Usagef("%s: %v", args[0], cause(err))
			}
			defer func() { _ = f.Close() }()
			engine, _, err := a.newEngine()
			if err != nil {
				return err
			}
			cases, found, err := readFixtures(f, engine)
			if err != nil {
				return exit.Runtimef("%s: %v; nothing was imported", args[0], err)
			}
			// Only now, with every line read and redacted, is the store touched.
			g, err := store.OpenGolden(cmd.Context(), a.cfg.Store, store.ReadWrite)
			if err != nil {
				return err
			}
			stats, err := g.ImportCases(cmd.Context(), cases)
			if cerr := g.Close(); err == nil && cerr != nil {
				err = fmt.Errorf("closing %s: %w", a.cfg.Store, cerr)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(a.stderr, "llmtap: imported %s into %s: %d added, %d already there\n", args[0], a.cfg.Store, stats.Added, stats.Existing)
			if found.Total() > 0 {
				fmt.Fprintf(a.stderr, "llmtap: redacted on the way in: %s\n", found)
			}
			return nil
		}),
	}
	bind(cmd.Flags(), "store", "store", "golden store to import into")
	return cmd
}

// readFixtures reads exported cases, one per line, and puts each through
// redaction. Errors name the line and never quote it.
func readFixtures(r io.Reader, engine *redact.Engine) ([]redact.Redacted, redact.Findings, error) {
	var out []redact.Redacted
	found := redact.Findings{}
	br := bufio.NewReader(r)
	for n := 1; ; n++ {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, nil, fmt.Errorf("line %d: %w", n, readErr)
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			var c model.Case
			if err := json.Unmarshal(line, &c); err != nil {
				return nil, nil, fmt.Errorf("line %d is not an exported case", n)
			}
			c.ID = 0 // row ids belong to the store the case came from
			red, err := engine.Apply(c)
			if err != nil {
				return nil, nil, fmt.Errorf("line %d: %w", n, err)
			}
			found.Add(red.Findings())
			out = append(out, red)
		}
		if readErr == io.EOF {
			return out, found, nil
		}
	}
}
