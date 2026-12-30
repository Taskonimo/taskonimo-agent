package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// codex runs Codex with `codex exec --json`: one process for a turn, the prompt on stdin, one JSON
// object per line on stdout, and the answer held to the schema. Codex works in its sandbox, and what
// needs more is judged by its own automatic review.
type codex struct{}

const tokenVariable = "TASKONIMO_MCP_TOKEN" // Codex keeps variables with TOKEN in the name from commands

func (codex) command(t Turn) (args, env []string, stdin string, err error) {
	schema := filepath.Join(t.MCP.Dir, "answer.json")
	if err := os.WriteFile(schema, []byte(codexSchema(t.Answers)), 0o600); err != nil {
		return nil, nil, "", err
	}
	set := func(key string, value any) {
		raw, _ := json.Marshal(value) // a JSON string is a TOML string too
		args = append(args, "-c", key+"="+string(raw))
	}
	args = []string{"exec", "--json", "--approve-for-me", "--output-schema", schema}
	set("developer_instructions", t.Instructions)
	set("mcp_servers.taskonimo.url", t.MCP.URL)
	set("mcp_servers.taskonimo.bearer_token_env_var", tokenVariable)
	set("mcp_servers.taskonimo.required", true)
	set("mcp_servers.taskonimo.default_tools_approval_mode", "approve")
	if t.Model != "" {
		set("model", t.Model)
	}
	if t.Effort != "" {
		if codexHasEffort(t) {
			args = append(args, "--effort="+t.Effort)
		} else {
			set("model_reasoning_effort", t.Effort)
		}
	}
	if !t.Config.OwnMCPServers {
		names, err := codexServers(t)
		if err != nil {
			return nil, nil, "", err
		}
		for _, name := range names {
			set("mcp_servers."+name+".enabled", false)
		}
	}
	if t.Conversation != "" {
		args = append(args, "resume", t.Conversation)
	}
	return append(args, "-"), []string{tokenVariable + "=" + t.MCP.Token}, t.Prompt, nil
}

// codexHasEffort: newer versions have an option for the level and call the setting deprecated; versions
// up to 0.170 at least do not start with that option.
func codexHasEffort(t Turn) bool {
	ctx, cancel := context.WithTimeout(context.Background(), checkTime)
	defer cancel()
	help, err := runnerOf(t.Program, t.Path)(ctx, "exec", "--help")
	return err == nil && strings.Contains(help, "--effort <") // other options speak of it in their help
}

// codexSchema is the answer in the strict form the service behind Codex takes: every field is
// required, and one that is not needed is null.
func codexSchema(a answers) string {
	field, name := "", ""
	if a.has(proto.Later) {
		field, name = `"wake_in_minutes":{"type":["integer","null"]},`, `"wake_in_minutes",`
	}
	return `{"type":"object","additionalProperties":false,"properties":{` +
		`"status":{"type":"string","enum":[` + a.enum() + `]},` + field +
		`"message":{"type":"string"},` +
		`"options":{"type":["array","null"],"items":{"type":"string"}},` +
		`"pull_request_url":{"type":["string","null"]}},"required":["status",` + name + `"message","options","pull_request_url"]}`
}

// codexServers are the MCP servers the person set up in Codex. Without the full list the agent does
// not start: it would have servers it must not have.
func codexServers(t Turn) (names []string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTime)
	defer cancel()
	out, err := runnerOf(t.Program, t.Path)(ctx, "mcp", "list", "--json")
	var servers []struct {
		Name string `json:"name"`
	}
	if err == nil {
		err = json.Unmarshal([]byte(out), &servers)
	}
	if err != nil {
		return nil, fmt.Errorf("the MCP servers of Codex cannot be listed, so they cannot be switched off for this turn: %w", err)
	}
	for _, s := range servers {
		if s.Name == "taskonimo" {
			continue // ours takes its place
		}
		if !codexName.MatchString(s.Name) {
			return nil, fmt.Errorf("the MCP server %q of Codex cannot be switched off for this turn: rename it", short(s.Name))
		}
		names = append(names, s.Name)
	}
	return names, nil
}

var codexName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type codexLine struct {
	Type    string   `json:"type"`
	Thread  string   `json:"thread_id"`
	Message string   `json:"message"`
	Error   codexErr `json:"error"`
	Item    struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Server  string `json:"server"`
		Tool    string `json:"tool"`
		Changes []struct {
			Path string `json:"path"`
		} `json:"changes"`
	} `json:"item"`
}

type codexErr struct {
	Message string `json:"message"`
}

func (codex) talk(t Turn, in *bufio.Reader, _ io.Writer) (s stream) {
	planned := false
	lines(in, func(l codexLine, _ []byte) bool {
		switch l.Type {
		case "thread.started":
			if !s.opened && l.Thread != "" {
				s.opened = true
				t.opened(l.Thread)
			}
		case "turn.completed":
			s.ended, s.failed = true, false
		case "turn.failed":
			s.ended, s.failed, s.said = true, true, l.Error.Message
		case "error": // it may try again and succeed
			s.said = l.Message
		case "item.started":
			if l.Item.Type == "command_execution" {
				t.step("ran", "") // the command itself is not told
			}
		case "item.completed":
			switch l.Item.Type {
			case "agent_message":
				s.messages = append(s.messages, l.Item.Text)
			case "file_change":
				for _, c := range l.Item.Changes {
					t.step("edited", inside(t.Copy.Root, c.Path))
				}
			case "mcp_tool_call":
				if l.Item.Server == "taskonimo" {
					t.step("taskonimo", short(strings.ReplaceAll(l.Item.Tool, "_", " ")))
				} else {
					t.step("other", short(l.Item.Tool))
				}
			case "web_search":
				t.step("web", "")
			}
		}
		if l.Item.Type == "todo_list" && !planned {
			planned = true
			t.step("planned", "")
		}
		return false
	})
	if !s.ended && s.said != "" { // it gave up before the turn
		s.ended, s.failed = true, true
	}
	return s
}

func checkCodex(ctx context.Context, run runner) string {
	help, err := run(ctx, "exec", "--help")
	if err != nil {
		return "does not start: " + err.Error()
	}
	for _, option := range []string{"--approve-for-me", "--output-schema", "--json"} {
		if !strings.Contains(help, option) {
			return "is too old. Run: codex update"
		}
	}
	return signedIn("codex login", "login", "status")(ctx, run)
}
