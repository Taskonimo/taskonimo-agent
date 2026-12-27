package helper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	runA = "5f0c1a52-6f8e-4d0a-9a55-0d8a3a1b9c01"
	runB = "6f0c1a52-6f8e-4d0a-9a55-0d8a3a1b9c02"
	runC = "7f0c1a52-6f8e-4d0a-9a55-0d8a3a1b9c03"
)

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newHome(t *testing.T) Home {
	t.Helper()
	t.Setenv("TASKONIMO_HOME", filepath.Join(t.TempDir(), "home dir"))
	h, err := FindHome()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// newRepo is a project with one commit on main.
func newRepo(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_AUTHOR_NAME": "A", "GIT_AUTHOR_EMAIL": "a@example.com", "GIT_COMMITTER_NAME": "A", "GIT_COMMITTER_EMAIL": "a@example.com"} {
		t.Setenv(k, v)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "my web")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, `git init -q -b main; mkdir -p packages/app; echo one > a.txt; echo x > packages/app/b.txt; printf '.env\nnode_modules/\n' > .gitignore; git add .; git commit -qm one`)
	return dir
}

// personal is everything about the person's own copy that must not change.
func personal(t *testing.T, dir string) string {
	return sh(t, dir, `git status --porcelain; git stash list; git symbolic-ref HEAD; git rev-parse HEAD main; cat a.txt; git config --list --local | sort`)
}

func TestPrepareCopy(t *testing.T) {
	h, dir, ctx := newHome(t), newRepo(t), context.Background()
	sh(t, dir, `git checkout -qb feature; echo mine >> a.txt; echo new > untracked; echo SECRET=1 > .env; mkdir -p .claude node_modules/x; echo '{}' > .claude/settings.local.json; echo big > node_modules/x/y; echo '.claude/' >> .git/info/exclude; printf '.env\n*.txt\n' > .worktreeinclude`)
	before := personal(t, dir)

	c, err := h.PrepareCopy(ctx, Copy{}, dir, "WEB", "WEB-42", runA)
	if err != nil {
		t.Fatal(err)
	}
	if c.Branch != "taskonimo/web-42" || c.Work != c.Root || !strings.HasPrefix(c.Root, string(h)) {
		t.Errorf("copy: %+v", c)
	}
	if got := sh(t, c.Root, `cat a.txt; cat .env; cat .claude/settings.local.json; ls -A; git rev-parse HEAD`); got != "one\nSECRET=1\n{}\n.claude\n.env\n.git\n.gitignore\na.txt\npackages\n"+sh(t, dir, "git rev-parse main") {
		t.Errorf("in the copy: %s", got)
	}
	if after := personal(t, dir); after != before {
		t.Errorf("the person's copy changed:\n%s\nwas\n%s", after, before)
	}

	// The same run again: the same copy, with what the agent did.
	sh(t, c.Root, `echo two >> a.txt; git commit -qam two`)
	if again, err := h.PrepareCopy(ctx, c, dir, "WEB", "WEB-42", runA); err != nil || again != c {
		t.Errorf("again: %+v, %v", again, err)
	}
	// Another run of the same task: the name is taken.
	other, err := h.PrepareCopy(ctx, Copy{}, dir, "WEB", "WEB-42", runB)
	if err != nil || other.Branch != "taskonimo/web-42-2" || other.Root == c.Root {
		t.Errorf("another run: %+v, %v", other, err)
	}
	// The person deleted the copy: its branch comes back to the same place.
	if err := os.RemoveAll(c.Root); err != nil {
		t.Fatal(err)
	}
	if again, err := h.PrepareCopy(ctx, c, dir, "WEB", "WEB-42", runA); err != nil || again != c || sh(t, c.Root, "cat a.txt") != "one\ntwo" {
		t.Errorf("after a deletion: %+v, %v", again, err)
	}
}

func TestPrepareCopyFromARemote(t *testing.T) {
	h, dir, ctx := newHome(t), newRepo(t), context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	sh(t, dir, `git clone -q --bare . "`+remote+`"; git remote add origin "`+remote+`"; git fetch -q; git push -q origin main:taskonimo/web-7`)
	// Somebody else pushed; the person's main is behind.
	sh(t, t.TempDir(), `git clone -q "`+remote+`" c; cd c; echo newer > a.txt; git commit -qam newer; git push -q origin main`)
	sub := filepath.Join(dir, "packages", "app")
	c, err := h.PrepareCopy(ctx, Copy{}, sub, "WEB", "WEB-7", runA)
	if err != nil {
		t.Fatal(err)
	}
	if got := sh(t, c.Root, "cat a.txt"); got != "newer" {
		t.Errorf("the copy starts from %q, want the remote's newest", got)
	}
	if c.Branch != "taskonimo/web-7-2" {
		t.Errorf("branch %s, but web-7 is taken on the remote", c.Branch)
	}
	if c.Work != filepath.Join(c.Root, "packages", "app") || sh(t, c.Work, "cat b.txt") != "x" {
		t.Errorf("work in %s", c.Work)
	}
	if out, err := git(ctx, c.Root, "rev-parse", "--abbrev-ref", "@{u}"); err == nil {
		t.Errorf("the branch follows %s: a plain push would go there", out)
	}
	// Without a connection the known state is used.
	sh(t, dir, `git remote set-url origin /nowhere`)
	if _, err := h.PrepareCopy(ctx, Copy{}, dir, "WEB", "WEB-8", runB); err != nil {
		t.Errorf("without a connection: %v", err)
	}
}

func TestPrepareCopyRefusals(t *testing.T) {
	h, dir, ctx := newHome(t), newRepo(t), context.Background()
	empty := t.TempDir()
	sh(t, empty, "git init -q")
	for folder, code := range map[string]string{filepath.Join(dir, "nowhere"): "folder_missing", t.TempDir(): "not_a_repository", empty: "copy_failed"} {
		_, err := h.PrepareCopy(ctx, Copy{}, folder, "WEB", "WEB-1", runA)
		var f *failure
		if !errors.As(err, &f) || f.code != code || f.detail == "" {
			t.Errorf("%s: %v, want %s", folder, err, code)
		}
	}
}

// TestRemoveCopy: only a copy without unsaved work goes, and its branch stays.
func TestRemoveCopy(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		do   string
		gone bool
	}{
		"committed":             {"echo two > a.txt; git commit -qam two; echo x > .env", true},
		"a changed file":        {"echo two > a.txt", false},
		"a new file":            {"echo two > new", false},
		"a commit nowhere":      {"git checkout -q --detach; echo two > a.txt; git commit -qam two", false},
		"detached, but nothing": {"git checkout -q --detach", true},
	} {
		t.Run(name, func(t *testing.T) {
			h, dir := newHome(t), newRepo(t)
			c, err := h.PrepareCopy(ctx, Copy{}, dir, "WEB", "WEB-1", runA)
			if err != nil {
				t.Fatal(err)
			}
			sh(t, c.Root, tc.do)
			gone, err := RemoveCopy(ctx, c, "")
			if err != nil {
				t.Error(err)
			}
			_, statErr := os.Stat(c.Root)
			if gone != tc.gone || errors.Is(statErr, os.ErrNotExist) != tc.gone {
				t.Errorf("gone %v, want %v", gone, tc.gone)
			}
			sh(t, dir, "git rev-parse --verify "+c.Branch)
		})
	}
}

// TestCopiesAtTheSameMoment: runs that begin together in one repository each get a copy and a branch of
// their own, and a copy is not removed meanwhile.
func TestCopiesAtTheSameMoment(t *testing.T) {
	h, repo := newHome(t), newRepo(t)
	ctx := context.Background()
	const n = 8
	copies, errs := make([]Copy, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			copies[i], errs[i] = h.PrepareCopy(ctx, Copy{}, filepath.Join(repo, "packages"), "WEB", "WEB-42", newID())
		})
	}
	wg.Wait()
	branches := map[string]bool{}
	for i, c := range copies {
		if errs[i] != nil {
			t.Errorf("%d: %v", i, errs[i])
			continue
		}
		branches[c.Branch] = true
	}
	if len(branches) != n {
		t.Errorf("%d branches: %v", len(branches), branches)
	}

	leave, err := enter(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if gone, err := RemoveCopy(ctx, copies[0], ""); gone || !errors.Is(err, errBusy) {
		t.Errorf("removed while another copy is made: %v %v", gone, err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := enter(short, copies[1].Work); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting goes on after the run was stopped: %v", err)
	}
	leave()
	if gone, err := RemoveCopy(ctx, copies[0], ""); !gone || err != nil {
		t.Errorf("%v %v", gone, err)
	}
}
