package helper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeCommand is a command that takes a minute. It is a program of our own, because macOS hides the
// environment of its own ones.
func fakeCommand(kind string) {
	self := func(kind, dir string) *exec.Cmd {
		cmd := exec.Command(os.Args[0])
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "FAKE_COMMAND="+kind)
		return cmd
	}
	switch kind {
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
	case "parent": // its child does not listen, and nothing tells whose it is
		child := self("stubborn", "")
		child.Env = []string{"FAKE_COMMAND=stubborn"}
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		_ = child.Start()
		_ = os.WriteFile(os.Getenv("FAKE_PREFIX")+"child", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
	case "daemon": // makes itself a service, as tmux does
		cmd := self("server", "")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = cmd.Start()
		return
	case "server": // the person uses it for something of their own
		person := self("sleep", "")
		person.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		_ = person.Start()
		_ = os.WriteFile("person", []byte(strconv.Itoa(person.Process.Pid)), 0o600)
		_ = os.WriteFile("server", []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	time.Sleep(time.Minute)
}

func fake(t *testing.T, kind string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return "env FAKE_COMMAND=" + kind + " " + self
}

// detached is a line of a script that starts a command in a process group of its own and writes its
// pid to a file. With "wait" the shell stays between the agent and the command, without it the command
// loses its parent.
func detached(command, file, wait string) string {
	return `bash -c 'set -m; ` + command + ` >/dev/null 2>&1 & echo $! > ` + file + `; ` + wait + `' &` + "\n"
}

func pidIn(t *testing.T, file string) string {
	t.Helper()
	var pid string
	until(t, file, func() bool {
		b, _ := os.ReadFile(file)
		pid = strings.TrimSpace(string(b))
		return pid != ""
	})
	t.Cleanup(func() { _ = exec.Command("kill", "-9", pid).Run() })
	return pid
}

// TestStopEndsDetached: a stop, and silence, also end the commands the agent detached from itself, but
// not what others may use.
func TestStopEndsDetached(t *testing.T) {
	ended := []string{"held", "unmarked", "lost", "stubborn", "nested"}
	stays := []string{"server", "person", "service", "held-service", "elsewhere"}
	for _, silent := range []bool{false, true} {
		t.Run(map[bool]string{false: "a stop", true: "silence"}[silent], func(t *testing.T) {
			t.Parallel()
			self, err := os.Executable()
			service := filepath.Join(t.TempDir(), "opencode")
			if err = errors.Join(err, os.Symlink(self, service)); err != nil {
				t.Fatal(err)
			}
			turn := turnOf(t, "trap '' TERM\n"+
				detached(fake(t, "sleep"), "held", "wait")+
				detached("env -i "+fake(t, "sleep"), "unmarked", "wait")+ // known only by its parent
				detached(fake(t, "sleep"), "lost", "")+
				detached(fake(t, "stubborn"), "stubborn", "")+
				detached(fake(t, "daemon"), "daemon", "")+
				detached("env FAKE_COMMAND=sleep "+service+" serve --service", "service", "")+
				detached("env FAKE_COMMAND=sleep "+service+" serve --service", "held-service", "wait")+
				detached("env FAKE_COMMAND=sleep "+service+" run nested", "nested", "wait")+
				detached("(cd / && exec "+fake(t, "sleep")+")", "elsewhere", "")+
				"while :; do sleep 1; done")
			turn.Silence, turn.Grace = 20*time.Second, 500*time.Millisecond
			if silent {
				turn.Silence = 3 * time.Second
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan Outcome, 1)
			go func() { done <- turn.Do(ctx) }()
			pids := map[string]string{}
			for _, name := range append(ended, stays...) {
				pids[name] = pidIn(t, filepath.Join(turn.Copy.Work, name))
			}
			daemon := pidIn(t, filepath.Join(turn.Copy.Work, "daemon"))
			until(t, "the start of the server is over", func() bool { return !alive(daemon) })
			time.Sleep(300 * time.Millisecond) // for "cd /" and for the signals to be ignored
			for name, pid := range pids {
				if !alive(pid) {
					t.Fatalf("%s did not start", name)
				}
			}
			if !silent {
				cancel()
			}
			if o := <-done; strings.Contains(o.Log, "could not") {
				t.Error(o.Log)
			}
			for _, name := range ended {
				if alive(pids[name]) {
					t.Errorf("%s is still there", name)
				}
			}
			for _, name := range stays {
				if !alive(pids[name]) {
					t.Errorf("%s was ended", name)
				}
			}
		})
	}
}

// TestFinishedTurnKeepsDetached: an agent that ended its turn itself may have left something for the person.
func TestFinishedTurnKeepsDetached(t *testing.T) {
	t.Parallel()
	turn := turnOf(t, detached(fake(t, "sleep"), "lost", "")+"while [ ! -s lost ]; do sleep 0.05; done\n"+result(answerDone))
	o := turn.Do(context.Background())
	if pid := pidIn(t, filepath.Join(turn.Copy.Work, "lost")); !alive(pid) || o.Failure != "" {
		t.Errorf("alive %v, %+v", alive(pid), o)
	}
}

// TestLeftoverDetached: a helper that starts after one was killed also ends the detached commands of its
// run, whether the agent is still there or not; those of another run it does not.
func TestLeftoverDetached(t *testing.T) {
	for _, agent := range []bool{true, false} {
		t.Run(map[bool]string{true: "with the agent", false: "without the agent"}[agent], func(t *testing.T) {
			h, dir := newHome(t), t.TempDir()
			start := func(run, prefix string) int {
				cmd := exec.Command(fakeClaude(t, detached(fake(t, "sleep"), prefix+"lost", "")+
					detached("env -i "+fake(t, "sleep"), prefix+"held", "wait")+
					detached(fake(t, "parent"), prefix+"parent", "")+
					"while :; do sleep 1; done"), run)
				cmd.Dir, cmd.Env = dir, append(os.Environ(), runMark+"="+run, "FAKE_PREFIX="+prefix)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				go func() { _ = cmd.Wait() }()
				t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
				return cmd.Process.Pid
			}
			pid := start(runA, "")
			start(runB, "other-")
			lost, held := pidIn(t, filepath.Join(dir, "lost")), pidIn(t, filepath.Join(dir, "held"))
			child, other := pidIn(t, filepath.Join(dir, "child")), pidIn(t, filepath.Join(dir, "other-lost"))
			pidIn(t, filepath.Join(dir, "other-child")) // to be ended after the test
			pidIn(t, filepath.Join(dir, "other-held"))
			time.Sleep(300 * time.Millisecond)
			if !agent {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				time.Sleep(100 * time.Millisecond)
			}
			if err := h.saveRun(runState{Run: runA, Copy: Copy{Root: dir, Work: dir}, PID: pid}); err != nil {
				t.Fatal(err)
			}
			startHelper(t, h, newFakeServer(t, newRepo(t)))
			until(t, "the start", func() bool { return h.loadRun(runA).PID == 0 })
			if alive(child) {
				t.Error("a command that does not listen is still there")
			}
			if alive(lost) || (agent && alive(held)) || !alive(other) {
				t.Errorf("lost alive %v, held alive %v, of another run alive %v", alive(lost), alive(held), alive(other))
			}
		})
	}
}

// TestStrays: who belongs to whom, without real processes.
func TestStrays(t *testing.T) {
	const none = 1 << 30 // above every real pid, so that nothing is read about a real process
	all := map[int]process{}
	for _, p := range []process{
		{pid: 10, parent: 1, group: 10, command: "/x/claude -p", marked: true},
		{pid: 11, parent: 10, group: 10, command: "node mcp.js", marked: true},
		{pid: 12, parent: 10, group: 12, leader: true, command: "bash -c run"},
		{pid: 13, parent: 12, group: 13, command: "claude -p nested"}, // a command like any other
		{pid: 14, parent: 12, group: 14, leader: true, command: "/x/opencode.exe serve --service"},
		{pid: 15, parent: 14, group: 15, command: "sleep 4"},
		{pid: 20, parent: 11, group: 20, command: "node --flag /x/opencode serve --service"},
		{pid: 21, parent: 20, group: 21, command: "sleep 5", marked: true}, // for another session
		{pid: 30, parent: 1, group: 30, command: "vim claude"},
		{pid: 40, parent: 1, group: 41, command: "sleep 6"}, // the pid of a known one, taken by another
		{pid: 50, parent: 51, group: 50}, {pid: 51, parent: 50, group: 50},
		{pid: 60, parent: 1, group: 60, command: "node dev", marked: true},
		{pid: 61, parent: 60, group: 61, leader: true, command: "chrome"},
		{pid: 70, parent: 1, group: 70, command: "zellij --server", marked: true}, // leads no session
		{pid: 71, parent: 70, group: 71, leader: true, terminal: true, command: "bash", marked: true},
		{pid: 72, parent: 71, group: 72, terminal: true, command: "vim", marked: true},
		{pid: 80, parent: 1, group: 80, command: "SCREEN"}, // its mark is hidden
		{pid: 81, parent: 80, group: 81, command: "npm run dev", marked: true},
		{pid: 90, parent: 1, group: 90, leader: true, command: "tmux", marked: true},
		{pid: 91, parent: 90, group: 91, command: "npm run dev", marked: true},
	} {
		p.pid, p.group = p.pid+none, p.group+none
		if p.parent != 1 {
			p.parent += none
		}
		all[p.pid] = p
	}
	here, err := os.Getwd() // where the made up processes are said to work
	if err != nil {
		t.Fatal(err)
	}
	folderOf = func(int) string { return here }
	defer func() { folderOf = currentFolder }()
	var got []int
	for pid := range strays(all, 10+none, map[int]int{40 + none: 40 + none}, here) {
		got = append(got, pid-none)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{12, 13, 60, 61}) {
		t.Errorf("got %v", got)
	}
}

func TestIsService(t *testing.T) {
	for command, want := range map[string]bool{
		"/x/bin/opencode.exe serve": true, "/x/.opencode serve --port 1": true, "/bin/sh -e /x/codex app-server": true,
		"/h/.local/share/claude/versions/2.1.358 daemon run": true, "node --flag /x/opencode serve": true,
		"claude": false, "claude -p server": false, "codex exec serve": false, "tail -f /x/.claude /x/log": false,
		"sleep 5": false, "": false, "/x/claude/project/server serve": false,
	} {
		if got := (process{command: command}).isService(); got != want {
			t.Errorf("%q: %v", command, got)
		}
	}
}
