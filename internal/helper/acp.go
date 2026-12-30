package helper

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// acp runs an agent that speaks the Agent Client Protocol (https://agentclientprotocol.com), version 1:
// JSON-RPC, one object per line, over stdin and stdout. The process is started for one turn; the
// conversation is opened again in the next one.
type acp struct {
	args, env []string
	// mode is the mode of a session in which the agent itself judges what is safe, where it has one.
	mode string
	// must: without that mode the agent can do nothing here, unless it is allowed everything.
	must bool
	// allow answers yes to everything the agent asks for; only for an agent with a Risk.
	allow bool
	// efforts are the reasoning levels it takes as an argument, for an agent that has no option for them
	// in a session and does not say when it does not know one.
	efforts []string
}

func (d acp) command(t Turn) (args, env []string, stdin string, err error) {
	args = d.args
	if t.Effort != "" && d.efforts != nil {
		if !slices.Contains(d.efforts, t.Effort) {
			return nil, nil, "", &failure{noEffort, t.Effort}
		}
		args = append(slices.Clone(args), "--effort", t.Effort)
	}
	return args, d.env, "", nil
}

type acpMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *acpError       `json:"error"`
}

type acpError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

const acpSignIn = -32000 // "authentication required"

func (e *acpError) Error() string {
	var data struct {
		Message string `json:"message"`
		Details string `json:"details"`
	}
	_ = json.Unmarshal(e.Data, &data)
	return strings.Join(strings.Fields(e.Message+" "+data.Message+" "+data.Details), " ")
}

var acpLost = regexp.MustCompile(`(?i)not found|no such|unknown session|does not exist|no (session|conversation)`)

type acpTool struct {
	ID        string `json:"toolCallId"`
	Name      string `json:"name"`
	Title     string `json:"title"` // may be the command itself: never told
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Locations []struct {
		Path string `json:"path"`
	} `json:"locations"`
	Input json.RawMessage `json:"rawInput"`
	// Grok gives no name; since version 2 it says here which of its own tools this is.
	Meta struct {
		Grok struct {
			Name string `json:"name"`
		} `json:"x.ai/tool"`
	} `json:"_meta"`

	told bool
}

// acpTalk is one conversation with the program.
type acpTalk struct {
	acp
	t      Turn
	in     *bufio.Reader
	out    io.Writer
	last   int
	s      stream
	live   bool // the turn began: what comes before is the past, told again
	speech strings.Builder
	saying string // the id of the message
	tools  map[string]*acpTool
	plan   bool
}

func (d acp) talk(t Turn, in *bufio.Reader, out io.Writer) stream {
	c := &acpTalk{acp: d, t: t, in: in, out: out, tools: map[string]*acpTool{}}
	c.turn()
	c.said()
	return c.s
}

func (c *acpTalk) fail(format string, args ...any) {
	c.s.ended, c.s.failed, c.s.said = true, true, fmt.Sprintf(format, args...)
}

func (c *acpTalk) turn() {
	var hello struct {
		Version int `json:"protocolVersion"`
		Can     struct {
			Load bool `json:"loadSession"`
			MCP  struct {
				HTTP bool `json:"http"`
			} `json:"mcpCapabilities"`
			Session struct {
				Resume json.RawMessage `json:"resume"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if !c.call("initialize", map[string]any{
		"protocolVersion":    1,
		"clientInfo":         map[string]string{"name": "taskonimo-agent", "title": "Taskonimo", "version": Version},
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
	}, &hello) {
		return
	}
	if hello.Version != 1 {
		c.fail("%s speaks another version of the Agent Client Protocol (%d).", c.t.Agent.Name, hello.Version)
		return
	}

	place := map[string]any{"cwd": c.t.Copy.Work, "mcpServers": []any{map[string]any{
		"type": "http", "name": ourServer, "url": c.t.MCP.URL,
		"headers": []any{map[string]string{"name": "Authorization", "value": "Bearer " + c.t.MCP.Token}},
	}}}
	method := "session/new"
	if c.t.Conversation != "" {
		place["sessionId"] = c.t.Conversation
		switch {
		case len(hello.Can.Session.Resume) > 0 && string(hello.Can.Session.Resume) != "null":
			method = "session/resume"
		case hello.Can.Load:
			method = "session/load"
		default:
			c.fail("This version of %s cannot go on with a conversation. Update it.", c.t.Agent.Name)
			return
		}
	}
	var session acpSession
	if !c.call(method, place, &session) {
		c.s.lost = c.t.Conversation != "" && !c.s.signedOut && acpLost.MatchString(c.s.said)
		return
	}
	id := c.t.Conversation
	if id == "" {
		id = session.ID
	}
	if !hello.Can.MCP.HTTP { // only now: some say so while nobody is signed in
		c.fail("This version of %s cannot use the tools of Taskonimo. Update it.", c.t.Agent.Name)
		return
	}
	if id == "" {
		c.fail("%s did not open a conversation.", c.t.Agent.Name)
		return
	}
	// The mode comes last: with it the agent judges what is safe, and another model may change it.
	if !c.choose(id, &session) {
		return
	}
	if c.mode != "" {
		known := session.Modes.Now == c.mode
		for _, m := range session.Modes.All {
			known = known || m.ID == c.mode
		}
		option, now, offered := modeOption(session.Options, c.mode)
		switch {
		case session.Modes.Now == c.mode || (!known && now):
		case known:
			if !c.call("session/set_mode", map[string]any{"sessionId": id, "modeId": c.mode}, nil) {
				return
			}
		case offered:
			if !c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": option, "value": c.mode}, nil) {
				return
			}
		case c.must && c.t.Config.consented(c.t.Agent):
			c.allow = true
		case c.must:
			c.fail("%[1]s has no Auto mode on this computer: it needs the sandbox of %[1]s and an account with that mode. "+
				"To let it run every command without asking, run there: taskonimo-agent enable %[2]s", c.t.Agent.Name, c.t.Agent.Code)
			return
		}
	}

	c.s.opened, c.live = true, true
	c.t.opened(id)
	var end struct {
		Reason string `json:"stopReason"`
	}
	if !c.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": c.t.whole()}}}, &end) {
		return
	}
	c.said()
	c.s.ended = true
	if end.Reason != "end_turn" && lastAnswer(c.s.messages) == nil {
		c.fail("%s ended its turn early: %s", c.t.Agent.Name, short(strings.ReplaceAll(end.Reason, "_", " ")))
	}
}

type acpSession struct {
	ID    string `json:"sessionId"`
	Modes struct {
		Now string `json:"currentModeId"`
		All []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	} `json:"modes"`
	Models struct { // of an agent without an option for the model
		All []acpModel `json:"availableModels"`
	} `json:"models"`
	Options []acpOption `json:"configOptions"`
}

type acpModel struct {
	ID string `json:"modelId"`
}

type acpOption struct {
	ID       string          `json:"id"`
	Category string          `json:"category"`
	Now      json.RawMessage `json:"currentValue"`
	Options  json.RawMessage `json:"options"`
}

func (o acpOption) is(value string) bool {
	var now string
	return json.Unmarshal(o.Now, &now) == nil && now == value
}

// values are those the agent offers itself. They may stand in groups.
func (o acpOption) values() (found []string) {
	var all []struct {
		Value   string `json:"value"`
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	}
	_ = json.Unmarshal(o.Options, &all)
	for _, v := range all {
		if v.Value != "" {
			found = append(found, v.Value)
		}
		for _, in := range v.Options {
			found = append(found, in.Value)
		}
	}
	return found
}

func (o acpOption) offers(value string) bool { return slices.Contains(o.values(), value) }

func (s *acpSession) option(category string) *acpOption {
	i := slices.IndexFunc(s.Options, func(o acpOption) bool { return o.Category == category })
	if i < 0 {
		return nil
	}
	return &s.Options[i]
}

// choose sets the model and the reasoning level the role names, in this order: the levels depend on the
// model.
func (c *acpTalk) choose(session string, s *acpSession) bool {
	if c.t.Model != "" && !c.set(session, s, "model", c.t.Model, noModel) {
		return false
	}
	return c.t.Effort == "" || c.efforts != nil || c.set(session, s, "thought_level", c.t.Effort, noEffort)
}

// set gives an option of the session a value. A value the agent does not have ends the turn with the
// code lacks, before the agent does anything.
func (c *acpTalk) set(session string, s *acpSession, category, value, lacks string) bool {
	o := s.option(category)
	switch {
	case o != nil && o.is(value):
		return true
	case o != nil:
		var after acpSession
		if !c.call("session/set_config_option", map[string]any{"sessionId": session, "configId": o.ID, "value": value}, &after) {
			// It is gone, or has another reason than the value.
			if !c.s.ended || c.s.signedOut || o.offers(value) || limit.MatchString(c.s.said) {
				return false
			}
			c.s.why = c.s.said
			break
		}
		if len(o.values()) > 0 && !o.offers(value) {
			break // Kiro says yes to every name, and only the prompt fails
		}
		if after.Options == nil {
			return true
		}
		s.Options = after.Options
		if o = s.option(category); o != nil && o.is(value) {
			return true
		}
	case category == "model" && slices.ContainsFunc(s.Models.All, func(m acpModel) bool { return m.ID == value }):
		// Kiro says yes to every name, so the list was looked at.
		return c.call("session/set_model", map[string]any{"sessionId": session, "modelId": value}, nil)
	}
	c.fail("%s", value)
	c.s.lacks = lacks
	return false
}

// modeOption is the option of a session that has the mode among its values; now: it is in it already.
func modeOption(all []acpOption, mode string) (id string, now, ok bool) {
	for _, o := range all {
		var current string
		var values []struct {
			Value string `json:"value"`
		}
		_ = json.Unmarshal(o.Now, &current)
		if o.Category != "mode" || json.Unmarshal(o.Options, &values) != nil {
			continue
		}
		for _, v := range values {
			if v.Value == mode {
				return o.ID, current == mode, true
			}
		}
	}
	return "", false, false
}

func (c *acpTalk) send(v map[string]any) {
	v["jsonrpc"] = "2.0"
	raw, err := json.Marshal(v)
	if err == nil {
		_, _ = c.out.Write(append(raw, '\n')) // a program that is gone is noticed when reading
	}
}

// call sends a request and takes what comes until its answer. false: the turn cannot go on, and the
// stream says why.
func (c *acpTalk) call(method string, params, result any) (ok bool) {
	c.last++
	id := fmt.Sprint(c.last)
	c.send(map[string]any{"id": c.last, "method": method, "params": params})
	lines(c.in, func(m acpMessage, _ []byte) bool {
		switch {
		case m.Method == "" && string(m.ID) == id:
			switch {
			case m.Error != nil:
				c.fail("%s", m.Error.Error())
				// Kiro uses the same code for other errors, such as a model it does not have.
				c.s.signedOut = m.Error.Code == acpSignIn && !aboutModel.MatchString(c.s.said) && !limit.MatchString(c.s.said)
			case result != nil && json.Unmarshal(m.Result, result) != nil:
				c.fail("%s answered %s in an unknown way.", c.t.Agent.Name, method)
			default:
				ok = true
			}
			return true
		case m.Method == "session/update":
			c.update(m.Params)
		case m.Method == "session/request_permission" && m.ID != nil:
			c.send(map[string]any{"id": m.ID, "result": map[string]any{"outcome": c.permission(m.Params)}})
		case m.Method != "" && m.ID != nil:
			c.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
		return false
	})
	return ok
}

// said puts away the message the agent was saying.
func (c *acpTalk) said() {
	if c.speech.Len() > 0 {
		c.s.messages = append(c.s.messages, c.speech.String())
		c.speech.Reset()
	}
}

func (c *acpTalk) update(raw json.RawMessage) {
	var u struct {
		Update struct {
			Kind    string `json:"sessionUpdate"`
			Message string `json:"messageId"`
		} `json:"update"`
	}
	if !c.live || json.Unmarshal(raw, &u) != nil {
		return
	}
	switch u.Update.Kind {
	case "agent_message_chunk":
		var chunk struct {
			Update struct {
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		_ = json.Unmarshal(raw, &chunk)
		if u.Update.Message != c.saying {
			c.said()
			c.saying = u.Update.Message
		}
		if c.speech.Len() < 1<<20 {
			c.speech.WriteString(chunk.Update.Content.Text)
		}
	case "tool_call", "tool_call_update":
		c.said()
		var tool struct {
			Update json.RawMessage `json:"update"`
		}
		_ = json.Unmarshal(raw, &tool)
		if known := c.tool(tool.Update); known != nil {
			c.tell(known)
		}
	case "plan":
		if !c.plan {
			c.plan = true
			c.t.step("planned", "")
		}
	}
}

// tool joins what is said about a tool call to what was said before.
func (c *acpTalk) tool(raw json.RawMessage) *acpTool {
	var id struct {
		ID string `json:"toolCallId"`
	}
	if json.Unmarshal(raw, &id) != nil || id.ID == "" {
		return nil
	}
	known := c.tools[id.ID]
	if known == nil {
		known = &acpTool{}
		c.tools[id.ID] = known
	}
	_ = json.Unmarshal(raw, known) // only the fields that are there
	return known
}

// tell reports a tool call once: as soon as there is something to say about it, or when it began.
func (c *acpTalk) tell(tool *acpTool) {
	if tool.told {
		return
	}
	step, detail, ok := c.describe(tool)
	if detail == "" && (tool.Status == "" || tool.Status == "pending") {
		return
	}
	tool.told = true
	if ok {
		c.t.step(step, detail)
	}
}

// ourServer is the name of our MCP server in an ACP agent. The person may have one of their own called
// "taskonimo", which acts in their name: Grok then leaves ours out without a word, Muse Code refuses it,
// and OpenCode opens both.
const ourServer = "taskonimo_run"

const ourServerRule = "\n\nThe \"taskonimo\" MCP server these rules speak of is called \"" + ourServer + "\" here. " +
	"If there is another MCP server for Taskonimo, never use it: it acts in the name of the person."

var (
	// ourTool finds a tool of Taskonimo in the ways the agents write it: mcp__taskonimo_run__get_task,
	// taskonimo.get_task, taskonimo: get_task.
	ourTool = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])taskonimo(?:_run)?[_./: -]+([a-z]+(?:_[a-z]+)*)`)
	// ourToolName is the name of a tool of our server and nothing else.
	ourToolName = regexp.MustCompile(`^(?:mcp__)?` + ourServer + `[_./:-]+[a-z_]+$`)
)

// ours is the tool of Taskonimo that is called, by what the program says and not the model: its name, or
// for Antigravity and Grok, which have one tool for all servers, what that tool is given.
func (tool *acpTool) ours() (name string, ok bool) {
	if ourToolName.MatchString(tool.Name) {
		return ourTool.FindStringSubmatch(tool.Name)[1], true
	}
	if tool.Meta.Grok.Name == "use_tool" {
		in := map[string]json.RawMessage{} // only the very key that Grok reads: a struct takes TOOL_NAME too
		called := ""
		_ = json.Unmarshal(tool.Input, &in)
		_ = json.Unmarshal(in["tool_name"], &called)
		return strings.CutPrefix(called, ourServer+"__")
	}
	var in struct{ ServerName, ToolName string }
	if tool.Name != "call_mcp_tool" || json.Unmarshal(tool.Input, &in) != nil || in.ServerName != ourServer {
		return "", false
	}
	return in.ToolName, in.ToolName != ""
}

// describe makes a step of a tool call. The title is not used: for a command it is the command.
func (c *acpTalk) describe(tool *acpTool) (step, detail string, ok bool) {
	var in toolInput
	_ = json.Unmarshal(tool.Input, &in)
	path := ""
	if len(tool.Locations) > 0 {
		path = tool.Locations[0].Path
	}
	if path == "" {
		path = in.file()
	}
	if name, ok := tool.ours(); ok {
		return "taskonimo", short(strings.ReplaceAll(name, "_", " ")), true
	}
	switch tool.Meta.Grok.Name {
	case "search_tool": // how Grok finds out what a tool takes
		return "", "", false
	case "use_tool": // of another server, whatever its name says
		return "other", "", true
	}
	switch tool.Kind {
	case "read":
		return "read", inside(c.t.Copy.Root, path), true
	case "edit", "delete", "move":
		return "edited", inside(c.t.Copy.Root, path), true
	case "search":
		return "searched", inside(c.t.Copy.Root, path), true
	case "execute":
		return "ran", short(in.Description), true
	case "fetch":
		return "web", in.host(), true
	case "think", "switch_mode":
		return "", "", false
	}
	for _, text := range []string{tool.Name, tool.Title, in.Code} {
		if m := ourTool.FindStringSubmatch(text); m != nil {
			return "taskonimo", short(strings.ReplaceAll(m[1], "_", " ")), true
		}
	}
	return "other", "", true
}

// permission answers a question of the program. Nobody is here to ask, so only what stays in the copy
// of the project and the tools of Taskonimo are allowed; the agent is told to say what was refused.
func (c *acpTalk) permission(raw json.RawMessage) map[string]any {
	var q struct {
		Tool    json.RawMessage `json:"toolCall"`
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(raw, &q)
	want := []string{"reject_once", "reject_always"}
	if tool := c.tool(q.Tool); c.allow || (tool != nil && c.harmless(tool)) {
		want = []string{"allow_once"}
	}
	for _, kind := range want {
		for _, o := range q.Options {
			if o.Kind == kind {
				return map[string]any{"outcome": "selected", "optionId": o.ID}
			}
		}
	}
	return map[string]any{"outcome": "cancelled"}
}

func (c *acpTalk) harmless(tool *acpTool) bool {
	if _, ok := tool.ours(); ok {
		return true
	}
	switch tool.Kind {
	case "read", "search", "edit", "delete", "move":
		ok := len(tool.Locations) > 0
		for _, l := range tool.Locations {
			ok = ok && within(c.t.Copy.Root, l.Path, tool.Kind == "read" || tool.Kind == "search")
		}
		return ok
	case "think":
		return true
	}
	return false
}

// within: the path really lies in the copy, links followed. Git's own files may only be read: what is
// written there runs later, outside every check.
func within(root, path string, read bool) bool {
	if path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	rest := ""
	for { // the deepest part that exists
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			path = filepath.Join(real, rest)
			break
		}
		if _, err := os.Lstat(path); err == nil || path == filepath.Dir(path) {
			return false // a link to nowhere
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = filepath.Dir(path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	return read || !slices.Contains(strings.Split(strings.ToLower(rel), "/"), ".git")
}
