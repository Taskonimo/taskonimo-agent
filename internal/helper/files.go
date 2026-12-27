package helper

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Home is the helper's own folder, ~/.taskonimo.
type Home string

// FindHome is $TASKONIMO_HOME, else ~/.taskonimo, made if missing and closed to other people.
func FindHome() (Home, error) {
	dir := os.Getenv("TASKONIMO_HOME")
	if dir == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(user, ".taskonimo")
	}
	for _, d := range []string{dir, filepath.Join(dir, "runs"), filepath.Join(dir, "outbox"), filepath.Join(dir, "worktrees")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	return Home(dir), os.Chmod(dir, 0o700)
}

func (h Home) path(parts ...string) string {
	return filepath.Join(append([]string{string(h)}, parts...)...)
}

// Config is config.json: the connection, and what agents may do here. Only this file decides the
// latter; nothing the server sends can change it.
type Config struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	Path   string `json:"path"` // PATH of the shell that connected: a service starts with a poor one

	PermissionMode string `json:"permissionMode"`
	OwnMCPServers  bool   `json:"ownMcpServers"`
	Model          string `json:"model"`

	Agents map[string]AgentConfig `json:"agents,omitempty"`

	Projects map[string]ProjectConfig `json:"projects,omitempty"` // by the folder that was connected
}

// ProjectConfig is what differs for one project. What is missing here is as on the whole computer.
type ProjectConfig struct {
	PermissionMode string                 `json:"permissionMode,omitempty"`
	OwnMCPServers  *bool                  `json:"ownMcpServers,omitempty"`
	Model          *string                `json:"model,omitempty"`
	Agents         map[string]AgentConfig `json:"agents,omitempty"`
}

// In is the config that counts for the project in a folder.
func (c Config) In(folder string) Config {
	key, ok := c.keyOf(folder)
	if !ok {
		return c
	}
	p := c.Projects[key]
	if p.PermissionMode != "" {
		c.PermissionMode = p.PermissionMode
	}
	if p.OwnMCPServers != nil {
		c.OwnMCPServers = *p.OwnMCPServers
	}
	if p.Model != nil {
		c.Model = *p.Model
	}
	agents := map[string]AgentConfig{}
	maps.Copy(agents, c.Agents)
	maps.Copy(agents, p.Agents)
	c.Agents = agents
	return c
}

// keyOf is the key under which Projects has a folder. A person may have written it by hand: with a slash
// at the end, with "~", or through a link.
func (c Config) keyOf(folder string) (key string, ok bool) {
	if _, ok := c.Projects[folder]; ok {
		return folder, true
	}
	place := realFolder(folder)
	for _, key := range slices.Sorted(maps.Keys(c.Projects)) {
		if realFolder(key) == place {
			return key, true
		}
	}
	return "", false
}

func realFolder(name string) string {
	if rest, ok := strings.CutPrefix(name, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			name = filepath.Join(home, rest)
		}
	}
	name = filepath.Clean(name)
	if real, err := filepath.EvalSymlinks(name); err == nil {
		return real
	}
	return name
}

// LoadConfig answers an empty config with the defaults when there is none yet.
func (h Home) LoadConfig() (Config, error) {
	c := Config{}
	err := readJSON(h.path("config.json"), &c)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if c.PermissionMode == "" {
		c.PermissionMode = "auto"
	}
	return c, err
}

func (h Home) SaveConfig(c Config) error { return writeJSON(h.path("config.json"), c) }

// Lock allows one working helper per person. The lock ends with the process.
func (h Home) Lock() (release func(), err error) {
	f, err := os.OpenFile(h.path("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another taskonimo-agent is already running on this computer")
	}
	return func() { _ = f.Close() }, nil
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeJSON replaces the file in one step, readable by its owner only.
func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(append(raw, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// cut shortens a text to n characters.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
