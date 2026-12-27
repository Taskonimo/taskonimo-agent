package helper

import (
	"context"
	"fmt"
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
)

// Agents give their commands process groups of their own, so ending the group of the agent does not
// reach them. Most agents end them themselves, but not a command that was started with nohup, and none
// when the agent had to be killed. Such commands are the strays here.

// process is one line of the process list.
type process struct {
	pid, parent, group int
	leader             bool // of a session: detached with setsid, as daemons are and commands behind nohup are not
	terminal           bool // it has one
	marked             bool // its environment names one of the runs
	command            string
}

// processes lists what runs on this computer. On macOS the system hides the environment of its own
// programs (/bin/sleep), so there a mark can be missing. runs are those of one copy: the stages of a chain.
func processes(runs []string) (map[int]process, error) {
	args := []string{"-axww", "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "stat=", "-o", "tty=", "-o", "command="}
	if runtime.GOOS == "darwin" {
		args = append([]string{"-E"}, args...) // with the environment, after the command
	}
	out, err := listing("ps", args...)
	if err != nil {
		return nil, fmt.Errorf("listing the processes: %w", err)
	}
	marked := func(env []string) bool {
		return slices.ContainsFunc(runs, func(run string) bool { return slices.Contains(env, runMark+"="+run) })
	}
	all := map[int]process{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 6 || strings.HasPrefix(f[3], "Z") {
			continue
		}
		var p process
		p.pid, _ = strconv.Atoi(f[0])
		p.parent, _ = strconv.Atoi(f[1])
		p.group, _ = strconv.Atoi(f[2])
		if p.pid <= 1 {
			continue
		}
		p.leader = strings.Contains(f[3], "s")
		p.terminal = !strings.HasPrefix(f[4], "?") && f[4] != "-"
		p.command = strings.Join(f[5:], " ")
		if runtime.GOOS == "darwin" {
			p.marked = marked(f[6:])
		} else if env, err := os.ReadFile(filepath.Join("/proc", f[0], "environ")); err == nil {
			p.marked = marked(strings.Split(string(env), "\x00"))
		}
		all[p.pid] = p
	}
	return all, nil
}

// listing runs a small program of the system, which must not hold up the helper.
func listing(program string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return string(out), err
}

// isService: an agent's program that serves other sessions too, like "opencode serve --service".
func (p process) isService() bool {
	words := strings.Fields(p.command)
	// The program is the first word, or the script behind an interpreter and its options.
	for i, w := range words {
		if i > 0 && strings.HasPrefix(w, "-") {
			continue
		}
		if ofAgent(w) {
			return i+1 < len(words) && serving.MatchString(words[i+1])
		}
		if i > 0 {
			break
		}
	}
	return false
}

var serving = regexp.MustCompile(`^(-*service|serve|([a-z]+-)?server|daemon)$`)

// ofAgent: the file is the program of an agent. OpenCode's own is opencode.exe or .opencode, Claude
// Code's is claude/versions/2.1.0.
func ofAgent(file string) bool {
	name := strings.TrimPrefix(strings.TrimSuffix(filepath.Base(file), ".exe"), ".")
	for _, a := range slices.Concat(Agents, notYet) {
		for _, program := range a.programs {
			if name == program || strings.Contains(file, "/"+program+"/versions/") {
				return true
			}
		}
	}
	return false
}

// worksIn: the current folder of the process is in root.
func (p process) worksIn(root string) bool {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	dir := folderOf(p.pid)
	return root != "" && (dir == root || strings.HasPrefix(dir, root+"/"))
}

var folderOf = currentFolder // changed in a test

func currentFolder(pid int) string {
	id := strconv.Itoa(pid)
	if runtime.GOOS != "darwin" {
		dir, _ := os.Readlink(filepath.Join("/proc", id, "cwd"))
		return dir
	}
	out, _ := listing("/usr/sbin/lsof", "-a", "-p", id, "-d", "cwd", "-Fn")
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(line, "n"); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

// strays finds the commands of a run outside the group of its agent, as their pids and groups:
//   - what descends from the agent, or from a stray known before;
//   - what lost its parent, but carries the mark of the run and works in the copy of the task.
//
// Spared, with everything below them, are processes that others may use by now: they inherit the mark
// and the folder too. A tmux server started by the agent may hold the person's own sessions. So what lost
// its parent is spared when it leads a session, as most daemons do, or when a terminal was opened below
// it, as in a multiplexer that leads none; and a service of an agent always is. When in doubt a process
// is spared.
func strays(all map[int]process, agent int, known map[int]int, root string) map[int]int {
	const (
		foreign = iota + 1
		ours    // the agent and its group
		stray
		spared
	)
	// Who takes over a process that lost its parent: init, or an ancestor of ours like "systemd --user".
	adopts := map[int]bool{0: true, 1: true}
	for pid := os.Getppid(); !adopts[pid]; pid = all[pid].parent {
		adopts[pid] = true
	}
	hosts := map[int]bool{} // what has a terminal of its own below it
	for _, p := range all {
		if p.leader && p.terminal {
			for pid := p.parent; !adopts[pid] && !hosts[pid]; pid = all[pid].parent {
				hosts[pid] = true
			}
		}
	}
	kinds := map[int]int{}
	var kind func(pid int) int
	kind = func(pid int) int {
		if k := kinds[pid]; k != 0 {
			return k
		}
		kinds[pid] = foreign // also ends a circle
		p, ok := all[pid]
		if !ok {
			return foreign
		}
		k := foreign
		if group, ok := known[pid]; ok && group == p.group {
			k = stray
		} else if agent > 1 && (pid == agent || p.group == agent) {
			k = ours
		} else if above := kind(p.parent); above == spared {
			k = spared
		} else if above == ours || above == stray {
			k = stray
			if p.isService() {
				k = spared
			}
		} else if p.marked && adopts[p.parent] {
			k = spared
			if !p.leader && !hosts[pid] && !p.isService() && p.worksIn(root) {
				k = stray
			}
		}
		kinds[pid] = k
		return k
	}
	found := map[int]int{}
	for pid, p := range all {
		if kind(pid) == stray {
			found[pid] = p.group
		}
	}
	return found
}

// endStrays asks the strays of the runs of a copy to end, and ends them when they do not. known are those found
// while the agent was alive.
func endStrays(runs []string, root string, known map[int]int, grace time.Duration) error {
	asked := map[int]int{}
	for began := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		all, err := processes(runs)
		if err != nil {
			return err
		}
		left := strays(all, 0, known, root)
		waited := time.Since(began)
		if len(left) == 0 {
			return nil
		} else if waited > grace+time.Second {
			return fmt.Errorf("%d commands of the agent could not be ended", len(left))
		}
		for pid, group := range left {
			if waited >= grace {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			} else if asked[pid] != group {
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		maps.Copy(asked, left)
		known = asked // those seen once stay strays when their parent has ended
	}
}
