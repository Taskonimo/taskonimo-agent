package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// answers are the ends a turn may have besides a question, a result and a failure, as the server names
// them: proto.Later and proto.Back.
type answers []string

func (a answers) has(status string) bool { return slices.Contains(a, status) }

// statuses are the words of the agent for the ends of its turn.
func (a answers) statuses() []string {
	s := []string{"needs_input", "done", "failed"}
	if a.has(proto.Back) {
		s = append(s, "send_back")
	}
	if a.has(proto.Later) {
		s = append(s, "later")
	}
	return s
}

func (a answers) enum() string { return `"` + strings.Join(a.statuses(), `","`) + `"` }

// schema is how every turn ends.
func (a answers) schema() string {
	wake := ""
	if a.has(proto.Later) {
		wake = `"wake_in_minutes":{"type":"integer","minimum":1,"maximum":1440},`
	}
	return `{"type":"object","properties":{` +
		`"status":{"type":"string","enum":[` + a.enum() + `]},` + wake +
		`"message":{"type":"string"},` +
		`"options":{"type":"array","maxItems":4,"items":{"type":"string"}},` +
		`"pull_request_url":{"type":"string"}},"required":["status","message"]}`
}

// rules ask for the same of an agent that cannot be held to a schema.
func (a answers) rules() string {
	more, wake, field := "", "", ""
	if a.has(proto.Back) {
		more += `; "send_back" when an earlier stage has to change its work first`
	}
	if a.has(proto.Later) {
		more += `; "later" when you have to wait for something outside`
		wake = "\n" + `- "wake_in_minutes": only with "later", when to look again, 1 to 1440.`
		field = `, "wake_in_minutes": number`
	}
	return strings.NewReplacer("{STATUS}", `"`+strings.Join(a.statuses(), `" | "`)+`"`, "{MORE}", more, "{WAKE}", wake, "{FIELD}", field).Replace(answerRules)
}

const answerRules = `# How to end your turn

This is the "final structured answer" the rules above speak of. The last message of your turn must be one JSON object and nothing else, without a code fence and without words before or after it. It must be valid JSON: write a quotation mark inside a text as \", a new line as \n.

{"status": {STATUS}, "message": string, "options": [string], "pull_request_url": string{FIELD}}

- "status": "needs_input" whenever "message" asks the person something or you need them to go on; "done" only when the work is finished and you ask nothing; "failed" when you cannot do the task{MORE}.{WAKE}
- "message": everything the person has to read. They do not see your other messages.
- "options": two to four short ready answers to your question, or leave it out.
- "pull_request_url": the address of the pull request you opened, or leave it out.`

// Turn is one run of the agent.
type Turn struct {
	Agent        Agent
	Program      string // the agent's file
	Path         string
	Copy         Copy
	Run          string
	Others       []string // the runs that worked in this copy before
	Conversation string   // the agent's own id of the conversation to go on with; empty for a new one
	Prompt       string
	Instructions string
	MCP          MCP
	Config       Config // as it counts for the project
	Model        string // what the role names; empty: what the config or the agent itself says
	Effort       string // its reasoning level
	Place        int    // see placeMark
	Answers      answers

	Silence time.Duration // without output for so long the agent is given up
	Grace   time.Duration // between asking it to end and ending it

	OnStart  func(pid int)
	OnOpened func(conversation string) // the conversation exists from now on
	OnStep   func(step, detail string)
}

// MCP is the agent's access to Taskonimo for one turn. The token must not stand in the process list.
type MCP struct {
	URL, Token string
	File       string // the same as a configuration for Claude Code
	Dir        string // a folder of the turn, for other files an agent needs
}

// Outcome is how a turn ended.
type Outcome struct {
	Status, Message, PullRequest string
	Options                      []string
	WakeIn                       int // minutes, with proto.Later
	Failure, Detail              string
	NoConversation               bool   // the conversation to go on with is not on this computer
	Exists                       bool   // the conversation to start is there already
	Code, CodeFailure            string // of a chain: the commit that was handed over, or why there is none
	Log                          string // what the agent wrote to stderr; only for the log here
}

// driver knows how to talk to one program.
type driver interface {
	// command is how the program is started. stdin is what it reads; a driver that answers the program
	// while it works leaves it empty and writes in talk.
	command(t Turn) (args, env []string, stdin string, err error)
	// talk follows the output until the program ends or the turn is over.
	talk(t Turn, in *bufio.Reader, out io.Writer) stream
}

// stream is what one run of the agent said.
type stream struct {
	opened    bool // the conversation began
	signedOut bool
	limited   bool
	lost      bool // see Outcome.NoConversation
	exists    bool
	ended     bool            // the agent ended its turn itself
	failed    bool            // … with an error
	said      string          // the error
	lacks     string          // the code of the failure when it does not have the model or level the role names
	why       string          // what it said about that, for the log
	answer    json.RawMessage // the answer of an agent that keeps to the schema
	messages  []string        // what the others said, oldest first
}

// agentEnv is the helper's environment with the PATH of the person's shell, and without the marks of
// a Claude Code session the helper itself may have been started from.
func agentEnv(path string) []string {
	var env []string
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if name == "CLAUDECODE" || strings.HasPrefix(name, "CLAUDE_CODE_SESSION") || name == "CLAUDE_CODE_ENTRYPOINT" || name == "CLAUDE_CODE_SSE_PORT" || name == runMark || (name == "PATH" && path != "") {
			continue
		}
		env = append(env, v)
	}
	if path != "" {
		env = append(env, "PATH="+path)
	}
	return env
}

// runMark names the run in the environment of its agent, see EndLeftover.
const runMark = "TASKONIMO_RUN"

// placeMark is the number of the run among those at work on this computer, from 1. The scripts of a
// project can keep ports and databases apart by it.
const placeMark = "TASKONIMO_PLACE"

// What a role names and an agent does not have.
const (
	noModel  = "model_unavailable"
	noEffort = "effort_unavailable"
)

var (
	aboutEffort = regexp.MustCompile(`(?i)reasoning[._ -]?effort|thinking level`)
	aboutModel  = regexp.MustCompile(`(?i)issue with the selected model|(unknown|invalid|unsupported) model|model_not_found|\bmodel\b.{0,150}(not supported|not found|does not exist|do(es)? not have access|not available)`)
)

// lacking tells from an error whether it is about the model or level of the role: neither is ever
// replaced by another without a word, so the person has to read which one it was.
func (t Turn) lacking(said string) (code, value string) {
	switch {
	case t.Effort != "" && aboutEffort.MatchString(said):
		return noEffort, t.Effort
	case t.Model != "" && aboutModel.MatchString(said):
		return noModel, t.Model
	}
	return "", ""
}

// whole is the prompt of an agent that has no separate place for the rules.
func (t Turn) whole() string {
	return t.Instructions + ourServerRule + "\n\n" + t.Answers.rules() + "\n\n# This turn\n\n" + t.Prompt
}

func (t Turn) opened(conversation string) {
	if t.OnOpened != nil {
		t.OnOpened(conversation)
	}
}

func (t Turn) step(step, detail string) {
	if t.OnStep != nil {
		t.OnStep(step, detail)
	}
}

// Do runs the agent and waits for its end. A cancelled ctx ends it with everything it started.
func (t Turn) Do(ctx context.Context) Outcome {
	args, env, input, err := t.Agent.driver.command(t)
	if err != nil {
		f := &failure{"agent_error", err.Error()}
		_ = errors.As(err, &f)
		return Outcome{Status: proto.Failed, Failure: f.code, Detail: cut(f.detail, proto.MaxFailure)}
	}
	cmd := exec.Command(t.Program, args...)
	cmd.Dir, cmd.Env = t.Copy.Work, append(append(agentEnv(t.Path), env...), runMark+"="+t.Run, placeMark+"="+strconv.Itoa(max(t.Place, 1)))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that all of its children can be ended
	cmd.WaitDelay = 3 * time.Second                       // a child left behind may hold the pipes
	stderr := &tail{max: 4000}
	cmd.Stderr = stderr
	out, in := io.Pipe()
	cmd.Stdout = in
	var talk io.WriteCloser
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	} else if talk, err = cmd.StdinPipe(); err != nil {
		return Outcome{Status: proto.Failed, Failure: "agent_error", Detail: err.Error()}
	}
	if err := cmd.Start(); err != nil {
		return Outcome{Status: proto.Failed, Failure: "agent_missing", Detail: t.Agent.Name + " could not be started: " + err.Error()}
	}
	pid := cmd.Process.Pid
	if t.OnStart != nil {
		t.OnStart(pid)
	}

	alive := make(chan struct{}, 1)
	read := make(chan stream, 1)
	go func() {
		s := t.Agent.driver.talk(t, bufio.NewReaderSize(&noticed{out, alive}, 1<<16), talk)
		read <- s
		_, _ = io.Copy(io.Discard, out) // so that a program that goes on writing can end
	}()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = in.Close()
		exited <- err
	}()

	silence := time.NewTimer(t.Silence)
	defer silence.Stop()
	var s stream
	var silent, over, gone bool
wait:
	for {
		select {
		case <-alive:
			silence.Reset(t.Silence)
		case <-silence.C:
			silent = true
			break wait
		case <-ctx.Done():
			break wait
		case s = <-read:
			over = true
			break wait
		case err = <-exited:
			gone = true
			break wait
		}
	}
	stopped := silent || !over && ctx.Err() != nil // the agent did not end its turn itself
	known, runs := map[int]int{}, append([]string{t.Run}, t.Others...)
	look := func() { // for the commands, before they lose their parent
		if all, err := processes(runs); stopped && err == nil { // else endStrays tells
			maps.Copy(known, strays(all, pid, known, t.Copy.Root))
		}
	}
	if !gone {
		if over && talk != nil {
			_ = talk.Close() // the turn is over: a program that listens ends by itself
			select {
			case err = <-exited:
				gone = true
			case <-time.After(t.Grace):
			}
		}
		if !gone {
			err = endGroup(pid, t.Grace, exited, look)
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL) // whatever the agent left running
	var left error
	if stopped {
		left = endStrays(runs, t.Copy.Root, known, t.Grace)
	}
	if !over {
		s = <-read
	}
	if log := stderr.String(); !s.opened && !s.ended && s.said == "" && (signIn.MatchString(log) || limit.MatchString(log)) {
		s.failed, s.said = true, log // it did not even begin, and said why
	}
	o := s.outcome(t.Agent, t.Answers, err, silent, t.Silence)
	o.Log = strings.TrimSpace(stderr.String() + "\n" + s.why)
	if o.Failure == "agent_error" {
		if code, value := t.lacking(s.said); code != "" {
			o.Failure, o.Detail, o.Log = code, value, strings.TrimSpace(o.Log+"\n"+s.said)
		}
	}
	o.NoConversation = t.Conversation != "" && !s.opened && (s.lost || t.Agent.lost(o.Log+" "+s.said))
	if left != nil {
		o.Log = strings.TrimSpace(o.Log + "\n" + left.Error())
	}
	o.Exists = t.Conversation == "" && !s.opened && (s.exists || strings.Contains(o.Log, "already in use"))
	return o
}

// noticed tells about everything that is read.
type noticed struct {
	r     io.Reader
	alive chan<- struct{}
}

func (n *noticed) Read(p []byte) (int, error) {
	c, err := n.r.Read(p)
	select {
	case n.alive <- struct{}{}:
	default:
	}
	return c, err
}

// lines calls f with every line of JSON until the output ends or f says that it is enough. A line of
// another kind or shape is passed over: newer versions of an agent add some.
func lines[T any](in *bufio.Reader, f func(line T, raw []byte) (enough bool)) {
	for {
		raw, err := in.ReadBytes('\n')
		var l T
		if json.Unmarshal(raw, &l) == nil && f(l, raw) {
			return
		}
		if err != nil {
			return
		}
	}
}

// endGroup asks the agent and its children to end, and ends them when they do not. look is called before
// each of the two.
func endGroup(pid int, grace time.Duration, exited <-chan error, look func()) error {
	look()
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case err := <-exited:
		return err
	case <-time.After(grace):
	}
	look()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return <-exited
}

// EndLeftover ends an agent that outlived a helper which was killed, and the commands of its run that
// work in root, the copy of the task. The process is taken for the agent of this run only if its command
// line or its environment names the run. others are the runs that worked in the same copy.
func EndLeftover(pid int, run, root string, grace time.Duration, others ...string) error {
	known, runs := map[int]int{}, append([]string{run}, others...)
	if pid > 1 && names(pid, run) {
		look := func() {
			if all, err := processes(runs); err == nil {
				maps.Copy(known, strays(all, pid, known, root))
			}
		}
		look()
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		for began := time.Now(); time.Since(began) < grace && syscall.Kill(pid, 0) == nil; {
			time.Sleep(100 * time.Millisecond)
		}
		look()
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return endStrays(runs, root, known, grace)
}

func names(pid int, run string) bool {
	id := strconv.Itoa(pid)
	args := []string{"-ww", "-o", "command=", "-p", id}
	if runtime.GOOS == "darwin" {
		args = append([]string{"-E"}, args...) // with the environment
	} else if env, err := os.ReadFile(filepath.Join("/proc", id, "environ")); err == nil && strings.Contains(string(env), runMark+"="+run) {
		return true
	}
	out, err := listing("ps", args...)
	return err == nil && strings.Contains(out, run)
}

var (
	signIn = regexp.MustCompile(`(?i)/login|not logged in|log ?in to |not signed in|not authenticated|authentication (is )?required|unauthorized|invalid api key|no api key`)
	limit  = regexp.MustCompile(`(?i)(usage|rate|spending|session|weekly|monthly) limit|quota|too many requests|out of credits|insufficient (credits|balance|funds)`)
)

// outcome turns what the agent said, or did not say, into the end of the turn.
func (s stream) outcome(a Agent, may answers, exit error, silent bool, limitOf time.Duration) Outcome {
	fail := func(code, detail string) Outcome {
		return Outcome{Status: proto.Failed, Failure: code, Detail: cut(strings.TrimSpace(detail), proto.MaxFailure)}
	}
	const nothing = "The agent ended without a question or a result."
	said := strings.TrimSpace(s.said)
	if s.ended && !s.failed && len(s.answer) == 0 {
		s.answer = lastAnswer(s.messages)
	}
	switch {
	case s.lacks != "":
		return fail(s.lacks, said)
	case silent:
		return fail("agent_silent", fmt.Sprintf("The agent said nothing for %d minutes.", int(limitOf.Minutes())))
	case s.ended && !s.failed && len(s.answer) > 0:
		if o, ok := readAnswer(s.answer, may); ok {
			return o
		}
		return fail("no_answer", nothing)
	case s.signedOut || (s.failed && signIn.MatchString(said)):
		return fail("not_signed_in", a.Name+" is not signed in on this computer.")
	case s.limited || (s.failed && limit.MatchString(said)):
		return fail("usage_limit", said)
	case s.failed:
		return fail("agent_error", said)
	case s.ended:
		// It stopped and did not say how to take it. Its last words are for the person to judge.
		for i := len(s.messages) - 1; i >= 0; i-- {
			if m := strings.TrimSpace(s.messages[i]); m != "" {
				return Outcome{Status: proto.Waiting, Message: cut(m, proto.MaxMessage)}
			}
		}
		return fail("no_answer", nothing)
	}
	detail := "The agent ended before it finished."
	var e *exec.ExitError
	if errors.As(exit, &e) {
		detail = "The agent ended before it finished (" + e.String() + ")."
	}
	return fail("agent_stopped", detail)
}

type finalAnswer struct {
	Status  string   `json:"status"`
	Message string   `json:"message"`
	Options []string `json:"options"`
	URL     string   `json:"pull_request_url"`

	Wake json.RawMessage `json:"wake_in_minutes"` // some models write a number as a text
}

// lastAnswer finds the last JSON object that is an answer; some agents say more around it.
func lastAnswer(messages []string) (found json.RawMessage) {
	for i := len(messages) - 1; i >= 0 && found == nil; i-- {
		if found = answerIn(messages[i]); found == nil {
			found = answerIn(escaped(messages[i]))
		}
	}
	return found
}

func answerIn(text string) (found json.RawMessage) {
	for {
		at := strings.IndexByte(text, '{')
		if at < 0 {
			return found
		}
		text = text[at:]
		d := json.NewDecoder(strings.NewReader(text))
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			text = text[1:]
			continue
		}
		var a finalAnswer
		if json.Unmarshal(raw, &a) == nil && a.Status != "" && a.Message != "" {
			found = raw
		}
		text = text[d.InputOffset():]
	}
}

// messageText is the text of "message" up to what can follow it in an answer.
var messageText = regexp.MustCompile(`(?s)("message"\s*:\s*")(.*?)("\s*(?:,\s*"(?:status|options|pull_request_url|wake_in_minutes)"\s*:|\}))`)

// escaped mends the message of an answer in which a model forgot to escape quotation marks and new lines.
func escaped(text string) string {
	return messageText.ReplaceAllStringFunc(text, func(all string) string {
		part := messageText.FindStringSubmatch(all)
		var b strings.Builder
		after := false // a backslash
		for _, r := range part[2] {
			switch {
			case r == '"' && !after:
				b.WriteString(`\"`)
			case r == '\n':
				b.WriteString(`\n`)
			case r == '\r':
			case r == '\t':
				b.WriteString(`\t`)
			default:
				b.WriteRune(r)
			}
			after = r == '\\' && !after
		}
		return part[1] + b.String() + part[3]
	})
}

func readAnswer(raw json.RawMessage, may answers) (o Outcome, ok bool) {
	var a finalAnswer
	if json.Unmarshal(raw, &a) != nil || strings.TrimSpace(a.Message) == "" {
		return o, false
	}
	o = Outcome{Message: cut(strings.TrimSpace(a.Message), proto.MaxMessage)}
	if strings.HasPrefix(a.URL, "https://") && len(a.URL) <= 500 && !strings.ContainsAny(a.URL, " \n\t") {
		o.PullRequest = a.URL
	}
	switch {
	case a.Status == "later" && may.has(proto.Later):
		n, err := strconv.ParseFloat(strings.Trim(string(a.Wake), `" `), 64)
		if err != nil || !(n >= 1) {
			n = 10 // it did not say when
		}
		o.Status, o.WakeIn = proto.Later, int(min(n, 24*60))
		return o, true
	case a.Status == "send_back" && may.has(proto.Back):
		o.Status = proto.Back
		return o, true
	}
	switch a.Status {
	case "needs_input", "later", "send_back": // the last two where nobody offered them: the person decides
		o.Status = proto.Waiting
		for _, opt := range a.Options {
			if opt = short(opt); opt != "" && len(o.Options) < 4 {
				o.Options = append(o.Options, opt)
			}
		}
		if len(o.Options) < 2 {
			o.Options = nil
		}
	case "done":
		o.Status = proto.Ready
	case "failed":
		o.Status, o.Failure = proto.Failed, "agent_gave_up"
	default:
		return Outcome{}, false
	}
	return o, true
}

// tail keeps the end of a text.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(string(t.b)) }
