package helper

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// errOver says that the turn is no longer this computer's: there is nobody to report to.
var errOver = errors.New("the turn is over")

const maxWaitingSteps = 1000

// outbox holds what the server has not confirmed about one turn. It goes to the disk when it cannot
// be delivered and when the turn ends, so neither a broken connection nor a restart loses the result.
// Everything in it has an id of its own: sending twice adds nothing.
type outbox struct {
	home Home
	send sync.Mutex // one delivery at a time

	mu   sync.Mutex
	kept bool // there is a file
	data outboxData
}

type outboxData struct {
	Run     string               `json:"run"`
	Turn    int                  `json:"turn"`
	Workdir string               `json:"workdir,omitempty"`
	Branch  string               `json:"branch,omitempty"`
	Talk    string               `json:"conversation,omitempty"`
	Steps   []proto.Step         `json:"steps"`
	Finish  *proto.FinishRequest `json:"finish,omitempty"`
	Plain   bool                 `json:"plain,omitempty"` // Finish already is the plain replacement
}

func (h Home) outboxFile(run string) string { return h.path("outbox", run+".json") }

func (h Home) newOutbox(run string, turn int) *outbox {
	return &outbox{home: h, data: outboxData{Run: run, Turn: turn}}
}

// outboxes reads what an earlier helper left.
func (h Home) outboxes() []*outbox {
	files, _ := filepath.Glob(h.path("outbox", "*.json"))
	var out []*outbox
	for _, f := range files {
		b := &outbox{home: h, kept: true}
		if err := readJSON(f, &b.data); err != nil || !validID(b.data.Run) {
			_ = os.Remove(f)
			continue
		}
		out = append(out, b)
	}
	return out
}

func (b *outbox) place(workdir, branch, conversation string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data.Workdir, b.data.Branch, b.data.Talk = workdir, branch, conversation
}

// step adds a step; one equal to the step before it is the same step.
func (b *outbox) step(step, detail string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := len(b.data.Steps); n > 0 && b.data.Steps[n-1].Step == step && b.data.Steps[n-1].Detail == detail {
		return
	}
	b.data.Steps = append(b.data.Steps, proto.Step{ClientID: newID(), Step: step, Detail: detail})
	if n := len(b.data.Steps); n > maxWaitingSteps {
		b.data.Steps = b.data.Steps[n-maxWaitingSteps:]
	}
}

// finish adds the end of the turn and writes it down before anything is sent.
func (b *outbox) finish(f proto.FinishRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data.Finish = &f
	return b.save()
}

// save needs b.mu.
func (b *outbox) save() error {
	err := writeJSON(b.home.outboxFile(b.data.Run), b.data)
	b.kept = b.kept || err == nil
	return err
}

func (b *outbox) drop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data.Steps, b.data.Finish, b.data.Workdir, b.data.Branch = nil, nil, "", ""
	if b.kept {
		_ = os.Remove(b.home.outboxFile(b.data.Run))
		b.kept = false
	}
}

func (b *outbox) copyOf() outboxData {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.data
	d.Steps = append([]proto.Step(nil), d.Steps...)
	return d
}

// deliver sends everything that waits: first the steps, then the end of the turn. An error means that
// it will be tried again; errOver, that the server wants nothing more of this turn.
func (b *outbox) deliver(ctx context.Context, c *Client) error {
	b.send.Lock()
	defer b.send.Unlock()
	for {
		d := b.copyOf()
		switch {
		case len(d.Steps) > 0 || d.Workdir != "":
			batch := d.Steps[:min(len(d.Steps), proto.MaxSteps)]
			answer, err := c.Progress(ctx, d.Run, proto.ProgressRequest{Turn: d.Turn, Workdir: d.Workdir, Branch: d.Branch, Conversation: d.Talk, Steps: batch})
			if over(err) || (err == nil && !answer.Current) {
				b.drop()
				return errOver
			}
			if err != nil && !refused(err) {
				b.mu.Lock()
				defer b.mu.Unlock()
				_ = b.save()
				return err
			}
			b.sent(batch, d.Workdir) // refused steps would be refused again
		case d.Finish != nil:
			err := c.Finish(ctx, d.Run, *d.Finish)
			switch {
			case err == nil || over(err):
				b.drop()
				return nil
			case !refused(err):
				return err
			case d.Plain:
				b.drop()
				return err
			}
			// The server does not take this answer. The person must not wait for ever.
			b.mu.Lock()
			b.data.Plain = true
			b.data.Finish = &proto.FinishRequest{Turn: d.Turn, ClientID: newID(), Status: proto.Failed, Branch: d.Finish.Branch,
				Failure: "no_answer", FailureDetail: "Taskonimo did not accept the agent's answer."}
			err = b.save()
			b.mu.Unlock()
			if err != nil {
				return err
			}
		default:
			b.drop()
			return nil
		}
	}
}

func (b *outbox) sent(batch []proto.Step, workdir string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := map[string]bool{}
	for _, s := range batch {
		last[s.ClientID] = true
	}
	rest := []proto.Step{}
	for _, s := range b.data.Steps {
		if !last[s.ClientID] {
			rest = append(rest, s)
		}
	}
	b.data.Steps = rest
	if b.data.Workdir == workdir {
		b.data.Workdir, b.data.Branch, b.data.Talk = "", "", ""
	}
}

func over(err error) bool {
	var s *StatusError
	return refused(err) && errors.As(err, &s) && (s.Status == http.StatusNotFound || s.Status == http.StatusConflict)
}

// runState is what this computer remembers of a run, in runs/<id>.json.
type runState struct {
	Run    string `json:"run"`
	Key    string `json:"key"`
	Copy   Copy   `json:"copy"`
	Opened bool   `json:"opened"`                 // the agent's conversation exists
	Talk   string `json:"conversation,omitempty"` // its id, where the agent chose it
	Turn   int    `json:"turn"`                   // the last turn whose prompt the agent received
	PID    int    `json:"pid"`                    // the working agent, 0 when there is none
	Chain  string `json:"chain,omitempty"`        // the runs of a chain share their copy
	Waits  bool   `json:"waits,omitempty"`        // its last turn ended with "later"
	Took   string `json:"took,omitempty"`         // the last commit from another computer that is in the copy
	Handed bool   `json:"handed,omitempty"`       // it handed code over to other computers
}

func (h Home) runFile(run string) string { return h.path("runs", run+".json") }

func (h Home) loadRun(run string) (s runState) {
	if readJSON(h.runFile(run), &s) != nil || s.Run != run {
		return runState{Run: run}
	}
	return s
}

// copyInChain is the copy other runs of a chain work in.
func (h Home) copyInChain(chain string) (Copy, bool) {
	for _, run := range h.knownRuns() {
		if s := h.loadRun(run); s.Chain == chain && s.Copy.Root != "" {
			return s.Copy, true
		}
	}
	return Copy{}, false
}

// runsIn are the runs here that work or worked in a copy.
func (h Home) runsIn(c Copy) []string {
	return slices.DeleteFunc(h.knownRuns(), func(run string) bool { return c.Root == "" || h.loadRun(run).Copy.Root != c.Root })
}

// sharesCopy tells whether another run here works in the copy of a run.
func (h Home) sharesCopy(s runState) bool {
	return slices.ContainsFunc(h.runsIn(s.Copy), func(run string) bool { return run != s.Run })
}

func (h Home) saveRun(s runState) error { return writeJSON(h.runFile(s.Run), s) }

func (h Home) knownRuns() []string {
	files, _ := filepath.Glob(h.path("runs", "*.json"))
	known := []string{}
	for _, f := range files {
		if id := strings.TrimSuffix(filepath.Base(f), ".json"); validID(id) && len(known) < 500 {
			known = append(known, id)
		}
	}
	return known
}

// turnFolder is for files of one turn that hold its access; it is removed with the turn.
func (h Home) turnFolder(run string) (string, error) {
	path := h.path("runs", run+".turn")
	return path, os.MkdirAll(path, 0o700)
}

// mcpFile writes the agent's access to Taskonimo for one turn.
func mcpFile(dir, url, token string) (string, error) {
	path := filepath.Join(dir, "mcp.json")
	return path, writeJSON(path, map[string]any{"mcpServers": map[string]any{"taskonimo": map[string]any{
		"type": "http", "url": url, "headers": map[string]string{"Authorization": "Bearer " + token},
	}}})
}
