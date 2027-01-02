// Package app implements the commands: it ties the snapshot engine, the
// metadata, the configuration, the cloud API and the agent adapters together.
package app

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/tupleyai/tupley-cli/internal/cloud"
	"github.com/tupleyai/tupley-cli/internal/config"
	"github.com/tupleyai/tupley-cli/internal/engine"
	"github.com/tupleyai/tupley-cli/internal/meta"
)

// App runs commands.
type App struct {
	Home string
	// Agents are the known adapters, in detection order. Generic is implied.
	Agents []AgentAdapter
	// Warn receives messages for the user that are not errors.
	Warn func(format string, args ...any)
	// HookAgent names the agent that runs the hook, if the hook command said so with
	// a flag. Otherwise HookAgentEnv does.
	HookAgent string

	secrets []string
}

// hide makes Redact remove s from now on.
func (a *App) hide(s string) {
	if len(s) >= 6 { // shorter ones would garble ordinary words
		a.secrets = append(a.secrets, s)
	}
}

// Redact removes passphrases and keys from a message. Nothing should put them
// there in the first place, but errors also come from libraries and servers.
func (a *App) Redact(msg string) string {
	all := a.secrets
	for _, k := range []string{"TUPLEY_PASSPHRASE", "TUPLEY_TOKEN", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		if v := os.Getenv(k); len(v) >= 6 {
			all = append(all, v)
		}
	}
	for _, s := range all {
		msg = strings.ReplaceAll(msg, s, "[redacted]")
	}
	return msg
}

func (a *App) agent(name string) (AgentAdapter, error) {
	if name == "" || name == GenericAgent {
		return Generic{}, nil
	}
	names := []string{GenericAgent}
	for _, ad := range a.Agents {
		if ad.Name() == name {
			return ad, nil
		}
		names = append(names, ad.Name())
	}
	return nil, fmt.Errorf("unknown agent %q; this build supports: %s", name, strings.Join(names, ", "))
}

func (a *App) detectAgent(ws string) AgentAdapter {
	for _, ad := range a.Agents {
		if ad.Detect(ws, a.Home) {
			return ad
		}
	}
	return Generic{}
}

// workspaceConfig loads a workspace's configuration with TUPLEY_SESSION applied.
func workspaceConfig(ws string) (cfg config.Workspace, ok bool, err error) {
	cfg, ok, err = config.LoadWorkspace(ws)
	if id := os.Getenv("TUPLEY_SESSION"); id != "" && err == nil {
		cfg.Session, ok = id, true
	}
	return cfg, ok, err
}

// target is a storage root together with the means to reach it.
type target struct {
	root  config.Root
	loc   engine.Location // zero in cloud mode
	cloud *cloud.Client   // nil in own-bucket mode
}

func (a *App) target(flag config.Root, ws config.Workspace) (target, error) {
	g, err := config.LoadGlobal(a.Home)
	if err != nil {
		return target{}, err
	}
	token := config.Token(g)
	a.hide(token)
	root, err := config.ResolveRoot(flag, ws, g, token != "")
	if errors.Is(err, config.ErrNoStorage) {
		// Only init creates the local store; once it is there, use it.
		if key, kerr := config.LocalKey(a.Home); kerr == nil && key != "" {
			root, err = config.Root{Root: engine.FileURL(config.LocalStore(a.Home))}, nil
		}
	}
	if err != nil {
		return target{}, err
	}
	t := target{root: root}
	if root.Root == config.CloudRoot {
		if t.cloud, err = cloud.New(config.API(), token); err == nil {
			t.cloud.CacheDir = filepath.Join(config.Dir(a.Home), "credentials")
		}
	} else {
		t.loc, err = engine.ParseLocation(root.Root, root.Endpoint, root.Region)
	}
	return t, err
}

// session is an open session: its metadata, and what is needed to open its
// snapshot repository.
type session struct {
	id       string
	loc      engine.Location
	password string
	meta     *meta.Repo
	cloud    *cloud.Client
	cached   bool // the credentials are from an earlier process
}

// isLocalStore reports whether t is the store that a plain `tupley init` uses.
func (a *App) isLocalStore(t target) bool {
	return t.cloud == nil && !t.loc.IsS3() && realPath(t.loc.Dir) == realPath(config.LocalStore(a.Home))
}

// savesSecrets reports whether a save includes the secret files of the workspace,
// such as .env, when the command line does not say. Steps that stay in the local
// store do. Steps that go anywhere else do not: a directory may be a mounted
// volume, and a bucket or Tupley Cloud is another machine.
func (a *App) savesSecrets(t target, cfg config.Workspace) (bool, error) {
	mode, from := cfg.Secrets, `"secrets" in .tupley/config.json`
	if env := os.Getenv("TUPLEY_SECRETS"); env != "" {
		mode, from = env, "TUPLEY_SECRETS"
	}
	switch mode {
	case "":
		return a.isLocalStore(t), nil
	case config.SecretsSave:
		return true, nil
	case config.SecretsSkip:
		return false, nil
	}
	return false, fmt.Errorf("%s is %q: want %s or %s", from, mode, config.SecretsSave, config.SecretsSkip)
}

// passphrase returns the repository password for own storage and where it is from.
// The local store has its own key: a variable that happens to be set in one shell
// must not decide whether the agent's hook can save.
func (a *App) passphrase(t target, configured string) (value, source string, err error) {
	if a.isLocalStore(t) {
		if key, err := config.LocalKey(a.Home); err != nil || key != "" {
			return key, "~/.tupley/store.key", err
		}
	}
	if env := os.Getenv("TUPLEY_PASSPHRASE"); env != "" {
		return env, "environment", nil
	}
	if configured != "" {
		return configured, "workspace config", nil
	}
	return "", "missing", nil
}

func checkSessionID(id string) error {
	if id == "" {
		return errors.New("no session: run `tupley init`, set TUPLEY_SESSION or pass a session ID")
	}
	if !meta.ValidSessionID(id) {
		return fmt.Errorf("%q is not a session ID (want ses_ and 26 characters)", id)
	}
	return nil
}

// open opens a session. Mode is "rw" or "ro"; it and the purpose matter for cloud
// credentials.
func (a *App) open(ctx context.Context, t target, id, passphrase, mode, purpose string) (*session, error) {
	if err := checkSessionID(id); err != nil {
		return nil, err
	}
	s := &session{id: id, cloud: t.cloud}
	if t.cloud != nil {
		access, err := t.cloud.Credentials(ctx, id, mode, purpose)
		if err != nil {
			return nil, err
		}
		s.loc, s.password, s.cached = access.Location, access.RepoPassword, access.Cached
	} else {
		s.loc = t.loc.Join("sessions", id)
		var err error
		if s.password, _, err = a.passphrase(t, passphrase); err != nil {
			return nil, err
		}
	}
	a.hide(s.password)
	var err error
	if s.meta, err = meta.Open(ctx, s.loc); err != nil {
		return nil, err
	}
	s.meta.CacheDir = a.cacheDir(s)
	return s, nil
}

// engine opens the session's snapshot repository. The cache directory in c is
// filled in.
func (a *App) engine(ctx context.Context, s *session, c engine.Config) (engine.Engine, error) {
	if s.password == "" {
		return nil, errors.New("no repository passphrase: set TUPLEY_PASSPHRASE to the value `tupley init` printed")
	}
	c.CacheDir = a.cacheDir(s)
	e := engine.NewKopia(c)
	err := e.Open(ctx, s.loc.Join("repo"), s.password)
	if errors.Is(err, engine.ErrBadPassword) {
		return nil, errors.New("the repository passphrase is wrong for this session: set TUPLEY_PASSPHRASE to the value `tupley init` printed")
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// newPassphrase returns 256 random bits, printable.
func newPassphrase() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

var stateNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

func checkStatePath(name, path string) error {
	if !stateNamePattern.MatchString(name) {
		return fmt.Errorf("invalid state path name %q: use letters, digits, '.', '_' and '-'", name)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("state path %s=%s must be absolute", name, path)
	}
	return nil
}

// ParseStatePaths parses name=/abs/path flags.
func ParseStatePaths(flags []string) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range flags {
		name, path, ok := strings.Cut(f, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --state-path %q: want name=/absolute/path", f)
		}
		if err := checkStatePath(name, path); err != nil {
			return nil, err
		}
		out[name] = filepath.Clean(path)
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// overlaps reports whether one path is the other or contains it.
func overlaps(a, b string) bool {
	in := func(root, p string) bool {
		rel, err := filepath.Rel(root, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return in(a, b) || in(b, a)
}

// realPath resolves symlinks in the part of p that exists.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if parent := filepath.Dir(p); parent != p {
		return filepath.Join(realPath(parent), filepath.Base(p))
	}
	return p
}
