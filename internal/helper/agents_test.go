package helper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// program puts a fake program into a folder.
func program(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// onlyAgents is a PATH where no agent is but those the test puts there.
func onlyAgents(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return dir
}

func TestScan(t *testing.T) {
	dir := onlyAgents(t)
	c := Config{Path: os.Getenv("PATH")}
	if all := Scan(context.Background(), c); len(all) != 0 {
		t.Fatalf("found %+v", all)
	}
	program(t, dir, "claude", goodClaude)
	program(t, dir, "codex", `[ "$1" = exec ] && echo "--approve-for-me --output-schema --json" || exit 1`)
	program(t, dir, "grok", `echo "You are not authenticated."`)
	program(t, dir, "agy", `[ "$*" = "login --status" ]`)
	program(t, dir, "pi", `exit 1`)
	program(t, dir, "kiro-cli", `[ "$1" = whoami ]`)
	yes, no := true, false
	c.Agents = map[string]AgentConfig{"kiro": {Enabled: &yes}, "antigravity": {Enabled: &no}}
	got := map[string]string{}
	all := Scan(context.Background(), c)
	for _, f := range all {
		got[f.Code] = map[bool]string{true: "off", false: "on"}[f.Off] + " " + f.Missing
	}
	want := map[string]string{
		"claude": "on ", "codex": "on is not signed in. Run: codex login", "grok": "on is not signed in. Run: grok login",
		"antigravity": "off ", "kiro": "on ",
	}
	for code, w := range want {
		if got[code] != w {
			t.Errorf("%s: %q, want %q", code, got[code], w)
		}
	}
	if codes := strings.Join(ready(all), " "); len(got) != len(want) || codes != "claude kiro" {
		t.Errorf("ready: %s of %v", codes, got)
	}
}

// TestRiskNeedsConsent: an agent that asks nobody is not used until the person says so.
func TestRiskNeedsConsent(t *testing.T) {
	for _, a := range Agents {
		risky := a.Code == "opencode" || a.Code == "kiro"
		if (a.Risk != "") != risky || (Config{}).allowed(a) == risky {
			t.Errorf("%s: risk %q", a.Code, a.Risk)
		}
		if d, ok := a.driver.(acp); ok && d.allow && a.Risk == "" {
			t.Errorf("%s is allowed everything without a word about it", a.Code)
		}
		if d, ok := a.driver.(acp); ok && d.must != (a.Unguarded != "") {
			t.Errorf("%s: unguarded %q", a.Code, a.Unguarded)
		}
	}
}

// anyAgent is an agent also when it is not offered yet.
func anyAgent(code string) Agent {
	all := append(slices.Clone(Agents), notYet...)
	i := slices.IndexFunc(all, func(a Agent) bool { return a.Code == code })
	if i < 0 {
		return Agent{}
	}
	return all[i]
}

func drive(t *testing.T, code, script string) (turn Turn, steps *[]string, opened *string) {
	t.Helper()
	turn = turnOf(t, script)
	turn.Agent = anyAgent(code)
	turn.Copy.Root = "/copy"
	turn.MCP = MCP{URL: "https://x.example/mcp", Token: "tkm_run_x", Dir: t.TempDir()}
	steps, opened = new([]string), new(string)
	turn.OnStep = func(step, detail string) { *steps = append(*steps, step+" "+detail) }
	turn.OnOpened = func(id string) { *opened += id }
	return turn, steps, opened
}

const codexTurn = `echo '{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"1","type":"command_execution","command":"cat SECRET","status":"in_progress"}}
{"type":"item.completed","item":{"id":"1","type":"command_execution","command":"cat SECRET","aggregated_output":"SECRET"}}
{"type":"item.completed","item":{"id":"2","type":"file_change","changes":[{"path":"/copy/a.go","kind":"update"},{"path":"/etc/x","kind":"add"}]}}
{"type":"item.completed","item":{"id":"3","type":"mcp_tool_call","server":"taskonimo","tool":"get_task"}}
{"type":"item.completed","item":{"id":"4","type":"web_search","query":"SECRET"}}
{"type":"item.updated","item":{"id":"5","type":"todo_list","items":[]}}
{"type":"item.completed","item":{"id":"5","type":"todo_list","items":[]}}
{"type":"error","message":"Reconnecting... 1/5"}
{"type":"item.completed","item":{"id":"6","type":"agent_message","text":"{\"status\":\"done\",\"message\":\"Fixed\",\"options\":null,\"pull_request_url\":null}"}}
{"type":"turn.completed","usage":{}}'`

func TestCodex(t *testing.T) {
	record := `if [ "$1" = mcp ]; then echo '[{"name":"mail"},{"name":"taskonimo"}]'; exit; fi
for a in "$@"; do printf '[%s]' "$a" >> args; done; cat > prompt; echo "$TASKONIMO_MCP_TOKEN" > token
`
	turn, steps, opened := drive(t, "codex", record+codexTurn)
	o := turn.Do(context.Background())
	if o.Status != proto.Ready || o.Message != "Fixed" || *opened != "th-1" {
		t.Errorf("%+v, opened %q", o, *opened)
	}
	if got, want := strings.Join(*steps, "|"), "ran |edited a.go|edited a file outside the project|taskonimo get task|web |planned "; got != want {
		t.Errorf("steps %q\nwant  %q", got, want)
	}
	args := sh(t, turn.Copy.Work, "cat args")
	for _, want := range []string{"[exec][--json][--approve-for-me]", `[developer_instructions="Be good"]`, `[mcp_servers.taskonimo.url="https://x.example/mcp"]`, "[mcp_servers.mail.enabled=false][-]"} {
		if !strings.Contains(args, want) {
			t.Errorf("no %s in %s", want, args)
		}
	}
	if strings.Contains(args, "tkm_run_x") || strings.Contains(args, "Hello") || sh(t, turn.Copy.Work, "cat prompt") != "Hello" || sh(t, turn.Copy.Work, "cat token") != "tkm_run_x" {
		t.Errorf("the token or the prompt went a wrong way: %s", args)
	}
	turn.Conversation, turn.Config.OwnMCPServers = "th-1", true
	if args, _, _, err := turn.Agent.driver.command(turn); err != nil || !strings.HasSuffix(strings.Join(args, " "), " resume th-1 -") || strings.Contains(strings.Join(args, " "), "mail") {
		t.Errorf("going on: %q, %v", args, err)
	}
	for help, want := range map[string]string{"--effort <LEVEL>": " --effort=low resume th-1 -", "Use --model and --effort to update": ` -c model_reasoning_effort="low" resume th-1 -`} {
		turn, _, _ := drive(t, "codex", `[ "$*" = "exec --help" ] && echo "`+help+`"`)
		turn.Effort, turn.Conversation, turn.Config.OwnMCPServers = "low", "th-1", true
		if args, _, _, err := turn.Agent.driver.command(turn); err != nil || !strings.HasSuffix(strings.Join(args, " "), want) || strings.Count(strings.Join(args, " "), "effort") != 1 {
			t.Errorf("a level, with %s in the help: %q, %v", help, args, err)
		}
	}
	var schema any
	if json.Unmarshal([]byte(codexSchema(answers{proto.Later})), &schema) != nil {
		t.Error("the schema is no JSON")
	}

	// Servers that cannot be switched off must not come along.
	for _, list := range []string{"exit 1", "echo no JSON", `echo '[{"name":"a b"}]'`} {
		turn, _, _ := drive(t, "codex", `[ "$1" = mcp ] && { `+list+`; exit; }; touch started; `+codexTurn)
		if o := turn.Do(context.Background()); o.Failure != "agent_error" || !strings.Contains(o.Detail, "switched off for this turn") {
			t.Errorf("%s: %+v", list, o)
		}
		if _, err := os.Stat(filepath.Join(turn.Copy.Work, "started")); err == nil {
			t.Errorf("%s: it was started", list)
		}
	}

	for what, c := range map[string]struct{ script, failure, detail string }{
		"signed out": {`echo '{"type":"thread.started","thread_id":"t"}
{"type":"turn.failed","error":{"message":"unexpected status 401 Unauthorized: Missing bearer"}}'; exit 1`, "not_signed_in", "Codex is not signed in on this computer."},
		"the limit": {`echo '{"type":"turn.failed","error":{"message":"You have hit your usage limit."}}'; exit 1`, "usage_limit", "You have hit your usage limit."},
		"an error":  {`echo '{"type":"error","message":"the model is gone"}'; exit 1`, "agent_error", "the model is gone"},
		"a crash":   {`exit 3`, "agent_stopped", "The agent ended before it finished (exit status 3)."},
	} {
		turn, _, _ := drive(t, "codex", `[ "$1" = mcp ] && echo "[]" && exit; `+c.script)
		if o := turn.Do(context.Background()); o.Failure != c.failure || o.Detail != c.detail {
			t.Errorf("%s: %+v", what, o)
		}
	}
}

const piTurn = `echo '{"type":"session","version":3,"id":"x"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"user","content":"SECRET"}}
{"type":"tool_execution_start","toolCallId":"1","toolName":"bash","args":{"command":"cat SECRET"}}
{"type":"tool_execution_start","toolCallId":"2","toolName":"edit","args":{"path":"/copy/a.go"}}
{"type":"tool_execution_start","toolCallId":"3","toolName":"mcp__taskonimo__get_task","args":{}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Working."}],"stopReason":"toolUse"}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"{}"},{"type":"text","text":"{\"status\":\"done\",\"message\":\"Fixed\"}"}],"stopReason":"stop"}}
{"type":"agent_settled","aborted":false}'`

func TestPi(t *testing.T) {
	turn, steps, opened := drive(t, "pi", `for a in "$@"; do printf '[%s]' "$a" >> args; done; cat > prompt; env > env; `+piTurn)
	o := turn.Do(context.Background())
	if o.Status != proto.Ready || o.Message != "Fixed" || *opened != runA {
		t.Errorf("%+v, opened %q", o, *opened)
	}
	if got, want := strings.Join(*steps, "|"), "ran |edited a.go|taskonimo get task"; got != want {
		t.Errorf("steps %q\nwant  %q", got, want)
	}
	args, env := sh(t, turn.Copy.Work, "cat args"), sh(t, turn.Copy.Work, "cat env")
	if !strings.Contains(args, "[--session-id]["+runA+"]") || !strings.Contains(args, "# How to end your turn") || strings.Contains(args, "tkm_run_x") ||
		!strings.Contains(env, "TASKONIMO_MCP_TOKEN=tkm_run_x") || sh(t, turn.Copy.Work, "cat prompt") != "Hello" {
		t.Errorf("args %s\nenv %s", args, env)
	}
	turn, _, _ = drive(t, "pi", `echo "$*" > args; echo "No session found matching 'x'" >&2; exit 1`)
	turn.Conversation = runA
	if o := turn.Do(context.Background()); !o.NoConversation || !strings.HasPrefix(sh(t, turn.Copy.Work, "cat args"), "--session "+runA) {
		t.Errorf("a lost conversation: %+v", o)
	}
	turn, _, _ = drive(t, "pi", `echo "No API key found for the selected model." >&2; echo '{"type":"session"}'; exit 1`)
	if o := turn.Do(context.Background()); o.Failure != "not_signed_in" {
		t.Errorf("signed out: %+v", o)
	}
	turn, _, _ = drive(t, "pi", `echo '{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"overloaded"}}
{"type":"agent_settled"}'`)
	if o := turn.Do(context.Background()); o.Failure != "agent_error" || o.Detail != "overloaded" {
		t.Errorf("an error: %+v", o)
	}
}

func TestLastAnswer(t *testing.T) {
	for text, want := range map[string]string{
		`{"status":"done","message":"a"}`: "a",
		"Hm {x} {\"a\":1}\n```json\n{\"status\":\"done\",\"message\":\"has { and }\"}\n```": "has { and }",
		`{"status":"done","message":"first"} then {"status":"failed","message":"last"}`:     "last",
		`{"status":"done"} {"message":"x"} { "status": `:                                    "",
		"nothing": "",
		// Not JSON: what a model wrote in a real turn, and its kin.
		`{"status": "done", "message": "It reads "goodbye." instead of "hello". Done.", "pull_request_url": ""}`: `It reads "goodbye." instead of "hello". Done.`,
		"{\"status\":\"done\",\"message\":\"say \\\"a\\\", \"b\"\nand C:\\\\\"}":                                 "say \"a\", \"b\"\nand C:\\",
		`{"message": "the "last" one" , "status": "done"}`:                                                       `the "last" one`,
	} {
		o, _ := readAnswer(lastAnswer([]string{text, "and some words"}), nil)
		if o.Message != want {
			t.Errorf("%s: %q, want %q", text, o.Message, want)
		}
	}
}
