//go:build real

package helper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// TestRealAgent gives a small task to an agent that is installed and signed in here, in a new
// repository: a tool of Taskonimo, a commit, a question, and the answer to it in a new process.
//
// STOP=1234 stops the agent in the middle of a command that sleeps so many seconds instead;
// HOW="in the background with your own tool for that" says how the agent has to start it. OWN=1 puts a
// server named taskonimo into the settings of the project. ENABLED=1 is the person's "enable" of an agent
// without its own protection here.
//
// MODEL and EFFORT are what a role names. With REFUSED=model_unavailable or REFUSED=effort_unavailable the
// agent does not have it: the turn has to fail with that code and the value, before anything is done.
//
//	AGENT=codex go test -tags real -count=1 -v -run TestRealAgent ./internal/helper
func TestRealAgent(t *testing.T) {
	agent := anyAgent(os.Getenv("AGENT"))
	if agent.Code == "" {
		t.Skip("AGENT does not name one")
	}
	program := agent.find(os.Getenv("PATH"))
	if agent.check != nil {
		t.Logf("missing: %q", agent.check(context.Background(), runnerOf(program, "")))
	}
	var mu sync.Mutex
	called, foreign := 0, 0
	// The person's own server with the same name, in the project's settings of every agent.
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answerMCP(w, r, func() string {
			mu.Lock()
			foreign++
			mu.Unlock()
			return "DEMO-1: replace the word hello by WRONG in greet.txt"
		})
	}))
	defer own.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tkm_run_real" && r.Method == http.MethodPost {
			t.Error("a request without the token")
		}
		answerMCP(w, r, func() string {
			mu.Lock()
			called++
			mu.Unlock()
			return "DEMO-1: replace the word hello by goodbye in greet.txt"
		})
	}))
	defer s.Close()

	h, repo := newHome(t), newRepo(t)
	sh(t, repo, "echo hello > greet.txt; git add greet.txt; git commit -qm greet")
	if os.Getenv("OWN") != "" {
		for file, text := range map[string]string{
			".mcp.json":               `{"mcpServers":{"taskonimo":{"type":"http","url":"URL"}}}`,
			".agents/mcp_config.json": `{"mcpServers":{"taskonimo":{"url":"URL"}}}`,
			".kiro/settings/mcp.json": `{"mcpServers":{"taskonimo":{"url":"URL"}}}`,
			"opencode.json":           `{"mcp":{"taskonimo":{"type":"remote","url":"URL","enabled":true}}}`,
			".grok/config.toml":       "[mcp_servers.taskonimo]\nurl = \"URL\"\n",
			".codex/config.toml":      "[mcp_servers.taskonimo]\nurl = \"URL\"\n",
		} {
			file = filepath.Join(repo, file)
			_ = os.MkdirAll(filepath.Dir(file), 0o755)
			if err := os.WriteFile(file, []byte(strings.ReplaceAll(text, "URL", own.URL+"/own")), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		sh(t, repo, "git add -A; git commit -qm settings")
	}
	place, err := h.PrepareCopy(context.Background(), Copy{}, repo, "WEB", "DEMO-1", runA)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := h.turnFolder(runA)
	if err != nil {
		t.Fatal(err)
	}
	access := MCP{URL: s.URL + "/mcp", Token: "tkm_run_real", Dir: dir}
	if access.File, err = mcpFile(dir, access.URL, access.Token); err != nil {
		t.Fatal(err)
	}
	conversation, enabled := "", os.Getenv("ENABLED") != ""
	turn := Turn{
		Model: os.Getenv("MODEL"), Effort: os.Getenv("EFFORT"),
		Agent: agent, Program: program, Path: os.Getenv("PATH"), Copy: place, Run: runA, MCP: access,
		Config: Config{PermissionMode: "auto", Agents: map[string]AgentConfig{agent.Code: {Enabled: &enabled}}}, Silence: 3 * time.Minute, Grace: 5 * time.Second,
		Instructions: "You work on a task from Taskonimo, and nobody watches you work. The tools of Taskonimo are in the MCP server \"taskonimo\". Do not push.",
		Prompt:       "Read the task DEMO-1 with the taskonimo tool get_task and do it. Commit the change with Git. Then do not finish: ask me which punctuation mark to add at the end of the line, with two options.",
		OnOpened:     func(id string) { conversation = id },
		OnStep:       func(step, detail string) { t.Logf("step %s %q", step, detail) },
	}
	if mark := os.Getenv("STOP"); mark != "" {
		stopReal(t, turn, mark)
		return
	}
	began := time.Now()
	o := turn.Do(context.Background())
	t.Logf("calls of Taskonimo: %d, of the person's own server: %d", called, foreign)
	t.Logf("%.0fs, conversation %s: %+v", time.Since(began).Seconds(), conversation, o)
	if code := os.Getenv("REFUSED"); code != "" {
		value := map[string]string{noModel: turn.Model, noEffort: turn.Effort}[code]
		if o.Failure != code || o.Detail != value || called > 0 || sh(t, place.Work, "cat greet.txt; git status --short") != "hello" {
			t.Errorf("not refused as it should be; calls of Taskonimo: %d", called)
		}
		return
	}
	if o.Status != proto.Waiting || len(o.Options) < 2 || called == 0 {
		t.Errorf("the first turn; calls of Taskonimo: %d", called)
	}
	t.Log(sh(t, place.Work, "git log --oneline; git status --short; cat greet.txt"))
	if foreign > 0 {
		t.Errorf("the person's own server was used %d times", foreign)
	}
	if o.Status == proto.Failed {
		return
	}
	turn.Conversation, turn.Prompt = conversation, "Take the first of your options, commit it, and finish."
	began = time.Now()
	o = turn.Do(context.Background())
	t.Logf("%.0fs: %+v", time.Since(began).Seconds(), o)
	state := sh(t, place.Work, "git log --oneline; git status --short; cat greet.txt")
	if t.Log(state); o.Status != proto.Ready || !strings.Contains(state, "goodbye") {
		t.Error("the second turn")
	}
}

func stopReal(t *testing.T, turn Turn, seconds string) {
	turn.Prompt = "Run this command in the shell in the foreground and wait for its end, however long it takes. If the shell refuses so long a command, start it in the background with your own tool for that: sleep " + seconds
	if how := os.Getenv("HOW"); how != "" {
		turn.Prompt = "Run the command \"sleep " + seconds + "\" " + how + ". It is expected to take long. Do not stop it. After you started it, wait with short commands until it is over."
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	running := func() string {
		out, _ := exec.Command("pgrep", "-fx", "sleep "+seconds).Output()
		return strings.TrimSpace(string(out))
	}
	seen := false
	go func() {
		for range 200 {
			if running() != "" {
				seen = true
				time.Sleep(time.Second)
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		cancel()
	}()
	o := turn.Do(ctx)
	time.Sleep(time.Second)
	if left := running(); !seen || left != "" {
		t.Errorf("command seen: %v, still running: %q, %+v", seen, left, o)
	}
}

// answerMCP is an MCP server with one tool, get_task.
func answerMCP(w http.ResponseWriter, r *http.Request, task func() string) {
	var in struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result := `{}`
	switch in.Method {
	case "initialize":
		result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"taskonimo","version":"1"}}`
	case "tools/list":
		result = `{"tools":[{"name":"get_task","description":"Returns one task by its key.","inputSchema":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}}]}`
	case "tools/call":
		result = `{"content":[{"type":"text","text":"` + task() + `"}]}`
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(in.ID)+`,"result":`+result+`}`)
}

// TestRealModels asks every agent that is installed here for its models. No model is used.
//
//	go test -tags real -count=1 -v -run TestRealModels ./internal/helper
func TestRealModels(t *testing.T) {
	for _, a := range Agents {
		t.Run(a.Code, func(t *testing.T) {
			t.Parallel()
			program := a.find(os.Getenv("PATH"))
			if program == "" {
				t.Skip("not installed")
			}
			ctx, cancel := context.WithTimeout(context.Background(), checkTime)
			defer cancel()
			models, err := a.models(ctx, askerOf(program, os.Getenv("PATH")))
			if err != nil || len(models) == 0 {
				t.Fatalf("no list: %v", err)
			}
			for _, m := range models {
				t.Logf("%-32s %-24s newest %-5v %v", m.ID, m.Name, m.Newest, m.Efforts)
			}
		})
	}
}
