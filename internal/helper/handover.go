package helper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// The stages of a chain may work on different computers. At the end of a turn the files of the copy, also
// what is not committed, become a commit on no branch, whose parent is the head of the branch. It is pushed
// to a ref of the project's own remote that no list of branches shows. The next computer fetches it, puts the
// branch at the parent and leaves the rest uncommitted, as it was.

// refs of this program. handed is here and in the remote; here it is what was handed over or taken last.
func handedRef(chain string) string { return "refs/taskonimo/chains/" + chain }

func takenRef(chain string) string { return "refs/taskonimo/in/" + chain }

var (
	commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

	attempts    = 3
	attemptTime = 10 * time.Minute // a large project over a slow line
	attemptWait = 2 * time.Second
)

// repeat tries what needs the remote a few times.
func repeat(ctx context.Context, do func(context.Context) error) (err error) {
	for n := range attempts {
		if n > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(attemptWait << (n - 1)):
			}
		}
		one, cancel := context.WithTimeout(ctx, attemptTime)
		err = do(one)
		cancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
	}
	return err
}

// stage puts all files into an index, without what Git ignores and without the local settings of Claude Code,
// which copyIgnored brought and which are nobody else's.
func (c Copy) stage(ctx context.Context, env []string) error {
	if _, err := gitWith(ctx, c.Root, env, nil, "add", "-A"); err != nil {
		return err
	}
	_, err := gitWith(ctx, c.Root, env, nil, "reset", "--quiet", "--", ".claude/settings.local.json")
	return err
}

// snapshot makes a commit of the files as they are, see stage, without a change to the copy, its index or a
// branch.
func (c Copy) snapshot(ctx context.Context) (string, error) {
	index, err := git(ctx, c.Root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	own, err := os.CreateTemp(filepath.Dir(index), "taskonimo-index-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(own.Name()) }()
	// With the index of the copy only what changed is read again. Its time goes along: Git looks twice at a file
	// that is not older than the index, for it may have changed in the same second and kept its size.
	var written time.Time
	if from, openErr := os.Open(index); openErr == nil {
		if info, statErr := from.Stat(); statErr == nil {
			written = info.ModTime()
		}
		_, err = io.Copy(own, from)
		_ = from.Close()
	}
	if err = errors.Join(err, own.Close()); err != nil {
		return "", err
	}
	if !written.IsZero() {
		if err := os.Chtimes(own.Name(), written, written); err != nil {
			return "", err
		}
	}
	if info, statErr := os.Stat(own.Name()); statErr == nil && info.Size() == 0 {
		_ = os.Remove(own.Name()) // an empty file is no index
	}
	env := []string{"GIT_INDEX_FILE=" + own.Name(),
		"GIT_AUTHOR_NAME=Taskonimo", "GIT_AUTHOR_EMAIL=agent@taskonimo.invalid", "GIT_COMMITTER_NAME=Taskonimo", "GIT_COMMITTER_EMAIL=agent@taskonimo.invalid"}
	if err := c.stage(ctx, env); err != nil {
		return "", err
	}
	tree, err := gitWith(ctx, c.Root, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	return gitWith(ctx, c.Root, env, nil, "commit-tree", tree, "-p", "HEAD", "-m", "The files of a Taskonimo task between two stages of its chain")
}

// inner are the repositories inside a copy that hold files of their own: submodules somebody filled, and others an
// agent made or cloned. A commit of the copy has nothing of them but the id of a commit.
func (c Copy) inner(ctx context.Context, snapshot string) (paths []string, err error) {
	list, err := git(ctx, c.Root, "ls-tree", "-r", "-z", snapshot)
	if err != nil {
		return nil, err
	}
	for _, entry := range strings.Split(list, "\x00") {
		about, path, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(about, "160000 ") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(c.Root, path, ".git")); err == nil {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// arrives checks that the next computer can get what the copy holds: the commits of its branch, and the
// repositories inside it, which come from remotes of their own.
func (c Copy) arrives(ctx context.Context, remote, snapshot string) error {
	if _, err := git(ctx, c.Root, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return errors.New("the copy of the project is on no branch, so commits of the task could be missing; let the agent finish what it began in Git and go back to its branch")
	}
	paths, err := c.inner(ctx, snapshot)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if err := c.published(ctx, remote, snapshot, path); err != nil {
			return err
		}
	}
	return nil
}

// published checks that a repository inside the copy is a submodule that holds nothing its own remote does not have.
func (c Copy) published(ctx context.Context, remote, snapshot, path string) error {
	if _, err := git(ctx, c.Root, "config", "--blob", snapshot+":.gitmodules", "--fixed-value", "--get-regexp", `^submodule\..*\.path$`, path); err != nil {
		return errors.New(path + " is a Git repository of its own, which the next computer would not get; make it a submodule, remove it or let Git ignore it")
	}
	at := filepath.Join(c.Root, path)
	if dirty, err := git(ctx, at, "status", "--porcelain"); err != nil || dirty != "" {
		return errors.New("the submodule " + path + " has changes that are not committed")
	}
	commit, err := git(ctx, at, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if on, err := git(ctx, at, "for-each-ref", "--contains", commit, "refs/remotes", "refs/tags"); err == nil && on != "" {
		return nil
	}
	// A shallow submodule may know no branch that has it; then the published project names it.
	if in, err := git(ctx, c.Root, "log", "-1", "--format=%H", "--find-object="+commit, "--remotes="+remote); err != nil || in == "" {
		return errors.New("the submodule " + path + " has commits that are not pushed")
	}
	return nil
}

// HandOver pushes the code of a copy for the next stage and answers its commit. Only what arrived in the remote
// counts as handed over here.
func (c Copy) HandOver(ctx context.Context, chain string) (string, error) {
	remote := remoteOf(ctx, c.Folder)
	if remote == "" {
		return "", errors.New("the project has no Git remote")
	}
	commit, err := c.snapshot(ctx)
	if err != nil {
		return "", err
	}
	if err := c.arrives(ctx, remote, commit); err != nil {
		return "", err
	}
	if err := repeat(ctx, func(ctx context.Context) error {
		if err := c.pushLarge(ctx, remote, chain, commit); err != nil {
			return err
		}
		// Without the hooks of the project: nothing is published, and what is half done would not pass them.
		_, err := git(ctx, c.Root, "push", "--quiet", "--force", "--no-verify", "--recurse-submodules=no", remote, commit+":"+handedRef(chain))
		return err
	}); err != nil {
		return "", err
	}
	_, err = git(ctx, c.Root, "update-ref", handedRef(chain), commit)
	return commit, err
}

var address = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"]+|[^\s'"@/]+@[^\s'":]+(:[^\s'"]+)?`)

// withoutAddress leaves the addresses of the project's remotes, the folder of the project and the home folder out of
// what Git said: it goes to Taskonimo, which has no need of them.
func withoutAddress(ctx context.Context, folder, said string) string {
	names, _ := git(ctx, folder, "remote")
	for _, name := range strings.Fields(names) {
		for _, which := range [][]string{{"remote", "get-url", name}, {"remote", "get-url", "--push", name}} {
			url, err := git(ctx, folder, which...)
			if err != nil || url == "" {
				continue
			}
			said = strings.ReplaceAll(said, url, "<remote>")
			// Git and the host name them also apart: https://user@host:port/path, user@host:path.
			var host, path string
			if _, rest, ok := strings.Cut(url, "://"); ok {
				host, path, _ = strings.Cut(rest, "/")
			} else if host, path, ok = strings.Cut(url, ":"); !ok {
				continue // a folder
			}
			host = host[strings.LastIndex(host, "@")+1:]
			host, _, _ = strings.Cut(host, ":")
			path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
			for _, part := range []string{path + ".git", path, host} {
				if len(strings.TrimSuffix(part, ".git")) > 2 {
					said = strings.ReplaceAll(said, part, "<remote>")
				}
			}
		}
	}
	said = address.ReplaceAllString(said, "<remote>")
	if top, err := git(ctx, folder, "rev-parse", "--show-toplevel"); err == nil && len(top) > 1 {
		said = strings.ReplaceAll(said, top, "<project>")
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		said = strings.ReplaceAll(said, home, "~")
	}
	return said
}

// pushLarge sends the files of Git LFS, which is otherwise done by a hook.
func (c Copy) pushLarge(ctx context.Context, remote, chain, commit string) error {
	if _, err := git(ctx, c.Root, "grep", "--quiet", "filter=lfs", commit, "--", ":(glob)**/.gitattributes"); err != nil {
		return nil // there are none
	}
	url, err := git(ctx, c.Root, "remote", "get-url", "--push", remote)
	if err != nil {
		return err
	}
	line := handedRef(chain) + " " + commit + " " + handedRef(chain) + " " + strings.Repeat("0", len(commit)) + "\n"
	_, err = gitIn(ctx, c.Root, []byte(line), "lfs", "pre-push", remote, url)
	return err
}

// takeCode brings the newest code of a chain from another computer into the copy here, or into a new one.
// kept names the commit that holds what stood here and was in no hand-over, "" when nothing was lost.
func (h Home) takeCode(ctx context.Context, old Copy, folder, projectKey, taskKey, run, chain string, from proto.From) (c Copy, kept string, err error) {
	if !validID(chain) || !commitID.MatchString(from.Commit) {
		return old, "", &failure{"code_not_received", "The server named no commit."}
	}
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return old, "", &failure{"folder_missing", "The folder " + folder + " is not there."}
	}
	prefix, err := git(ctx, folder, "rev-parse", "--show-prefix")
	if err != nil {
		return old, "", &failure{"not_a_repository", err.Error()}
	}
	// Before its turn: other tasks of this repository need not wait for the network.
	remote := h.fetch(ctx, folder)
	if remote == "" {
		return old, "", &failure{"code_not_received", "The project has no Git remote on this computer."}
	}
	if err := repeat(ctx, func(ctx context.Context) error {
		if _, err := git(ctx, folder, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", remote, "+"+handedRef(chain)+":"+takenRef(chain)); err != nil {
			return err
		}
		if got, err := git(ctx, folder, "rev-parse", "--verify", takenRef(chain)); err != nil || got != from.Commit {
			return fmt.Errorf("%s of %s holds %s and not %s", handedRef(chain), remote, got, from.Commit)
		}
		return nil
	}); err != nil {
		return old, "", &failure{"code_not_received", withoutAddress(ctx, folder, err.Error())}
	}
	leave, err := enter(ctx, folder)
	if err != nil {
		return old, "", &failure{"copy_failed", err.Error()}
	}
	defer leave()
	failed := func(err error) (Copy, string, error) { return old, kept, &failure{"copy_failed", err.Error()} }

	there := old.Root != "" && old.exists(ctx)
	c = old
	if from.Branch != "" {
		c.Branch = from.Branch
	}
	if c.Branch == "" {
		c.Branch = "taskonimo/" + safeName(taskKey)
	}
	if c.Root == "" {
		c.Folder, c.Root = folder, h.path("worktrees", safeName(projectKey+"-"+taskKey)+"-"+run[:8])
		c.Work = filepath.Join(c.Root, prefix)
	}
	if err := c.mayHoldBranch(ctx, there, old.Branch, from.Commit); err != nil {
		return old, "", err
	}
	if there {
		if kept, err = c.keep(ctx, chain); err != nil {
			return failed(err)
		}
		// What an agent left unfinished belongs to files that are replaced now.
		for _, what := range []string{"rebase", "merge", "cherry-pick", "revert"} {
			_, _ = git(ctx, c.Root, what, "--quit")
		}
		// Known to the index, a file that the other computer does not have goes.
		if err := c.stage(ctx, nil); err != nil {
			return failed(err)
		}
		before, err := git(ctx, c.Root, "write-tree")
		if err != nil {
			return failed(err)
		}
		had, err := c.inner(ctx, before)
		if err != nil {
			return failed(err)
		}
		if _, err := git(ctx, c.Root, "read-tree", "--reset", "-u", from.Commit); err != nil {
			return failed(err)
		}
		// Left at its old commit, a submodule would go back with the next hand-over.
		inner, err := c.inner(ctx, from.Commit)
		if err != nil {
			return failed(err)
		}
		// Git leaves the folder of a submodule that is no more, as a repository nobody knows.
		for _, path := range had {
			if !slices.Contains(inner, path) && c.published(ctx, remote, before, path) == nil {
				if err := os.RemoveAll(filepath.Join(c.Root, path)); err != nil {
					return failed(err)
				}
			}
		}
		if len(inner) > 0 {
			one, cancel := context.WithTimeout(ctx, attemptTime)
			defer cancel()
			if _, err := git(one, c.Root, append([]string{"submodule", "--quiet", "update", "--"}, inner...)...); err != nil {
				return old, kept, &failure{"code_not_received", withoutAddress(ctx, folder, err.Error())}
			}
		}
	} else {
		_, _ = git(ctx, folder, "worktree", "prune")
		if _, err := os.Stat(c.Root); err == nil && old.Root == "" { // left by an attempt that was cut off
			_, _ = git(ctx, folder, "worktree", "remove", "--force", c.Root)
		}
		if _, err := git(ctx, folder, "worktree", "add", "--quiet", "--detach", c.Root, from.Commit); err != nil {
			return failed(err)
		}
	}
	for _, step := range [][]string{
		{"update-ref", "refs/heads/" + c.Branch, from.Commit + "^1"},
		{"symbolic-ref", "HEAD", "refs/heads/" + c.Branch},
		{"reset", "--quiet", "--mixed"},
		{"update-ref", handedRef(chain), from.Commit},
		{"update-ref", "-d", takenRef(chain)},
	} {
		if _, err := git(ctx, c.Root, step...); err != nil {
			return failed(err)
		}
	}
	if !there {
		h.copyIgnored(ctx, folder, c.Root)
	}
	if err := os.MkdirAll(c.Work, 0o755); err != nil {
		return failed(err)
	}
	return c, kept, nil
}

// mayHoldBranch tells whether the branch of the code can be the one of the copy: another of the same name may
// hold work of the person that is nowhere else. known is the branch this copy had last.
func (c Copy) mayHoldBranch(ctx context.Context, there bool, known, commit string) error {
	taken := func(why string) error { return &failure{"branch_taken", why} }
	ref := "refs/heads/" + c.Branch
	if _, err := git(ctx, c.Folder, "check-ref-format", ref); err != nil || strings.HasPrefix(c.Branch, "-") {
		return taken("The branch has the name " + c.Branch + ", which Git does not allow.")
	}
	list, err := git(ctx, c.Folder, "worktree", "list", "--porcelain")
	if err != nil {
		return &failure{"copy_failed", err.Error()}
	}
	place, own := "", false
	for _, line := range strings.Split(list, "\n") {
		if at, ok := strings.CutPrefix(line, "worktree "); ok {
			place = at
		}
		if line != "branch "+ref {
			continue
		}
		if own = there && realFolder(place) == realFolder(c.Root); own {
			continue
		}
		if _, err := os.Stat(place); err == nil {
			return taken("The branch " + c.Branch + " is checked out in " + place + " on this computer.")
		}
	}
	at, err := git(ctx, c.Folder, "rev-parse", "--verify", "--quiet", ref)
	if err != nil || own {
		return nil // there is no such branch, or it is the one of this copy, whose commits keep holds
	}
	if c.Branch != known && !strings.HasPrefix(c.Branch, "taskonimo/") {
		return taken("The branch " + c.Branch + " is on this computer already, and this task did not make it.")
	}
	if _, err := git(ctx, c.Folder, "merge-base", "--is-ancestor", at, commit+"^1"); err != nil {
		return taken("The branch " + c.Branch + " on this computer has commits that the branch of this task does not have.")
	}
	return nil
}

// keep makes a commit of what is in the copy when that is not what was handed over or taken last.
func (c Copy) keep(ctx context.Context, chain string) (string, error) {
	now, err := c.snapshot(ctx)
	if err != nil {
		return "", err
	}
	if c.isHanded(ctx, chain, now) {
		return "", nil
	}
	ref := "refs/taskonimo/kept/" + chain[:8] + "-" + time.Now().Format("20060102-150405") + "-" + newID()[:4]
	_, err = git(ctx, c.Root, "update-ref", ref, now)
	return ref, err
}

// wasHanded tells whether code of the chain left this computer or came to it.
func wasHanded(ctx context.Context, folder, chain string) bool {
	_, err := git(ctx, folder, "rev-parse", "--verify", "--quiet", handedRef(chain))
	return folder != "" && err == nil
}

// isHanded tells whether a snapshot is what was handed over or taken last. The ref to it stays in this repository.
func (c Copy) isHanded(ctx context.Context, chain, snapshot string) bool {
	state := func(commit string) string {
		s, _ := git(ctx, c.Root, "show", "--no-patch", "--format=%T %P", commit)
		return s
	}
	last, err := git(ctx, c.Root, "rev-parse", "--verify", "--quiet", handedRef(chain))
	return err == nil && state(last) != "" && state(last) == state(snapshot)
}

// forgetCode removes the code of a chain that is over from the remote. Every computer that handed some over
// tries it: the one that worked last may not reach the remote.
func forgetCode(ctx context.Context, folder, chain string) {
	if remote := remoteOf(ctx, folder); remote != "" {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_ = repeat(ctx, func(ctx context.Context) error {
			left, err := git(ctx, folder, "ls-remote", remote, handedRef(chain))
			if err != nil || left == "" {
				return err
			}
			_, err = git(ctx, folder, "push", "--quiet", "--no-verify", remote, ":"+handedRef(chain))
			return err
		})
	}
}

// carries are the links whose project has a remote, so its code can go to another computer.
func carries(ctx context.Context, links []proto.Link) []string {
	can := []string{}
	for _, l := range links {
		if remoteOf(ctx, l.Folder) != "" {
			can = append(can, l.ID)
		}
	}
	return can
}
