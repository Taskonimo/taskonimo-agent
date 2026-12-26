package helper

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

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
// not what others may use: a service of an agent, a program that went to another folder.
func TestStopEndsDetached(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(map[bool]string{false: "a stop", true: "silence"}[silent], func(t *testing.T) {
			t.Parallel()
			turn := turnOf(t, "trap '' TERM\n"+
				detached("sleep 60", "held", "wait")+
				detached("sleep 60", "lost", "")+
				detached(`sh -c "trap : TERM; while :; do sleep 0.1; done"`, "stubborn", "")+
				detached(fakeProgram(t, "opencode", "sleep 60 & wait")+" serve --service", "service", "")+
				detached("(cd / && exec sleep 60)", "elsewhere", "")+
				"while :; do sleep 1; done")
			turn.Silence, turn.Grace = 10*time.Second, 500*time.Millisecond
			if silent {
				turn.Silence = 2 * time.Second
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan Outcome, 1)
			go func() { done <- turn.Do(ctx) }()
			pids := map[string]string{}
			for _, name := range []string{"held", "lost", "stubborn", "service", "elsewhere"} {
				pids[name] = pidIn(t, filepath.Join(turn.Copy.Work, name))
			}
			time.Sleep(200 * time.Millisecond) // for "cd /"
			for name, pid := range pids {
				if !alive(pid) {
					t.Fatalf("%s did not start", name)
				}
			}
			if !silent {
				cancel()
			}
			<-done
			time.Sleep(200 * time.Millisecond)
			for name, pid := range pids {
				if want := name == "service" || name == "elsewhere"; alive(pid) != want {
					t.Errorf("%s: alive %v, want %v", name, !want, want)
				}
			}
		})
	}
}

// TestFinishedTurnKeepsDetached: an agent that ended its turn itself may have left something for the person.
func TestFinishedTurnKeepsDetached(t *testing.T) {
	t.Parallel()
	turn := turnOf(t, detached("sleep 60", "lost", "")+"while [ ! -s lost ]; do sleep 0.05; done\n"+result(answerDone))
	o := turn.Do(context.Background())
	if pid := pidIn(t, filepath.Join(turn.Copy.Work, "lost")); !alive(pid) || o.Failure != "" {
		t.Errorf("alive %v, %+v", alive(pid), o)
	}
}

// TestEndLeftoverDetached: after a helper was killed the detached commands of its run are ended too,
// whether the agent is still there or not; those of another run are not.
func TestEndLeftoverDetached(t *testing.T) {
	for _, agent := range []bool{true, false} {
		t.Run(map[bool]string{true: "with the agent", false: "without the agent"}[agent], func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			start := func(run, file string) (int, string) {
				cmd := exec.Command(fakeClaude(t, detached("sleep 60", file, "")+"exec sleep 60"))
				cmd.Dir, cmd.Env = dir, append(os.Environ(), runMark+"="+run)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				go func() { _ = cmd.Wait() }()
				t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
				return cmd.Process.Pid, pidIn(t, filepath.Join(dir, file))
			}
			pid, ours := start(runA, "ours")
			_, foreign := start(runB, "foreign")
			if !agent {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				time.Sleep(100 * time.Millisecond)
			}
			EndLeftover(pid, runA, dir)
			time.Sleep(100 * time.Millisecond)
			if alive(ours) || !alive(foreign) {
				t.Errorf("ours alive %v, of another run alive %v", alive(ours), alive(foreign))
			}
		})
	}
}

// TestStrays: who belongs to whom, without real processes.
func TestStrays(t *testing.T) {
	all := map[int]process{}
	for _, p := range []process{
		{pid: 1, command: "init"},
		{pid: 10, parent: 1, group: 10, command: "/x/claude -p", marked: true},
		{pid: 11, parent: 10, group: 10, command: "node mcp.js", marked: true},
		{pid: 12, parent: 10, group: 12, command: "bash -c run"},
		{pid: 13, parent: 12, group: 13, command: "claude -p nested"}, // a command like any other
		{pid: 20, parent: 11, group: 20, command: "node /x/opencode serve --service"},
		{pid: 21, parent: 20, group: 21, command: "sleep 5", marked: true}, // for another session
		{pid: 30, parent: 1, group: 30, command: "vim claude"},
		{pid: 40, parent: 1, group: 41, command: "sleep 6"}, // the pid of a known one, taken by another
		{pid: 50, parent: 51, group: 50}, {pid: 51, parent: 50, group: 50},
	} {
		all[p.pid] = p
	}
	got := strays(all, 10, map[int]int{40: 40}, "")
	if len(got) != 2 || got[12] != 12 || got[13] != 13 {
		t.Errorf("got %v", got)
	}
}
