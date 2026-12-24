package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// answerSchema is how every turn ends.
const answerSchema = `{"type":"object","properties":{` +
	`"status":{"type":"string","enum":["needs_input","done","failed"]},` +
	`"message":{"type":"string"},` +
	`"options":{"type":"array","maxItems":4,"items":{"type":"string"}},` +
	`"pull_request_url":{"type":"string"}},"required":["status","message"]}`

// Turn is one run of the agent.
type Turn struct {
	Claude, Path string
	Copy         Copy
	Run          string // also the id of the conversation
	Resume       bool   // the conversation exists
	Prompt       string
	Instructions string
	MCPConfig    string // a file: the address and the token must not stand in the process list
	Config       Config

	Silence time.Duration // without output for so long the agent is given up
	Grace   time.Duration // between asking it to end and ending it

	OnStart  func(pid int)
	OnOpened func() // the conversation exists from now on
	OnStep   func(step, detail string)
}

// Outcome is how a turn ended.
type Outcome struct {
	Status, Message, PullRequest string
	Options                      []string
	Failure, Detail              string
	NoConversation               bool   // the conversation to resume is not on this computer
	Exists                       bool   // the conversation to start is there already
	Log                          string // what the agent wrote to stderr; only for the log here
}

func (t Turn) args() []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--json-schema", answerSchema,
		"--permission-mode", t.Config.PermissionMode, "--permission-prompts", "none",
		"--mcp-config", t.MCPConfig, "--append-system-prompt", t.Instructions}
	if !t.Config.OwnMCPServers {
		args = append(args, "--strict-mcp-config")
	}
	if t.Config.Model != "" {
		args = append(args, "--model", t.Config.Model)
	}
	if t.Resume {
		return append(args, "--resume", t.Run)
	}
	return append(args, "--session-id", t.Run)
}

// agentEnv is the helper's environment with the PATH of the person's shell, and without the marks of
// a Claude Code session the helper itself may have been started from.
func agentEnv(path string) []string {
	var env []string
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if name == "CLAUDECODE" || strings.HasPrefix(name, "CLAUDE_CODE_SESSION") || name == "CLAUDE_CODE_ENTRYPOINT" || name == "CLAUDE_CODE_SSE_PORT" || (name == "PATH" && path != "") {
			continue
		}
		env = append(env, v)
	}
	if path != "" {
		env = append(env, "PATH="+path)
	}
	return env
}

// Do runs the agent and waits for its end. A cancelled ctx ends it with everything it started.
func (t Turn) Do(ctx context.Context) Outcome {
	cmd := exec.Command(t.Claude, t.args()...)
	cmd.Dir, cmd.Env, cmd.Stdin = t.Copy.Work, agentEnv(t.Path), strings.NewReader(t.Prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that all of its children can be ended
	cmd.WaitDelay = 3 * time.Second                       // a child left behind may hold the pipes
	stderr := &tail{max: 4000}
	cmd.Stderr = stderr
	out, in := io.Pipe()
	cmd.Stdout = in
	if err := cmd.Start(); err != nil {
		return Outcome{Status: proto.Failed, Failure: "agent_missing", Detail: "Claude Code could not be started: " + err.Error()}
	}
	pid := cmd.Process.Pid
	if t.OnStart != nil {
		t.OnStart(pid)
	}

	alive := make(chan struct{}, 1)
	read := make(chan stream, 1)
	go func() { read <- t.read(out, alive) }()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = in.Close()
		exited <- err
	}()

	silence := time.NewTimer(t.Silence)
	defer silence.Stop()
	var silent bool
	var err error
wait:
	for {
		select {
		case <-alive:
			silence.Reset(t.Silence)
		case <-silence.C:
			silent = true
			err = endGroup(pid, t.Grace, exited)
			break wait
		case <-ctx.Done():
			err = endGroup(pid, t.Grace, exited)
			break wait
		case err = <-exited:
			break wait
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL) // whatever the agent left running
	s := <-read
	o := s.outcome(err, silent, t.Silence)
	o.Log = stderr.String()
	o.NoConversation = t.Resume && !s.opened && strings.Contains(o.Log+s.result.Result+strings.Join(s.result.Errors, " "), "No conversation found")
	o.Exists = !t.Resume && !s.opened && strings.Contains(o.Log, "already in use")
	return o
}

// endGroup asks the agent and its children to end, and ends them when they do not.
func endGroup(pid int, grace time.Duration, exited <-chan error) error {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case err := <-exited:
		return err
	case <-time.After(grace):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return <-exited
}

// EndLeftover ends an agent that outlived a helper which was killed. The process is taken for the
// agent of this run only if its command line names the run.
func EndLeftover(pid int, run string) {
	if pid <= 1 {
		return
	}
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || !strings.Contains(string(out), run) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	for range 50 {
		if syscall.Kill(pid, 0) != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// stream is what one run of the agent said.
type stream struct {
	opened    bool // the conversation began
	signedOut bool
	limited   bool
	ended     bool // there is a result
	result    resultLine
}

type resultLine struct {
	IsError bool            `json:"is_error"`
	Subtype string          `json:"subtype"`
	Result  string          `json:"result"`
	Errors  []string        `json:"errors"`
	Answer  json.RawMessage `json:"structured_output"`
}

type line struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Error   string `json:"error"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Limit struct {
		Status string `json:"status"`
	} `json:"rate_limit_info"`
}

type block struct {
	Type  string          `json:"type"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// read goes through the agent's output, one JSON object per line, until it ends. A line of an unknown
// kind or shape is passed over: newer versions of the agent add some.
func (t Turn) read(r io.Reader, alive chan<- struct{}) (s stream) {
	in := bufio.NewReaderSize(r, 1<<16)
	for {
		raw, err := in.ReadBytes('\n')
		select {
		case alive <- struct{}{}:
		default:
		}
		var l line
		if json.Unmarshal(raw, &l) == nil {
			switch l.Type {
			case "system":
				if l.Subtype == "init" && !s.opened {
					s.opened = true
					if t.OnOpened != nil {
						t.OnOpened()
					}
				}
			case "rate_limit_event":
				s.limited = l.Limit.Status == "rejected"
			case "assistant":
				s.signedOut = s.signedOut || l.Error == "authentication_failed"
				t.steps(l.Message.Content)
			case "result":
				s.result = resultLine{}
				s.ended = json.Unmarshal(raw, &s.result) == nil
			}
		}
		if err != nil {
			return s
		}
	}
}

func (t Turn) steps(content json.RawMessage) {
	var blocks []block
	if t.OnStep == nil || json.Unmarshal(content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" {
			continue
		}
		var in toolInput
		_ = json.Unmarshal(b.Input, &in)
		if step, detail, ok := describe(t.Copy.Root, b.Name, in); ok {
			t.OnStep(step, detail)
		}
	}
}

var signIn = regexp.MustCompile(`(?i)/login|not logged in|invalid api key`)

// outcome turns what the agent said, or did not say, into the end of the turn.
func (s stream) outcome(exit error, silent bool, limit time.Duration) Outcome {
	fail := func(code, detail string) Outcome {
		return Outcome{Status: proto.Failed, Failure: code, Detail: cut(strings.TrimSpace(detail), proto.MaxFailure)}
	}
	said := strings.TrimSpace(s.result.Result + " " + strings.Join(s.result.Errors, " "))
	switch {
	case silent:
		return fail("agent_silent", fmt.Sprintf("The agent said nothing for %d minutes.", int(limit.Minutes())))
	case s.ended && !s.result.IsError && len(s.result.Answer) > 0 && !bytes.Equal(s.result.Answer, []byte("null")):
		return s.answer(fail)
	case s.signedOut || (s.result.IsError && signIn.MatchString(said)):
		return fail("not_signed_in", "Claude Code is not signed in on this computer.")
	case s.limited:
		return fail("usage_limit", said)
	case s.ended && s.result.IsError:
		if said == "" {
			said = s.result.Subtype
		}
		return fail("agent_error", said)
	case s.ended:
		return fail("no_answer", "The agent ended without a question or a result.")
	}
	detail := "The agent ended before it finished."
	var e *exec.ExitError
	if errors.As(exit, &e) {
		detail = "The agent ended before it finished (" + e.String() + ")."
	}
	return fail("agent_stopped", detail)
}

func (s stream) answer(fail func(code, detail string) Outcome) Outcome {
	var a struct {
		Status  string   `json:"status"`
		Message string   `json:"message"`
		Options []string `json:"options"`
		URL     string   `json:"pull_request_url"`
	}
	if json.Unmarshal(s.result.Answer, &a) != nil || strings.TrimSpace(a.Message) == "" {
		return fail("no_answer", "The agent ended without a question or a result.")
	}
	o := Outcome{Message: cut(strings.TrimSpace(a.Message), proto.MaxMessage)}
	if strings.HasPrefix(a.URL, "https://") && len(a.URL) <= 500 && !strings.ContainsAny(a.URL, " \n\t") {
		o.PullRequest = a.URL
	}
	switch a.Status {
	case "needs_input":
		o.Status = proto.Waiting
		for _, opt := range a.Options {
			if opt = short(opt); opt != "" && len(o.Options) < 4 {
				o.Options = append(o.Options, opt)
			}
		}
		if len(o.Options) < 2 {
			o.Options = nil
		}
	case "done":
		o.Status = proto.Ready
	case "failed":
		o.Status, o.Failure = proto.Failed, "agent_gave_up"
	default:
		return fail("no_answer", "The agent ended without a question or a result.")
	}
	return o
}

// tail keeps the end of a text.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(string(t.b)) }

// FindClaude looks where the person's shell would, and where Claude Code is usually installed.
func FindClaude() string {
	if p, err := exec.LookPath("claude"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{home + "/.local/bin/claude", home + "/.claude/local/claude", "/opt/homebrew/bin/claude", "/usr/local/bin/claude"} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// CheckClaude says in plain words what is missing, or nothing.
func CheckClaude(ctx context.Context, claude, path string) string {
	if claude == "" {
		return "Claude Code is not installed on this computer. Install it from https://claude.com/claude-code, sign in, and run this again."
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, claude, args...)
		cmd.Env = agentEnv(path)
		out, err := cmd.Output()
		return string(out), err
	}
	help, err := run("--help")
	if err != nil {
		return "Claude Code does not start: " + err.Error()
	}
	for _, option := range []string{"--json-schema", "--permission-prompts", "--strict-mcp-config", "--session-id"} {
		if !strings.Contains(help, option) {
			return "This version of Claude Code is too old. Run: claude update"
		}
	}
	// Only whether somebody is signed in is looked at; the rest of the answer is dropped.
	out, _ := run("auth", "status", "--json")
	var status struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(out), &status) != nil || !status.LoggedIn {
		return "Claude Code is not signed in. Run: claude auth login"
	}
	return ""
}
