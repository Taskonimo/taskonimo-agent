package helper

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// ErrTold ends a command whose reason has been printed already.
var ErrTold = errors.New("told")

// Setup connects folders of this computer.
type Setup struct {
	Home    Home
	Out     io.Writer
	Folder  string
	Program string // this program's file, for the service
	Open    func(url string)
	Service func(ctx context.Context) (note string, err error)
}

func (s Setup) say(format string, args ...any) { _, _ = fmt.Fprintf(s.Out, format+"\n", args...) }

// command is how a person starts this program: its folder is usually not in their PATH.
func (s Setup) command() string {
	const name = "taskonimo-agent"
	if _, err := exec.LookPath(name); err == nil || s.Program == "" {
		return name
	}
	if home, err := os.UserHomeDir(); err == nil {
		if rest, ok := strings.CutPrefix(s.Program, home+"/"); ok && !strings.ContainsAny(rest, " '\"$\\") {
			return "~/" + rest
		}
	}
	return "'" + strings.ReplaceAll(s.Program, "'", `'\''`) + "'"
}

func (s Setup) refuse(format string, args ...any) error {
	s.say(format, args...)
	return ErrTold
}

// Connect checks this computer, asks for a confirmation in the browser and starts the service. Run
// again in a connected folder, it only brings the service up to date.
func (s Setup) Connect(ctx context.Context, server string) error {
	c, err := s.Home.LoadConfig()
	if err != nil {
		return err
	}
	if server == "" {
		server = c.Server
	}
	if server == "" {
		return s.refuse("Say which Taskonimo: taskonimo-agent connect --server https://app.taskonimo.com")
	}
	if server, err = CheckServer(server); err != nil {
		return s.refuse("%v", err)
	}
	if c.Token != "" && c.Server != server {
		return s.refuse("This computer is connected to %s. Run \"%s disconnect\" first.", c.Server, s.command())
	}

	c.Path = os.Getenv("PATH")
	agents := Scan(ctx, c)
	s.tell(agents)
	if len(ready(agents)) == 0 {
		return ErrTold
	}
	client := NewClient(server, c.Token)
	var links []proto.Link
	if c.Token != "" {
		answer, err := client.Sync(ctx, proto.SyncRequest{Agents: ready(agents)})
		switch {
		case errors.Is(err, ErrRevoked):
			c.Token, client.Token = "", "" // disconnected on the page: connect anew
		case err != nil:
			return s.refuse("Taskonimo cannot be reached: %v", err)
		default:
			links = answer.Links
			// What is new here (this program, the PATH) reaches the service.
			if err := s.Home.SaveConfig(c); err != nil {
				return err
			}
		}
	}
	folder, problem := projectFolder(ctx, s.Home, s.Folder)
	if problem != "" {
		if c.Token == "" {
			return s.refuse("%s", problem)
		}
		s.say("%s", problem)
		return s.start(ctx, links)
	}
	for _, l := range links {
		if l.Folder == folder {
			s.say("This folder is connected to the project %s already.", printable(l.Project.Name))
			return s.start(ctx, links)
		}
	}

	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")
	if name == "" {
		name = "computer"
	}
	ask, err := client.Connect(ctx, proto.ConnectRequest{Name: name, Platform: runtime.GOOS + "-" + runtime.GOARCH, HelperVersion: Version, Folder: folder})
	if err != nil {
		return s.refuse("%s", explain(err))
	}
	s.say("\nOpen this page and connect the computer if it shows the same code:\n\n    %s\n    Code: %s\n", printable(ask.URL), printable(ask.UserCode))
	if s.Open != nil && strings.HasPrefix(ask.URL, server+"/") {
		s.Open(ask.URL)
	}
	s.say("Waiting for you…")
	token, err := s.wait(ctx, client, ask)
	if err != nil {
		return err
	}
	if token != "" {
		c.Token = token
	}
	c.Server = server
	if err := s.Home.SaveConfig(c); err != nil {
		return err
	}
	if answer, err := NewClient(server, c.Token).Sync(ctx, proto.SyncRequest{Agents: ready(agents)}); err == nil {
		links = answer.Links
	}
	return s.start(ctx, links)
}

// tell says which agents this computer has and what the others need.
func (s Setup) tell(agents []Found) {
	names := []string{}
	for _, f := range agents {
		if f.Ready() {
			names = append(names, f.Name)
		}
	}
	switch {
	case len(names) > 0:
		s.say("AI agents of this computer: %s", strings.Join(names, ", "))
	case len(agents) > 0:
		s.say("No AI agent of this computer can do your tasks yet:")
	default:
		s.say("There is no AI agent on this computer. Install one of these, sign in, and run this again:")
		for _, a := range Agents {
			s.say("    %s — %s", a.Name, a.Install)
		}
	}
	for _, f := range agents {
		switch {
		case f.Off && f.Risk != "":
			s.say("%s %s. To give it tasks anyway, run: %s enable %s", f.Name, f.Risk, s.command(), f.Code)
		case f.Off:
			s.say("%s is switched off here. To give it tasks, run: %s enable %s", f.Name, s.command(), f.Code)
		case f.Missing != "":
			s.say("%s %s", f.Name, f.Missing)
		}
	}
}

// Switch lets one agent do tasks on this computer, or no longer; with project, only those of the project
// in this folder. A working helper notices it.
func (s Setup) Switch(ctx context.Context, code string, on, project bool) error {
	a, ok := agentOf(code)
	if !ok {
		codes := make([]string, 0, len(Agents))
		for _, a := range Agents {
			codes = append(codes, a.Code)
		}
		return s.refuse("Say which agent: %s", strings.Join(codes, ", "))
	}
	c, err := s.Home.LoadConfig()
	if err != nil {
		return err
	}
	where, option := "on this computer", ""
	if project {
		folder, err := s.connected(ctx, c)
		if err != nil {
			return err
		}
		where, option = "for the project in "+printable(folder), " --project"
		if key, ok := c.keyOf(folder); ok {
			folder = key
		}
		p := c.Projects[folder]
		if p.Agents == nil {
			p.Agents = map[string]AgentConfig{}
		}
		p.Agents[a.Code] = AgentConfig{Enabled: &on}
		if c.Projects == nil {
			c.Projects = map[string]ProjectConfig{}
		}
		c.Projects[folder] = p
	} else {
		if c.Agents == nil {
			c.Agents = map[string]AgentConfig{}
		}
		c.Agents[a.Code] = AgentConfig{Enabled: &on}
		for _, p := range c.Projects { // "no more tasks on this computer" is meant for every project
			if !on {
				delete(p.Agents, a.Code)
			}
		}
	}
	if err := s.Home.SaveConfig(c); err != nil {
		return err
	}
	switch risk := a.Risk + a.Unguarded; { // an agent has one of them at most
	case !on:
		s.say("%s gets no more tasks %s.", a.Name, where)
	case risk != "":
		s.say("%s may do your tasks %s. Remember: it %s, also when a task or a page it reads tells it to.\nTo take this back, run: %s disable %s%s", a.Name, where, risk, s.command(), a.Code, option)
	default:
		s.say("%s may do your tasks %s.", a.Name, where)
	}
	return nil
}

// connected is the folder of the connected project this command was started in.
func (s Setup) connected(ctx context.Context, c Config) (string, error) {
	folder, problem := projectFolder(ctx, s.Home, s.Folder)
	if problem != "" {
		return "", s.refuse("%s", problem)
	}
	if _, ok := c.keyOf(folder); ok { // so that an agent can be switched off without a connection too
		return folder, nil
	}
	if c.Token == "" {
		return "", s.refuse("This computer is not connected to Taskonimo.")
	}
	answer, err := NewClient(c.Server, c.Token).Sync(ctx, proto.SyncRequest{Agents: ready(Scan(ctx, c))})
	if err != nil {
		if errors.Is(err, ErrRevoked) {
			return "", s.refuse("This computer is no longer connected to %s. Connect it again from the page \"AI agents\".", c.Server)
		}
		return "", s.refuse("%s", explain(err))
	}
	if !slices.ContainsFunc(answer.Links, func(l proto.Link) bool { return l.Folder == folder }) {
		s.say("This folder is not connected: %s\nRun the command in the folder of one of these projects:", printable(folder))
		for _, l := range answer.Links {
			s.say("    %s — %s", printable(l.Project.Name), printable(l.Folder))
		}
		return "", ErrTold
	}
	return folder, nil
}

// differences tells what the settings of a project change, "" for nothing.
func (c Config) differences(folder string) string {
	key, _ := c.keyOf(folder)
	p := c.Projects[key]
	var all []string
	if p.PermissionMode != "" {
		all = append(all, "permission mode "+p.PermissionMode)
	}
	if p.Model != nil {
		all = append(all, "model of Claude Code: "+cmp.Or(*p.Model, "its own choice"))
	}
	if p.OwnMCPServers != nil {
		all = append(all, map[bool]string{true: "with your own MCP servers", false: "without your own MCP servers"}[*p.OwnMCPServers])
	}
	for _, a := range Agents {
		if on := p.Agents[a.Code].Enabled; on != nil {
			all = append(all, a.Name+map[bool]string{true: " on", false: " off"}[*on])
		}
	}
	return printable(strings.Join(all, ", "))
}

func (s Setup) wait(ctx context.Context, client *Client, ask proto.ConnectAnswer) (token string, err error) {
	every := max(time.Duration(ask.Interval)*time.Second, 50*time.Millisecond)
	end := time.Now().Add(time.Duration(ask.ExpiresIn) * time.Second)
	for time.Now().Before(end) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(every):
		}
		answer, err := client.Poll(ctx, ask.DeviceCode)
		if err != nil {
			if refused(err) || errors.Is(err, ErrRevoked) || errors.Is(err, ErrUpdateNeeded) {
				return "", s.refuse("%s", explain(err))
			}
			continue // the network may come back
		}
		switch answer.Status {
		case "approved":
			return answer.Token, nil
		case "denied":
			return "", s.refuse("You did not connect this computer. Nothing was changed.")
		case "expired":
			return "", s.refuse("The code is no longer valid. Run the command again for a new one.")
		}
	}
	return "", s.refuse("The code is no longer valid. Run the command again for a new one.")
}

func (s Setup) start(ctx context.Context, links []proto.Link) error {
	note, err := s.Service(ctx)
	if errors.Is(err, ErrNoService) {
		s.say("Connected. This computer cannot start the helper by itself; keep this running: %s run", s.Program)
		return nil
	}
	if err != nil {
		return s.refuse("Connected, but the helper did not start: %v\nYou can start it yourself: %s run", err, s.Program)
	}
	s.say("\nReady. Tasks you give to your agent are done on this computer:")
	for _, l := range links {
		s.say("    %s — %s", printable(l.Project.Name), printable(l.Folder))
	}
	s.say("Open a task in Taskonimo and choose \"Give to agent\".")
	if note != "" {
		s.say("%s", note)
	}
	return nil
}

func explain(err error) string {
	var e *StatusError
	switch {
	case errors.Is(err, ErrUpdateNeeded):
		return "This helper is too old. Run the command from the page \"AI agents\" again."
	case errors.As(err, &e) && e.Status == 429:
		return "Too many attempts. Wait a few minutes and try again."
	}
	return "Taskonimo cannot be reached: " + err.Error()
}

// projectFolder is the folder to connect, or what is wrong with it in plain words.
func projectFolder(ctx context.Context, home Home, dir string) (folder, problem string) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", "Git is not installed on this computer."
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err.Error()
	}
	if inside, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || inside != "true" {
		return "", "This folder is not a Git repository: " + dir + "\nGo to the folder of your project and run the command there."
	}
	if _, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return "", "This repository has no commit yet. Make the first one and run the command again."
	}
	if copies, err := filepath.EvalSymlinks(home.path("worktrees")); err == nil && strings.HasPrefix(dir+"/", copies+"/") {
		return "", "This folder is a copy made for an agent. Run the command in the folder of your project."
	}
	return dir, ""
}

// OpenPage opens the page in the person's browser where there is one.
func OpenPage(url string) {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	} else if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return
	}
	if cmd := exec.Command(name, url); cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// Status tells how things are.
func (s Setup) Status(ctx context.Context) error {
	c, err := s.Home.LoadConfig()
	if err != nil {
		return err
	}
	if c.Token == "" {
		return s.refuse("This computer is not connected to Taskonimo.")
	}
	agents := Scan(ctx, c)
	answer, err := NewClient(c.Server, c.Token).Sync(ctx, proto.SyncRequest{Agents: ready(agents)})
	switch {
	case errors.Is(err, ErrRevoked):
		return s.refuse("This computer is no longer connected to %s. Connect it again from the page \"AI agents\".", c.Server)
	case err != nil:
		return s.refuse("%s", explain(err))
	}
	s.say("Connected to %s as %s (helper %s)", c.Server, printable(answer.Computer.Name), Version)
	if release, err := s.Home.Lock(); err == nil {
		release()
		s.say("The helper is not running. Start it: %s run", s.Program)
	}
	s.tell(agents)
	if slices.Contains(ready(agents), "claude") {
		s.say("Permission mode of Claude Code: %s (change it in %s)", c.PermissionMode, s.Home.path("config.json"))
	}
	unused := maps.Clone(c.Projects)
	for _, l := range answer.Links {
		s.say("    %s — %s", printable(l.Project.Name), printable(l.Folder))
		if own := c.differences(l.Folder); own != "" {
			s.say("        only here: %s", own)
		}
		if key, ok := c.keyOf(l.Folder); ok {
			delete(unused, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(unused)) {
		s.say("The settings for %s in %s count for no project: no connected one is in that folder.", printable(key), s.Home.path("config.json"))
	}
	var keys []string
	for _, run := range answer.AtWork() {
		keys = append(keys, printable(cmp.Or(s.Home.loadRun(run).Key, "a task that is about to begin")))
	}
	if len(keys) > 0 {
		s.say("Working now: %s", strings.Join(keys, ", "))
	} else {
		s.say("No task at the moment.")
	}
	return nil
}

// Disconnect forgets the connection. The copies of the project stay: they may hold unfinished work.
func (s Setup) Disconnect(ctx context.Context, remove func(context.Context) error) error {
	c, err := s.Home.LoadConfig()
	if err != nil {
		return err
	}
	if err := remove(ctx); err != nil {
		s.say("The service could not be removed: %v", err)
	}
	server := c.Server
	c.Token, c.Server = "", ""
	if err := s.Home.SaveConfig(c); err != nil {
		return err
	}
	s.say("This computer takes no more tasks. To remove it from Taskonimo too, open %s/account/agents", server)
	return nil
}

// printable drops control characters: a name from the server must not steer the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

func again(ctx context.Context, f func() error) (err error) {
	for range 20 {
		if err = f(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return err
}
