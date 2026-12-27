package helper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// fakeServer keeps runs as Taskonimo does: queued runs are claimed one by one, a claim is repeated
// while the turn lasts, and reports carry ids that count once.
type fakeServer struct {
	*httptest.Server
	t      *testing.T
	folder string
	links  []proto.Link

	mu           sync.Mutex
	queue        []*fakeRun
	runs         map[string]*fakeRun
	working      []string // the runs at work
	places       int      // how many may work at once; 0 is 1
	old          bool     // a server that knows only one run
	asked        []proto.SyncRequest
	askModels    string   // the person wants the lists again
	askedAtClaim int      // how many of them came before the first claim
	claims       []string // the runs a claim said it has, joined
	reports      int
	role         map[string][2]string                     // model and level a claim names, by run
	more         func(run string, out *proto.ClaimAnswer) // what a claim says besides
	lookIn       int
	streams      map[chan struct{}]bool
	syncs        int
	revoked      bool
	loseOne      map[string]bool // the next answer of this kind gets lost after it was done
	refuse       string          // a message the server does not take
	offline      bool
	proxy        int // the status a proxy answers with in place of the server
	proxied      map[string]int
	gotProto     map[string]bool
	agents       []string                     // what the helper said last
	agent        string                       // the one a claim names
	find         func(program string) []Found // what is installed; Claude Code alone without it
}

func (s *fakeServer) found(program string) []Found {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.find != nil {
		return s.find(program)
	}
	return []Found{{Agent: Agents[0], Program: program}}
}

type fakeRun struct {
	id, key  string
	turn     int
	messages []string
	state    string
	steps    map[string]proto.Step
	order    []string
	ends     []proto.FinishRequest
	workdir  string
	branch   string
	talk     string
}

func newFakeServer(t *testing.T, folder string) *fakeServer {
	s := &fakeServer{t: t, folder: folder, runs: map[string]*fakeRun{}, streams: map[chan struct{}]bool{}, loseOne: map[string]bool{}, proxied: map[string]int{}, gotProto: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	return s
}

func (s *fakeServer) give(id, key string, messages ...string) {
	s.mu.Lock()
	r := s.runs[id]
	if r == nil {
		r = &fakeRun{id: id, key: key, steps: map[string]proto.Step{}}
		s.runs[id] = r
	}
	r.state, r.messages = "queued", messages
	s.queue = append(s.queue, r)
	s.mu.Unlock()
	s.signal()
}

// leave needs s.mu.
func (s *fakeServer) leave(id string) {
	s.working = slices.DeleteFunc(s.working, func(x string) bool { return x == id })
}

func (s *fakeServer) signal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.streams {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// set changes the server from outside and signals.
func (s *fakeServer) set(f func()) {
	s.mu.Lock()
	f()
	s.mu.Unlock()
	s.signal()
}

func (s *fakeServer) run(id string) fakeRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := *s.runs[id]
	r.ends = append([]proto.FinishRequest(nil), r.ends...)
	return r
}

// deny refuses a request as Taskonimo does, with a code.
func deny(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(proto.ErrorAnswer{Error: code})
}

func (s *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.gotProto[r.Header.Get(proto.Header)] = true
	if s.offline {
		s.mu.Unlock()
		panic(http.ErrAbortHandler)
	}
	if s.proxy != 0 {
		s.proxied[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]++
		status := s.proxy
		s.mu.Unlock()
		http.Error(w, "404 page not found", status)
		return
	}
	if s.revoked || r.Header.Get("Authorization") != "Bearer token" {
		s.mu.Unlock()
		deny(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	if r.URL.Path == "/agent/v1/stream" {
		c := make(chan struct{}, 1)
		s.streams[c] = true
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := io.WriteString(w, "data: {\"type\":\"look\"}\n\n"); err != nil {
				return
			}
			_ = http.NewResponseController(w).Flush()
			select {
			case <-c:
			case <-r.Context().Done():
				s.mu.Lock()
				delete(s.streams, c)
				s.mu.Unlock()
				return
			}
		}
	}
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	answer := func(kind string, v any) {
		if s.loseOne[kind] {
			delete(s.loseOne, kind)
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	part := strings.Split(strings.TrimPrefix(r.URL.Path, "/agent/v1/"), "/")
	switch part[0] {
	case "sync":
		s.syncs++
		var in proto.SyncRequest
		_ = json.Unmarshal(body, &in)
		s.agents = in.Agents
		s.asked = append(s.asked, in)
		if in.ModelsAsked == s.askModels {
			s.askModels = ""
		}
		out := proto.SyncAnswer{Links: s.links, Claimable: (s.old || len(s.working) < max(s.places, 1)) && len(s.queue) > 0, Ended: []string{}, LookIn: s.lookIn, AskModels: s.askModels}
		if len(s.working) > 0 {
			out.Working = &s.working[0]
		}
		if !s.old {
			out.Runs = append([]string{}, s.working...)
		}
		for _, k := range in.Known {
			if run := s.runs[k]; run == nil || run.state == "closed" {
				out.Ended = append(out.Ended, k)
			}
		}
		answer("sync", out)
	case "claim":
		var in proto.ClaimRequest
		_ = json.Unmarshal(body, &in)
		if s.old {
			in.Have = nil
		}
		if len(s.claims) == 0 {
			s.askedAtClaim = len(s.asked)
		}
		s.claims = append(s.claims, strings.Join(in.Have, " "))
		again := slices.IndexFunc(s.working, func(id string) bool { return !slices.Contains(in.Have, id) })
		if again < 0 {
			if len(s.queue) == 0 || len(s.working) >= max(s.places, 1) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next := s.queue[0]
			s.queue = s.queue[1:]
			next.turn++
			next.state = "working"
			again = len(s.working)
			s.working = append(s.working, next.id)
		}
		run := s.runs[s.working[again]]
		out := proto.ClaimAnswer{Run: run.id, Turn: run.turn, First: run.turn == 1, Messages: run.messages, Brief: "BRIEF", Instructions: "RULES"}
		out.Agent, out.Place = s.agent, again+1
		out.Model, out.Effort = s.role[run.id][0], s.role[run.id][1]
		out.Task.Key, out.Link.Folder, out.MCP.URL, out.MCP.Token = run.key, s.folder, s.URL+"/mcp", "run-token"
		if s.more != nil {
			s.more(run.id, &out)
		}
		answer("claim", out)
	case "runs":
		run := s.runs[part[1]]
		if run == nil {
			deny(w, http.StatusNotFound, "not_found")
			return
		}
		if part[2] == "progress" {
			s.reports++
			var in proto.ProgressRequest
			_ = json.Unmarshal(body, &in)
			current := slices.Contains(s.working, run.id) && in.Turn == run.turn
			if current {
				if in.Workdir != "" {
					run.workdir, run.branch, run.talk = in.Workdir, in.Branch, in.Conversation
				}
				for _, st := range in.Steps {
					if _, known := run.steps[st.ClientID]; !known {
						run.steps[st.ClientID] = st
						run.order = append(run.order, st.Step+" "+st.Detail)
					}
				}
			}
			answer("progress", proto.ProgressAnswer{Current: current})
			return
		}
		var in proto.FinishRequest
		_ = json.Unmarshal(body, &in)
		if s.refuse != "" && in.Message == s.refuse {
			deny(w, http.StatusUnprocessableEntity, "invalid_request")
			return
		}
		for _, e := range run.ends {
			if e.ClientID == in.ClientID {
				answer("finish", proto.FinishAnswer{State: run.state})
				return
			}
		}
		if !slices.Contains(s.working, run.id) || in.Turn != run.turn {
			deny(w, http.StatusConflict, "stale")
			return
		}
		run.ends, run.state = append(run.ends, in), in.Status
		s.leave(run.id)
		answer("finish", proto.FinishAnswer{State: run.state})
	}
}

// scripted is a fake agent that does what the file "next" of its folder says, and keeps the prompts.
// With a file "dead" it ends at once.
const scripted = `[ -e "$DIR/dead" ] && exit 1
cat >> "$DIR/prompts"; echo "
---" >> "$DIR/prompts"; echo "$@" | tail -c 60 >> "$DIR/calls"
echo '{"type":"system","subtype":"init"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"SECRET","description":"Run the tests"}}]}}'
. "$DIR/next"`

func startHelper(t *testing.T, h Home, s *fakeServer) (stop func() error) {
	t.Helper()
	dir := string(h)
	c := Config{Server: s.URL, Token: "token", PermissionMode: "auto"}
	program := fakeClaude(t, "DIR='"+dir+"'\n"+scripted)
	p := NewHelper(h, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.Every, p.Report, p.Retry, p.Grace = 300*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	p.Find = func(_ context.Context, known []Found, full bool) []Found {
		if !full {
			return known
		}
		return s.found(program)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				err = fmt.Errorf("the helper does not end")
			}
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func next(t *testing.T, h Home, script string) {
	t.Helper()
	if err := os.WriteFile(h.path("next"), []byte(script+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func text(h Home, name string) string {
	b, _ := os.ReadFile(h.path(name))
	return string(b)
}

const (
	answerDone     = `{"status":"done","message":"Fixed"}`
	answerQuestion = `{"status":"needs_input","message":"Which?","options":["a","b"]}`
)

// TestQuestionAnswerResult is the whole way of one task, with every answer of the server lost once.
func TestQuestionAnswerResult(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	before := personal(t, repo)
	s := newFakeServer(t, repo)
	for _, k := range []string{"sync", "claim", "progress", "finish"} {
		s.loseOne[k] = true
	}
	next(t, h, result(answerQuestion))
	startHelper(t, h, s)
	s.give(runA, "WEB-42")
	until(t, "a question", func() bool { return s.run(runA).state == "waiting" })
	r := s.run(runA)
	if len(r.ends) != 1 || r.ends[0].Message != "Which?" || len(r.ends[0].Options) != 2 || r.ends[0].Branch != "taskonimo/web-42" || r.branch != "taskonimo/web-42" {
		t.Errorf("%+v", r)
	}
	if strings.Join(r.order, "|") != "ran Run the tests" {
		t.Errorf("steps %q", r.order)
	}
	first := r.workdir

	next(t, h, `cat a.txt > "$DIR/a"; echo two > a.txt; git commit -qam two; git checkout -qb better; `+result(answerDone))
	s.set(func() { s.loseOne["finish"] = true })
	s.give(runA, "WEB-42", "Take a.", "And b.")
	until(t, "a result", func() bool { return s.run(runA).state == "ready" })
	r = s.run(runA)
	if len(r.ends) != 2 || r.ends[1].Turn != 2 || r.ends[1].Branch != "better" || r.workdir != first {
		t.Errorf("%+v", r)
	}
	prompts := text(h, "prompts")
	if !strings.Contains(prompts, "BRIEF") || !strings.HasSuffix(strings.TrimSpace(prompts), "---\nTake a.\n\nAnd b.\n---") {
		t.Errorf("prompts:\n%s", prompts)
	}
	if calls := strings.Split(strings.TrimSpace(text(h, "calls")), "\n"); len(calls) != 2 || !strings.HasSuffix(calls[0], "--session-id "+runA) || !strings.HasSuffix(calls[1], "--resume "+runA) {
		t.Errorf("calls %q", calls)
	}
	if left, _ := filepath.Glob(h.path("*", "*.turn")); len(left) != 0 {
		t.Errorf("the access of the turn is still on the disk: %v", left)
	}

	// Closed: the copy goes, the branch stays, and the person's own copy never changed.
	s.set(func() { s.runs[runA].state = "closed" })
	until(t, "the copy is gone", func() bool { _, err := os.Stat(first); return os.IsNotExist(err) && len(h.knownRuns()) == 0 })
	if got := sh(t, repo, "git show better:a.txt"); got != "two" {
		t.Errorf("the branch has %q", got)
	}
	if after := personal(t, repo); after != before {
		t.Errorf("the person's copy changed:\n%s", after)
	}
	if !s.gotProto["1"] || len(s.gotProto) != 1 {
		t.Errorf("protocols %v", s.gotProto)
	}
}

// TestStop: a run that is no longer this computer's ends at once, and nothing is reported of it. The
// next one starts.
func TestStop(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	next(t, h, `echo $$ > "$DIR/pid"; sleep 60`)
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "it works", func() bool { return text(h, "pid") != "" })
	pid := strings.TrimSpace(text(h, "pid"))
	next(t, h, result(answerDone))
	s.give(runB, "WEB-2")
	s.set(func() { s.leave(runA); s.runs[runA].state = "stopped" })
	until(t, "the next one is done", func() bool { return s.run(runB).state == "ready" })
	if alive(pid) {
		t.Error("the stopped agent is still there")
	}
	if n := len(s.run(runA).ends); n != 0 {
		t.Errorf("%d reports of a stopped run", n)
	}
}

// TestRestart: a helper that is ended in the middle leaves the turn open; the next one goes on with
// the same conversation and says that the work was interrupted.
func TestRestart(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	next(t, h, `echo $$ > "$DIR/pid"; sleep 60`)
	stop := startHelper(t, h, s)
	s.give(runA, "WEB-1", "Hurry")
	until(t, "it works", func() bool { return text(h, "pid") != "" })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if n := len(s.run(runA).ends); n != 0 || alive(strings.TrimSpace(text(h, "pid"))) {
		t.Errorf("%d reports, agent alive %v", n, alive(strings.TrimSpace(text(h, "pid"))))
	}
	next(t, h, result(answerDone))
	startHelper(t, h, s)
	until(t, "a result", func() bool { return s.run(runA).state == "ready" })
	if r := s.run(runA); r.turn != 1 || len(r.ends) != 1 {
		t.Errorf("%+v", r)
	}
	if p := text(h, "prompts"); !strings.Contains(p, "interrupted") || strings.Count(p, "Hurry") != 2 {
		t.Errorf("prompts:\n%s", p)
	}
}

// TestResultWithoutConnection: the result is ready while the server cannot be reached and the
// computer restarts; it arrives once, and the agent does not work again.
func TestResultWithoutConnection(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	next(t, h, `until [ -e "$DIR/go" ]; do sleep 0.05; done; `+result(answerDone))
	stop := startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "it works", func() bool { return text(h, "prompts") != "" })
	s.set(func() { s.offline = true })
	s.CloseClientConnections()
	if err := os.WriteFile(h.path("go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "the result is on the disk", func() bool { return strings.Contains(text(h, "outbox/"+runA+".json"), "Fixed") })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	startHelper(t, h, s)
	time.Sleep(200 * time.Millisecond)
	s.set(func() { s.offline = false })
	until(t, "the result", func() bool { return s.run(runA).state == "ready" })
	until(t, "an empty outbox", func() bool { return len(h.outboxes()) == 0 })
	if r := s.run(runA); len(r.ends) != 1 || len(r.order) != 1 || strings.Count(text(h, "prompts"), "---") != 1 {
		t.Errorf("%+v, prompts %q", r, text(h, "prompts"))
	}
}

// TestAnswerOfProxy: while the server is replaced, a proxy may answer in its place, with any status.
// Nothing is dropped, neither steps nor the result, and the agent does not do the turn again.
func TestAnswerOfProxy(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUpgradeRequired, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, repo := newHome(t), newRepo(t)
			s := newFakeServer(t, repo)
			next(t, h, `until [ -e "$DIR/go" ]; do sleep 0.05; done
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"SECRET","description":"Build"}}]}}'
until [ -e "$DIR/end" ]; do sleep 0.05; done; `+result(answerDone))
			startHelper(t, h, s)
			s.give(runA, "WEB-1")
			until(t, "the first step", func() bool { return len(s.run(runA).order) == 1 })
			proxied := func(kind string) func() bool {
				return func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.proxied[kind] > 1 }
			}
			s.set(func() { s.proxy = status })
			s.CloseClientConnections()
			if err := os.WriteFile(h.path("go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			until(t, "steps are tried again", proxied("progress"))
			if err := os.WriteFile(h.path("end"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			until(t, "the result is on the disk", func() bool { return strings.Contains(text(h, "outbox/"+runA+".json"), "Fixed") })
			time.Sleep(100 * time.Millisecond)
			s.set(func() { s.proxy = 0 })
			until(t, "the result", func() bool { return s.run(runA).state == "ready" })
			if r := s.run(runA); len(r.ends) != 1 || strings.Join(r.order, ",") != "ran Run the tests,ran Build" || strings.Count(text(h, "prompts"), "---") != 1 {
				t.Errorf("ends %d, steps %q, prompts %q", len(r.ends), r.order, text(h, "prompts"))
			}
		})
	}
}

// TestLostConversation: the agent does not know the conversation, or has it although this computer
// did not write that down. Both go on.
func TestLostConversation(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	if err := h.saveRun(runState{Run: runA, Opened: true, Turn: 1}); err != nil {
		t.Fatal(err)
	}
	dir := string(h)
	claude := fakeClaude(t, `DIR='`+dir+`'; cat > "$DIR/prompt-$PPID-$(ls "$DIR" | grep -c prompt)"
case "$*" in
*"--resume `+runA+`") echo "No conversation found with session ID: `+runA+`" >&2; exit 1 ;;
*"--session-id `+runB+`") echo "Error: Session ID `+runB+` is already in use." >&2; exit 1 ;;
esac
echo '{"type":"system","subtype":"init"}'
`+result(answerDone))
	p := NewHelper(h, Config{Server: s.URL, Token: "token", PermissionMode: "auto"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.Find = func(context.Context, []Found, bool) []Found { return s.found(claude) }
	p.Report, p.Retry = 20*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = p.Run(ctx) }()
	s.give(runA, "WEB-1", "Hurry")
	s.give(runB, "WEB-2")
	for _, r := range []string{runA, runB} {
		until(t, "a result of "+r, func() bool { return s.run(r).state == "ready" })
	}
	files, _ := filepath.Glob(h.path("prompt-*"))
	asked := map[string]int{}
	for _, f := range files {
		switch p := text(h, filepath.Base(f)); {
		case strings.Contains(p, "interrupted"):
			asked["interrupted"]++
		case strings.Contains(p, "BRIEF"):
			asked["whole"]++
		}
	}
	// WEB-1: the interrupted turn, then the whole task; WEB-2: the whole task, then only "go on".
	if len(files) != 4 || asked["interrupted"] != 1 || asked["whole"] != 2 {
		t.Errorf("%d prompts: %v", len(files), asked)
	}
	until(t, "both written down", func() bool { return h.loadRun(runA).Opened && h.loadRun(runB).Opened })
}

// TestNoFolderWithoutConversation: with a folder Taskonimo offers "Open in terminal", so an agent
// that ended before its conversation began reports none.
func TestNoFolderWithoutConversation(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	if err := os.WriteFile(h.path("dead"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	startHelper(t, h, s)
	s.give(runA, "WEB-42")
	until(t, "a failure", func() bool { return s.run(runA).state == "failed" })
	if r := s.run(runA); r.workdir != "" {
		t.Errorf("folder %q was reported, but there is no conversation to open there", r.workdir)
	}
}

// TestRefusedAnswer: an answer the server does not take becomes a plain failure, so the person does
// not wait for ever.
func TestRefusedAnswer(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	s.refuse = "Fixed"
	next(t, h, result(answerDone))
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "a failure", func() bool { return s.run(runA).state == "failed" })
	if e := s.run(runA).ends; len(e) != 1 || e[0].Failure != "no_answer" {
		t.Errorf("%+v", e)
	}
}

// TestRevoked: a disconnected computer ends its work and says so.
func TestRevoked(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	next(t, h, `echo $$ > "$DIR/pid"; sleep 60`)
	program := fakeClaude(t, "DIR='"+string(h)+"'\n"+scripted)
	p := NewHelper(h, Config{Server: s.URL, Token: "token", PermissionMode: "auto"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.Find = func(context.Context, []Found, bool) []Found { return s.found(program) }
	p.Every, p.Retry, p.Grace = 200*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- p.Run(context.Background()) }()
	s.give(runA, "WEB-1")
	until(t, "it works", func() bool { return text(h, "pid") != "" })
	s.set(func() { s.revoked = true })
	select {
	case err := <-done:
		if err != ErrRevoked {
			t.Errorf("err %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the helper goes on")
	}
	if alive(strings.TrimSpace(text(h, "pid"))) {
		t.Error("the agent goes on")
	}
}

// TestManySteps: more steps than one report holds arrive all, in order, equal neighbours once.
func TestManySteps(t *testing.T) {
	h := newHome(t)
	s := newFakeServer(t, "")
	s.give(runA, "WEB-1")
	s.mu.Lock()
	s.working, s.runs[runA].turn = []string{runA}, 1
	s.mu.Unlock()
	b := h.newOutbox(runA, 1)
	want := []string{}
	for i := range 250 {
		b.step("read", fmt.Sprint(i))
		b.step("read", fmt.Sprint(i))
		want = append(want, fmt.Sprint("read ", i))
	}
	if err := b.deliver(context.Background(), NewClient(s.URL, "token")); err != nil {
		t.Fatal(err)
	}
	if got := s.run(runA).order; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%d steps: %v", len(got), got)
	}
	for range maxWaitingSteps + 5 {
		b.step("read", newID())
	}
	if n := len(b.copyOf().Steps); n != maxWaitingSteps {
		t.Errorf("%d steps wait", n)
	}
}

// TestResultIsWrittenFirst: the end of a turn is on the disk before anything is sent.
func TestResultIsWrittenFirst(t *testing.T) {
	h := newHome(t)
	if err := h.newOutbox(runA, 3).finish(proto.FinishRequest{Turn: 3, Message: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	if left := h.outboxes(); len(left) != 1 || left[0].data.Finish == nil || left[0].data.Finish.Message != "Fixed" || left[0].data.Turn != 3 {
		t.Errorf("%+v", left)
	}
}

// TestAnotherAgent (Taskonimo 036): the server hears which agents can work, a run goes to the one it
// names with a conversation of its own, and an agent that is not there is told so.
func TestAnotherAgent(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	codex, _ := agentOf("codex")
	missing := "is not signed in"
	fake := fakeClaude(t, `[ "$1" = debug ] && exit 1; [ "$1" = mcp ] && echo "[]" && exit; echo "$@" | tail -c 20 >> '`+h.path("calls")+`'; `+codexTurn)
	s.agent = "codex"
	s.find = func(claude string) []Found {
		return []Found{{Agent: Agents[0], Program: claude}, {Agent: codex, Program: fake, Missing: missing}, {Agent: Agents[len(Agents)-1], Program: "/x", Off: true}}
	}
	startHelper(t, h, s)
	told := func(want string) func() bool {
		return func() bool { s.mu.Lock(); defer s.mu.Unlock(); return strings.Join(s.agents, " ") == want }
	}
	until(t, "Claude Code alone", told("claude"))
	s.set(func() { missing = "" }) // the person signs in, and the helper notices
	until(t, "both", told("claude codex"))
	for range 2 {
		s.give(runA, "WEB-1")
		until(t, "a result", func() bool { return s.run(runA).state == "ready" })
	}
	if r := s.run(runA); r.talk != "th-1" || r.workdir == "" || h.loadRun(runA).Talk != "th-1" {
		t.Errorf("%+v, %+v", r, h.loadRun(runA))
	}
	if calls := strings.Split(strings.TrimSpace(text(h, "calls")), "\n"); len(calls) != 2 || strings.Contains(calls[0], "resume") || !strings.HasSuffix(calls[1], "resume th-1 -") {
		t.Errorf("calls %q", calls)
	}
	s.set(func() { s.agent = "muse" })
	s.give(runB, "WEB-2")
	until(t, "a refusal", func() bool { return s.run(runB).state == "failed" })
	if e := s.run(runB).ends[0]; e.Failure != "agent_missing" || !strings.HasPrefix(e.FailureDetail, "Muse Code is not installed") {
		t.Errorf("%+v", e)
	}
}
