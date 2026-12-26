//go:build real

package helper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// TestRealAgent gives a small task to an agent that is installed and signed in here, in a new
// repository: a tool of Taskonimo, a commit, a question, and the answer to it in a new process.
//
// ENABLED=1 is the person's "enable" of an agent without its own protection here.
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
	called := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Header.Get("Authorization") != "Bearer tkm_run_real" {
			t.Errorf("%s without the token", in.Method)
		}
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
			mu.Lock()
			called++
			mu.Unlock()
			result = `{"content":[{"type":"text","text":"DEMO-1: replace the word hello by goodbye in greet.txt"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(in.ID)+`,"result":`+result+`}`)
	}))
	defer s.Close()

	h, repo := newHome(t), newRepo(t)
	sh(t, repo, "echo hello > greet.txt; git add greet.txt; git commit -qm greet")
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
		Agent: agent, Program: program, Path: os.Getenv("PATH"), Copy: place, Run: runA, MCP: access,
		Config: Config{PermissionMode: "auto", Agents: map[string]AgentConfig{agent.Code: {Enabled: &enabled}}}, Silence: 3 * time.Minute, Grace: 5 * time.Second,
		Instructions: "You work on a task from Taskonimo, and nobody watches you work. The tools of Taskonimo are in the MCP server \"taskonimo\". Do not push.",
		Prompt:       "Read the task DEMO-1 with the taskonimo tool get_task and do it. Commit the change with Git. Then do not finish: ask me which punctuation mark to add at the end of the line, with two options.",
		OnOpened:     func(id string) { conversation = id },
		OnStep:       func(step, detail string) { t.Logf("step %s %q", step, detail) },
	}
	began := time.Now()
	o := turn.Do(context.Background())
	t.Logf("%.0fs, conversation %s: %+v", time.Since(began).Seconds(), conversation, o)
	if o.Status != proto.Waiting || len(o.Options) < 2 || called == 0 {
		t.Errorf("the first turn; calls of Taskonimo: %d", called)
	}
	t.Log(sh(t, place.Work, "git log --oneline; git status --short; cat greet.txt"))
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
