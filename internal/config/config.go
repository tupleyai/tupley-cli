// Package config reads and writes Tupley's configuration files.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tupleyai/tupley-cli/internal/retryfs"
)

// DefaultAPI is the Tupley Cloud API.
const DefaultAPI = "https://api.tupley.ai"

// ErrNoStorage means that nothing says where sessions are stored.
var ErrNoStorage = errors.New("no storage configured: run `tupley init`, or set TUPLEY_ROOT to s3://bucket/prefix or file:///path")

// CloudRoot is the root value that selects Tupley Cloud.
const CloudRoot = "cloud"

// Root says where sessions are stored.
type Root struct {
	Root     string `json:"root,omitempty"` // file:///path, s3://bucket/prefix or "cloud"
	Endpoint string `json:"endpoint,omitempty"`
	Region   string `json:"region,omitempty"`
}

// Global is ~/.tupley/config.json.
type Global struct {
	Root
	Token string `json:"token,omitempty"`
}

// Workspace is <workspace>/.tupley/config.json.
type Workspace struct {
	Root
	Session string `json:"session"`
	Agent   string `json:"agent"`
	Hooks   bool   `json:"hooks,omitempty"` // the hook of Agent is installed
	// HookAgents are all agents whose hook is installed. Empty if v0.1 wrote this.
	HookAgents []string `json:"hookAgents,omitempty"`
	Passphrase string   `json:"passphrase,omitempty"`
	// StatePaths are extra directories or files to save: name -> absolute path.
	StatePaths map[string]string `json:"state_paths,omitempty"`
	// Secrets says whether saves include the secret files of the workspace:
	// SecretsSave, SecretsSkip, or "" for the default of the storage.
	Secrets string `json:"secrets,omitempty"`
	// Alerts says whether a turn ends with a line if files that are not in Git are gone.
	// It is on unless this is false: v0.3.0 and v0.3.1 wrote true to turn it on, and
	// nothing otherwise.
	Alerts *bool `json:"alerts,omitempty"`
}

// AlertsOn reports whether the workspace wants the line at the end of a turn.
func (w Workspace) AlertsOn() bool { return w.Alerts == nil || *w.Alerts }

// Values of Workspace.Secrets and of TUPLEY_SECRETS.
const (
	SecretsSave = "save"
	SecretsSkip = "skip"
)

// State is <workspace>/.tupley/state.json: which head this workspace is based on.
type State struct {
	Writer string `json:"writer"`
	Head   string `json:"head,omitempty"` // hash of the head this workspace saved or restored last
	// Pending is the hash of a head that was about to be written. If the process
	// died after writing it, the next save recognises it as its own.
	Pending string `json:"pending,omitempty"`
}

// Dir returns the Tupley directory of a workspace or home directory.
func Dir(parent string) string { return filepath.Join(parent, ".tupley") }

func workspaceFile(ws string) string { return filepath.Join(Dir(ws), "config.json") }
func stateFile(ws string) string     { return filepath.Join(Dir(ws), "state.json") }

func read(path string, v any) (bool, error) {
	b, err := retryfs.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

// write replaces a file atomically, readable by the owner only.
func write(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return retryfs.Rename(tmp.Name(), path)
}

// LoadGlobal reads the global configuration.
func LoadGlobal(home string) (Global, error) {
	var g Global
	_, err := read(filepath.Join(Dir(home), "config.json"), &g)
	return g, err
}

// SaveGlobal writes the global configuration.
func SaveGlobal(home string, g Global) error {
	return write(filepath.Join(Dir(home), "config.json"), g)
}

// LoadWorkspace reads a workspace configuration; ok is false if there is none.
func LoadWorkspace(ws string) (w Workspace, ok bool, err error) {
	ok, err = read(workspaceFile(ws), &w)
	return w, ok, err
}

// SaveWorkspace writes a workspace configuration and keeps it out of git.
func SaveWorkspace(ws string, w Workspace) error {
	if err := os.MkdirAll(Dir(ws), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(Dir(ws), ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return err
	}
	return write(workspaceFile(ws), w)
}

// LoadState reads the workspace state.
func LoadState(ws string) (State, error) {
	var s State
	_, err := read(stateFile(ws), &s)
	return s, err
}

// SaveState writes the workspace state.
func SaveState(ws string, s State) error { return write(stateFile(ws), s) }

// SaveError is <workspace>/.tupley/last-error.json: why the latest save failed. It
// is removed by the next save that works.
type SaveError struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

func saveErrorFile(ws string) string { return filepath.Join(Dir(ws), "last-error.json") }

// LoadSaveError returns the latest failure, or nil.
func LoadSaveError(ws string) *SaveError {
	var e SaveError
	if ok, err := read(saveErrorFile(ws), &e); err != nil || !ok {
		return nil
	}
	return &e
}

// SetSaveError records a failure; "" removes it.
func SetSaveError(ws, message string) error {
	if message == "" {
		if err := os.Remove(saveErrorFile(ws)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return write(saveErrorFile(ws), SaveError{time.Now().UTC(), message})
}

// LocalStore is where `tupley init` stores sessions when nothing else is said.
func LocalStore(home string) string { return filepath.Join(Dir(home), "store") }

func localKeyFile(home string) string { return filepath.Join(Dir(home), "store.key") }

// LocalKey returns the repository password of LocalStore, or "" if there is none.
func LocalKey(home string) (string, error) {
	b, err := os.ReadFile(localKeyFile(home))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

// CreateLocalKey stores key unless there is one already, and returns the one that
// counts.
func CreateLocalKey(home, key string) (string, error) {
	if err := os.MkdirAll(Dir(home), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(Dir(home), ".tmp-*") // mode 0600
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(key + "\n")
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	// Link never replaces, so two inits at once agree on one key.
	if err := os.Link(tmp.Name(), localKeyFile(home)); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	return LocalKey(home)
}

// ResolveRoot picks the storage root: flag, TUPLEY_ROOT, workspace config,
// global config, then Tupley Cloud if there is a token. The endpoint and region
// come from the same place as the root unless given as flags.
func ResolveRoot(flag Root, w Workspace, g Global, hasToken bool) (Root, error) {
	var r Root
	env := os.Getenv("TUPLEY_ROOT")
	switch {
	case flag.Root != "":
		r.Root = flag.Root
	case env != "":
		r.Root = env
		// Keep the endpoint when the variable names the root we already know.
		if env == w.Root.Root {
			r = w.Root
		} else if env == g.Root.Root {
			r = g.Root
		}
	case w.Root.Root != "":
		r = w.Root
	case g.Root.Root != "":
		r = g.Root
	case hasToken:
		r.Root = CloudRoot
	default:
		return r, ErrNoStorage
	}
	if filepath.IsAbs(r.Root) {
		// A URL path starts with a slash, which a Windows path with a drive does not.
		p := filepath.ToSlash(r.Root)
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		r.Root = "file://" + p
	}
	if flag.Endpoint != "" {
		r.Endpoint = flag.Endpoint
	}
	if flag.Region != "" {
		r.Region = flag.Region
	}
	if strings.HasPrefix(r.Root, "s3://") && r.Endpoint == "" {
		// The AWS SDK's own variables; Kopia's S3 client does not read them.
		if r.Endpoint = os.Getenv("AWS_ENDPOINT_URL_S3"); r.Endpoint == "" {
			r.Endpoint = os.Getenv("AWS_ENDPOINT_URL")
		}
	}
	return r, nil
}

// Token returns the Tupley Cloud API key, or "".
func Token(g Global) string {
	if t := os.Getenv("TUPLEY_TOKEN"); t != "" {
		return t
	}
	return g.Token
}

// API returns the Tupley Cloud base URL.
func API() string {
	if a := os.Getenv("TUPLEY_API"); a != "" {
		return strings.TrimRight(a, "/")
	}
	return DefaultAPI
}
