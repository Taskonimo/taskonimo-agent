package helper

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// pi runs Pi with `pi --mode json`: one process for a turn, one JSON object per line on stdout. The
// id of the conversation is the id of the run.
type pi struct{}

// piExtension gives Pi the tools of Taskonimo for this turn only, without a change in the person's
// settings. The token leaves the environment before the model runs its first command.
const piExtension = `export default function (pi) {
  const token = process.env.` + tokenVariable + `;
  delete process.env.` + tokenVariable + `;
  pi.registerMcpServer("taskonimo", {
    url: process.env.TASKONIMO_MCP_URL,
    headers: { Authorization: "Bearer " + token },
    exposure: "direct", // not only from scripts
  });
}
`

func (pi) command(t Turn) (args, env []string, stdin string, err error) {
	extension := filepath.Join(t.MCP.Dir, "taskonimo.ts")
	if err := os.WriteFile(extension, []byte(piExtension), 0o600); err != nil {
		return nil, nil, "", err
	}
	session := []string{"--session-id", t.Run}
	if t.Conversation != "" {
		session = []string{"--session", t.Conversation} // which has to exist
	}
	return append(session, "--mode", "json", "--extension", extension, "--append-system-prompt", t.Instructions+"\n\n"+t.Answers.rules()),
		[]string{tokenVariable + "=" + t.MCP.Token, "TASKONIMO_MCP_URL=" + t.MCP.URL}, t.Prompt, nil
}

type piLine struct {
	Type    string    `json:"type"`
	Tool    string    `json:"toolName"`
	Args    toolInput `json:"args"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Stop    string          `json:"stopReason"`
		Error   string          `json:"errorMessage"`
	} `json:"message"`
}

func (pi) talk(t Turn, in *bufio.Reader, _ io.Writer) (s stream) {
	lines(in, func(l piLine, _ []byte) bool {
		switch l.Type {
		case "agent_start": // not "session": that comes before it knows whether it can work
			if !s.opened {
				s.opened = true
				t.opened(t.Run)
			}
		case "tool_execution_start":
			if step, detail, ok := piStep(t.Copy.Root, l.Tool, l.Args); ok {
				t.step(step, detail)
			}
		case "message_end":
			if l.Message.Role != "assistant" {
				break
			}
			s.failed, s.said = l.Message.Stop == "error" || l.Message.Stop == "aborted", l.Message.Error
			var blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(l.Message.Content, &blocks)
			text := ""
			for _, b := range blocks {
				if b.Type == "text" {
					text += b.Text
				}
			}
			if text != "" {
				s.messages = append(s.messages, text)
			}
		case "agent_settled":
			s.ended = true
		}
		return false
	})
	return s
}

func piStep(root, tool string, in toolInput) (step, detail string, ok bool) {
	switch tool {
	case "read":
		return "read", inside(root, in.file()), true
	case "edit", "write":
		return "edited", inside(root, in.file()), true
	case "bash":
		return "ran", "", true
	case "grep", "find", "ls":
		return "searched", inside(root, in.file()), true
	}
	if m := ourTool.FindStringSubmatch(tool + " " + in.Code); m != nil {
		return "taskonimo", short(strings.ReplaceAll(m[1], "_", " ")), true
	}
	return "other", short(tool), true
}
