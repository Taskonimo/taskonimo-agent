package helper

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// Agent is one AI agent the helper can start. The server knows it by its code.
type Agent struct {
	Code, Name string
	Install    string   // where a person gets it
	programs   []string // its file, by the names it may have
	places     []string // where it is usually installed, besides the PATH; ~ is the home folder
	driver     driver
	// check says what is missing, as the rest of a sentence that begins with the name; "" when it can work.
	check func(ctx context.Context, run runner) string
	// models asks for the models it offers, where it has a command for that.
	models func(ctx context.Context, ask asker) ([]proto.Model, error)
	// gone matches what it says about a conversation it does not have.
	gone *regexp.Regexp
	// Risk: it does everything the model wants on this computer without asking anybody. Such an agent
	// works here only after the person said so. The text says it as the rest of a sentence.
	Risk string
	// Unguarded is a Risk only where the agent's own protection is missing, which shows when a task
	// begins. There it works only after the person switched it on by name.
	Unguarded string
}

// runner starts the program of an agent with arguments and answers its output.
type runner func(ctx context.Context, args ...string) (string, error)

// asker does the same with a question on the input.
type asker func(ctx context.Context, q question, args ...string) (string, error)

// askedIn becomes a JSON string.
const askedIn = `"{the empty folder}"`

type question struct {
	input string // it ends after this, where askedIn stands for the empty folder,
	until string // or, when given, stays open, and the program is killed after a line with this in it
	data  string // the variable that says where the agent keeps its data, to keep it for this question only
	env   []string
}

const checkTime = 30 * time.Second

func runnerOf(program, path string) runner {
	return func(ctx context.Context, args ...string) (string, error) {
		return ask(ctx, program, path, "", question{}, args)
	}
}

// askerOf asks in an empty folder. In the one the helper was started from there may be settings of a
// project, and an agent runs commands they name. It is not in the common temporary folder, where others
// could put such settings above it.
func askerOf(program, path string) asker {
	return func(ctx context.Context, q question, args ...string) (string, error) {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return "", err
		}
		dir, err := os.MkdirTemp(cache, "taskonimo-agent-")
		if err != nil {
			return "", err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		return ask(ctx, program, path, dir, q, args)
	}
}

func ask(ctx context.Context, program, path, dir string, q question, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir, cmd.Env = dir, agentEnv(path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // it ends with all it started
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Env = append(cmd.Env, q.env...)
	if q.data != "" {
		cmd.Env = append(cmd.Env, q.data+"="+filepath.Join(dir, "data"))
	}
	here, _ := json.Marshal(dir)
	q.input = strings.ReplaceAll(q.input, askedIn, string(here))
	var out answered
	cmd.Stdout = &out
	switch {
	case q.until != "":
		in, err := cmd.StdinPipe()
		if err != nil {
			return "", err
		}
		out.until, out.enough = q.until, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		if err := cmd.Start(); err != nil {
			return "", err
		}
		_, _ = io.WriteString(in, q.input) // one that does not read it says so by its end
		if err = cmd.Wait(); out.enough == nil {
			err = nil
		}
		return out.String(), err
	case q.input != "":
		cmd.Stdin = strings.NewReader(q.input)
	}
	err := cmd.Run()
	return out.String(), err
}

// answered keeps what a program says and calls enough, once, after the line it waits for.
type answered struct {
	strings.Builder
	until  string
	enough func()
}

func (a *answered) Write(p []byte) (int, error) {
	n, err := a.Builder.Write(p)
	if a.enough != nil {
		if _, rest, ok := strings.Cut(a.String(), a.until); ok && strings.Contains(rest, "\n") {
			a.enough()
			a.enough = nil
		}
	}
	return n, err
}

// Agents in the order they are offered.
var Agents = []Agent{
	{
		Code: "claude", Name: "Claude Code", Install: "https://claude.com/claude-code",
		programs: []string{"claude"}, places: []string{"~/.claude/local"},
		driver: claude{}, check: checkClaude, gone: regexp.MustCompile("No conversation found"),
		models: claudeModels,
	},
	{
		Code: "codex", Name: "Codex", Install: "https://github.com/openai/codex",
		programs: []string{"codex"},
		driver:   codex{}, check: checkCodex, gone: regexp.MustCompile(`(?i)no (rollout|saved session|conversation|thread) found|(thread|session|conversation) not found`),
		models: codexModels,
	},
	{
		Code: "opencode", Name: "OpenCode", Install: "https://opencode.ai",
		programs: []string{"opencode"}, places: []string{"~/.opencode/bin"},
		driver: acp{args: []string{"acp"}}, // works without an account
		Risk:   "runs every command without asking, unless its own settings say otherwise",
		models: openCodeModels,
	},
	{
		Code: "antigravity", Name: "Antigravity", Install: "https://antigravity.google",
		programs: []string{"agy", "antigravity"},
		// Without its auto mode it asks about every command, and a refusal ends its turn.
		driver:    acp{args: []string{"acp", "--process-per-session"}, mode: "auto", must: true},
		check:     signedIn("agy login", "login", "--status"),
		Unguarded: "runs every command without asking where its Auto mode is not available",
		models:    antigravityModels,
	},
	{
		Code: "grok", Name: "Grok", Install: "https://x.ai/cli",
		programs: []string{"grok"}, places: []string{"~/.grok/bin"},
		driver: acp{args: []string{"--permission-mode", "auto", "agent", "stdio"}, mode: "auto"},
		check: func(ctx context.Context, run runner) string {
			if out, err := run(ctx, "models"); err != nil || strings.Contains(out, "not authenticated") {
				return "is not signed in. Run: grok login"
			}
			return ""
		},
		models: grokModels,
	},
	{
		Code: "kiro", Name: "Kiro", Install: "https://kiro.dev/docs/cli",
		programs: []string{"kiro-cli"},
		driver:   acp{args: []string{"acp"}, allow: true, efforts: kiroEfforts},
		check:    signedIn("kiro-cli login", "whoami"),
		Risk:     "has nobody to ask here, so everything it asks for would be allowed",
		models:   kiroModels,
	},
	{
		Code: "muse", Name: "Muse Code", Install: "https://dev.meta.ai/docs/muse-code",
		programs: []string{"muse"},
		// In a folder it does not trust it starts no MCP server, also not ours, and does not say so.
		driver: acp{args: []string{"acp", "--trust-workspace"}, env: []string{"MUSE_EXPERIMENTAL_ACP=on"}},
		models: museModels,
	},
}

// notYet are agents with a driver that did no real task so far. Nobody is offered them.
var notYet = []Agent{
	{
		Code: "pi", Name: "Pi", Install: "https://github.com/earendil-works/pi",
		programs: []string{"pi"},
		driver:   pi{}, gone: regexp.MustCompile("No session found"),
		Risk: "runs every command without asking and has no protection of its own",
	},
}

func agentOf(code string) (Agent, bool) {
	i := slices.IndexFunc(Agents, func(a Agent) bool { return a.Code == code })
	if i < 0 {
		return Agent{}, false
	}
	return Agents[i], true
}

func (a Agent) lost(said string) bool { return a.gone != nil && a.gone.MatchString(said) }

// consented: the person switched the agent on by name, and was told what it does.
func (c Config) consented(a Agent) bool {
	on := c.Agents[a.Code].Enabled
	return on != nil && *on
}

// signedIn is the check of an agent whose command answers with its exit code.
func signedIn(command string, args ...string) func(context.Context, runner) string {
	return func(ctx context.Context, run runner) string {
		if _, err := run(ctx, args...); err != nil {
			return "is not signed in. Run: " + command
		}
		return ""
	}
}

// find looks where the person's shell would, and where the agent is usually installed.
func (a Agent) find(path string) string {
	home, _ := os.UserHomeDir()
	dirs := filepath.SplitList(path)
	for _, p := range append(slices.Clone(a.places), "~/.local/bin", "/opt/homebrew/bin", "/usr/local/bin") {
		dirs = append(dirs, strings.Replace(p, "~", home, 1))
	}
	for _, name := range a.programs {
		for _, dir := range dirs {
			file := filepath.Join(dir, name)
			if info, err := os.Stat(file); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 && filepath.IsAbs(file) {
				return file
			}
		}
	}
	return ""
}

// AgentConfig is what the person decided about one agent on this computer.
type AgentConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// allowed: an agent works here unless the person switched it off; one with a risk only when they
// switched it on.
func (c Config) allowed(a Agent) bool {
	if on := c.Agents[a.Code].Enabled; on != nil {
		return *on
	}
	return a.Risk == ""
}

// allowedSomewhere: on the whole computer or for one of its projects.
func (c Config) allowedSomewhere(a Agent) bool {
	for folder := range c.Projects {
		if c.In(folder).allowed(a) {
			return true
		}
	}
	return c.allowed(a)
}

// linkAgents are the agents each project may use, where that is not every one that is ready.
func (c Config) linkAgents(links []proto.Link, all []Found) map[string][]string {
	differ := map[string][]string{}
	for _, l := range links {
		own := []string{}
		for _, f := range all {
			if f.Ready() && c.In(l.Folder).allowed(f.Agent) {
				own = append(own, f.Code)
			}
		}
		if len(own) < len(ready(all)) {
			differ[l.ID] = own
		}
	}
	return differ
}

// Found is an agent that is installed on this computer.
type Found struct {
	Agent
	Program string
	Off     bool   // no project here may use it: the person has to switch it on
	Missing string // what it needs before it can work, "" for nothing
}

// Ready: it can be given a task.
func (f Found) Ready() bool { return !f.Off && f.Missing == "" }

// installed are the agents of this computer, without a look at whether they can work.
func installed(c Config) (all []Found) {
	for _, a := range Agents {
		if file := a.find(c.Path); file != "" {
			all = append(all, Found{Agent: a, Program: file, Off: !c.allowedSomewhere(a)})
		}
	}
	return all
}

// same tells whether two looks found the same programs with the same decisions of the person.
func same(a, b []Found) bool {
	return slices.EqualFunc(a, b, func(x, y Found) bool { return x.Code == y.Code && x.Program == y.Program && x.Off == y.Off })
}

// ready are the codes of the agents that can be given a task.
func ready(all []Found) []string {
	codes := []string{}
	for _, f := range all {
		if f.Ready() {
			codes = append(codes, f.Code)
		}
	}
	return codes
}

// Scan finds the agents of this computer and checks those that are switched on.
func Scan(ctx context.Context, c Config) []Found {
	all := installed(c)
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	var wg sync.WaitGroup
	for i := range all {
		f := &all[i]
		if f.Off || f.check == nil {
			continue
		}
		wg.Go(func() {
			f.Missing = f.check(ctx, runnerOf(f.Program, c.Path))
		})
	}
	wg.Wait()
	return all
}
