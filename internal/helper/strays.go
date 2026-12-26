package helper

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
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
	marked             bool // its environment names the run
	command            string
}

// processes lists what runs on this computer. On macOS the system hides the environment of its own
// programs (/bin/sleep), so there a mark can be missing.
func processes(run string) (map[int]process, error) {
	args := []string{"-axww", "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "stat=", "-o", "command="}
	if runtime.GOOS == "darwin" {
		args = append([]string{"-E"}, args...) // with the environment, after the command
	}
	out, err := listing("ps", args...)
	if err != nil {
		return nil, fmt.Errorf("listing the processes: %w", err)
	}
	mark := runMark + "=" + run
	all := map[int]process{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 5 || strings.HasPrefix(f[3], "Z") {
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
		p.command = strings.Join(f[4:], " ")
		if runtime.GOOS == "darwin" {
			p.marked = slices.Contains(f[5:], mark)
		} else if env, err := os.ReadFile(filepath.Join("/proc", f[0], "environ")); err == nil {
			p.marked = slices.Contains(strings.Split(string(env), "\x00"), mark)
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

// isAgent: the process is the program of an agent, or an interpreter that runs it.
func (p process) isAgent() bool {
	words := strings.Fields(p.command)
	if len(words) == 0 {
		return false
	}
	files := words[:1]
	for _, w := range words[1:] {
		if !strings.HasPrefix(w, "-") { // an option of the interpreter
			if filepath.IsAbs(w) {
				files = append(files, w)
			}
			break
		}
	}
	if exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(p.pid), "exe")); err == nil {
		files = append(files, exe)
	}
	for _, file := range files {
		// OpenCode's own file is opencode.exe or .opencode, Claude Code's is claude/versions/2.1.0.
		name := strings.TrimPrefix(strings.TrimSuffix(filepath.Base(file), ".exe"), ".")
		for _, a := range slices.Concat(Agents, notYet) {
			for _, program := range a.programs {
				if name == program || strings.Contains(file, "/"+program+"/versions/") {
					return true
				}
			}
		}
	}
	return false
}

// worksIn: the current folder of the process is in root.
func (p process) worksIn(root string) bool {
	id := strconv.Itoa(p.pid)
	dir, _ := os.Readlink(filepath.Join("/proc", id, "cwd"))
	if runtime.GOOS == "darwin" {
		out, _ := listing("/usr/sbin/lsof", "-a", "-p", id, "-d", "cwd", "-Fn")
		for line := range strings.Lines(out) {
			if name, ok := strings.CutPrefix(line, "n"); ok {
				dir = strings.TrimSpace(name)
			}
		}
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return root != "" && (dir == root || strings.HasPrefix(dir, root+"/"))
}

// strays finds the commands of a run outside the group of its agent, as their pids and groups:
//   - what descends from the agent, or from a stray known before;
//   - what lost its parent, but carries the mark of the run and works in the copy of the task.
//
// Spared, with everything below them, are processes that others may use by now. Such a service inherits
// the mark and the folder too: a tmux server started by the agent may hold the person's own sessions. It
// is known by having lost its parent and leading a session, or by being an agent's program that was
// detached, like "opencode serve --service". When in doubt a process is spared.
func strays(all map[int]process, agent int, known map[int]int, root string) map[int]int {
	const (
		foreign = iota + 1
		ours    // the agent and its group
		stray
		spared
	)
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
		} else {
			switch above := kind(p.parent); {
			case above == spared:
				k = spared
			case above == ours:
				k = stray
				if p.isAgent() {
					k = spared
				}
			case above == stray:
				k = stray
				if p.leader && p.isAgent() { // without a session of its own it is a command like any other
					k = spared
				}
			case p.marked:
				k = spared
				if !p.leader && !p.isAgent() && p.worksIn(root) {
					k = stray
				}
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

// endStrays asks the strays of a run to end, and ends them when they do not. known are those found
// while the agent was alive.
func endStrays(run, root string, known map[int]int, grace time.Duration) error {
	asked := map[int]int{}
	for began := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		all, err := processes(run)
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
