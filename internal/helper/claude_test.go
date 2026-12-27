package helper

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// fakeClaude writes a program that stands in for Claude Code.
func fakeClaude(t *testing.T, script string) string {
	t.Helper()
	// The question for its models is not a turn.
	return fakeProgram(t, "claude", `case "$*" in *--no-session-persistence*) exit;; esac`+"\n"+script)
}

// fakeProgram writes a script. No other test may start a process meanwhile: it would inherit the file
// open for writing, and the script could not be started ("text file busy").
func fakeProgram(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

const initLine = `echo '{"type":"system","subtype":"init"}'`

func result(answer string) string {
	return `echo '{"type":"result","subtype":"success","is_error":false,"structured_output":` + answer + `}'`
}

func turnOf(t *testing.T, script string) Turn {
	dir := t.TempDir()
	return Turn{Agent: Agents[0], Program: fakeClaude(t, script), Copy: Copy{Root: dir, Work: dir}, Run: runA, Prompt: "Hello", Instructions: "Be good",
		MCP: MCP{File: "/x/mcp"}, Config: Config{PermissionMode: "auto"}, Silence: 10 * time.Second, Grace: time.Second}
}

// TestRecordedTurn reads a recorded stream of the real Claude Code: the question comes out whole, the
// steps are short, and no command, output or file content is among them.
func TestRecordedTurn(t *testing.T) {
	recorded, err := filepath.Abs("testdata/question.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	turn := turnOf(t, "cat '"+recorded+"'")
	turn.Copy.Root = "/copy"
	var steps []string
	opened := 0
	turn.OnStep = func(step, detail string) { steps = append(steps, step+": "+detail) }
	turn.OnOpened = func(string) { opened++ }
	o := turn.Do(context.Background())
	if o.Status != proto.Waiting || !strings.Contains(o.Message, "git push` failed") || opened != 1 {
		t.Errorf("%+v, opened %d", o, opened)
	}
	want := "ran: Show files, orders.py, and git remote state|ran: Run the tests|ran: Push the current branch"
	if got := strings.Join(steps, "|"); got != want {
		t.Errorf("steps %s\nwant %s", got, want)
	}
}

func TestDescribe(t *testing.T) {
	secret := toolInput{FilePath: "/home/me/.ssh/id_ed25519"}
	for _, c := range []struct {
		tool         string
		in           toolInput
		step, detail string
	}{
		{"Read", toolInput{FilePath: "/copy/src/a.go"}, "read", "src/a.go"},
		{"Read", secret, "read", "a file outside the project"},
		{"Write", toolInput{FilePath: "/copy/../other/x"}, "edited", "a file outside the project"},
		{"Edit", toolInput{FilePath: "/copy/..data"}, "edited", "..data"},
		{"NotebookEdit", toolInput{NotebookPath: "/copy/n.ipynb"}, "edited", "n.ipynb"},
		{"Bash", toolInput{Description: "Run\nthe  tests"}, "ran", "Run the tests"},
		{"Bash", toolInput{}, "ran", ""},
		{"Grep", toolInput{Path: "/copy"}, "searched", ""},
		{"WebFetch", toolInput{URL: "https://example.com/a?token=1"}, "web", "example.com"},
		{"mcp__taskonimo__get_task", toolInput{}, "taskonimo", "get task"},
		{"TodoWrite", toolInput{}, "planned", ""},
		{"SomethingNew", toolInput{}, "other", "SomethingNew"},
	} {
		if step, detail, ok := describe("/copy", c.tool, c.in); !ok || step != c.step || detail != c.detail {
			t.Errorf("%s %+v: %s %q %v", c.tool, c.in, step, detail, ok)
		}
	}
	if _, _, ok := describe("/copy", "StructuredOutput", toolInput{}); ok {
		t.Error("the answer itself is not a step")
	}
	if _, d, _ := describe("/copy", "Bash", toolInput{Description: strings.Repeat("ї", 500)}); len([]rune(d)) != proto.MaxDetail {
		t.Errorf("%d characters", len([]rune(d)))
	}
}

func TestOutcomes(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		want   Outcome
	}{
		"done": {initLine + "\n" + result(`{"status":"done","message":" Fixed ","pull_request_url":"https://github.com/a/b/pull/1","options":["a","b"]}`),
			Outcome{Status: "ready", Message: "Fixed", PullRequest: "https://github.com/a/b/pull/1"}},
		"a question": {result(`{"status":"needs_input","message":"Which?","options":["a"," ","b"],"pull_request_url":"javascript:alert(1)"}`),
			Outcome{Status: "waiting", Message: "Which?", Options: []string{"a", "b"}}},
		"one option":     {result(`{"status":"needs_input","message":"Which?","options":["a"]}`), Outcome{Status: "waiting", Message: "Which?"}},
		"gave up":        {result(`{"status":"failed","message":"No way"}`), Outcome{Status: "failed", Message: "No way", Failure: "agent_gave_up"}},
		"no words":       {result(`{"status":"done","message":" "}`), Outcome{Status: "failed", Failure: "no_answer", Detail: "The agent ended without a question or a result."}},
		"no answer":      {result(`null`), Outcome{Status: "failed", Failure: "no_answer", Detail: "The agent ended without a question or a result."}},
		"an error":       {`echo '{"type":"result","is_error":true,"result":"API Error: 500"}'; exit 1`, Outcome{Status: "failed", Failure: "agent_error", Detail: "API Error: 500"}},
		"signed out":     {`echo '{"type":"result","is_error":true,"result":"Not logged in · Please run /login"}'; exit 1`, Outcome{Status: "failed", Failure: "not_signed_in", Detail: "Claude Code is not signed in on this computer."}},
		"signed out too": {`echo '{"type":"assistant","error":"authentication_failed","message":{"content":[]}}'; exit 1`, Outcome{Status: "failed", Failure: "not_signed_in", Detail: "Claude Code is not signed in on this computer."}},
		"the limit": {`echo '{"type":"rate_limit_event","rate_limit_info":{"status":"rejected"}}'; echo '{"type":"result","is_error":true,"result":"You have hit your limit"}'; exit 1`,
			Outcome{Status: "failed", Failure: "usage_limit", Detail: "You have hit your limit"}},
		"it broke":  {`echo not json; exit 3`, Outcome{Status: "failed", Failure: "agent_stopped", Detail: "The agent ended before it finished (exit status 3)."}},
		"nothing":   {`:`, Outcome{Status: "failed", Failure: "agent_stopped", Detail: "The agent ended before it finished."}},
		"long line": {`head -c 300000 /dev/zero | tr '\0' x; echo; ` + result(`{"status":"done","message":"ok"}`), Outcome{Status: "ready", Message: "ok"}},
	} {
		o := turnOf(t, c.script).Do(context.Background())
		o.Log = ""
		if o.Status != c.want.Status || o.Message != c.want.Message || o.Failure != c.want.Failure || o.Detail != c.want.Detail || o.PullRequest != c.want.PullRequest || strings.Join(o.Options, "|") != strings.Join(c.want.Options, "|") {
			t.Errorf("%s: %+v\nwant %+v", name, o, c.want)
		}
	}
	missing := turnOf(t, "")
	missing.Program = "/nowhere/claude"
	if o := missing.Do(context.Background()); o.Failure != "agent_missing" {
		t.Errorf("no agent: %+v", o)
	}
}

// TestAgentIsCalled: the prompt goes to its input, the options are what the person's config says, and
// nothing secret stands among the arguments, which other people of the computer can read.
func TestAgentIsCalled(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	turn := turnOf(t, `for a in "$@"; do printf '[%s]' "$a" >> args; done; cat > prompt; env > env; `+result(`{"status":"done","message":"ok"}`))
	turn.Path = "/my/bin:" + os.Getenv("PATH")
	turn.Do(context.Background())
	args, prompt, env := sh(t, turn.Copy.Work, "cat args"), sh(t, turn.Copy.Work, "cat prompt"), sh(t, turn.Copy.Work, "cat env")
	for _, want := range []string{"[-p]", "[--permission-mode][auto]", "[--permission-prompts][none]", "[--strict-mcp-config]", "[--session-id][" + runA + "]", "[--mcp-config][/x/mcp]", "[--append-system-prompt][Be good]"} {
		if !strings.Contains(args, want) {
			t.Errorf("no %s in %s", want, args)
		}
	}
	if prompt != "Hello" || strings.Contains(args, "Hello") {
		t.Errorf("prompt %q, args %s", prompt, args)
	}
	if !strings.Contains(env, "PATH=/my/bin:") || strings.Contains(env, "CLAUDECODE") {
		t.Errorf("env %s", env)
	}
	turn.Conversation, turn.Config = runA, Config{PermissionMode: "acceptEdits", OwnMCPServers: true, Model: "opus"}
	called, _, _, _ := claude{}.command(turn)
	got := strings.Join(called, " ")
	if !strings.HasSuffix(got, "--model opus --resume "+runA) || strings.Contains(got, "strict") || !strings.Contains(got, "--permission-mode acceptEdits") {
		t.Errorf("args %s", got)
	}
}

func alive(pid string) bool {
	return exec.Command("kill", "-0", pid).Run() == nil
}

// TestAgentIsEnded: a stop ends the agent with everything it started, also when it does not listen;
// so does silence. A child left behind by an agent that finished does not hold up the result.
func TestAgentIsEnded(t *testing.T) {
	stubborn := `trap '' TERM; echo $$ > pid; sleep 60 & echo $! > child; while :; do sleep 1; done`
	for name, c := range map[string]struct {
		script string
		stop   bool
		want   string
	}{
		"a stop":  {stubborn, true, "agent_stopped"},
		"silence": {stubborn, false, "agent_silent"},
		"a child": {`echo $$ > pid; sleep 60 & echo $! > child; ` + result(`{"status":"done","message":"ok"}`), false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			turn := turnOf(t, c.script)
			turn.Silence, turn.Grace = 5*time.Second, 300*time.Millisecond
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "silence" {
				turn.Silence = 500 * time.Millisecond
			}
			if c.stop {
				time.AfterFunc(500*time.Millisecond, cancel)
			}
			began := time.Now()
			o := turn.Do(ctx)
			if o.Failure != c.want || time.Since(began) > 5*time.Second {
				t.Errorf("%+v after %v", o, time.Since(began))
			}
			time.Sleep(100 * time.Millisecond)
			for _, f := range []string{"pid", "child"} {
				if pid := sh(t, turn.Copy.Work, "cat "+f); alive(pid) {
					t.Errorf("%s %s is still there", f, pid)
				}
			}
		})
	}
}

// TestEndLeftover: only a process that names the run is ended.
func TestEndLeftover(t *testing.T) {
	start := func(program, arg, env string) int {
		cmd := exec.Command(program, arg)
		cmd.Env = append(os.Environ(), "FAKE_COMMAND=sleep", runMark+"="+env)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		return cmd.Process.Pid
	}
	self, err := os.Executable() // macOS hides the environment of a script, that is of /bin/sh
	if err != nil {
		t.Fatal(err)
	}
	script := fakeClaude(t, "sleep 60")
	ours, marked, foreign := start(script, runA, ""), start(self, "x", runA), start(script, runB, runB)
	time.Sleep(100 * time.Millisecond)
	_ = EndLeftover(ours, runA, t.TempDir(), time.Second)
	_ = EndLeftover(marked, runA, t.TempDir(), time.Second)
	_ = EndLeftover(foreign, runA, t.TempDir(), time.Second)
	_ = EndLeftover(0, runA, t.TempDir(), time.Second)
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(ours, 0) == nil || syscall.Kill(marked, 0) == nil {
		t.Error("the leftover is still there")
	}
	if syscall.Kill(foreign, 0) != nil {
		t.Error("a process of somebody else was ended")
	}
}
