package helper

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// waits is an agent that writes down its process and its place, and ends when the test lets it.
var waits = `echo $$ > "$DIR/pid-$TASKONIMO_RUN"; echo "$TASKONIMO_PLACE" > "$DIR/place-$TASKONIMO_RUN"
until [ -e "$DIR/go-$TASKONIMO_RUN" ]; do sleep 0.05; done; ` + result(answerDone)

func letGo(t *testing.T, h Home, run string) {
	t.Helper()
	if err := os.WriteFile(h.path("go-"+run), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func pidOf(h Home, run string) string { return strings.TrimSpace(text(h, "pid-"+run)) }

// TestTwoAtOnce: as many agents work as the server allows. Stopping one does not touch the other and
// lets the next one begin.
func TestTwoAtOnce(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	t.Setenv(placeMark, "77") // of an agent that started this helper: not ours
	s := newFakeServer(t, repo)
	s.places = 2
	next(t, h, waits)
	startHelper(t, h, s)
	for i, run := range []string{runA, runB, runC} {
		s.give(run, fmt.Sprint("WEB-", i+1))
	}
	until(t, "two work", func() bool { return pidOf(h, runA) != "" && pidOf(h, runB) != "" })
	time.Sleep(200 * time.Millisecond)
	if pidOf(h, runC) != "" {
		t.Error("the third began without a place")
	}
	if a, b := strings.TrimSpace(text(h, "place-"+runA)), strings.TrimSpace(text(h, "place-"+runB)); a != "1" || b != "2" {
		t.Errorf("places %q and %q", a, b)
	}
	s.set(func() { s.leave(runA); s.runs[runA].state = "stopped" })
	until(t, "the third works", func() bool { return pidOf(h, runC) != "" })
	if alive(pidOf(h, runA)) || !alive(pidOf(h, runB)) {
		t.Errorf("stopped alive: %v, the other alive: %v", alive(pidOf(h, runA)), alive(pidOf(h, runB)))
	}
	letGo(t, h, runC)
	until(t, "the third is done", func() bool { return s.run(runC).state == "ready" })
	letGo(t, h, runB)
	until(t, "the second is done", func() bool { return s.run(runB).state == "ready" })
	a, b, c := s.run(runA), s.run(runB), s.run(runC)
	if len(a.ends) != 0 || len(b.ends) != 1 || len(c.ends) != 1 || b.turn != 1 || c.turn != 1 {
		t.Errorf("ends %d %d %d, turns %d %d", len(a.ends), len(b.ends), len(c.ends), b.turn, c.turn)
	}
	if b.workdir == c.workdir || b.ends[0].Branch != "taskonimo/web-2" || c.ends[0].Branch != "taskonimo/web-3" {
		t.Errorf("%+v\n%+v", b, c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.claims, runA+" "+runB) || !slices.Contains(s.claims, runB) {
		t.Errorf("claims with %q", s.claims)
	}
	for _, in := range s.asked {
		if !in.Parallel {
			t.Fatal("the server does not learn that several runs can work here")
		}
	}
}

// TestRestartWithTwo: both turns stay open and go on, each in its own conversation.
func TestRestartWithTwo(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	s.places = 2
	next(t, h, waits)
	stop := startHelper(t, h, s)
	s.give(runA, "WEB-1")
	s.give(runB, "WEB-2")
	until(t, "two work", func() bool { return pidOf(h, runA) != "" && pidOf(h, runB) != "" })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if alive(pidOf(h, runA)) || alive(pidOf(h, runB)) {
		t.Error("an agent outlives the helper")
	}
	letGo(t, h, runA)
	letGo(t, h, runB)
	startHelper(t, h, s)
	for _, run := range []string{runA, runB} {
		until(t, "a result", func() bool { return s.run(run).state == "ready" })
		if r := s.run(run); r.turn != 1 || len(r.ends) != 1 {
			t.Errorf("%+v", r)
		}
	}
	if p := text(h, "prompts"); strings.Count(p, "interrupted") != 2 {
		t.Errorf("prompts:\n%s", p)
	}
}

// TestOlderServer: one that knows only one run repeats it with every claim, and gets one at a time.
func TestOlderServer(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	s := newFakeServer(t, repo)
	s.old = true
	next(t, h, waits)
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	s.give(runB, "WEB-2")
	until(t, "the first works", func() bool { return pidOf(h, runA) != "" })
	time.Sleep(400 * time.Millisecond) // longer than Every: it looks again
	s.mu.Lock()
	claims := len(s.claims)
	s.mu.Unlock()
	if claims != 1 || pidOf(h, runB) != "" {
		t.Errorf("%d claims, the second one works: %q", claims, pidOf(h, runB))
	}
	letGo(t, h, runA)
	letGo(t, h, runB)
	for _, run := range []string{runA, runB} {
		until(t, "a result", func() bool { return s.run(run).state == "ready" })
	}
}

// TestReportsOfManyJobs: the server allows a computer so many requests, however many agents work.
func TestReportsOfManyJobs(t *testing.T) {
	h := newHome(t)
	s := newFakeServer(t, "")
	p := NewHelper(h, Config{Server: s.URL, Token: "token"}, nil)
	p.Report = 50 * time.Millisecond
	const jobs = 4
	p.working.Store(jobs)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	ended := make(chan struct{})
	for i := range jobs {
		run := newID()
		s.mu.Lock()
		s.runs[run] = &fakeRun{id: run, turn: 1, steps: map[string]proto.Step{}}
		s.working = append(s.working, run)
		s.mu.Unlock()
		j := &job{run: run, turn: 1, box: h.newOutbox(run, 1)}
		go func() {
			for n := 0; ctx.Err() == nil; n++ {
				j.box.step("read", fmt.Sprint(i, " ", n))
				time.Sleep(40 * time.Millisecond)
			}
		}()
		go func() { p.report(ctx, j, nil); ended <- struct{}{} }()
	}
	for range jobs {
		<-ended
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Without a slower pace there would be about 96. One more is possible for a step that comes meanwhile.
	if most := 2 * 1200 / 50; s.reports > most || s.reports < jobs {
		t.Errorf("%d reports, want at most %d", s.reports, most)
	}
}

// TestProjectSettings: what is set for one project counts there, and the server hears which agents it
// may use before it is asked for a run.
func TestProjectSettings(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	yes, no, own, none := true, false, "opus", ""
	c := Config{
		PermissionMode: "auto", Model: "sonnet", Agents: map[string]AgentConfig{"codex": {Enabled: &no}},
		Projects: map[string]ProjectConfig{
			repo:     {PermissionMode: "plan", OwnMCPServers: &yes, Model: &own, Agents: map[string]AgentConfig{"opencode": {Enabled: &yes}}},
			"/other": {Model: &none, Agents: map[string]AgentConfig{"claude": {Enabled: &no}}},
		},
	}
	in, other, third := c.In(repo), c.In("/other"), c.In("/third")
	if in.PermissionMode != "plan" || !in.OwnMCPServers || in.Model != "opus" || other.Model != "" || other.PermissionMode != "auto" || third.Model != "sonnet" || third.OwnMCPServers {
		t.Errorf("%+v\n%+v\n%+v", in, other, third)
	}
	claude, _ := agentOf("claude")
	codex, _ := agentOf("codex")
	openCode, _ := agentOf("opencode")
	if !in.allowed(claude) || in.allowed(codex) || !in.allowed(openCode) || other.allowed(claude) || third.allowed(openCode) || len(c.Agents) != 1 {
		t.Error("the agents of a project")
	}
	if !c.allowedSomewhere(openCode) || c.allowedSomewhere(codex) || !c.allowedSomewhere(claude) {
		t.Error("the agents somewhere")
	}
	links := []proto.Link{{ID: "1", Folder: repo}, {ID: "2", Folder: "/other"}, {ID: "3", Folder: "/third"}}
	all := []Found{{Agent: claude}, {Agent: codex, Off: true}, {Agent: openCode}}
	if got := fmt.Sprint(c.linkAgents(links, all)); got != "map[2:[] 3:[claude]]" {
		t.Error(got)
	}

	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	s := newFakeServer(t, repo)
	s.links = links
	next(t, h, `echo "$@" > "$DIR/args"; `+result(answerDone))
	s.give(runA, "WEB-1")
	startHelper(t, h, s)
	until(t, "a result", func() bool { return s.run(runA).state == "ready" })
	if args := text(h, "args"); !strings.Contains(args, "--permission-mode plan") || !strings.Contains(args, "--model opus") || strings.Contains(args, "--strict-mcp-config") {
		t.Errorf("args %s", args)
	}
	s.mu.Lock()
	before := s.asked[:s.askedAtClaim]
	s.mu.Unlock()
	if last := before[len(before)-1]; fmt.Sprint(last.LinkAgents) != "map[2:[]]" || before[0].LinkAgents != nil {
		t.Errorf("before the claim it heard %+v", before)
	}

	// The person switches the agent off for this project while the helper works.
	p := c.Projects[repo]
	p.Agents = map[string]AgentConfig{"claude": {Enabled: &no}}
	c.Projects[repo] = p
	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	s.give(runB, "WEB-2")
	until(t, "a refusal", func() bool { return s.run(runB).state == "failed" })
	if e := s.run(runB).ends[0]; e.Failure != "agent_missing" {
		t.Errorf("%+v", e)
	}
}
