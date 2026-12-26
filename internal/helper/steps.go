package helper

import (
	"net/url"
	"path/filepath"
	"strings"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// toolInput is what the helper looks at in a tool call. Commands, contents and search words are not
// here, so they cannot get out by mistake.
type toolInput struct {
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Path         string `json:"path"`
	Description  string `json:"description"`
	URL          string `json:"url"`
	Code         string `json:"code"` // only searched for the name of a tool of Taskonimo
}

func (in toolInput) file() string {
	for _, p := range []string{in.FilePath, in.NotebookPath, in.Path} {
		if p != "" {
			return p
		}
	}
	return ""
}

func (in toolInput) host() string {
	u, err := url.Parse(in.URL)
	if err != nil {
		return ""
	}
	return short(u.Hostname())
}

// describe turns one tool call of Claude Code into a short step, or false for a call that is not worth one.
func describe(root, tool string, in toolInput) (step, detail string, ok bool) {
	file := in.FilePath
	if file == "" {
		file = in.NotebookPath
	}
	switch tool {
	case "Read":
		return "read", inside(root, file), true
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		return "edited", inside(root, file), true
	case "Bash", "PowerShell":
		return "ran", short(in.Description), true // the agent's own words about the command
	case "Grep", "Glob", "LS", "LSP":
		return "searched", inside(root, in.Path), true
	case "WebFetch":
		return "web", in.host(), true
	case "WebSearch":
		return "web", "", true
	case "TodoWrite", "TaskCreate", "TaskUpdate", "EnterPlanMode", "ExitPlanMode":
		return "planned", "", true
	case "StructuredOutput", "ToolSearch", "BashOutput", "TaskOutput", "TaskList", "TaskGet":
		return "", "", false
	}
	if name, ours := strings.CutPrefix(tool, "mcp__taskonimo__"); ours {
		return "taskonimo", short(strings.ReplaceAll(name, "_", " ")), true
	}
	return "other", short(tool), true
}

// inside is a path relative to the copy; a path elsewhere is not told.
func inside(root, path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "a file outside the project"
	}
	if rel == "." {
		return ""
	}
	return short(rel)
}

func short(s string) string {
	return cut(strings.Join(strings.Fields(s), " "), proto.MaxDetail)
}
