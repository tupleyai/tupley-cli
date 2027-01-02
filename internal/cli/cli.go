// Package cli is the command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupleyai/tupley-cli/internal/app"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/workspace"
)

// hookTimeout limits a save that the agent is waiting for.
const hookTimeout = 5 * time.Minute

type runner struct {
	app     *app.App
	version string
	json    bool
	ws      string
	root    config.Root
	in      io.Reader
	out     io.Writer
	err     io.Writer
	// In a hook, out is the log. agentOut is what the agent reads, and alertOut is
	// set to it if the hook command asks for the line at the end of a turn there.
	agentOut io.Writer
	alertOut io.Writer
}

// Main runs the command line and returns the exit code.
func Main(ctx context.Context, version string, agents []app.AgentAdapter, args []string, in io.Reader, out, errw io.Writer) int {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(errw, "tupley:", err)
		return 1
	}
	r := &runner{version: version, in: in, out: out, err: errw}
	r.app = &app.App{Home: home, Agents: agents, Warn: func(f string, a ...any) {
		fmt.Fprint(r.err, r.app.Redact(fmt.Sprintf("warning: "+f+"\n", a...)))
	}}
	if isHook(args) {
		r.hookMain(ctx, args)
		return 0
	}
	cmd := r.command()
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		if (errors.As(err, new(errDoctor)) || errors.As(err, new(errOutside))) && r.json {
			return 1 // the report says it all
		}
		if r.json {
			r.print(map[string]any{"error": map[string]string{"message": r.app.Redact(err.Error())}})
		} else {
			fmt.Fprintln(errw, "tupley:", r.app.Redact(err.Error()))
		}
		return 1
	}
	return 0
}

func (r *runner) print(v any) error {
	e := json.NewEncoder(r.out)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(v)
}

// workspace returns --workspace, or the workspace around the current directory.
func (r *runner) workspace() (string, error) {
	if r.ws != "" {
		return filepath.Abs(r.ws)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return workspace.Find(cwd, r.app.Home), nil
}

func (r *runner) command() *cobra.Command {
	root := &cobra.Command{
		Use:           "tupley",
		Short:         "Undo for coding agents",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetIn(r.in)
	root.SetOut(r.out)
	root.SetErr(r.err)
	root.PersistentFlags().BoolVar(&r.json, "json", false, "print machine-readable output")
	root.PersistentFlags().StringVar(&r.ws, "workspace", "", "workspace directory (default: the git root, else the current directory)")
	root.AddCommand(r.initCmd(), r.undoCmd(), r.rewindCmd(), r.recoverCmd(), r.historyCmd(), r.reviewCmd(), r.sizeCmd(), r.saveCmd(), r.restoreCmd(), r.logCmd(), r.diffCmd(), r.forkCmd(), r.sessionsCmd(),
		r.statusCmd(), r.loginCmd(), r.hooksCmd(), r.doctorCmd(), r.versionCmd())
	return root
}

// rootFlags adds the flags that choose where sessions are stored.
func (r *runner) rootFlags(c *cobra.Command) {
	setRoot := func(s string) { r.root.Root = s }
	c.Flags().Func("bucket", "store in s3://bucket/prefix", func(s string) error {
		if !strings.HasPrefix(s, "s3://") {
			return errors.New("want s3://bucket/prefix")
		}
		setRoot(s)
		return nil
	})
	c.Flags().Func("dir", "store in a local directory", func(s string) error {
		p, err := filepath.Abs(strings.TrimPrefix(s, "file://"))
		setRoot(p)
		return err
	})
	c.Flags().BoolFunc("cloud", "store in Tupley Cloud", func(string) error { setRoot(config.CloudRoot); return nil })
	c.MarkFlagsMutuallyExclusive("bucket", "dir", "cloud")
	c.Flags().StringVar(&r.root.Endpoint, "endpoint", "", "endpoint of an S3-compatible service, e.g. https://host")
	c.Flags().StringVar(&r.root.Region, "region", "", "bucket region")
}

// printNotSaved says what the steps of this workspace leave out, so that nobody
// finds out when it is needed.
func (r *runner) printNotSaved(res app.InitResult) {
	switch {
	case res.SecretsSaved && res.LocalStore:
		fmt.Fprintln(r.out, "- secret files such as .env are saved too, because the steps stay on this machine (--no-secrets leaves them out)")
	case res.SecretsSaved:
		fmt.Fprintln(r.out, "- secret files such as .env are saved too")
	case len(res.SkippedSecrets) > 0:
		fmt.Fprintf(r.out, "- not saved, so undo cannot bring them back: %s (secret files; `tupley init --include-secrets` saves them)\n", brief(res.SkippedSecrets))
	default:
		fmt.Fprintln(r.out, "- secret files such as .env are not saved, so undo cannot bring them back (`tupley init --include-secrets` saves them)")
	}
	if len(res.IgnoredDirs) > 0 {
		fmt.Fprintf(r.out, "- never saved: %s (.tupleyignore changes that)\n", strings.Join(res.IgnoredDirs, ", "))
	}
}

func tupleyBin() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func (r *runner) initCmd() *cobra.Command {
	var o app.InitOptions
	var state []string
	var secrets, noSecrets bool
	c := &cobra.Command{
		Use: "init", Short: "Connect a workspace to a new or existing session", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) (err error) {
			if o.Workspace, err = r.workspace(); err != nil {
				return err
			}
			if o.StatePaths, err = app.ParseStatePaths(state); err != nil {
				return err
			}
			if o.TupleyBin, err = tupleyBin(); err != nil {
				return err
			}
			if o.Session == "" {
				o.Session = os.Getenv("TUPLEY_SESSION")
			}
			o.Root = r.root
			switch {
			case secrets && noSecrets:
				return errors.New("--include-secrets and --no-secrets exclude each other")
			case secrets:
				o.Secrets = config.SecretsSave
			case noSecrets:
				o.Secrets = config.SecretsSkip
			}
			res, err := r.app.Init(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(res)
			}
			fmt.Fprintf(r.out, "%s is ready\n  workspace  %s\n  storage    %s\n  agent      %s\n", res.Session, res.Workspace, res.Root, res.Agent)
			if res.HeadStep > res.Baseline {
				fmt.Fprintf(r.out, "  continues after step %d\n", res.HeadStep)
			}
			for _, ch := range res.Changes {
				fmt.Fprintf(r.out, "- %s\n", ch)
			}
			if res.HookNotice != "" {
				fmt.Fprintln(r.out, res.HookNotice)
			}
			if !res.Hooks {
				fmt.Fprintln(r.out, "- no agent hook installed: call `tupley save` yourself, or `tupley save --hook` from your own tooling")
			}
			r.printNotSaved(res)
			if res.LocalStore {
				disk, bucket := app.StoreElsewhere()
				fmt.Fprintf(r.out, `
Everything stays on this machine, in ~/.tupley/store. It is encrypted, but the key
is next to it (~/.tupley/store.key), so that does not protect it from someone who
can use your account.

If your home directory is deleted or its disk fails, these steps are gone too. To
store them on another disk or in your own bucket, begin a new history there, in this
workspace, with one of
  %s
  %s
It prints a passphrase to keep, and saves files such as .env only with
--include-secrets. Steps made so far stay in ~/.tupley/store.
`, disk, bucket)
			}
			if res.Hooks {
				fmt.Fprint(r.out, `
Use your agent as usual: every tool call becomes a step. Then:
  tupley log          list the steps
  tupley undo         take back the last tool call, files and conversation
  tupley rewind <n>   go back to step n
`)
			}
			if res.Passphrase != "" {
				fmt.Fprintf(r.out, `
Passphrase (shown once): %s

Everything is encrypted with it. It is stored in this workspace only
(.tupley/config.json), so keep a copy outside the sandbox: without it nobody can
restore this session on another machine. Better: set TUPLEY_PASSPHRASE in the
sandbox environment before running init.
`, res.Passphrase)
			}
			return nil
		},
	}
	r.rootFlags(c)
	c.Flags().StringVar(&o.Agent, "agent", "", "agent name (default: detect)")
	c.Flags().StringVar(&o.Session, "session", "", "attach to this existing session")
	c.Flags().BoolVar(&o.NoHooks, "no-hooks", false, "do not install the agent hook")
	c.Flags().BoolVar(&secrets, "include-secrets", false, "save secret files such as .env in every step (the default only in ~/.tupley/store)")
	c.Flags().BoolVar(&noSecrets, "no-secrets", false, "never save secret files such as .env")
	c.Flags().StringArrayVar(&state, "state-path", nil, "also save this file or directory, as name=/absolute/path (repeatable)")
	return c
}

func (r *runner) saveCmd() *cobra.Command {
	var req app.Request
	var state []string
	var hook, async, drain, alert bool
	var from string
	c := &cobra.Command{
		Use: "save", Short: "Save a step", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			if drain {
				return r.drain(c.Context(), ws)
			}
			if req.StatePaths, err = app.ParseStatePaths(state); err != nil {
				return err
			}
			if req.Trigger != "tool" && req.Trigger != "stop" && req.Trigger != "manual" {
				return fmt.Errorf("invalid --trigger %q: want tool, stop or manual", req.Trigger)
			}
			if hook {
				if from != "" {
					r.app.HookAgent = from
				}
				if alert {
					r.alertOut = r.agentOut
				}
				return r.hook(c.Context(), ws, req, async)
			}
			if err := r.app.CheckReady(ws); err != nil {
				return err
			}
			if async {
				if err := app.Enqueue(ws, req); err != nil {
					return err
				}
				if err := r.spawnDrain(ws); err != nil {
					return err
				}
				if r.json {
					return r.print(map[string]bool{"queued": true})
				}
				fmt.Fprintln(r.out, "saving in the background; see `tupley status`")
				return nil
			}
			step, err := r.app.Save(c.Context(), ws, req)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(step)
			}
			fmt.Fprintf(r.out, "saved step %d: +%d ~%d -%d files, %s uploaded, %d ms\n", step.Step,
				step.Summary.Added, step.Summary.Modified, step.Summary.Deleted, size(step.Summary.BytesUploaded), step.DurationMs)
			if n := len(step.SkippedSecrets); n > 0 {
				fmt.Fprintf(r.out, "skipped %d secret file(s): %s (--include-secrets saves them now; `tupley init --include-secrets` in every step)\n", n, brief(step.SkippedSecrets))
			}
			if step.Summary.BytesUploaded >= largeStep {
				fmt.Fprintf(r.out, "this step added %s to the store; `tupley size` shows which paths do that\n", size(step.Summary.BytesUploaded))
			}
			return nil
		},
	}
	c.Flags().StringVar(&req.Trigger, "trigger", "manual", "tool, stop or manual")
	c.Flags().StringVar(&req.ToolName, "tool", "", "name of the tool that ran")
	c.Flags().BoolVar(&hook, "hook", false, "read the agent's hook payload on stdin; never fails, logs to ~/.tupley/logs")
	// A hook command that no shell reads cannot set variables or open descriptors,
	// so it says the same with flags. Windows hooks are written this way.
	c.Flags().StringVar(&from, "from", "", "with --hook: the agent that calls, as TUPLEY_HOOK_AGENT does")
	c.Flags().BoolVar(&alert, "alert", false, "with --hook: at the end of a turn, print the line for the agent on stdout")
	_ = c.Flags().MarkHidden("from")
	_ = c.Flags().MarkHidden("alert")
	c.Flags().BoolVar(&async, "async", false, "return at once and save in the background")
	c.Flags().BoolVar(&req.IncludeSecrets, "include-secrets", false, "also save files with secrets, such as .env and *.pem, in this step, and those of the agent state (the README has the list)")
	c.Flags().StringArrayVar(&state, "state-path", nil, "also save this file or directory, as name=/absolute/path (repeatable)")
	c.Flags().BoolVar(&drain, "drain", false, "save for the requests waiting in the queue")
	_ = c.Flags().MarkHidden("drain")
	return c
}

// isHook reports whether this is a call from an agent's hook.
func isHook(args []string) bool {
	return len(args) > 0 && args[0] == "save" && (slices.Contains(args, "--hook") || slices.Contains(args, "--hook=true"))
}

// hookMain runs a hook save. Whatever happens, the agent sees success and no
// output; problems go to the log.
func (r *runner) hookMain(ctx context.Context, args []string) {
	logw := io.Discard
	if f, err := r.app.OpenLog(); err == nil {
		defer f.Close()
		logw = f
	}
	r.agentOut = r.out
	r.out, r.err = &stamped{logw}, &stamped{logw}
	defer func() {
		if p := recover(); p != nil {
			fmt.Fprintf(r.err, "hook save crashed: %v\n", p)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	cmd := r.command()
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(r.err, "hook save failed: %s\n", r.app.Redact(err.Error()))
	}
}

type stamped struct{ w io.Writer }

func (s *stamped) Write(b []byte) (int, error) {
	_, err := fmt.Fprintf(s.w, "%s [%d] %s", time.Now().UTC().Format(time.RFC3339), os.Getpid(), b)
	return len(b), err
}

func (r *runner) hook(ctx context.Context, ws string, req app.Request, async bool) error {
	payload, err := io.ReadAll(io.LimitReader(r.in, 64<<20))
	if err != nil {
		return err
	}
	ws, req, err = r.app.HookRequest(ws, r.ws != "", payload, req)
	if errors.Is(err, app.ErrIgnoreEvent) {
		return nil
	}
	if err != nil {
		return err
	}
	if req.IsBefore() { // the agent is waiting, and it has to be now
		ctx, cancel := context.WithTimeout(ctx, app.BeforeTimeout)
		defer cancel()
		step, err := r.app.SaveBefore(ctx, ws, req)
		if step != nil {
			fmt.Fprintf(r.out, "%s: saved step %d %s, %s uploaded, %d ms\n", step.SessionID, step.Step, step.Note, size(step.Summary.BytesUploaded), step.DurationMs)
		}
		return err
	}
	if err := app.Enqueue(ws, req); err != nil {
		return err
	}
	if async {
		return r.spawnDrain(ws)
	}
	if err := r.drain(ctx, ws); err != nil || req.Trigger != "stop" {
		return err
	}
	return r.alert(ctx, ws, req)
}

// alert tells the user through the agent which files are gone, if the workspace asks
// for that. It has its own descriptor, because agents read all of stdout as JSON.
func (r *runner) alert(ctx context.Context, ws string, req app.Request) error {
	to := alertDescriptor()
	if to == nil && r.alertOut != nil {
		to = nopCloser{r.alertOut}
	}
	if to == nil {
		return nil
	}
	defer to.Close()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	line, err := r.app.TurnAlert(ctx, ws, req)
	if err != nil {
		return fmt.Errorf("alert: %w", err)
	}
	if line == "" {
		return nil
	}
	fmt.Fprintln(r.out, line)
	enc := json.NewEncoder(to)
	enc.SetEscapeHTML(false)
	return enc.Encode(map[string]string{"systemMessage": line})
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func (r *runner) drain(ctx context.Context, ws string) error {
	steps, err := r.app.Drain(ctx, ws)
	for _, s := range steps {
		fmt.Fprintf(r.out, "%s: saved step %d for %d request(s), %s uploaded, %d ms\n", s.SessionID, s.Step, s.Coalesced, size(s.Summary.BytesUploaded), s.DurationMs)
	}
	return err
}

// spawnDrain starts a process that outlives this one and empties the queue.
func (r *runner) spawnDrain(ws string) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := r.app.OpenLog()
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(bin, "save", "--drain", "--workspace", ws)
	cmd.Dir = ws
	cmd.Stdout, cmd.Stderr = logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (r *runner) restoreCmd() *cobra.Command {
	var o app.RestoreOptions
	var state []string
	var printResume bool
	c := &cobra.Command{
		Use: "restore <sessionId>", Short: "Restore a step into a workspace", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) (err error) {
			o.Session, o.Root = args[0], r.root
			// Not the git root: restoring into a parent directory by surprise
			// would be worse than asking for --workspace.
			if o.Workspace, err = filepath.Abs(r.ws); err != nil {
				return err
			}
			if o.StatePaths, err = app.ParseStatePaths(state); err != nil {
				return err
			}
			if o.TupleyBin, err = tupleyBin(); err != nil {
				return err
			}
			o.Output = r.err
			res, err := r.app.Restore(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(res)
			}
			resume := ""
			if len(res.ResumeCommand) > 0 {
				resume = "cd " + app.ShellQuote([]string{res.Workspace}) + app.ShellThen() + app.ShellQuote(res.ResumeCommand)
			}
			w := r.out
			if printResume {
				if resume == "" {
					return fmt.Errorf("the files are restored, but step %d has no agent session to resume (agent %q)", res.Step, res.Agent)
				}
				w = r.err
			}
			fmt.Fprintf(w, "restored %s step %d into %s\n", res.Session, res.Step, res.Workspace)
			for n, p := range res.StatePaths {
				fmt.Fprintf(w, "  state %s -> %s\n", n, p)
			}
			if res.Step < res.HeadStep {
				fmt.Fprintf(w, "the session is at step %d; the next save here becomes step %d (use `tupley fork` to branch instead)\n", res.HeadStep, res.HeadStep+1)
			}
			if len(res.SkippedSecrets) > 0 {
				fmt.Fprintf(w, "not in the checkpoint, add them yourself: %s\n", brief(res.SkippedSecrets))
			}
			r.printNotWritten(w, res.NotWritten, res.Step)
			if res.Hooks {
				fmt.Fprintln(w, "installed the agent hook")
			}
			if res.HookNotice != "" {
				fmt.Fprintln(w, res.HookNotice)
			}
			for _, cmd := range res.InstallCommands {
				if res.Installed {
					fmt.Fprintf(w, "ran: %s\n", app.ShellQuote(cmd))
				} else {
					fmt.Fprintf(w, "install dependencies with: %s (or restore with --install)\n", app.ShellQuote(cmd))
				}
			}
			if res.ConversationNote != "" {
				fmt.Fprintln(w, "note: "+res.ConversationNote)
			}
			switch {
			case printResume:
				fmt.Fprintln(r.out, resume)
			case resume != "":
				fmt.Fprintf(w, "resume the agent with:\n  %s\n", resume)
			default:
				fmt.Fprintf(w, "no agent session to resume (agent %q)\n", res.Agent)
			}
			return nil
		},
	}
	r.rootFlags(c)
	c.Flags().IntVar(&o.Step, "step", 0, "step to restore (default: the latest)")
	c.Flags().BoolVar(&o.Force, "force", false, "restore over a non-empty workspace and delete files that are not in the checkpoint")
	c.Flags().BoolVar(&o.Install, "install", false, "install dependencies from the lockfiles")
	c.Flags().BoolVar(&o.NoHooks, "no-hooks", false, "do not reinstall the agent hook")
	c.Flags().BoolVar(&printResume, "print-resume", false, "print only the resume command on stdout")
	c.Flags().StringArrayVar(&state, "state-path", nil, "restore a state path somewhere else, as name=/absolute/path (repeatable)")
	return c
}

func (r *runner) logCmd() *cobra.Command {
	limit := 0
	c := &cobra.Command{
		Use: "log [sessionId]", Short: "List steps, newest first", Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			steps, err := r.app.Log(c.Context(), ws, strings.Join(args, ""), r.root, limit)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(steps)
			}
			w := r.table("STEP", "AGE", "TRIGGER", "TOOL", "CHANGES", "GIT", "NOTE")
			for _, s := range steps {
				git := "-"
				if s.Git != nil {
					git = s.Git.Branch + "@" + s.Git.Head[:min(7, len(s.Git.Head))]
				}
				note := s.Note
				if s.RewoundFrom > 0 {
					note = fmt.Sprintf("rewound to step %d", s.RewoundFrom)
				}
				trigger := s.Trigger
				if s.Before() {
					trigger = "before"
				}
				row(w, s.Step, age(time.Since(s.CreatedAt)), trigger, dash(s.ToolName),
					fmt.Sprintf("+%d ~%d -%d", s.Summary.Added, s.Summary.Modified, s.Summary.Deleted), git, dash(note))
			}
			return w.Flush()
		},
	}
	r.rootFlags(c)
	c.Flags().IntVar(&limit, "limit", 50, "number of steps to show, 0 for all")
	return c
}

func (r *runner) diffCmd() *cobra.Command {
	c := &cobra.Command{
		Use: "diff <sessionId> <stepA> <stepB>", Short: "List workspace files that differ between two steps", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			from, err1 := strconv.Atoi(args[1])
			to, err2 := strconv.Atoi(args[2])
			if err1 != nil || err2 != nil {
				return errors.New("steps must be numbers")
			}
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			changes, err := r.app.Diff(c.Context(), ws, args[0], r.root, from, to)
			if err != nil {
				return err
			}
			if r.json {
				if changes == nil {
					return r.print([]string{})
				}
				return r.print(changes)
			}
			for _, ch := range changes {
				fmt.Fprintf(r.out, "%s %s\n", map[string]string{"added": "A", "modified": "M", "deleted": "D"}[ch.Kind], ch.Path)
			}
			return nil
		},
	}
	r.rootFlags(c)
	return c
}

func (r *runner) forkCmd() *cobra.Command {
	var o app.ForkOptions
	c := &cobra.Command{
		Use: "fork <sessionId>", Short: "Create a new session from a step", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) (err error) {
			o.Session, o.Root = args[0], r.root
			if o.Workspace, err = r.workspace(); err != nil {
				return err
			}
			res, err := r.app.Fork(c.Context(), o)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(res)
			}
			fmt.Fprintf(r.out, "created %s from %s step %d\nstart it in an empty directory with: tupley restore %s\n", res.Session, res.Parent.SessionID, res.Parent.Step, res.Session)
			return nil
		},
	}
	r.rootFlags(c)
	c.Flags().IntVar(&o.Step, "step", 0, "step to fork from (default: the latest)")
	return c
}

func (r *runner) sessionsCmd() *cobra.Command {
	c := &cobra.Command{
		Use: "sessions", Short: "List sessions in the configured storage", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			list, err := r.app.Sessions(c.Context(), ws, r.root)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(list)
			}
			w := r.table("SESSION", "AGENT", "STEP", "UPDATED", "WORKSPACE", "FORKED FROM")
			for _, s := range list {
				parent := "-"
				if s.Parent != nil {
					parent = fmt.Sprintf("%s:%d", s.Parent.SessionID, s.Parent.Step)
				}
				row(w, s.ID, s.Agent, s.HeadStep, stamp(s.UpdatedAt), s.WorkspacePath, parent)
			}
			return w.Flush()
		},
	}
	r.rootFlags(c)
	return c
}

func (r *runner) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use: "status", Short: "Show the configuration, the session and its latest step", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			s, err := r.app.Status(c.Context(), ws)
			if err != nil {
				return err
			}
			if r.json {
				return r.print(s)
			}
			fmt.Fprintf(r.out, "workspace   %s\n", s.Workspace)
			if !s.Configured {
				fmt.Fprintln(r.out, "not set up: run `tupley init`")
				return nil
			}
			hook := "not installed"
			if len(s.HookAgents) > 0 {
				hook = "installed"
				if len(s.HookAgents) > 1 {
					hook += " for " + strings.Join(s.HookAgents, " and ")
				}
			}
			fmt.Fprintf(r.out, "session     %s\nstorage     %s\nagent       %s (hook %s)\npassphrase  %s\n", s.Session, s.Root, s.Agent, hook, s.PassphraseSource)
			if s.Alerts {
				fmt.Fprintln(r.out, "alerts      on: a turn ends with a line if files that are not in Git disappeared (`tupley hooks install --no-alert` turns this off)")
			} else if s.AlertsOff {
				fmt.Fprintln(r.out, "alerts      off (`tupley hooks install --alert` turns them on)")
			}
			if s.SecretsSaved {
				fmt.Fprintln(r.out, "secrets     saved (.env and the like are in every step)")
			} else {
				fmt.Fprintln(r.out, "secrets     not saved (`tupley init --include-secrets` changes that)")
			}
			if s.Head == nil {
				fmt.Fprintln(r.out, "head        no steps yet")
			} else {
				fmt.Fprintf(r.out, "head        step %d, %s, by %s\n", s.Head.Step, stamp(s.Head.UpdatedAt), s.Head.Writer)
			}
			if s.OnDisk != nil && s.Head != nil {
				fmt.Fprintf(r.out, "on disk     %s for this session (`tupley size` shows which paths add to it)\n", size(*s.OnDisk))
			}
			if !s.Owner {
				fmt.Fprintln(r.out, "another workspace has saved to this session since: saves here will be refused")
			}
			if s.LastError != nil {
				fmt.Fprintf(r.out, "last save   FAILED %s: %s\n", stamp(s.LastError.At), s.LastError.Message)
			}
			if s.Waiting > 0 {
				fmt.Fprintf(r.out, "waiting     %d save request(s)\n", s.Waiting)
			}
			return nil
		},
	}
}

func (r *runner) loginCmd() *cobra.Command {
	var token string
	c := &cobra.Command{
		Use: "login", Short: "Store a Tupley Cloud API key", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if !strings.HasPrefix(token, "tup_") {
				return errors.New("pass your API key with --token tup_...")
			}
			if err := r.app.Login(token); err != nil {
				return err
			}
			if r.json {
				return r.print(map[string]bool{"stored": true})
			}
			fmt.Fprintln(r.out, "stored the API key in ~/.tupley/config.json; `tupley doctor --cloud` checks it")
			return nil
		},
	}
	c.Flags().StringVar(&token, "token", "", "API key")
	return c
}

func (r *runner) hooksCmd() *cobra.Command {
	c := &cobra.Command{Use: "hooks", Short: "Install or remove the agent hook"}
	for _, install := range []bool{true, false} {
		use := "install"
		if !install {
			use = "uninstall"
		}
		var name string
		var alert, noAlert bool
		sub := &cobra.Command{
			Use: use, Short: strings.ToUpper(use[:1]) + use[1:] + " the hooks that save a step for every tool call", Args: cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				ws, err := r.workspace()
				if err != nil {
					return err
				}
				bin, err := tupleyBin()
				if err != nil {
					return err
				}
				if alert {
					if err := r.app.CanAlert(ws, name); err != nil {
						return err
					}
				}
				agent, change, notice, err := r.app.Hooks(ws, name, bin, install)
				if err != nil {
					return err
				}
				if alert || noAlert {
					if err := r.app.SetAlerts(ws, alert); err != nil {
						return err
					}
					change += map[bool]string{true: "\nalerts are on: when a turn ends, the agent shows a line if files that are not in Git disappeared (--no-alert turns this off)",
						false: "\nalerts are off (--alert turns them on again)"}[alert]
				}
				if r.json {
					return r.print(map[string]any{"agent": agent, "hooksInstalled": install, "change": change, "hookNotice": notice})
				}
				fmt.Fprintln(r.out, change)
				if notice != "" {
					fmt.Fprintln(r.out, notice)
				}
				return nil
			},
		}
		sub.Flags().StringVar(&name, "agent", "", "agent name (default: the workspace's agent)")
		if install {
			sub.Flags().BoolVar(&alert, "alert", false, "show a line at the end of a turn if files that are not in Git disappeared; this is the default, and the flag turns it on again")
			sub.Flags().BoolVar(&noAlert, "no-alert", false, "do not show that line")
			sub.MarkFlagsMutuallyExclusive("alert", "no-alert")
		}
		c.AddCommand(sub)
	}
	return c
}

func (r *runner) doctorCmd() *cobra.Command {
	c := &cobra.Command{
		Use: "doctor", Short: "Check the configuration, credentials and write access", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ws, err := r.workspace()
			if err != nil {
				return err
			}
			checks := r.app.Doctor(c.Context(), ws, r.root)
			failed := 0
			for _, ch := range checks {
				if !ch.OK {
					failed++
				}
			}
			if r.json {
				if err := r.print(map[string]any{"ok": failed == 0, "checks": checks}); err != nil {
					return err
				}
			} else {
				for _, ch := range checks {
					mark := "ok  "
					if !ch.OK {
						mark = "FAIL"
					}
					fmt.Fprintf(r.out, "%s  %-15s %s\n", mark, ch.Name, ch.Detail)
				}
			}
			if failed > 0 {
				return errDoctor{failed}
			}
			return nil
		},
	}
	r.rootFlags(c)
	return c
}

type errDoctor struct{ failed int }

func (e errDoctor) Error() string { return fmt.Sprintf("%d check(s) failed", e.failed) }

func (r *runner) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if r.json {
				return r.print(map[string]string{"version": r.version, "os": runtime.GOOS, "arch": runtime.GOARCH})
			}
			fmt.Fprintf(r.out, "tupley %s %s/%s\n", r.version, runtime.GOOS, runtime.GOARCH)
			return nil
		},
	}
}

func (r *runner) table(cols ...any) *tabwriter.Writer {
	w := tabwriter.NewWriter(r.out, 0, 0, 2, ' ', 0)
	row(w, cols...)
	return w
}

func row(w io.Writer, cols ...any) {
	s := make([]string, len(cols))
	for i, c := range cols {
		s[i] = fmt.Sprint(c)
	}
	fmt.Fprintln(w, strings.Join(s, "\t"))
}

func stamp(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

// age formats a duration as its largest unit.
func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// printNotWritten names the files of a step that this system cannot hold.
func (r *runner) printNotWritten(w io.Writer, files []engine.NotWritten, step int) {
	if len(files) == 0 {
		return
	}
	fmt.Fprintf(w, "not written, because this system cannot hold them (step %d still has them, later saves from here will not):\n", step)
	for i, f := range files {
		if i == 20 {
			fmt.Fprintf(w, "  and %d more\n", len(files)-i)
			break
		}
		fmt.Fprintf(w, "  %s: %s\n", app.ShowPath(f.Path), f.Reason)
	}
}

func brief(names []string) string {
	if len(names) > 5 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:5], ", "), len(names)-5)
	}
	return strings.Join(names, ", ")
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
