// Package cli wires llmtap's commands. It parses flags and delegates; it
// holds no domain logic.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"sync"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/solasamuel/llmtap/internal/config"
	"github.com/solasamuel/llmtap/internal/exit"
	"github.com/solasamuel/llmtap/internal/logging"
)

// Build information, set with -ldflags "-X ...".
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// app carries what commands share.
type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	env            func(string) (string, bool)
	// claude is the Claude API credential, once it has been looked for.
	claude *credential
	// versionHeaders are the --anthropic-version and --anthropic-beta
	// overrides of a replay.
	versionHeaders http.Header
	// routeFlag is the --route of a replay: the route every case is sent
	// through, whatever route it was captured on.
	routeFlag string
	// probes are the llama-server routes asked about themselves so far.
	probeMu sync.Mutex
	probes  map[string]*routeProbe
	cfg     *config.Config
	log     *slog.Logger
}

// errDone ends a command early with success, e.g. after --print-config.
var errDone = errors.New("done")

// configKey is the flag annotation naming the config key a flag sets.
const configKey = "llmtap_config_key"

// noConfig marks commands that must work even when the configuration is broken.
const noConfig = "llmtap_no_config"

// bind marks a flag as the command-line layer for a config key. The flag's
// own default is never used: config.Default is the single source of defaults.
func bind(fs *pflag.FlagSet, flag, key, usage string) {
	fs.String(flag, "", usage)
	_ = fs.SetAnnotation(flag, configKey, []string{key})
}

// negate marks a boolean flag that sets its config key to the opposite of
// the flag's value, as --no-dedup does for capture.dedup.
const negate = "llmtap_negate"

// bindNot is bind for a boolean flag that turns a config key off.
func bindNot(fs *pflag.FlagSet, flag, key, usage string) {
	fs.Bool(flag, false, usage)
	_ = fs.SetAnnotation(flag, configKey, []string{key})
	_ = fs.SetAnnotation(flag, negate, []string{"true"})
}

// Run executes llmtap with args and returns the process exit code. Reports go
// to stdout; diagnostics go to stderr. Cancelling ctx stops the running
// command, which is how SIGINT and SIGTERM are delivered.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, env func(string) (string, bool)) int {
	return RunIO(ctx, args, os.Stdin, stdout, stderr, env)
}

// RunIO is Run with the standard input named. Only `llmtap mcp` reads it.
func RunIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) (string, bool)) int {
	a := &app{stdin: stdin, stdout: stdout, stderr: stderr, env: env}
	root := a.rootCmd()
	root.SetArgs(args)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil || errors.Is(err, errDone) {
		return exit.OK
	}
	// Commands classify their own errors (see runE). Anything unclassified
	// came from cobra's flag and argument parsing.
	if _, ok := exit.KindOf(err); !ok {
		err = exit.WithKind(exit.KindUsage, err)
	}
	fmt.Fprintf(stderr, "llmtap: %v\n", err)
	if exit.Code(err) == exit.Usage {
		fmt.Fprintf(stderr, "\n%s", cmd.UsageString())
	}
	return exit.Code(err)
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "llmtap",
		Short:         "Capture your real LLM traffic and turn it into a regression suite",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	pf := root.PersistentFlags()
	pf.String("config", "", "config file (default ./llmtap.yaml if present; env LLMTAP_CONFIG)")
	pf.Bool("print-config", false, "print the effective configuration and exit")
	bind(pf, "state-dir", "state_dir", "directory for the redaction salt and run store (default .llmtap)")
	bind(pf, "log-level", "log.level", "debug, info, warn or error (default info)")
	bind(pf, "log-format", "log.format", "text or json (default text)")
	root.PersistentPreRunE = a.loadConfig
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)

	root.AddCommand(
		a.recordCmd(),
		a.replayCmd(),
		a.casesCmd(),
		a.servedCmd(),
		a.promptsCmd(),
		a.agentsCmd(),
		a.statsCmd(),
		a.exportCmd(),
		a.importCmd(),
		stub("scan", "Re-check a store against the current redaction rules", "M4"),
		a.runsCmd(),
		a.judgeCheckCmd(),
		a.judgeCmd(),
		a.reportCmd(),
		a.mcpCmd(),
		a.versionCmd(),
	)
	return root
}

// runE adapts a command body so that every error it returns has a kind. An
// unclassified error from command code is a runtime failure.
func runE(fn func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := fn(cmd, args)
		if err == nil {
			return nil
		}
		if _, ok := exit.KindOf(err); ok {
			return err
		}
		if errors.Is(err, context.Canceled) {
			return exit.Runtimef("interrupted")
		}
		return exit.WithKind(exit.KindRuntime, err)
	}
}

// stub is a command whose implementation lands in a later milestone.
func stub(name, short, milestone string) *cobra.Command {
	return &cobra.Command{
		Use:   name,
		Short: short,
		RunE: runE(func(*cobra.Command, []string) error {
			return exit.Runtimef("%s is not implemented yet (planned for %s)", name, milestone)
		}),
	}
}

// loadConfig resolves the configuration before any command body runs, so an
// invalid configuration fails before any work starts.
func (a *app) loadConfig(cmd *cobra.Command, _ []string) error {
	if _, skip := cmd.Annotations[noConfig]; skip || cmd.Name() == "help" {
		return nil
	}
	flags := map[string]string{}
	cmd.Flags().Visit(func(f *pflag.Flag) { // Visit sees only flags the user set
		if keys := f.Annotations[configKey]; len(keys) == 1 {
			v := f.Value.String()
			if _, not := f.Annotations[negate]; not {
				set, _ := strconv.ParseBool(v)
				v = strconv.FormatBool(!set)
			}
			flags[keys[0]] = v
		}
	})
	file, _ := cmd.Flags().GetString("config")
	cfg, err := config.Load(config.Options{File: file, Env: a.env, Flags: flags})
	if err != nil {
		return err
	}
	a.cfg = cfg
	// Validate has already checked level and format, so this cannot fail
	// for a reason the user can fix.
	if a.log, err = logging.New(a.stderr, cfg.Log.Level, cfg.Log.Format); err != nil {
		return exit.WithKind(exit.KindRuntime, err)
	}
	if show, _ := cmd.Flags().GetBool("print-config"); show {
		if err := cfg.Print(a.stdout); err != nil {
			return exit.WithKind(exit.KindRuntime, err)
		}
		return errDone
	}
	return nil
}

func (a *app) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "version",
		Short:       "Print the llmtap version",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{noConfig: ""},
		RunE: runE(func(*cobra.Command, []string) error {
			info, _ := debug.ReadBuildInfo()
			version, commit, date := buildIdentity(Version, Commit, Date, info)
			fmt.Fprintf(a.stdout, "llmtap %s (commit %s, built %s)\n", version, commit, date)
			return nil
		}),
	}
}

// errRequired reports a setting that the command needs and no layer supplied.
func errRequired(key string) error {
	return exit.Usagef("--%s is required (or set %s, or %s: in llmtap.yaml)", key, config.EnvName(key), key)
}

// buildIdentity is what `llmtap version` prints. A release build is
// stamped with -ldflags and keeps those values. A binary from `go install`
// or a plain `go build` is not, so the module version and the commit are
// read from the build information Go embeds.
func buildIdentity(version, commit, date string, info *debug.BuildInfo) (string, string, string) {
	if version != "dev" || info == nil {
		return version, commit, date
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		version = v
	}
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			commit = s.Value[:min(7, len(s.Value))]
		case "vcs.time":
			date = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if dirty && commit != "none" {
		commit += "-dirty"
	}
	return version, commit, date
}
