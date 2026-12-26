package helper

import (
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
	command            string
	marked             bool // its environment names the run
}

// processes lists what runs on this computer. On macOS the system hides the environment of its own
// programs (/bin/sleep), so there a mark can be missing.
func processes(run string) map[int]process {
	args := []string{"-axww", "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "stat=", "-o", "command="}
	if runtime.GOOS == "darwin" {
		args = append([]string{"-E"}, args...) // with the environment, after the command
	}
	out, _ := exec.Command("ps", args...).Output()
	mark := runMark + "=" + run
	all := map[int]process{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 5 || strings.HasPrefix(f[3], "Z") {
			continue
		}
		var p process
		p.pid, _ = strconv.Atoi(f[0])
		p.parent, _ = strconv.Atoi(f[1])
		p.group, _ = strconv.Atoi(f[2])
		p.command = strings.Join(f[4:], " ")
		if runtime.GOOS == "darwin" {
			p.marked = slices.Contains(f[5:], mark)
		} else if env, err := os.ReadFile(filepath.Join("/proc", f[0], "environ")); err == nil {
			p.marked = slices.Contains(strings.Split(string(env), "\x00"), mark)
		}
		all[p.pid] = p
	}
	return all
}

// isAgent: the process is one of the agents itself. Outside the group of ours it is a service that other
// sessions of the person may use, like "opencode serve --service".
func (p process) isAgent() bool {
	words := strings.Fields(p.command)
	for i, w := range words[:min(2, len(words))] {
		if i == 1 && !filepath.IsAbs(w) { // the second word is the program only behind an interpreter
			continue
		}
		for _, a := range slices.Concat(Agents, notYet) {
			if slices.Contains(a.programs, filepath.Base(w)) {
				return true
			}
		}
	}
	return false
}

// worksIn: the current folder of the process is in root.
func (p process) worksIn(root string) bool {
	id := strconv.Itoa(p.pid)
	dir, err := os.Readlink(filepath.Join("/proc", id, "cwd"))
	if err != nil {
		out, _ := exec.Command("lsof", "-a", "-p", id, "-d", "cwd", "-Fn").Output()
		for line := range strings.Lines(string(out)) {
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

// strays finds the commands of a run outside the group of its agent: what descends from the agent or
// from a stray known before (its pid and group), and what lost its parent, but carries the mark of the
// run and works in the copy of the task. The mark alone is not enough: a service that somebody needs
// later, like gpg-agent, inherits it too.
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
		} else if above := kind(p.parent); above == stray || above == spared {
			k = above
		} else if above == ours || p.marked {
			k = spared
			if !p.isAgent() && (above == ours || p.worksIn(root)) {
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

// endStrays asks the strays of a run to end, and ends them when they do not. known are those found
// while the agent was alive.
func endStrays(run, root string, known map[int]int, grace time.Duration) {
	asked := map[int]int{}
	for began := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		left := strays(processes(run), 0, known, root)
		if len(left) == 0 {
			return
		}
		late := time.Since(began) >= grace
		for pid, group := range left {
			if late {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			} else if asked[pid] != group {
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		if late {
			return
		}
		maps.Copy(asked, left)
		known = asked // a child of one that ended by now is still a stray
	}
}
