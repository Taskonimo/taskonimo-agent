package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// claude runs Claude Code with `claude -p`: one process for a turn, the prompt on stdin, one JSON
// object per line on stdout. The id of the conversation is the id of the run.
type claude struct{}

func (claude) command(t Turn) (args, env []string, stdin string, err error) {
	args = []string{"-p", "--output-format", "stream-json", "--verbose", "--json-schema", t.Answers.schema(),
		"--permission-mode", t.Config.PermissionMode, "--permission-prompts", "none",
		"--mcp-config", t.MCP.File, "--append-system-prompt", t.Instructions}
	if !t.Config.OwnMCPServers {
		args = append(args, "--strict-mcp-config")
	}
	// What stands above the person's own settings for this turn: without it Claude Code would go on with
	// another model or level than the role names, and not say so.
	settings := map[string]any{}
	switch {
	case t.Model != "":
		args, env = append(args, "--model", t.Model), []string{"CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK=1"}
		settings["fallbackModel"], settings["switchModelsOnFlag"] = []string{}, false
	case t.Config.Model != "":
		args = append(args, "--model", t.Config.Model)
	}
	if t.Effort != "" {
		if !slices.Contains(claudeEfforts(t), t.Effort) {
			return nil, nil, "", &failure{noEffort, t.Effort}
		}
		args = append(args, "--effort", t.Effort)
		env = append(env, claudeLevel+"="+t.Effort)
		settings["env"] = map[string]string{claudeLevel: t.Effort} // else the one in the person's settings counts
	}
	if len(settings) > 0 {
		raw, err := json.Marshal(settings)
		if err != nil {
			return nil, nil, "", err
		}
		args = append(args, "--settings", string(raw))
	}
	if t.Conversation != "" {
		return append(args, "--resume", t.Conversation), env, t.Prompt, nil
	}
	return append(args, "--session-id", t.Run), env, t.Prompt, nil
}

// claudeLevel is a variable that counts more than --effort.
const claudeLevel = "CLAUDE_CODE_EFFORT_LEVEL"

var claudeEffort = regexp.MustCompile(`--effort <[^>]*>[^()]*\(([^)]*)\)`)

// claudeEfforts are the levels this version of Claude Code has, by its own help. One it does not know it
// only warns about, and then uses its default.
func claudeEfforts(t Turn) []string {
	ctx, cancel := context.WithTimeout(context.Background(), checkTime)
	defer cancel()
	help, err := runnerOf(t.Program, t.Path)(ctx, "--help")
	m := claudeEffort.FindStringSubmatch(help)
	if err != nil || m == nil {
		return nil
	}
	return strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

type claudeLine struct {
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

type claudeResult struct {
	IsError bool            `json:"is_error"`
	Subtype string          `json:"subtype"`
	Result  string          `json:"result"`
	Errors  []string        `json:"errors"`
	Answer  json.RawMessage `json:"structured_output"`
}

func (claude) talk(t Turn, in *bufio.Reader, _ io.Writer) (s stream) {
	lines(in, func(l claudeLine, raw []byte) bool {
		switch l.Type {
		case "system":
			if l.Subtype == "init" && !s.opened {
				s.opened = true
				t.opened(t.Run)
			}
		case "rate_limit_event":
			s.limited = l.Limit.Status == "rejected"
		case "assistant":
			s.signedOut = s.signedOut || l.Error == "authentication_failed"
			claudeSteps(t, l.Message.Content)
		case "result":
			var r claudeResult
			s.ended = json.Unmarshal(raw, &r) == nil
			s.failed, s.answer = r.IsError, nil
			s.said = strings.TrimSpace(r.Result + " " + strings.Join(r.Errors, " "))
			if s.said == "" {
				s.said = r.Subtype
			}
			if !bytes.Equal(r.Answer, []byte("null")) {
				s.answer = r.Answer
			}
			if !r.IsError && len(s.answer) > 0 {
				s.signedOut, s.limited = false, false
			}
		}
		return false
	})
	return s
}

func claudeSteps(t Turn, content json.RawMessage) {
	var blocks []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" {
			continue
		}
		var in toolInput
		_ = json.Unmarshal(b.Input, &in)
		if step, detail, ok := describe(t.Copy.Root, b.Name, in); ok {
			t.step(step, detail)
		}
	}
}

func checkClaude(ctx context.Context, run runner) string {
	help, err := run(ctx, "--help")
	if err != nil {
		return "does not start: " + err.Error()
	}
	for _, option := range []string{"--json-schema", "--permission-prompts", "--strict-mcp-config", "--session-id"} {
		if !strings.Contains(help, option) {
			return "is too old. Run: claude update"
		}
	}
	// Only whether somebody is signed in is looked at; the rest of the answer is dropped.
	out, _ := run(ctx, "auth", "status", "--json")
	var status struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(out), &status) != nil || !status.LoggedIn {
		return "is not signed in. Run: claude auth login"
	}
	return ""
}
