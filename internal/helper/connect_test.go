package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

const goodClaude = `case "$1" in
--help) echo "--json-schema --permission-prompts --strict-mcp-config --session-id" ;;
auth) echo '{"loggedIn": true, "email": "PRIVATE@example.com"}' ;;
esac`

// connectServer answers the requests of connecting; polls are the answers of H3 in order.
type connectServer struct {
	*httptest.Server
	polls   []string
	links   []proto.Link
	asked   []proto.ConnectRequest
	tokens  []string // the Authorization of every request
	bodies  string
	revoked bool
}

func newConnectServer(t *testing.T, polls ...string) *connectServer {
	s := &connectServer{polls: polls}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.tokens = append(s.tokens, r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		s.bodies += string(body)
		switch r.URL.Path {
		case "/agent/v1/connect":
			var in proto.ConnectRequest
			_ = json.Unmarshal(body, &in)
			s.asked = append(s.asked, in)
			_ = json.NewEncoder(w).Encode(proto.ConnectAnswer{DeviceCode: "device", UserCode: "KDPT-7XQW", URL: s.URL + "/connect-computer?code=KDPT-7XQW", ExpiresIn: 2})
		case "/agent/v1/connect/poll":
			p := s.polls[0]
			if len(s.polls) > 1 {
				s.polls = s.polls[1:]
			}
			if p == "approved" {
				l := proto.Link{Folder: s.asked[len(s.asked)-1].Folder}
				l.Project.Name = "Web\x1b[31msite"
				s.links = append(s.links, l)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": p, "token": map[string]string{"approved": "new-token"}[p]})
		case "/agent/v1/sync":
			if s.revoked && r.Header.Get("Authorization") != "Bearer new-token" {
				deny(w, http.StatusUnauthorized, "unauthenticated")
				return
			}
			_ = json.NewEncoder(w).Encode(proto.SyncAnswer{Links: s.links})
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// connect runs the command in a folder and answers its output and whether the service started.
func connect(t *testing.T, h Home, folder, server string) (out string, started bool, opened string, err error) {
	t.Helper()
	var b bytes.Buffer
	err = Setup{Home: h, Out: &b, Folder: folder, Program: "/bin/helper", Open: func(u string) { opened = u },
		Service: func(context.Context) (string, error) { started = true; return "", nil }}.Connect(context.Background(), server)
	return b.String(), started, opened, err
}

func withClaude(t *testing.T, script string) {
	t.Helper()
	program(t, onlyAgents(t), "claude", script)
}

func TestConnect(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	withClaude(t, goodClaude)
	s := newConnectServer(t, "pending", "approved")
	out, started, opened, err := connect(t, h, repo, s.URL+"/")
	if err != nil || !started {
		t.Fatalf("%v, started %v\n%s", err, started, out)
	}
	for _, want := range []string{"KDPT-7XQW", s.URL + "/connect-computer?code=KDPT-7XQW", "Web[31msite — " + repo, "Give to agent"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\x1b") || strings.Contains(out, "new-token") {
		t.Errorf("an escape code or the token on the screen: %q", out)
	}
	if opened != s.URL+"/connect-computer?code=KDPT-7XQW" {
		t.Errorf("opened %q", opened)
	}
	if len(s.asked) != 1 || s.asked[0].Folder != repo || s.asked[0].Name == "" || s.asked[0].Platform == "" {
		t.Errorf("%+v", s.asked)
	}
	if strings.Contains(s.bodies, "PRIVATE") {
		t.Error("the person's Claude account was sent")
	}
	c, err := h.LoadConfig()
	if err != nil || c.Token != "new-token" || c.Server != s.URL || c.PermissionMode != "auto" || c.OwnMCPServers || c.Path == "" {
		t.Errorf("%+v, %v", c, err)
	}
	for path, want := range map[string]os.FileMode{h.path("config.json"): 0o600, string(h): 0o700 | os.ModeDir} {
		if info, err := os.Stat(path); err != nil || info.Mode() != want {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}

	// In the same folder: nothing new is asked, the service starts again, and what the person set stays.
	c.PermissionMode, c.Model = "acceptEdits", "opus"
	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if out, started, _, err := connect(t, h, repo, ""); err != nil || !started || len(s.asked) != 1 || !strings.Contains(out, "already") {
		t.Errorf("again: %v, %v, %d, %s", err, started, len(s.asked), out)
	}
	// Outside a project it only brings the service up to date.
	if out, started, _, err := connect(t, h, t.TempDir(), ""); err != nil || !started || !strings.Contains(out, "not a Git repository") {
		t.Errorf("outside a project: %v, %v, %s", err, started, out)
	}
	// Another folder is added to the same computer.
	s.polls = []string{"approved"}
	if _, _, _, err := connect(t, h, newRepo(t), ""); err != nil || len(s.asked) != 2 || s.tokens[len(s.tokens)-2] != "Bearer new-token" {
		t.Errorf("another folder: %v, %v", err, s.tokens)
	}
	if c, _ := h.LoadConfig(); c.PermissionMode != "acceptEdits" || c.Model != "opus" {
		t.Errorf("the person's settings are lost: %+v", c)
	}
	if out, _, _, err := connect(t, h, repo, "https://other.example.com"); !errors.Is(err, ErrTold) || !strings.Contains(out, "disconnect") {
		t.Errorf("another server: %v %s", err, out)
	}
	// Disconnected on the page: the computer connects anew.
	s.revoked, s.links, c.Token = true, nil, "old-token"
	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := connect(t, h, repo, ""); err != nil {
		t.Error(err)
	}
	if c, _ := h.LoadConfig(); c.Token != "new-token" {
		t.Errorf("token %q", c.Token)
	}
}

func TestConnectRefusals(t *testing.T) {
	repo := newRepo(t)
	empty := t.TempDir()
	sh(t, empty, "git init -q")
	for name, c := range map[string]struct{ claude, folder, poll, want string }{
		"no login":      {strings.Replace(goodClaude, "true", "false", 1), repo, "approved", "claude auth login"},
		"an old Claude": {`echo "--json-schema"`, repo, "approved", "claude update"},
		"no repository": {goodClaude, t.TempDir(), "approved", "not a Git repository"},
		"no commit":     {goodClaude, empty, "approved", "no commit yet"},
		"denied":        {goodClaude, repo, "denied", "Nothing was changed"},
		"expired":       {goodClaude, repo, "expired", "for a new one"},
		"too late":      {goodClaude, repo, "pending", "for a new one"},
	} {
		h := newHome(t)
		s := newConnectServer(t, c.poll)
		t.Run(name, func(t *testing.T) {
			withClaude(t, c.claude)
			out, started, _, err := connect(t, h, c.folder, s.URL)
			if !errors.Is(err, ErrTold) || started || !strings.Contains(out, c.want) {
				t.Errorf("%v, started %v: %s", err, started, out)
			}
			if c, _ := h.LoadConfig(); c.Token != "" {
				t.Errorf("a token is kept: %+v", c)
			}
		})
	}
	// The copy of an agent is not a project of its own.
	h := newHome(t)
	copied, err := h.PrepareCopy(context.Background(), Copy{}, repo, "WEB", "WEB-1", runA)
	if err != nil {
		t.Fatal(err)
	}
	if _, problem := projectFolder(context.Background(), h, copied.Work); !strings.Contains(problem, "copy made for an agent") {
		t.Errorf("a copy: %q", problem)
	}
}

func TestStatusAndDisconnect(t *testing.T) {
	h := newHome(t)
	s := newConnectServer(t, "approved")
	var b bytes.Buffer
	setup := Setup{Home: h, Out: &b, Program: "/bin/helper"}
	withClaude(t, goodClaude)
	if err := setup.Status(context.Background()); !errors.Is(err, ErrTold) || !strings.Contains(b.String(), "not connected") {
		t.Errorf("%v %s", err, b.String())
	}
	if err := h.SaveConfig(Config{Server: s.URL, Token: "token", PermissionMode: "plan", Path: os.Getenv("PATH")}); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := setup.Status(context.Background()); err != nil || !strings.Contains(b.String(), "not running") || !strings.Contains(b.String(), "plan") {
		t.Errorf("%v %s", err, b.String())
	}
	release, err := h.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Lock(); err == nil {
		t.Error("two helpers at once")
	}
	b.Reset()
	if err := setup.Status(context.Background()); err != nil || strings.Contains(b.String(), "not running") {
		t.Errorf("%v %s", err, b.String())
	}
	release()
	removed := false
	if err := setup.Disconnect(context.Background(), func(context.Context) error { removed = true; return nil }); err != nil || !removed {
		t.Errorf("%v %v", err, removed)
	}
	if raw := text(h, "config.json"); strings.Contains(raw, `"token": "token"`) || !strings.Contains(raw, "plan") || !strings.Contains(b.String(), s.URL+"/account/agents") {
		t.Errorf("config %s\n%s", raw, b.String())
	}
}

func TestCheckServer(t *testing.T) {
	for in, want := range map[string]string{
		"https://app.taskonimo.com": "https://app.taskonimo.com", "https://a.example/": "https://a.example", "http://localhost:8080": "http://localhost:8080",
		"http://127.0.0.1:1": "http://127.0.0.1:1", "http://a.example": "", "app.taskonimo.com": "", "https://u:p@a.example": "", "https://a.example/x": "", "http://localhost.a.example": "", "file:///x": "",
	} {
		if got, err := CheckServer(in); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
}

// TestTokenStaysWithItsServer: a redirect is not followed. A silent stream is given up.
func TestTokenStaysWithItsServer(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/v1/stream" {
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	c := NewClient(s.URL, "token")
	if _, err := c.Sync(context.Background(), proto.SyncRequest{}); err == nil {
		t.Error("a redirect is no answer")
	}
	c.Silence = 100 * time.Millisecond
	began := time.Now()
	if err := c.Listen(context.Background(), func() {}); err == nil || !strings.Contains(err.Error(), "silent") || time.Since(began) > 3*time.Second {
		t.Errorf("%v after %v", err, time.Since(began))
	}
}

// TestServiceFiles: both files are well formed for a folder with special characters.
func TestServiceFiles(t *testing.T) {
	home := Home(`/home/a b/100%/"x"/$y & <z>`)
	var doc struct {
		Strings []string `xml:"dict>string"`
		Program []string `xml:"dict>array>string"`
		Env     []string `xml:"dict>dict>string"`
	}
	if err := xml.Unmarshal([]byte(plist(home.path("bin", "helper"), home)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Strings[0] != label || len(doc.Program) != 2 || doc.Program[0] != home.path("bin", "helper") || doc.Env[0] != string(home) {
		t.Errorf("%+v", doc)
	}
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip("no systemd here")
	}
	// systemd itself reads the file; the program is one that exists.
	dir := filepath.Join(t.TempDir(), `a b 100%`)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "helper")
	file := filepath.Join(t.TempDir(), unitName)
	if err := errors.Join(os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755), os.WriteFile(file, []byte(unit(program, Home(dir))), 0o644)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir()) // it wants one, and a CI machine has none
	if out, err := exec.Command("systemd-analyze", "--user", "verify", file).CombinedOutput(); err != nil || bytes.Contains(out, []byte(unitName)) {
		t.Errorf("%v: %s", err, out)
	}
}

// TestConnectWithOtherAgents: any one agent is enough, one with a risk waits for the person's word,
// and without any the person learns which there are.
func TestConnectWithOtherAgents(t *testing.T) {
	dir, h, repo := onlyAgents(t), newHome(t), newRepo(t)
	s := newConnectServer(t, "approved")
	out, _, _, err := connect(t, h, repo, s.URL)
	if !errors.Is(err, ErrTold) || !strings.Contains(out, "Codex — https://") || !strings.Contains(out, "Muse Code — https://") || strings.Contains(out, "Pi —") {
		t.Errorf("no agent: %v %s", err, out)
	}
	program(t, dir, "opencode", "exit 1")
	out, _, _, err = connect(t, h, repo, s.URL)
	if !errors.Is(err, ErrTold) || !strings.Contains(out, "without asking") || !strings.Contains(out, " enable opencode") || len(s.asked) != 0 {
		t.Errorf("OpenCode alone: %v %s", err, out)
	}
	var b bytes.Buffer
	setup := Setup{Home: h, Out: &b}
	if err := setup.Switch(context.Background(), "opencode", true, false); err != nil || !strings.Contains(b.String(), "without asking") {
		t.Errorf("enable: %v %s", err, b.String())
	}
	if out, started, _, err := connect(t, h, repo, s.URL); err != nil || !started || !strings.Contains(out, "AI agents of this computer: OpenCode") || !strings.Contains(s.bodies, `"agents":["opencode"]`) {
		t.Errorf("OpenCode is switched on: %v %s\n%s", err, out, s.bodies)
	}
	b.Reset()
	if err := setup.Switch(context.Background(), "antigravity", true, false); err != nil || !strings.Contains(b.String(), "without asking where its Auto mode is not available") {
		t.Errorf("enable Antigravity: %v %s", err, b.String())
	}
	if err := setup.Switch(context.Background(), "pi", true, false); !errors.Is(err, ErrTold) {
		t.Errorf("an agent that is not offered is switched on: %v", err)
	}
	if err := setup.Switch(context.Background(), "opencode", false, false); err != nil {
		t.Error(err)
	}
	if c, _ := h.LoadConfig(); c.Token != "new-token" || c.allowed(Agents[2]) {
		t.Errorf("disable: %+v", c)
	}
	// The command that is printed works also where the program is not in the PATH.
	home, _ := os.UserHomeDir()
	for file, want := range map[string]string{"": "taskonimo-agent", home + "/.taskonimo/bin/x": "~/.taskonimo/bin/x", "/a b/it's": `'/a b/it'\''s'`} {
		if got := (Setup{Program: file}).command(); got != want {
			t.Errorf("command of %q: %s", file, got)
		}
	}
	program(t, dir, "taskonimo-agent", "")
	if got := (Setup{Program: "/x"}).command(); got != "taskonimo-agent" {
		t.Errorf("a command in the PATH: %s", got)
	}
	b.Reset()
	if err := setup.Switch(context.Background(), "wat", true, false); !errors.Is(err, ErrTold) || !strings.Contains(b.String(), "claude, codex") {
		t.Errorf("an unknown agent: %v %s", err, b.String())
	}
}

// TestProjectSwitch: --project counts for the project of this folder only, needs a connected one, and
// "status" shows it.
func TestProjectSwitch(t *testing.T) {
	h, repo, other := newHome(t), newRepo(t), newRepo(t)
	dir := onlyAgents(t)
	program(t, dir, "claude", goodClaude)
	program(t, dir, "opencode", "exit 1")
	s := newConnectServer(t, "approved")
	if out, _, _, err := connect(t, h, repo, s.URL); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var b bytes.Buffer
	ctx := context.Background()
	setup := Setup{Home: h, Out: &b, Program: "/bin/taskonimo-agent", Folder: other}
	if err := setup.Switch(ctx, "opencode", true, true); !errors.Is(err, ErrTold) || !strings.Contains(b.String(), "not connected: "+other) || !strings.Contains(b.String(), repo) {
		t.Errorf("another folder: %v %s", err, b.String())
	}
	if c, _ := h.LoadConfig(); len(c.Projects) != 0 {
		t.Errorf("%+v", c.Projects)
	}
	b.Reset()
	setup.Folder = repo
	if err := setup.Switch(ctx, "opencode", true, true); err != nil || !strings.Contains(b.String(), "for the project in "+repo) || !strings.Contains(b.String(), "without asking") || !strings.Contains(b.String(), "disable opencode --project") {
		t.Errorf("enable: %v %s", err, b.String())
	}
	c, _ := h.LoadConfig()
	openCode, _ := agentOf("opencode")
	if c.allowed(openCode) || !c.In(repo).allowed(openCode) || c.In(other).allowed(openCode) {
		t.Errorf("%+v", c)
	}
	s.bodies = ""
	b.Reset()
	if err := setup.Status(ctx); err != nil || !strings.Contains(b.String(), "only here: OpenCode on") {
		t.Errorf("status: %v %s", err, b.String())
	}
	// It is not the helper: it does not know the projects yet and must not say that none differs.
	if !strings.Contains(s.bodies, `"agents":["claude","opencode"]`) || strings.Contains(s.bodies, "linkAgents") {
		t.Errorf("sent %s", s.bodies)
	}
	c.Projects["/nowhere"] = ProjectConfig{}
	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := setup.Status(ctx); err != nil || !strings.Contains(b.String(), "The settings for /nowhere in ") || strings.Contains(b.String(), "The settings for "+repo) {
		t.Errorf("status: %v %s", err, b.String())
	}
	// Known already: this works without a connection too.
	s.Close()
	if err := setup.Switch(ctx, "opencode", false, true); err != nil {
		t.Error(err)
	}
	if c, _ := h.LoadConfig(); c.In(repo).allowed(openCode) {
		t.Errorf("%+v", c)
	}
}

// TestDisableEverywhere: switched off on the computer, an agent does no task of a project either that had
// it switched on.
func TestDisableEverywhere(t *testing.T) {
	h, on := newHome(t), true
	c := Config{Projects: map[string]ProjectConfig{"/p": {Model: new(string), Agents: map[string]AgentConfig{"opencode": {Enabled: &on}, "kiro": {Enabled: &on}}}}}
	if err := h.SaveConfig(c); err != nil {
		t.Fatal(err)
	}
	setup := Setup{Home: h, Out: io.Discard, Program: "/bin/taskonimo-agent"}
	openCode, _ := agentOf("opencode")
	kiro, _ := agentOf("kiro")
	if err := setup.Switch(context.Background(), "opencode", false, false); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.LoadConfig(); c.In("/p").allowed(openCode) || c.allowedSomewhere(openCode) || !c.In("/p").allowed(kiro) || c.Projects["/p"].Model == nil {
		t.Errorf("%+v", c)
	}
}

// TestProjectByHand: a person writes the folder of a project as they are used to, and "status" tells
// about one that belongs to no project.
func TestProjectByHand(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Dir(repo))
	off := false
	openCode, _ := agentOf("opencode")
	for _, key := range []string{repo, repo + "/", link, "~/" + filepath.Base(repo)} {
		c := Config{PermissionMode: "auto", Projects: map[string]ProjectConfig{key: {PermissionMode: "plan"}, "/nowhere": {}}}
		if got := c.In(repo).PermissionMode; got != "plan" || c.differences(repo) == "" || c.In("/other").PermissionMode != "auto" {
			t.Errorf("%s: %q", key, got)
		}
		if err := h.SaveConfig(c); err != nil {
			t.Fatal(err)
		}
		if err := (Setup{Home: h, Out: io.Discard, Folder: repo}).Switch(context.Background(), "opencode", off, true); err != nil {
			t.Error(err)
		}
		if c, _ := h.LoadConfig(); len(c.Projects) != 2 || c.Projects[key].Agents["opencode"].Enabled == nil || c.In(repo).allowed(openCode) {
			t.Errorf("%s: written elsewhere: %+v", key, c.Projects)
		}
	}
}
