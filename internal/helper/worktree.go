package helper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Failures of preparing a copy, as codes the server knows.
type failure struct{ code, detail string }

func (f *failure) Error() string { return f.code + ": " + f.detail }

// git runs one git command in a folder and answers its output without the last newline.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitIn(ctx, dir, nil, args...)
}

func gitIn(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	return gitWith(ctx, dir, nil, stdin, args...)
}

func gitWith(ctx context.Context, dir string, env []string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Stdin = dir, bytes.NewReader(stdin)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	cmd.WaitDelay = 2 * time.Second
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errs.String()))
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// Copy is a separate copy of a project (a Git worktree) for one run.
type Copy struct {
	Folder string `json:"folder"` // the folder the person connected
	Root   string `json:"root"`   // the worktree
	Work   string `json:"work"`   // the same place in the worktree as Folder in the project
	Branch string `json:"branch"`
}

// repositories let one change of the copies of a repository happen at a time: two at once would meet at
// Git's lock files, and could choose the same name for a branch.
var repositories sync.Map // of chan struct{}, by the folder of Git

func repository(ctx context.Context, folder string) (chan struct{}, error) {
	dir, err := git(ctx, folder, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	turn, _ := repositories.LoadOrStore(dir, make(chan struct{}, 1))
	return turn.(chan struct{}), nil
}

// enter waits for the turn in the repository of a folder.
func enter(ctx context.Context, folder string) (leave func(), err error) {
	turn, err := repository(ctx, folder)
	if err != nil {
		return nil, err
	}
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errBusy: a copy of the same repository is being made.
var errBusy = errors.New("the repository is in use")

// PrepareCopy makes the copy of a run, or finds the one made before.
func (h Home) PrepareCopy(ctx context.Context, old Copy, folder, projectKey, taskKey, run string) (Copy, error) {
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return old, &failure{"folder_missing", "The folder " + folder + " is not there."}
	}
	prefix, err := git(ctx, folder, "rev-parse", "--show-prefix")
	if err != nil {
		return old, &failure{"not_a_repository", err.Error()}
	}
	leave, err := enter(ctx, folder)
	if err != nil {
		return old, &failure{"copy_failed", err.Error()}
	}
	defer leave()
	if old.Root != "" {
		if old.exists(ctx) {
			return old, nil
		}
		// The person removed the copy: put the branch back in the same place, where the agent's
		// conversation belongs.
		_, _ = git(ctx, folder, "worktree", "prune")
		if _, err := git(ctx, folder, "worktree", "add", old.Root, old.Branch); err != nil {
			return old, &failure{"copy_failed", err.Error()}
		}
		h.copyIgnored(ctx, folder, old.Root)
		return old, os.MkdirAll(old.Work, 0o755)
	}

	remote := h.fetch(ctx, folder)
	base, err := baseCommit(ctx, folder, remote)
	if err != nil {
		return old, &failure{"copy_failed", err.Error()}
	}
	c := Copy{Folder: folder, Root: h.path("worktrees", safeName(projectKey+"-"+taskKey)+"-"+run[:8])}
	c.Work = filepath.Join(c.Root, prefix)
	// A folder left by an attempt that was cut off before it was written down.
	if _, err := os.Stat(c.Root); err == nil {
		_, _ = git(ctx, folder, "worktree", "remove", c.Root)
		if _, err := os.Stat(c.Root); err == nil {
			c.Root += "-" + newID()[:4]
			c.Work = filepath.Join(c.Root, prefix)
		}
	}
	for n := 1; ; n++ {
		c.Branch = "taskonimo/" + safeName(taskKey)
		if n > 1 {
			c.Branch += fmt.Sprintf("-%d", n)
		}
		if branchTaken(ctx, folder, remote, c.Branch) && n < 1000 {
			continue
		}
		if _, err := git(ctx, folder, "worktree", "add", "--no-track", "-b", c.Branch, c.Root, base); err != nil {
			return old, &failure{"copy_failed", err.Error()}
		}
		break
	}
	h.copyIgnored(ctx, folder, c.Root)
	return c, os.MkdirAll(c.Work, 0o755)
}

// remoteOf is the remote of a project the helper uses, "" when it has none.
func remoteOf(ctx context.Context, folder string) (remote string) {
	out, _ := git(ctx, folder, "remote")
	names := strings.Fields(out)
	if len(names) == 0 {
		return ""
	}
	remote = names[0]
	for _, n := range names {
		if n == "origin" {
			remote = n
		}
	}
	return remote
}

// fetch gets the newest state of the project's remote; without a connection the known one is used.
func (h Home) fetch(ctx context.Context, folder string) (remote string) {
	if remote = remoteOf(ctx, folder); remote == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, _ = git(ctx, folder, "fetch", "--quiet", remote)
	return remote
}

// baseCommit is the remote's default branch, else a local main or master, else what is checked out.
func baseCommit(ctx context.Context, folder, remote string) (string, error) {
	var refs []string
	if remote != "" {
		refs = append(refs, "refs/remotes/"+remote+"/HEAD", "refs/remotes/"+remote+"/main", "refs/remotes/"+remote+"/master")
	}
	for _, ref := range append(refs, "refs/heads/main", "refs/heads/master", "HEAD") {
		if id, err := git(ctx, folder, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return id, nil
		}
	}
	return "", errors.New("the repository has no commit yet")
}

func branchTaken(ctx context.Context, folder, remote, branch string) bool {
	refs := []string{"refs/heads/" + branch}
	if remote != "" {
		refs = append(refs, "refs/remotes/"+remote+"/"+branch)
	}
	for _, ref := range refs {
		if _, err := git(ctx, folder, "show-ref", "--verify", "--quiet", ref); err == nil {
			return true
		}
	}
	return false
}

// copyIgnored copies what Git does not carry and the project needs: the ignored files that match its
// .worktreeinclude, as Claude Code does for its own worktrees, and the local settings of Claude Code.
func (h Home) copyIgnored(ctx context.Context, folder, root string) {
	top, err := git(ctx, folder, "rev-parse", "--show-toplevel")
	if err != nil {
		return
	}
	files := []string{filepath.Join(".claude", "settings.local.json")}
	if _, err := os.Stat(filepath.Join(top, ".worktreeinclude")); err == nil {
		list, err := git(ctx, top, "ls-files", "-z", "--others", "--ignored", "--exclude-from=.worktreeinclude")
		if err == nil && list != "" {
			ignored, err := gitIn(ctx, top, []byte(list), "check-ignore", "-z", "--stdin")
			if err == nil {
				files = append(files, strings.Split(strings.TrimSuffix(ignored, "\x00"), "\x00")...)
			}
		}
	}
	for _, f := range files {
		_ = copyFile(filepath.Join(top, f), filepath.Join(root, f))
	}
}

// copyFile copies a regular file and leaves one that is there alone.
func copyFile(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// RemoveCopy removes a copy that holds nothing uncommitted; its branch always stays. handed names the chain
// for which this copy was handed over, "" for none: what was handed over is in a commit. It says whether
// the copy is gone. It does not wait for its turn: errBusy means that it has to be tried later.
func RemoveCopy(ctx context.Context, c Copy, handed string) (gone bool, err error) {
	if turn, err := repository(ctx, c.Folder); err == nil { // else the project is gone, and git says so below
		select {
		case turn <- struct{}{}:
			defer func() { <-turn }()
		default:
			return false, errBusy
		}
	}
	return removeCopy(ctx, c, handed), nil
}

func removeCopy(ctx context.Context, c Copy, handed string) bool {
	if _, err := os.Stat(c.Root); errors.Is(err, fs.ErrNotExist) {
		_, _ = git(ctx, c.Folder, "worktree", "prune")
		return true
	}
	if handed != "" {
		now, err := c.snapshot(ctx)
		if err == nil && c.isHanded(ctx, handed, now) {
			if inner, err := c.inner(ctx, now); err != nil || len(inner) > 0 {
				return false // a commit does not hold them
			}
			_, err = git(ctx, c.Folder, "worktree", "remove", "--force", c.Root)
			return err == nil
		}
	}
	dirty, err := git(ctx, c.Root, "status", "--porcelain")
	if err != nil || dirty != "" {
		return false
	}
	// A commit made on no branch would be lost with the copy.
	if _, err := git(ctx, c.Root, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		if on, err := git(ctx, c.Root, "branch", "--contains", "HEAD", "--format=%(refname:short)"); err != nil || !strings.Contains("\n"+on+"\n", "\n"+c.Branch+"\n") {
			return false
		}
	}
	_, err = git(ctx, c.Folder, "worktree", "remove", c.Root)
	return err == nil
}

func (c Copy) exists(ctx context.Context) bool {
	_, err := git(ctx, c.Root, "rev-parse", "--git-dir")
	return err == nil
}

// CurrentBranch is the branch the copy is on now: the agent may have renamed it.
func (c Copy) CurrentBranch(ctx context.Context) string {
	if b, err := git(ctx, c.Root, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && b != "" {
		return b
	}
	return c.Branch
}

// safeName keeps letters, digits and dashes: it names a branch and a folder.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, s)
}
