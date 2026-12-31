package helper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// The answers are cut from those of the real programs.
var modelAnswers = map[string]struct{ args, out, want string }{
	"claude": {"--print --verbose --input-format stream-json --output-format stream-json --strict-mcp-config --settings {\"disableAllHooks\":true} --no-session-persistence", `{"type":"system","subtype":"hook_started"}
{"type":"control_response","response":{"subtype":"success","request_id":"other","response":{"models":[{"value":"no"}]}}}
{"type":"control_response","response":{"subtype":"success","request_id":"taskonimo-models","response":{"models":[{"value":"default","resolvedModel":"claude-opus-5-6","displayName":"Default (recommended)","supportedEffortLevels":["low","max"]},{"value":"opus","resolvedModel":"claude-opus-5-6","displayName":"Opus 5.6","supportedEffortLevels":["low","max"]},{"value":"sonnet[1m]","resolvedModel":"claude-sonnet-5-6[1m]","displayName":"Sonnet (1M context)","supportedEffortLevels":["low"]},{"value":"claude-haiku-4-5","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku 4.5"},{"value":"fable","resolvedModel":"claude-fable-5-1","displayName":"Fable 5.1"},{"value":"claude-fable-5-1","resolvedModel":"claude-fable-5-1","displayName":"Fable 5.1 itself"},{"value":"next","resolvedModel":"claude-next","displayName":"Next","disabled":true}]}}}
`,
		"opus=Opus 5.6*[low max] sonnet[1m]=Sonnet (1M context)*[low] fable=Fable 5.1*[] claude-opus-5-6=Opus 5.6[low max] claude-sonnet-5-6[1m]=Sonnet (1M context)[low] claude-fable-5-1=Fable 5.1 itself[] claude-haiku-4-5=Haiku 4.5[]"},
	"muse": {"serve --no-session-log", `{"jsonrpc":"2.0","id":"1","result":{"serverInfo":{"name":"muse"}}}
{"jsonrpc":"2.0","method":"news","params":{}}
{"jsonrpc":"2.0","id":"2","result":{"models":[{"modelId":"muse-ember-1.1","displayLabel":"Muse Ember 1.1","variants":["low"]}]}}
`, "muse-ember-1.1=Muse Ember 1.1[]"},
	"codex": {"debug models", `{"models":[
{"slug":"gpt-reserve","visibility":"hide","supported_reasoning_levels":[{"effort":"low"}]},
{"slug":"gpt-6-luna","display_name":"GPT-6-Luna","visibility":"list","supported_reasoning_levels":[{"effort":"low","description":"Fast"},{"effort":"xhigh"}]},
{"slug":"gpt-x","visibility":"list"}]}`, "gpt-6-luna=GPT-6-Luna[low xhigh] gpt-x[]"},
	"antigravity": {"models", "Fetching available models...\ngemini-helium-high\tGemini Helium (High)\ngemini-helium-low\tGemini Helium (Low)\ngemini-4-hydrogen-xhigh\tGemini Hydrogen (XHigh)\nplain\tPlain (beta)\n",
		"gemini-helium=Gemini Helium[high low] gemini-4-hydrogen=Gemini Hydrogen[xhigh] plain=Plain (beta)[]"},
	"grok":     {"models", "You are logged in with grok.com.\n\nDefault model: grok-4.7\n\nAvailable models:\n  * grok-4.7 (default)\n  - grok-code\n", "grok-4.7[] grok-code[]"},
	"opencode": {"models --standalone", "opencode/big-pickle\nopenrouter/a/b:free\n", "opencode/big-pickle[] openrouter/a/b:free[]"},
	"kiro": {"chat --list-models --format json", `{"models":[{"model_name":"auto","model_id":"auto","rate_unit":"Credit"},{"model_id":"glm-5"}],"default_model":"auto"}`,
		"auto[low medium high xhigh max] glm-5[low medium high xhigh max]"},
}

func TestModels(t *testing.T) {
	for _, a := range Agents {
		c, ok := modelAnswers[a.Code]
		if ok != (a.models != nil) {
			t.Errorf("%s: asked for its models: %v", a.Code, a.models != nil)
		}
		if !ok {
			continue
		}
		say := func(out string, err error) string {
			models, _ := a.models(context.Background(), func(_ context.Context, _ question, args ...string) (string, error) {
				if got := strings.Join(args, " "); got != c.args && (a.Code != "muse" || got != "acp") {
					t.Errorf("%s is asked with %q", a.Code, args)
				}
				return out, err
			})
			var got []string
			for _, m := range models {
				if m.Efforts == nil {
					t.Errorf("%s: %s has null for its levels", a.Code, m.ID)
				}
				name := m.ID
				if m.Name != "" {
					name += "=" + m.Name
				}
				if m.Newest {
					name += "*"
				}
				got = append(got, name+fmt.Sprint(m.Efforts))
			}
			return strings.Join(got, " ")
		}
		if got := say(c.out, nil); got != c.want {
			t.Errorf("%s: %s\nwant %s", a.Code, got, c.want)
		}
		// A version that answers in another way costs the list and nothing else.
		for _, out := range []string{"", "Something new\n  for you\n", `{}`, `{"models":"x"}`, `[]`, "\x00\x1b[31m"} {
			if got := say(out, nil); got != "" {
				t.Errorf("%s makes %q of %q", a.Code, got, out)
			}
		}
		if got := say("", errors.New("exit 1")); got != "" {
			t.Errorf("%s makes %q of an error", a.Code, got)
		}
	}
}

// TestModelsAreTold: the server hears a list once, and again when the program is another one.
func TestModelsAreTold(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	codex, _ := agentOf("codex")
	fake := fakeProgram(t, "codex", `echo x >> '`+h.path("asked")+`'; cat '`+h.path("list")+`'`)
	list := func(model string) {
		if err := os.WriteFile(h.path("list"), []byte(`{"models":[{"slug":"`+model+`"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list("gpt-1")
	s.find = func(string) []Found { return []Found{{Agent: codex, Program: fake}} }
	startHelper(t, h, s)
	told := func() (models []string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, in := range s.asked {
			for _, m := range in.Models["codex"] {
				models = append(models, m.ID)
			}
		}
		return models
	}
	until(t, "the list", func() bool { return fmt.Sprint(told()) == "[gpt-1]" })
	list("gpt-2")
	time.Sleep(700 * time.Millisecond) // two more looks
	if got := fmt.Sprint(told()); got != "[gpt-1]" || strings.Count(text(h, "asked"), "x") != 1 {
		t.Errorf("told %s, asked %q", got, text(h, "asked"))
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(fake, later, later); err != nil {
		t.Fatal(err)
	}
	until(t, "the new list", func() bool { return fmt.Sprint(told()) == "[gpt-1 gpt-2]" })
}

// TestModelsAskedAgain: when the person wants it, all agents are asked although their lists are new, and the
// server hears that it is done, also when nothing changed.
func TestModelsAskedAgain(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	codex, _ := agentOf("codex")
	fake := fakeProgram(t, "codex", `echo x >> '`+h.path("asked")+`'; cat '`+h.path("list")+`'`)
	list := func(model string) {
		if err := os.WriteFile(h.path("list"), []byte(`{"models":[{"slug":"`+model+`"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list("gpt-1")
	s.find = func(string) []Found { return []Found{{Agent: codex, Program: fake}} }
	startHelper(t, h, s)
	told := func() (models []string, done int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, in := range s.asked {
			for _, m := range in.Models["codex"] {
				models = append(models, m.ID)
			}
			if in.ModelsAsked != "" {
				done++
			}
			if !in.AsksModels {
				t.Error("the helper does not say that it can ask again")
			}
		}
		return models, done
	}
	until(t, "the first list", func() bool { m, _ := told(); return len(m) == 1 })
	list("gpt-2")
	s.set(func() { s.askModels = "first" })
	until(t, "the new list", func() bool { m, n := told(); return fmt.Sprint(m) == "[gpt-1 gpt-2]" && n == 1 })
	s.set(func() { s.askModels = "second" })
	until(t, "the end without news", func() bool { _, n := told(); return n == 2 })
	time.Sleep(700 * time.Millisecond) // two more looks
	if m, n := told(); fmt.Sprint(m) != "[gpt-1 gpt-2]" || n != 2 || strings.Count(text(h, "asked"), "x") != 3 {
		t.Errorf("told %v, done %d times, asked %q", m, n, text(h, "asked"))
	}
	s.set(func() { s.find, s.askModels = func(string) []Found { return nil }, "third" })
	until(t, "the end without agents", func() bool { _, n := told(); return n == 3 })
}

// TestModelsWishedMeanwhile: a wish that comes while the agents are asked for an earlier one is not done with it.
func TestModelsWishedMeanwhile(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	codex, _ := agentOf("codex")
	fake := fakeProgram(t, "codex", `echo x >> '`+h.path("asked")+`'; sleep 1; echo '{"models":[{"slug":"gpt-1"}]}'`)
	s.find = func(string) []Found { return []Found{{Agent: codex, Program: fake}} }
	asked := func() int { return strings.Count(text(h, "asked"), "x") }
	startHelper(t, h, s)
	s.set(func() { s.askModels = "first" })
	until(t, "asked for the first wish", func() bool { return asked() == 2 })
	s.set(func() { s.askModels = "second" })
	until(t, "the second is done", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.asked[len(s.asked)-1].ModelsAsked == "second"
	})
	if asked() != 3 {
		t.Errorf("asked %d times, want 3", asked())
	}
}

// TestMuseOffers: before its first conversation Muse Code has no list. It only answers while its input is
// open, and runs hooks of the person when it ends by itself.
func TestMuseOffers(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir()) // as pwd tells it; on macOS /var is a link
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "/of/the/person")
	seen := t.TempDir()
	script := `if [ "$1" = serve ]; then echo '{"jsonrpc":"2.0","id":"2","result":{"source":"bundledCatalog","models":[]}}'; exit; fi
read -r a; read -r b; echo "$b" > '` + seen + `/asked'; pwd > '` + seen + `/pwd'; echo "$XDG_DATA_HOME $MUSE_NO_AUTO_UPDATE" > '` + seen + `/data'
exec 3<&0; (cat <&3 >/dev/null; touch '` + seen + `/closed') &
sleep 0.3; [ -e '` + seen + `/closed' ] && exit
echo '{"jsonrpc":"2.0","method":"session/update","params":{}}'
echo '%s'
wait; touch '` + seen + `/ended'`
	offer := `{"jsonrpc":"2.0","id":"taskonimo-open","result":{"sessionId":"s","configOptions":[{"id":"mode","category":"mode","options":[{"value":"allowAll"}]},{"id":"model","category":"model","currentValue":"muse-wonder-1.0","options":[{"value":"muse-wonder-1.0","name":"muse-wonder-1.0"},{"value":"muse-ember-1.1","name":"muse-ember-1.1"}]}]}}`
	signedOut := `{"jsonrpc":"2.0","id":"taskonimo-open","error":{"code":-32000,"message":"log in to Muse before opening a session"}}`
	for answer, want := range map[string]string{offer: "[{muse-wonder-1.0  false []} {muse-ember-1.1  false []}]", signedOut: "[]"} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		models, err := museModels(ctx, askerOf(fakeProgram(t, "muse", fmt.Sprintf(script, answer)), os.Getenv("PATH")))
		cancel()
		if got := fmt.Sprint(models); err != nil || got != want {
			t.Errorf("%s, %v\nwant %s", got, err, want)
		}
		dir := sh(t, seen, "cat pwd")
		if data := sh(t, seen, "cat data"); data != dir+"/data 1" || !strings.Contains(sh(t, seen, "cat asked"), `"cwd":"`+dir+`"`) {
			t.Errorf("asked in %s with the data in %s", dir, data)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("its data is still there: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
		if left := sh(t, seen, "ls"); left != "asked\ndata\npwd" {
			t.Errorf("it came to an end of its own: %s", left)
		}
	}
}

// TestAskedInAnEmptyFolder: an agent does not see the project the helper was started from, and what it
// started ends with it.
func TestAskedInAnEmptyFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	out, err := askerOf(fakeProgram(t, "codex", `pwd; ls -A`), os.Getenv("PATH"))(context.Background(), question{})
	dir, more, _ := strings.Cut(out, "\n")
	if err != nil || !strings.Contains(dir, "taskonimo-agent-") || more != "" {
		t.Errorf("asked in %q with %q: %v", dir, more, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	child := t.TempDir() + "/child"
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := askerOf(fakeProgram(t, "codex", `sleep 60 & echo $! > '`+child+`'; wait`), os.Getenv("PATH"))(ctx, question{}); err == nil {
		t.Error("it was not ended")
	}
	raw, _ := os.ReadFile(child)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid == 0 {
		t.Fatal("it did not start")
	}
	until(t, "the end of its child", func() bool { return syscall.Kill(pid, 0) != nil })
}

func TestStaleModels(t *testing.T) {
	v := time.Now().Add(-time.Hour)
	list := []proto.Model{{ID: "m"}}
	for name, c := range map[string]struct {
		o    offer
		want bool
	}{
		"never asked":          {offer{}, true},
		"asked today":          {offer{program: "/a", version: v, asked: time.Now().Add(-23 * time.Hour), models: list}, false},
		"asked yesterday":      {offer{program: "/a", version: v, asked: time.Now().Add(-25 * time.Hour), models: list}, true},
		"another program":      {offer{program: "/b", version: v, asked: time.Now(), models: list}, true},
		"another version":      {offer{program: "/a", version: v.Add(1), asked: time.Now(), models: list}, true},
		"no answer just now":   {offer{program: "/a", version: v, asked: time.Now()}, false},
		"no answer long since": {offer{program: "/a", version: v, asked: time.Now().Add(-2 * time.Hour)}, true},
	} {
		if got := c.o.stale("/a", v); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	known := map[string]offer{"codex": {models: list, told: true}}
	if heard(known, map[string]offer{"codex": {}}) || len(known["codex"].models) != 1 || len(untold(known)) != 0 {
		t.Errorf("an agent that says nothing today loses its list: %+v", known)
	}
	if !heard(known, map[string]offer{"codex": {models: []proto.Model{{ID: "n"}}}}) || untold(known)["codex"][0].ID != "n" {
		t.Errorf("a new list is not told: %+v", known)
	}
}

const claudeHelp = `if [ "$1" = --help ]; then echo "  --effort <level>    Effort level for the current session
                      (low, medium, high, xhigh, max)
  --environment <id>  Create (nope)"; exit; fi
echo "$@" > args; echo "$CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK$CLAUDE_CODE_EFFORT_LEVEL" > env; cat > /dev/null
`

func failing(text string) string {
	return `echo '{"type":"result","subtype":"success","is_error":true,"result":"` + text + `"}'`
}

// TestClaudeChoice: the model and level of a role go to Claude Code, before those of the computer, and
// what it does not have ends the turn with its name.
func TestClaudeChoice(t *testing.T) {
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "low") // the person's own: it counts more than --effort
	turn := turnOf(t, claudeHelp+initLine+"\n"+result(answerDone))
	turn.Model, turn.Effort, turn.Config.Model = "opus", "xhigh", "haiku"
	o := turn.Do(context.Background())
	args, env := sh(t, turn.Copy.Work, "cat args"), sh(t, turn.Copy.Work, "cat env")
	if o.Status != proto.Ready || !strings.Contains(args, "--model opus --effort xhigh") || strings.Contains(args, "haiku") || env != "1xhigh" ||
		!strings.Contains(args, `--settings {"env":{"CLAUDE_CODE_EFFORT_LEVEL":"xhigh"},"fallbackModel":[],"switchModelsOnFlag":false}`) {
		t.Errorf("%+v\n%s\n%q", o, args, env)
	}
	turn.Model, turn.Effort = "", ""
	turn.Do(context.Background())
	if args, env := sh(t, turn.Copy.Work, "cat args"), sh(t, turn.Copy.Work, "cat env"); !strings.Contains(args, "--model haiku") || strings.Contains(args, "--effort") || strings.Contains(args, "--settings") || env != "low" {
		t.Errorf("without a role: %s %q", args, env)
	}

	for _, c := range []struct{ script, model, effort, code, detail string }{
		{claudeHelp + "touch started", "", "nope", noEffort, "nope"},
		{"exit 1", "", "high", noEffort, "high"}, // a version without levels
		{claudeHelp + initLine + "\n" + failing("There is an issue with the selected model (opus-9). It may not exist or you may not have access to it."), "opus-9", "low", noModel, "opus-9"},
		{claudeHelp + initLine + "\n" + failing("API Error: 500 the model stumbled"), "opus", "low", "agent_error", "API Error: 500 the model stumbled"},
		{claudeHelp + initLine + "\n" + failing("There is an issue with the selected model (x)."), "", "", "agent_error", "There is an issue with the selected model (x)."},
	} {
		turn := turnOf(t, c.script)
		turn.Model, turn.Effort = c.model, c.effort
		o := turn.Do(context.Background())
		if o.Failure != c.code || o.Detail != c.detail {
			t.Errorf("%+v: %+v", c, o)
		}
		if _, err := os.Stat(turn.Copy.Work + "/started"); err == nil {
			t.Error("it began with a level it does not have")
		}
	}
}

func TestCodexChoice(t *testing.T) {
	turn, _, _ := drive(t, "codex", `[ "$1" = mcp ] && echo "[]" && exit; [ "$*" = "exec --help" ] && exit; echo "$@" > args; `+codexTurn)
	turn.Model, turn.Effort = "gpt-6-luna", "xhigh"
	if o := turn.Do(context.Background()); o.Status != proto.Ready {
		t.Errorf("%+v", o)
	}
	if args := sh(t, turn.Copy.Work, "cat args"); !strings.Contains(args, `-c model="gpt-6-luna" -c model_reasoning_effort="xhigh"`) {
		t.Error(args)
	}
	for said, want := range map[string]string{
		`The 'gpt-9' model is not supported when using Codex with a ChatGPT account.`:                  noModel,
		`Unsupported value: 'huge' is not supported with the 'gpt-9' model. (param: reasoning.effort)`: noEffort,
		`The model "gpt-9" does not exist or you do not have access to it.`:                            noModel,
		`stream disconnected`: "agent_error",
		`You have hit your usage limit for the gpt-9 model, which is not available until tomorrow.`: "usage_limit",
	} {
		turn, _, _ := drive(t, "codex", `[ "$1" = mcp ] && echo "[]" && exit; cat <<'X'
{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.failed","error":{"message":`+fmt.Sprintf("%q", said)+`}}
X`)
		turn.Model, turn.Effort = "gpt-9", "huge"
		o := turn.Do(context.Background())
		if o.Failure != want || (want == noModel && o.Detail != "gpt-9") || (want == noEffort && o.Detail != "huge") {
			t.Errorf("%s: %+v", said, o)
		}
	}
}

// TestACPChoice: the options of the session take the model and then the level, since the levels depend
// on the model. Nothing begins with a value the agent does not have, also when it says yes to it.
func TestACPChoice(t *testing.T) {
	kiro := acp{efforts: kiroEfforts}
	for _, c := range []struct {
		d                      acp
		traits, model, effort  string
		code, detail, has, not string
	}{
		{acp{}, "choice", "big", "max", "", "", `"value":"big"|"value":"max"`, ""},
		{acp{}, "choice", "small", "low", "", "", "", "set_config_option"},       // it has both already
		{acp{}, "choice", "small", "max", noEffort, "max", "", "session/prompt"}, // only big has it
		{acp{}, "choice", "nope", "", noModel, "nope", "", "session/prompt"},
		{acp{}, "choice yes", "nope", "", noModel, "nope", "", "session/prompt"}, // it says yes and stays with its own
		{acp{}, "", "big", "", noModel, "big", "", "session/prompt"},             // it has no such option
		{acp{}, "", "", "high", noEffort, "high", "", "session/prompt"},
		{acp{mode: "auto"}, "choice", "big", "", "", "", `"modeId":"auto"`, ""},
		{kiro, "list", "glm-5", "high", "", "", `"modelId":"glm-5"`, ""},
		{kiro, "list load", "glm-5", "", "", "", `"modelId":"glm-5"`, ""},
		{kiro, "list", "nope", "", noModel, "nope", "", "session/set_model"},
		{kiro, "list", "", "nope", noEffort, "nope", "", "initialize"},
		{acp{}, "choice broken", "big", "", "agent_error", "Internal error", "", "session/prompt"}, // it has it, and could not
		{acp{}, "choice broken", "nope", "", noModel, "nope", "", "session/prompt"},
		{acp{}, "choice any", "nope", "", noModel, "nope", "", "session/prompt"}, // it says yes and takes the name
		{acp{}, "choice nomodel", "big", "", noModel, "big", "session/prompt", ""},
		{acp{}, "choice nolimit", "nope", "", "usage_limit", "You have hit your usage limit", "", "session/prompt"},
		{acp{}, "choice signedout", "big", "", "not_signed_in", "Fake is not signed in on this computer.", "", "session/prompt"},
	} {
		turn, _, _ := acpTurn(t, c.d, c.traits)
		turn.Model, turn.Effort = c.model, c.effort
		if strings.Contains(c.traits, "load") {
			turn.Conversation = "ses_1"
		}
		o := turn.Do(context.Background())
		log := sh(t, turn.Copy.Work, "touch log; cat log")
		if o.Failure != c.code || (c.code != "" && o.Detail != c.detail) || (c.code == "" && o.Status != proto.Waiting) {
			t.Errorf("%+v: %+v", c, o)
		}
		if c.not != "" && strings.Contains(log, c.not) {
			t.Errorf("%+v: %s in the log:\n%s", c, c.not, log)
		}
		at := 0
		for _, want := range strings.Split(c.has, "|") {
			i := strings.Index(log[at:], want)
			if i < 0 {
				t.Errorf("%+v: no %s in its place in the log:\n%s", c, want, log)
				break
			}
			at += i
		}
	}
	if args, _, _, err := kiro.command(Turn{Effort: "high"}); err != nil || strings.Join(args, " ") != "--effort high" {
		t.Errorf("%q %v", args, err)
	}
}
