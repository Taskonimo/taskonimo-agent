package helper

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

const (
	answerBack  = `{"status":"send_back","message":"Wrong name"}`
	answerLater = `{"status":"later","message":"CI is running","wake_in_minutes":7}`
	chainA      = "7b1e4a90-2f3c-4d5e-8a6b-1c2d3e4f5a60"
)

// TestChain: the runs of a chain work one after the other in one copy, what is not committed included;
// what another stage says reaches the agent apart from the person's words, and the copy goes with the
// last run.
func TestChain(t *testing.T) {
	folder, h := newRepo(t), newHome(t)
	s := newFakeServer(t, folder)
	first, handover := true, ""
	s.more = func(_ string, out *proto.ClaimAnswer) {
		out.Chain, out.Handover, out.Answers = &proto.Chain{ID: chainA, First: first}, handover, []string{proto.Back}
	}
	next(t, h, `echo half > half.txt; git checkout -q -b renamed; `+result(answerDone))
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "the first stage", func() bool { return len(s.run(runA).ends) == 1 })
	if asked := s.asked[0]; !asked.Chains {
		t.Error("the helper does not say that it knows chains")
	}

	s.set(func() { first, handover = false, "From the stage Develop: look at half.txt" })
	next(t, h, `cat half.txt >> "$DIR/seen"; `+result(answerBack))
	s.give(runB, "WEB-1", "Be quick")
	until(t, "the second stage", func() bool { return len(s.run(runB).ends) == 1 })
	a, b := s.run(runA), s.run(runB)
	if a.workdir == "" || a.workdir != b.workdir || text(h, "seen") != "half\n" {
		t.Errorf("copies %q and %q, seen %q", a.workdir, b.workdir, text(h, "seen"))
	}
	if b.ends[0].Status != proto.Back || b.ends[0].Message != "Wrong name" || b.ends[0].Branch != "renamed" || b.branch != "renamed" {
		t.Errorf("the end %+v, branch %q", b.ends[0], b.branch)
	}
	prompts := strings.Split(text(h, "prompts"), "---\n")
	if !strings.HasPrefix(prompts[0], "Do your stage of the Taskonimo task WEB-1.") || !strings.Contains(prompts[1], "</task>\n\nFrom the stage Develop: look at half.txt\n\nThe person adds:\n\nBe quick") {
		t.Errorf("prompts %q", prompts)
	}

	// Sent back: the conversation of the first stage goes on with the words of the second.
	s.set(func() { handover = "From the stage Review: wrong name" })
	next(t, h, `rm half.txt; `+result(answerDone))
	s.give(runA, "WEB-1")
	until(t, "the stage it was sent back to", func() bool { return len(s.run(runA).ends) == 2 })
	if prompts := strings.Split(text(h, "prompts"), "---\n"); strings.TrimSpace(prompts[2]) != "From the stage Review: wrong name" {
		t.Errorf("the prompt %q", prompts[2])
	}

	s.set(func() { s.runs[runA].state = "closed" })
	until(t, "one run is forgotten", func() bool { return !slices.Contains(h.knownRuns(), runA) })
	if _, err := os.Stat(a.workdir); err != nil {
		t.Errorf("the copy went while a run needs it: %v", err)
	}
	s.set(func() { s.runs[runB].state = "closed" })
	until(t, "the copy goes with the last run", func() bool {
		_, err := os.Stat(a.workdir)
		return os.IsNotExist(err) && len(h.knownRuns()) == 0
	})
}

// TestChainWithoutItsCopy: a later stage never begins in a fresh copy without the work of the others.
func TestChainWithoutItsCopy(t *testing.T) {
	folder, h := newRepo(t), newHome(t)
	s := newFakeServer(t, folder)
	s.more = func(_ string, out *proto.ClaimAnswer) { out.Chain = &proto.Chain{ID: chainA} }
	next(t, h, `touch "$DIR/started"; `+result(answerDone))
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "the turn fails", func() bool { return len(s.run(runA).ends) == 1 })
	if e := s.run(runA).ends[0]; e.Status != proto.Failed || e.Failure != "copy_gone" || !strings.Contains(e.FailureDetail, "earlier stages") {
		t.Errorf("the end %+v", e)
	}
	if text(h, "started") != "" || strings.Contains(text(h, "prompts"), "WEB-1") {
		t.Error("the agent was started")
	}
}

// TestChainCopyDeleted: neither the next stage nor one that work comes back to begins in a new copy when the
// person deleted the shared one: what was not committed, or stands on another branch, would be missing.
func TestChainCopyDeleted(t *testing.T) {
	folder, h := newRepo(t), newHome(t)
	s := newFakeServer(t, folder)
	first := true
	s.more = func(_ string, out *proto.ClaimAnswer) { out.Chain = &proto.Chain{ID: chainA, First: first} }
	next(t, h, `echo half > half.txt; git checkout -q -b elsewhere; `+result(answerDone))
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "the first stage", func() bool { return len(s.run(runA).ends) == 1 })
	root := h.loadRun(runA).Copy.Root
	if err := os.RemoveAll(root); err != nil || root == "" {
		t.Fatal(root, err)
	}
	s.set(func() { first = false })
	next(t, h, `touch "$DIR/started"; `+result(answerDone))
	s.give(runB, "WEB-1")
	until(t, "the next stage fails", func() bool { return len(s.run(runB).ends) == 1 })
	s.give(runA, "WEB-1")
	until(t, "the first stage fails", func() bool { return len(s.run(runA).ends) == 2 })
	for _, e := range []proto.FinishRequest{s.run(runB).ends[0], s.run(runA).ends[1]} {
		if e.Failure != "copy_gone" || !strings.Contains(e.FailureDetail, "was in "+root) {
			t.Errorf("the end %+v", e)
		}
	}
	if _, err := os.Stat(root); err == nil || text(h, "started") != "" {
		t.Error("a stage began in a new copy")
	}
}

// TestStopEndsEarlierStages: Stop also ends what an earlier stage left running in the shared copy.
func TestStopEndsEarlierStages(t *testing.T) {
	h := newHome(t)
	turn := turnOf(t, detached(fake(t, "sleep"), "lost", "")+"while [ ! -s lost ]; do sleep 0.05; done\n"+result(answerDone))
	turn.Run = runA
	turn.Do(context.Background())
	lost := pidIn(t, filepath.Join(turn.Copy.Work, "lost"))
	for _, run := range []string{runA, runB} {
		if err := h.saveRun(runState{Run: run, Copy: turn.Copy}); err != nil {
			t.Fatal(err)
		}
	}
	later := turnOf(t, "touch began; while :; do sleep 1; done")
	later.Run, later.Copy, later.Others, later.Grace = runB, turn.Copy, h.runsIn(turn.Copy), 500*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Outcome, 1)
	go func() { done <- later.Do(ctx) }()
	until(t, "the next stage works", func() bool { _, err := os.Stat(filepath.Join(turn.Copy.Work, "began")); return err == nil })
	if !alive(lost) {
		t.Fatal("it went before the stop")
	}
	cancel()
	<-done
	if alive(lost) {
		t.Error("what the earlier stage left is still there")
	}
}

// TestInterruptedPrompt: whose words come again after an interruption.
func TestInterruptedPrompt(t *testing.T) {
	c := proto.ClaimAnswer{Turn: 2, Messages: []string{"Hurry"}}
	s := runState{Opened: true, Turn: 2}
	if p := prompt(c, s); !strings.Contains(p, "The person's last messages, which you may have read already:\n\nHurry") {
		t.Errorf("the prompt %q", p)
	}
	c.Handover = "From the stage Review: wrong"
	if p := prompt(c, s); !strings.Contains(p, "The last messages, which") || !strings.Contains(p, "wrong\n\nThe person adds:\n\nHurry") {
		t.Errorf("the prompt %q", p)
	}
}

// TestLater: the helper passes on when to wake, looks again when the server says so, and tells the agent
// why it goes on.
func TestLater(t *testing.T) {
	folder, h := newRepo(t), newHome(t)
	s := newFakeServer(t, folder)
	s.more = func(_ string, out *proto.ClaimAnswer) { out.Answers = []string{proto.Later} }
	next(t, h, result(answerLater))
	startHelper(t, h, s)
	s.give(runA, "WEB-1")
	until(t, "the turn ends", func() bool { return len(s.run(runA).ends) == 1 })
	if e := s.run(runA).ends[0]; e.Status != proto.Later || e.WakeIn != 7 || e.Message != "CI is running" {
		t.Errorf("the end %+v", e)
	}
	next(t, h, `while [ ! -e "$DIR/go" ]; do sleep 0.05; done; `+result(answerDone))
	s.give(runA, "WEB-1")
	until(t, "it works again", func() bool { return h.loadRun(runA).Turn == 2 })
	if h.loadRun(runA).Waits { // else a turn after a stop would say that it was waiting
		t.Error("it is remembered as waiting while it works")
	}
	if err := os.WriteFile(h.path("go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "it goes on", func() bool { return len(s.run(runA).ends) == 2 })
	if prompts := strings.Split(text(h, "prompts"), "---\n"); !strings.HasPrefix(prompts[1], "You were waiting for something.") {
		t.Errorf("the prompt %q", prompts[1])
	}
}

// TestLooksWhenARunWakes: without a signal and long before the usual look.
func TestLooksWhenARunWakes(t *testing.T) {
	s, h := newFakeServer(t, newRepo(t)), newHome(t)
	s.lookIn = 1
	p := NewHelper(h, Config{Server: s.URL, Token: "token"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.Every, p.Find = time.Hour, func(context.Context, []Found, bool) []Found { return s.found("claude") }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	defer func() { cancel(); <-done }()
	syncs := func() int { s.mu.Lock(); defer s.mu.Unlock(); return s.syncs }
	until(t, "a look", func() bool { return syncs() > 0 })
	time.Sleep(300 * time.Millisecond) // the looks of the start
	before := syncs()
	until(t, "another", func() bool { return syncs() > before })
}

// TestAnswersOffered: an agent is asked only for the ends the server offers, in every form, and one that
// uses another leaves the decision to the person.
func TestAnswersOffered(t *testing.T) {
	both := answers{proto.Later, proto.Back}
	for name, text := range map[string]func(answers) string{"schema": answers.schema, "Codex schema": codexSchema, "rules": answers.rules} {
		for _, word := range []string{"send_back", "later", "wake_in_minutes"} {
			if strings.Contains(text(nil), word) || !strings.Contains(text(both), word) {
				t.Errorf("%s: %s offered wrongly", name, word)
			}
		}
		if name == "rules" && strings.Contains(strings.ReplaceAll(text(both), `{"status"`, ""), "{") {
			t.Errorf("a placeholder is left: %s", text(both))
		}
		if name != "rules" && !json.Valid([]byte(text(both))) {
			t.Errorf("%s is no JSON", name)
		}
	}
	for _, c := range []struct {
		answer, status string
		may            answers
		wake           int
	}{
		{answerBack, proto.Back, both, 0},
		{answerBack, proto.Waiting, nil, 0},
		{answerLater, proto.Later, both, 7},
		{answerLater, proto.Waiting, nil, 0},
		{`{"status":"later","message":"x"}`, proto.Later, both, 10},
		{`{"status":"later","message":"x","wake_in_minutes":"15"}`, proto.Later, both, 15},
		{`{"status":"later","message":"x","wake_in_minutes":-3}`, proto.Later, both, 10},
		{`{"status":"later","message":"x","wake_in_minutes":1e30}`, proto.Later, both, 1440},
		{`{"status":"done","message":"x","wake_in_minutes":null}`, proto.Ready, both, 0},
	} {
		if o, ok := readAnswer(json.RawMessage(c.answer), c.may); !ok || o.Status != c.status || o.WakeIn != c.wake || o.Message == "" {
			t.Errorf("%s with %v: %+v, %v", c.answer, c.may, o, ok)
		}
	}
}
