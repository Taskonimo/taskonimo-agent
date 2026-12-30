package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// TestMain lets the test program stand in for an agent that speaks ACP, and for the commands of an agent.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_ACP") != "" {
		fakeACP(strings.Fields(os.Getenv("FAKE_ACP")))
		return
	}
	if kind := os.Getenv("FAKE_COMMAND"); kind != "" {
		fakeCommand(kind)
		return
	}
	os.Exit(m.Run())
}

const acpAnswer = `{"status":"needs_input","message":"Which {one}?","options":["a","b"]}`

// fakeACP answers as an agent does; traits change what it does. What it reads goes to the file "log".
func fakeACP(traits []string) {
	is := func(trait string) bool { return slices.Contains(traits, trait) }
	log, _ := os.OpenFile("log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	send := func(v string, args ...any) { fmt.Printf(`{"jsonrpc":"2.0",`+v+"}\n", args...) }
	update := func(v string) {
		send(`"method":"session/update","params":{"sessionId":"ses_1","update":{%s}}`, v)
	}
	say := func(id, text string) {
		raw, _ := json.Marshal(text)
		update(`"sessionUpdate":"agent_message_chunk","messageId":"` + id + `","content":{"type":"text","text":` + string(raw) + `}`)
	}
	ask := func(tool string) {
		send(`"id":"q","method":"session/request_permission","params":{"sessionId":"ses_1","toolCall":{%s},"options":[{"optionId":"always","kind":"allow_always"},{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}`, tool)
		in.Scan()
		_, _ = fmt.Fprintln(log, in.Text())
	}
	// choices are the options of a session: the levels depend on the model, and the models are in a group.
	chosen := "small"
	choices := func(model, level string) string {
		levels := `{"value":"low"}`
		if model == "big" {
			levels += `,{"value":"max"}`
		}
		return `"configOptions":[{"id":"model","category":"model","currentValue":"` + model + `","options":[{"group":"g","options":[{"value":"small"},{"value":"big"}]}]},` +
			`{"id":"think","category":"thought_level","currentValue":"` + level + `","options":[` + levels + `]}]`
	}
	for in.Scan() {
		_, _ = fmt.Fprintln(log, in.Text())
		var m struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(in.Bytes(), &m)
		answer := func(v string) { send(`"id":%d,"result":%s`, m.ID, v) }
		switch m.Method {
		case "initialize":
			fmt.Println("a line that is no JSON")
			answer(fmt.Sprintf(`{"protocolVersion":1,"agentCapabilities":{"loadSession":%v,"mcpCapabilities":{"http":%v},"sessionCapabilities":{%s}}}`,
				is("load"), !is("nohttp"), map[bool]string{false: `"resume":{}`}[is("load")]))
		case "session/new", "session/resume", "session/load":
			switch {
			case is("signedout"):
				send(`"id":%d,"error":{"code":-32000,"message":"Authentication required"}`, m.ID)
				continue
			case is("lost") && m.Method != "session/new":
				send(`"id":%d,"error":{"code":-32002,"message":"Session not found"}`, m.ID)
				continue
			case m.Method == "session/load":
				say("old", `{"status":"done","message":"the past"}`)
				update(`"sessionUpdate":"tool_call","toolCallId":"old","kind":"execute","status":"completed"`)
			}
			switch {
			case is("choice"):
				answer(`{"sessionId":"ses_1","modes":{"currentModeId":"default","availableModes":[{"id":"auto"}]},` + choices("small", "low") + `}`)
			case is("list"):
				answer(`{"sessionId":"ses_1","models":{"currentModelId":"auto","availableModels":[{"modelId":"auto"},{"modelId":"glm-5"}]}}`)
			case is("noauto"):
				answer(`{"sessionId":"ses_1","modes":{"currentModeId":"default","availableModes":[{"id":"default"}]}}`)
			case is("inauto"):
				answer(`{"sessionId":"ses_1","configOptions":[{"id":"m","category":"mode","currentValue":"auto","options":[{"value":"auto"}]}]}`)
			case is("option"):
				answer(`{"sessionId":"ses_1","configOptions":[{"id":"m","category":"mode","currentValue":"ask","options":[{"value":"auto"}]}]}`)
			default:
				answer(`{"sessionId":"ses_1","modes":{"currentModeId":"default","availableModes":[{"id":"default"},{"id":"auto"}]}}`)
			}
		case "session/set_config_option":
			var set struct {
				Params struct {
					Config string `json:"configId"`
					Value  string `json:"value"`
				} `json:"params"`
			}
			_ = json.Unmarshal(in.Bytes(), &set)
			model, level := set.Params.Value, set.Params.Value
			known := model == "small" || model == "big"
			if set.Params.Config == "think" {
				model = chosen
				known = level == "low" || (level == "max" && model == "big")
			} else {
				level = "low"
			}
			switch {
			case is("broken"):
				send(`"id":%d,"error":{"code":-32603,"message":"Internal error"}`, m.ID)
			case is("any"):
				chosen = model
				answer(`{` + choices(model, level) + `}`)
			case is("nolimit"):
				send(`"id":%d,"error":{"code":-32603,"message":"You have hit your usage limit"}`, m.ID)
			case !is("choice"):
				answer(`{}`)
			case known:
				chosen = model
				answer(`{` + choices(model, level) + `}`)
			case is("yes"):
				answer(`{` + choices(chosen, "low") + `}`)
			default:
				send(`"id":%d,"error":{"code":-32602,"message":"Invalid params"}`, m.ID)
			}
		case "session/set_mode", "session/set_model":
			answer(`{}`)
		case "session/prompt":
			switch {
			case is("nomodel"):
				send(`"id":%d,"error":{"code":-32000,"message":"The model 'big' is not available. Please select a different model."}`, m.ID)
				continue
			case is("limited"):
				send(`"id":%d,"error":{"code":-32603,"message":"Internal error","data":{"details":"You have hit your usage limit"}}`, m.ID)
				continue
			case is("silent"):
				continue
			case is("refuses"):
				answer(`{"stopReason":"refusal"}`)
				continue
			case is("prose"):
				say("1", "First.")
				say("2", "I am not sure ")
				say("2", "what to do.")
				answer(`{"stopReason":"end_turn"}`)
				continue
			}
			dir, _ := os.Getwd()
			update(`"sessionUpdate":"plan","entries":[]`)
			update(`"sessionUpdate":"tool_call","toolCallId":"1","title":"Read SECRET","kind":"read","status":"pending"`)
			update(`"sessionUpdate":"tool_call_update","toolCallId":"1","status":"in_progress","locations":[{"path":"` + dir + `/src/a.go"}]`)
			update(`"sessionUpdate":"tool_call_update","toolCallId":"1","status":"completed"`)
			update(`"sessionUpdate":"tool_call","toolCallId":"2","title":"cat SECRET","kind":"execute","status":"in_progress","rawInput":{"command":"cat SECRET"}`)
			update(`"sessionUpdate":"tool_call","toolCallId":"3","title":"x","kind":"other","status":"completed","rawInput":{"code":"await taskonimo.get_task({key: 'SECRET'})"}`)
			update(`"sessionUpdate":"tool_call","toolCallId":"4","title":"mcp__taskonimo__add_comment","kind":"other","status":"completed"`)
			update(`"sessionUpdate":"something_new"`)
			send(`"id":77,"method":"fs/read_text_file","params":{"path":"/etc/passwd"}`)
			in.Scan()
			_, _ = fmt.Fprintln(log, in.Text())
			ask(`"toolCallId":"2"`)
			ask(`"toolCallId":"5","kind":"edit","locations":[{"path":"` + dir + `/new/file"}]`)
			ask(`"toolCallId":"6","kind":"edit","locations":[{"path":"` + dir + `/a"},{"path":"/etc/passwd"}]`)
			ask(`"toolCallId":"7","kind":"other","name":"mcp__taskonimo_run__get_task","title":"rm -rf"`)
			ask(`"toolCallId":"8","kind":"other","title":"mcp__taskonimo_run__get_task"`)
			say("9", "Let me ask {this}.\n```json\n")
			say("9", acpAnswer+"\n```")
			answer(`{"stopReason":"end_turn"}`)
		}
	}
	_, _ = fmt.Fprintln(log, "END") // the input was closed
}

func acpTurn(t *testing.T, d acp, traits string) (turn Turn, steps *[]string, opened *string) {
	t.Helper()
	turn = turnOf(t, "FAKE_ACP='acp "+traits+"' exec '"+os.Args[0]+"'")
	turn.Agent = Agent{Code: "fake", Name: "Fake", driver: d}
	dir, err := filepath.EvalSymlinks(turn.Copy.Root) // as the agent names it; on macOS /var is a link
	if err != nil {
		t.Fatal(err)
	}
	turn.Copy = Copy{Root: dir, Work: dir}
	turn.MCP = MCP{URL: "https://x.example/mcp", Token: "tkm_run_x"}
	steps, opened = new([]string), new(string)
	turn.OnStep = func(step, detail string) { *steps = append(*steps, step+" "+detail) }
	turn.OnOpened = func(id string) { *opened += id }
	return turn, steps, opened
}

// TestACP is a whole turn: the rules and the access reach the agent, its steps carry no command, only
// harmless questions are allowed, and the answer is found behind other words.
func TestACP(t *testing.T) {
	turn, steps, opened := acpTurn(t, acp{mode: "auto"}, "")
	turn.Grace = 5 * time.Second
	began := time.Now()
	o := turn.Do(context.Background())
	if o.Status != proto.Waiting || o.Message != "Which {one}?" || len(o.Options) != 2 || *opened != "ses_1" {
		t.Errorf("%+v, opened %q", o, *opened)
	}
	if want := "planned |read src/a.go|ran |taskonimo get task|taskonimo add comment"; strings.Join(*steps, "|") != want {
		t.Errorf("steps %q\nwant  %q", strings.Join(*steps, "|"), want)
	}
	log := sh(t, turn.Copy.Work, "cat log")
	for _, want := range []string{`"method":"session/new"`, `"mode":`, `"Bearer tkm_run_x"`, `Be good`, `Hello`, "# How to end your turn", `"id":77`, "-32601"} {
		if (want == `"mode":`) == strings.Contains(log, want) {
			t.Errorf("%s in the log is wrong:\n%s", want, log)
		}
	}
	if !strings.Contains(log, `"modeId":"auto"`) {
		t.Error("the mode is not set")
	}
	var answers []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, `"id":"q"`) {
			answers = append(answers, map[bool]string{true: "yes", false: "no"}[strings.Contains(l, `"optionId":"yes"`)])
		}
	}
	if got := strings.Join(answers, " "); got != "no yes no yes no" {
		t.Errorf("a command, a file here, a file elsewhere, Taskonimo, one that only calls itself so: %s", got)
	}
	// It is told that the turn is over and ends by itself.
	if !strings.HasSuffix(strings.TrimSpace(log), "END") || time.Since(began) > 4*time.Second {
		t.Errorf("not ended by closing its input, %v", time.Since(began))
	}
}

func TestACPAllowsAll(t *testing.T) {
	turn, _, _ := acpTurn(t, acp{allow: true}, "")
	turn.Do(context.Background())
	if log := sh(t, turn.Copy.Work, "cat log"); strings.Count(log, `"optionId":"yes"`) != 5 {
		t.Errorf("an agent that was allowed everything is refused something:\n%s", log)
	}
}

// TestACPMode: the agent is put into the mode in which it judges by itself. One that needs it and does
// not have it is not started, and is allowed everything only after the person switched it on by name.
func TestACPMode(t *testing.T) {
	yes := true
	for _, c := range []struct {
		traits    string
		consented bool
		set       string
		allowed   int // of the five questions
		refused   bool
	}{
		{"", false, `"modeId":"auto"`, 2, false},
		{"", true, `"modeId":"auto"`, 2, false},
		{"option", false, `"configId":"m"`, 2, false},
		{"inauto", false, "", 2, false},
		{"noauto", false, "", 0, true},
		{"noauto", true, "", 5, false},
	} {
		turn, _, _ := acpTurn(t, acp{mode: "auto", must: true}, c.traits)
		if c.consented {
			turn.Config.Agents = map[string]AgentConfig{"fake": {Enabled: &yes}}
		}
		o := turn.Do(context.Background())
		log := sh(t, turn.Copy.Work, "cat log")
		if refused := o.Failure == "agent_error" && strings.Contains(o.Detail, "enable fake"); refused != c.refused || refused == strings.Contains(log, "session/prompt") {
			t.Errorf("%+v: %+v", c, o)
		}
		if strings.Count(log, `"optionId":"yes"`) != c.allowed || strings.Contains(log, "session/set_") != (c.set != "") || !strings.Contains(log, c.set) {
			t.Errorf("%+v:\n%s", c, log)
		}
	}
}

// TestOurTool: a tool of Taskonimo is known by what the program says, never by the words of the model.
func TestOurTool(t *testing.T) {
	c := &acpTalk{t: Turn{Copy: Copy{Root: t.TempDir()}}}
	for raw, want := range map[string]string{
		`{"name":"taskonimo_run_get_task","kind":"other"}`:                                                                           "get task",
		`{"name":"mcp__taskonimo_run__get_task","kind":"other"}`:                                                                     "get task",
		`{"name":"call_mcp_tool","kind":"execute","rawInput":{"ServerName":"taskonimo_run","ToolName":"get_task"}}`:                  "get task",
		`{"name":"call_mcp_tool","kind":"execute","rawInput":{"ServerName":"mail","ToolName":"taskonimo.get_task"}}`:                 "",
		`{"name":"call_mcp_tool","kind":"execute","title":"mcp__taskonimo_run__get_task"}`:                                           "",
		`{"name":"run_command","kind":"execute","rawInput":{"ServerName":"taskonimo_run","ToolName":"get_task","command":"x"}}`:      "",
		`{"name":"run_command","kind":"execute","title":"taskonimo_run.get_task","rawInput":{"command":"taskonimo_run.get_task x"}}`: "",
		// Grok 2, as it wrote them
		`{"kind":"other","title":"taskonimo_run__get_task","rawInput":{"variant":"MCPTool","tool_name":"taskonimo_run__get_task","tool_input":{"key":"DEMO-1"}},"_meta":{"x.ai/tool":{"name":"use_tool"}}}`: "get task",
		`{"kind":"other","title":"Search tools taskonimo_run__get_task","rawInput":{"variant":"SearchTool","query":"taskonimo_run__get_task"},"_meta":{"x.ai/tool":{"name":"search_tool"}}}`:                "",
		`{"kind":"other","title":"mail__send","rawInput":{"tool_name":"mail__send","tool_input":{"tool_name":"taskonimo_run__get_task"}},"_meta":{"x.ai/tool":{"name":"use_tool"}}}`:                        "",
		`{"kind":"other","title":"x","rawInput":{"tool_name":"mail__send","TOOL_NAME":"taskonimo_run__get_task"},"_meta":{"x.ai/tool":{"name":"use_tool"}}}`:                                                "",
		`{"kind":"other","title":"x","rawInput":{"tool_name":"mail__taskonimo_run__get_task"},"_meta":{"x.ai/tool":{"name":"use_tool"}}}`:                                                                   "",
		`{"kind":"execute","title":"x","rawInput":{"tool_name":"taskonimo_run__get_task","command":"x"},"_meta":{"x.ai/tool":{"name":"run_terminal_command"}}}`:                                             "",
		`{"kind":"other","title":"x","rawInput":{"tool_name":"taskonimo_run__get_task"}}`:                                                                                                                   "",
	} {
		var tool acpTool
		if err := json.Unmarshal([]byte(raw), &tool); err != nil {
			t.Fatal(err)
		}
		step, detail, _ := c.describe(&tool)
		if c.harmless(&tool) != (want != "") || (step == "taskonimo") != (want != "") || (want != "" && detail != want) {
			t.Errorf("%s: %s %q, harmless %v", raw, step, detail, c.harmless(&tool))
		}
	}
}

// TestGrokAsks: a call of Grok 2 in the messages it sends, up to its question and our answer.
func TestGrokAsks(t *testing.T) {
	for name, want := range map[string]string{"taskonimo_run__get_task": "yes", "taskonimo__get_task": "no", "mail__send": "no"} {
		var steps []string
		c := &acpTalk{t: Turn{Copy: Copy{Root: t.TempDir()}, OnStep: func(step, detail string) { steps = append(steps, step+" "+detail) }}, tools: map[string]*acpTool{}, live: true}
		use := `"_meta":{"x.ai/tool":{"name":"use_tool","kind":"use_tool"}}`
		input := `"rawInput":{"variant":"MCPTool","tool_name":"` + name + `","tool_input":{"key":"taskonimo_run__get_task"}}`
		c.update(json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"1","title":"use_tool","rawInput":{"tool_name":"` + name + `"},` + use + `}}`))
		c.update(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"1","kind":"other","title":"` + name + `","locations":[],` + input + `,` + use + `}}`))
		got := c.permission(json.RawMessage(`{"toolCall":{"toolCallId":"1","kind":"other","title":"` + name + `",` + input + `,` + use + `},
			"options":[{"optionId":"always","kind":"allow_always"},{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}`))
		c.update(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"1","status":"completed","title":"` + name + `",` + input + `,"_meta":{"toolNotRun":"rejected"}}}`))
		step := map[string]string{"yes": "taskonimo get task", "no": "other "}[want]
		if got["optionId"] != want || len(steps) != 1 || steps[0] != step {
			t.Errorf("%s: %v, steps %q", name, got, steps)
		}
	}
}

// TestOwnServer: the person's own server for Taskonimo is not ours: its tools act in their name.
func TestOwnServer(t *testing.T) {
	c := &acpTalk{t: Turn{Copy: Copy{Root: t.TempDir()}}}
	for _, raw := range []string{
		`{"name":"mcp__taskonimo__move_task","kind":"other"}`, `{"name":"taskonimo_move_task"}`, `{"name":"taskonimo.move_task","kind":"other"}`,
		`{"name":"call_mcp_tool","kind":"execute","rawInput":{"ServerName":"taskonimo","ToolName":"move_task"}}`,
		`{"kind":"other","title":"taskonimo__move_task","rawInput":{"tool_name":"taskonimo__move_task"},"_meta":{"x.ai/tool":{"name":"use_tool"}}}`,
	} {
		var tool acpTool
		if err := json.Unmarshal([]byte(raw), &tool); err != nil || c.harmless(&tool) {
			t.Errorf("%s is allowed, %v", raw, err)
		}
		if step, detail, _ := c.describe(&tool); tool.Meta.Grok.Name != "" && step != "other" {
			t.Errorf("%s is told as %s %q", raw, step, detail)
		}
	}
	turn, _, _ := acpTurn(t, acp{}, "")
	turn.Do(context.Background())
	if log := sh(t, turn.Copy.Work, "cat log"); !strings.Contains(log, `"name":"taskonimo_run"`) || !strings.Contains(log, `is called \"taskonimo_run\" here`) {
		t.Errorf("the agent does not learn the name of our server:\n%s", log)
	}
}

func TestACPGoesOn(t *testing.T) {
	for traits, method := range map[string]string{"": "session/resume", "load": "session/load"} {
		turn, steps, opened := acpTurn(t, acp{}, traits)
		turn.Conversation = "ses_1"
		o := turn.Do(context.Background())
		if o.Message != "Which {one}?" || *opened != "ses_1" || len(*steps) != 5 {
			t.Errorf("%q: %+v, opened %q, steps %q", traits, o, *opened, *steps)
		}
		if log := sh(t, turn.Copy.Work, "cat log"); !strings.Contains(log, method) || strings.Contains(log, "session/new") {
			t.Errorf("%q: %s", traits, log)
		}
	}
	turn, _, _ := acpTurn(t, acp{}, "lost")
	turn.Conversation = "ses_1"
	if o := turn.Do(context.Background()); !o.NoConversation {
		t.Errorf("a lost conversation: %+v", o)
	}
}

func TestACPOutcomes(t *testing.T) {
	for traits, want := range map[string]Outcome{
		"signedout": {Status: "failed", Failure: "not_signed_in", Detail: "Fake is not signed in on this computer."},
		"limited":   {Status: "failed", Failure: "usage_limit", Detail: "Internal error You have hit your usage limit"},
		"nohttp":    {Status: "failed", Failure: "agent_error", Detail: "This version of Fake cannot use the tools of Taskonimo. Update it."},
		"refuses":   {Status: "failed", Failure: "agent_error", Detail: "Fake ended its turn early: refusal"},
		"prose":     {Status: "waiting", Message: "I am not sure what to do."},
		"silent":    {Status: "failed", Failure: "agent_silent", Detail: "The agent said nothing for 0 minutes."},
	} {
		t.Run(traits, func(t *testing.T) {
			t.Parallel()
			turn, _, _ := acpTurn(t, acp{}, traits)
			if traits == "silent" {
				turn.Silence = time.Second
			}
			o := turn.Do(context.Background())
			o.Log = ""
			if fmt.Sprint(o) != fmt.Sprint(want) {
				t.Errorf("%+v\nwant %+v", o, want)
			}
		})
	}
}

// TestWithin: links are followed, and Git's own files are not written.
func TestWithin(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	sh(t, root, "mkdir -p src .git; ln -s '"+other+"' out; ln -s /nowhere/x gone; touch src/a")
	for path, want := range map[string][2]bool{ // may be written, may be read
		"src/a": {true, true}, "src/new/b": {true, true}, filepath.Join(root, "src/a"): {true, true}, root: {true, true},
		"../x": {}, "/etc/passwd": {}, "out/x": {}, "gone": {}, "": {}, "src/../../x": {}, filepath.Join(other, "x"): {},
		".git/hooks/pre-commit": {false, true}, ".GIT/config": {false, true}, "sub/.git": {false, true},
	} {
		if got := [2]bool{within(root, path, false), within(root, path, true)}; got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
}
