package helper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// site is a computer: its own home, and its own clone of the project.
type site struct {
	Home
	folder string
}

// newSites are computers with clones of one project.
func newSites(t *testing.T, names ...string) (remote string, sites []site) {
	t.Helper()
	defer func(n int, d time.Duration) { t.Cleanup(func() { attempts, attemptWait = n, d }) }(attempts, attemptWait)
	attempts, attemptWait = 2, time.Millisecond
	base := newRepo(t)
	remote = filepath.Join(filepath.Dir(base), "remote.git")
	sh(t, base, `git clone -q --bare . ../remote.git`)
	for _, name := range names {
		folder := filepath.Join(filepath.Dir(base), name)
		sh(t, base, `git clone -q ../remote.git "../`+name+`"; cd "../`+name+`"; printf '.claude/\n' >> .git/info/exclude`)
		t.Setenv("TASKONIMO_HOME", filepath.Join(filepath.Dir(base), name+" home"))
		h, err := FindHome()
		if err != nil {
			t.Fatal(err)
		}
		sites = append(sites, site{h, folder})
	}
	return remote, sites
}

func (s site) prepare(t *testing.T, name, run string) Copy {
	t.Helper()
	c, err := s.PrepareCopy(context.Background(), Copy{}, s.folder, "WEB", name, run)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (s site) take(old Copy, run, commit, branch string) (Copy, string, error) {
	return s.takeCode(context.Background(), old, s.folder, "WEB", "WEB-1", run, chainA, proto.From{Commit: commit, Branch: branch})
}

func handOver(t *testing.T, c Copy) string {
	t.Helper()
	commit, err := c.HandOver(context.Background(), chainA)
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

func code(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return ""
}

// status is everything about a copy that has to be the same on both sides.
const status = `git symbolic-ref HEAD; git rev-parse HEAD; git status --porcelain; cat a.txt; ls -A packages/app; cat packages/app/run 2>/dev/null; test ! -x packages/app/run || echo executable`

// TestCodeGoesAndComesBack: commits, changes, new, deleted and executable files arrive as they were on the
// same branch, and go back over the copy that is there; ignored files and local settings stay where they are.
func TestCodeGoesAndComesBack(t *testing.T) {
	_, sites := newSites(t, "strong", "weak")
	strong, weak := sites[0], sites[1]
	sh(t, strong.folder, `: > .git/info/exclude`) // a project that does not ignore the settings of Claude Code
	a := strong.prepare(t, "WEB-1-7b1e", runA)
	mine := personal(t, strong.folder)
	sh(t, a.Root, `echo two > a.txt; git commit -qam two; echo three > a.txt; echo '#!/bin/sh' > packages/app/run; git rm -q packages/app/b.txt; chmod +x packages/app/run; echo S=1 > .env; mkdir -p .claude; echo '{"key":"SECRET"}' > .claude/settings.local.json; echo 'half staged' > staged; git add staged`)
	before := sh(t, a.Root, status+"; git diff --cached --name-only")
	commit := handOver(t, a)
	if after := sh(t, a.Root, status+"; git diff --cached --name-only"); after != before {
		t.Errorf("handing over changed the copy:\n%s\nwas\n%s", after, before)
	}
	if after := personal(t, strong.folder); after != mine {
		t.Errorf("the person's copy changed:\n%s", after)
	}
	if left, _ := filepath.Glob(filepath.Join(strong.folder, ".git", "worktrees", "*", "taskonimo-index-*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if files := sh(t, a.Root, `git ls-tree -r --name-only `+commit); strings.Contains(files, ".env") || strings.Contains(files, "settings.local") {
		t.Errorf("handed over too much:\n%s", files)
	}

	theirs := personal(t, weak.folder)
	b, kept, err := weak.take(Copy{}, runB, commit, a.Branch)
	if err != nil || kept != "" || b.Branch != "taskonimo/web-1-7b1e" {
		t.Fatalf("%+v, %q, %v", b, kept, err)
	}
	// What was staged is not told apart: nothing is staged there.
	there := sh(t, b.Root, status)
	if want := strings.ReplaceAll(strings.ReplaceAll(sh(t, a.Root, "git reset -q; "+status), "?? .claude/\n", ""), "?? .env\n", ""); there != want {
		t.Errorf("arrived:\n%s\nwant\n%s", there, want)
	}
	if after := personal(t, weak.folder); after != theirs {
		t.Errorf("the other copy of the person changed:\n%s", after)
	}

	sh(t, b.Root, `git add -A; git commit -qm review; rm staged; echo four > a.txt; echo S=2 > .env`)
	back := handOver(t, b)
	again, kept, err := strong.take(a, runA, back, b.Branch)
	if err != nil || kept != "" || again != a {
		t.Fatalf("%+v, %q, %v", again, kept, err)
	}
	if got, want := strings.ReplaceAll(sh(t, a.Root, status), "?? .claude/\n", ""), sh(t, b.Root, status); got != want {
		t.Errorf("back:\n%s\nwant\n%s", got, want)
	}
	if got := sh(t, a.Root, `cat .env .claude/settings.local.json; git stash list; git log --format=%s -3`); got != "S=1\n{\"key\":\"SECRET\"}\nreview\ntwo\none" {
		t.Errorf("what only this computer has:\n%s", got)
	}
}

// TestHiddenInTheRemote: the code is in no list of branches, runs no hook, and goes when the chain is over.
func TestHiddenInTheRemote(t *testing.T) {
	remote, sites := newSites(t, "strong")
	s := sites[0]
	c := s.prepare(t, "WEB-1", runA)
	sh(t, s.folder, `printf '#!/bin/sh\nexit 1\n' > .git/hooks/pre-push; cp .git/hooks/pre-push .git/hooks/pre-commit; chmod +x .git/hooks/pre-*; git config commit.gpgsign true; git config push.recurseSubmodules check`)
	branches := `git for-each-ref refs/heads refs/tags`
	before := sh(t, remote, branches)
	commit := handOver(t, c)
	if got := sh(t, remote, `git rev-parse `+handedRef(chainA)); got != commit || sh(t, remote, branches) != before {
		t.Errorf("in the remote: %s, %s", got, sh(t, remote, "git for-each-ref"))
	}
	forgetCode(context.Background(), s.folder, chainA)
	if got := sh(t, remote, `git for-each-ref refs/taskonimo`); got != "" {
		t.Errorf("left in the remote: %s", got)
	}
}

// TestLargeFiles: a project with Git LFS has its files sent before the commit that names them, and a failure
// of that is one of the hand-over.
func TestLargeFiles(t *testing.T) {
	_, sites := newSites(t, "strong")
	c := sites[0].prepare(t, "WEB-1", runA)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git-lfs"), []byte("#!/bin/sh\n[ ! -e \""+bin+"/fail\" ] || { echo no space >&2; exit 2; }\necho \"$@\" > \""+bin+"/args\"; cat > \""+bin+"/in\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	handOver(t, c)
	if _, err := os.Stat(filepath.Join(bin, "args")); err == nil {
		t.Error("asked for a project without large files")
	}
	sh(t, c.Root, `mkdir -p art; echo '*.psd filter=lfs diff=lfs merge=lfs -text' > art/.gitattributes`)
	commit := handOver(t, c)
	args, _ := os.ReadFile(filepath.Join(bin, "args"))
	in, _ := os.ReadFile(filepath.Join(bin, "in"))
	if !strings.HasPrefix(string(args), "pre-push origin ") || !strings.Contains(string(in), commit) {
		t.Errorf("git lfs %s with %s", args, in)
	}
	if err := os.WriteFile(filepath.Join(bin, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HandOver(context.Background(), chainA); err == nil || !strings.Contains(err.Error(), "no space") {
		t.Errorf("a failure: %v", err)
	}
}

// TestCodeNotReceived: only exactly what was handed over is taken; else the copy stays as it was.
func TestCodeNotReceived(t *testing.T) {
	remote, sites := newSites(t, "strong", "weak")
	strong, weak := sites[0], sites[1]
	a := strong.prepare(t, "WEB-1", runA)
	first := handOver(t, a)
	sh(t, a.Root, `echo two > a.txt`)
	second := handOver(t, a)
	for what, commit := range map[string]string{"an older one": first, "nonsense": "--upload-pack=touch x", "none": ""} {
		if _, _, err := weak.take(Copy{}, runB, commit, a.Branch); code(err) != "code_not_received" {
			t.Errorf("%s: %v", what, err)
		}
	}
	b, _, err := weak.take(Copy{}, runB, second, a.Branch)
	if err != nil {
		t.Fatal(err)
	}
	sh(t, b.Root, `echo mine > a.txt`)
	sh(t, remote, `git update-ref -d `+handedRef(chainA))
	if got, _, err := weak.take(b, runB, first, a.Branch); code(err) != "code_not_received" || got != b || sh(t, b.Root, `cat a.txt`) != "mine" {
		t.Errorf("gone from the remote: %+v, %v", got, err)
	}
	sh(t, weak.folder, `git remote remove origin`)
	if _, _, err := weak.take(Copy{}, runC, second, a.Branch); code(err) != "code_not_received" {
		t.Errorf("no remote: %v", err)
	}
	if _, err := b.HandOver(context.Background(), chainA); err == nil {
		t.Error("handed over without a remote")
	}
}

// TestNothingIsLost: what was only here when newer code arrives is kept, commits included, and a branch of
// the same name with other work is not touched.
func TestNothingIsLost(t *testing.T) {
	_, sites := newSites(t, "strong", "weak")
	strong, weak := sites[0], sites[1]
	a := strong.prepare(t, "WEB-1", runA)
	b, _, err := weak.take(Copy{}, runB, handOver(t, a), a.Branch)
	if err != nil {
		t.Fatal(err)
	}
	// The computer worked on, was not heard of, and the task went on without it.
	sh(t, b.Root, `echo lost > lost.txt; git add lost.txt; git commit -qm lost; echo more > more.txt`)
	sh(t, a.Root, `echo two > a.txt`)
	next := handOver(t, a)
	got, kept, err := weak.take(b, runB, next, a.Branch)
	if err != nil || got != b || !strings.HasPrefix(kept, "refs/taskonimo/kept/"+chainA[:8]+"-") {
		t.Fatalf("%+v, %q, %v", got, kept, err)
	}
	if files := sh(t, b.Root, `ls; cat a.txt; git show `+kept+`:more.txt `+kept+`^:lost.txt`); files != "a.txt\npackages\ntwo\nmore\nlost" {
		t.Errorf("the copy and what is kept:\n%s", files)
	}

	// The person has a branch of this name.
	third := sites[1]
	third.folder = weak.folder
	sh(t, weak.folder, `git branch theirs; git worktree add -q ../theirs theirs; cd ../theirs; echo x > x; git add x; git commit -qm x`)
	sh(t, a.Root, `git branch -m theirs`)
	last := handOver(t, a)
	for _, what := range []string{"checked out", "with other commits"} {
		if what == "with other commits" {
			sh(t, weak.folder, `git worktree remove --force ../theirs`)
		}
		if _, _, err := weak.take(b, runB, last, "theirs"); code(err) != "branch_taken" {
			t.Errorf("%s: %v", what, err)
		}
		if what == "checked out" && sh(t, weak.folder, `cat ../theirs/x`) != "x" {
			t.Error("the person's files changed")
		}
	}
	if got := sh(t, b.Root, `git symbolic-ref --short HEAD; cat a.txt`); got != a.Branch+"\ntwo" {
		t.Errorf("the copy after a refusal:\n%s", got)
	}
	// A branch the person has, even one that could go forward without a loss, is theirs.
	sh(t, weak.folder, `git branch develop HEAD`)
	sh(t, a.Root, `git branch -m develop`)
	was := sh(t, weak.folder, `git rev-parse develop`)
	if _, _, err := weak.take(b, runB, last, "develop"); code(err) != "branch_taken" || sh(t, weak.folder, `git rev-parse develop`) != was {
		t.Errorf("a branch of the person: %v", err)
	}
	for _, bad := range []string{"-f", "a..b", "a b", "../x"} {
		if _, _, err := weak.take(b, runB, last, bad); code(err) != "branch_taken" {
			t.Errorf("a branch %q: %v", bad, err)
		}
	}
}

// TestCopyOfAChainGoes: what was handed over is in a commit here, so the copy goes with it; what came after does not.
func TestCopyOfAChainGoes(t *testing.T) {
	_, sites := newSites(t, "strong")
	s, ctx := sites[0], context.Background()
	c := s.prepare(t, "WEB-1", runA)
	sh(t, c.Root, `echo two > a.txt; echo new > new.txt`)
	if wasHanded(ctx, s.folder, chainA) {
		t.Error("nothing was handed over yet")
	}
	if gone, err := RemoveCopy(ctx, c, chainA); gone || err != nil {
		t.Fatalf("before: %v, %v", gone, err)
	}
	commit := handOver(t, c)
	sh(t, c.Root, `echo mine > mine.txt`)
	if gone, err := RemoveCopy(ctx, c, chainA); gone || err != nil {
		t.Fatalf("changed by hand: %v, %v", gone, err)
	}
	sh(t, c.Root, `rm mine.txt`)
	if gone, err := RemoveCopy(ctx, c, ""); gone || err != nil {
		t.Fatalf("not known as handed over: %v, %v", gone, err)
	}
	if gone, err := RemoveCopy(ctx, c, chainA); !gone || err != nil {
		t.Fatalf("%v, %v", gone, err)
	}
	if _, err := os.Stat(c.Root); !errors.Is(err, os.ErrNotExist) || !wasHanded(ctx, s.folder, chainA) {
		t.Errorf("the copy: %v", err)
	}
	if got := sh(t, s.folder, `git show `+commit+`:new.txt; git rev-parse `+handedRef(chainA)); got != "new\n"+commit {
		t.Errorf("kept: %s", got)
	}
}

// TestInnerRepositories: a commit has nothing of a repository inside the copy, so it is neither handed over
// nor removed as if it had; a submodule goes when its own remote has it.
func TestInnerRepositories(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1") // the submodule of this test is a folder
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	remote, sites := newSites(t, "strong", "weak")
	strong, weak, ctx := sites[0], sites[1], context.Background()
	a := strong.prepare(t, "WEB-1", runA)
	refused := func(c Copy, want string) {
		t.Helper()
		if commit, err := c.HandOver(ctx, chainA); err == nil || commit != "" || !strings.Contains(err.Error(), want) {
			t.Errorf("handed over %q, %v; want %q", commit, err, want)
		}
	}
	sh(t, a.Root, `git init -q lib; cd lib; echo x > x; git add x; git commit -qm x; echo y > y`)
	refused(a, "lib is a Git repository of its own")
	if gone, _ := RemoveCopy(ctx, a, chainA); gone || sh(t, a.Root, `cat lib/y`) != "y" {
		t.Error("the copy with a repository inside was removed")
	}
	sh(t, a.Root, `rm -rf lib`)

	dep := filepath.Join(filepath.Dir(remote), "dep")
	sh(t, filepath.Dir(remote), `git init -q dep; cd dep; echo 1 > d; git add d; git commit -qm 1`)
	sh(t, a.Root, `git submodule --quiet add "`+dep+`" dep; git commit -qm dep`)
	b, _, err := weak.take(Copy{}, runB, handOver(t, a), a.Branch)
	if err != nil {
		t.Fatal(err)
	}
	sh(t, b.Root, `git submodule --quiet update --init`)
	sh(t, a.Root, `echo 2 > dep/d`)
	refused(a, "dep has changes that are not committed")
	sh(t, a.Root, `cd dep; git commit -qam 2`)
	refused(a, "dep has commits that are not pushed")
	sh(t, a.Root, `cd dep; git push -q origin HEAD:refs/heads/two; git fetch -q`)
	last := handOver(t, a)
	if b, _, err = weak.take(b, runB, last, a.Branch); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, b.Root, `cat dep/d; git status --porcelain`); got != "2\n M dep" {
		t.Errorf("the submodule arrived as %q", got)
	}
	if gone, _ := RemoveCopy(ctx, a, chainA); gone {
		t.Error("the copy with a submodule was removed")
	}

	// Removed on one computer, it goes on the other one too, unless it holds something of its own there.
	sh(t, b.Root, `git add dep; git commit -qm two; git rm -q dep; git commit -qm "no dep"`)
	gone := handOver(t, b)
	sh(t, a.Root, `echo mine > dep/mine`)
	if _, _, err := strong.take(a, runA, gone, b.Branch); err != nil || sh(t, a.Root, `cat dep/mine`) != "mine" {
		t.Errorf("a submodule with changes: %v", err)
	}
	refused(a, "dep is a Git repository of its own")
	sh(t, a.Root, `rm -rf dep; git checkout -q HEAD~1 -- dep .gitmodules; git submodule --quiet update --init; git commit -qm again`)
	if b, _, err = weak.take(b, runB, handOver(t, a), a.Branch); err != nil {
		t.Fatal(err)
	}
	sh(t, b.Root, `git rm -q dep; git commit -qm "no dep"`)
	if _, _, err := strong.take(a, runA, handOver(t, b), b.Branch); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, a.Root, `ls; git status --porcelain`); got != "a.txt\npackages" {
		t.Errorf("after the submodule was removed:\n%s", got)
	}
	handOver(t, a)
}

// TestOffItsBranch: on no branch the commits of the task would be missing on the other computer.
func TestOffItsBranch(t *testing.T) {
	remote, sites := newSites(t, "strong")
	a := sites[0].prepare(t, "WEB-1", runA)
	sh(t, a.Root, `git branch side; echo two > a.txt; git commit -qam two`)
	for _, left := range []string{
		`git checkout -q --detach HEAD~1`,
		`git checkout -q side; echo three > a.txt; git commit -qam three; git checkout -q ` + a.Branch + `; git rebase side >/dev/null 2>&1 || true`,
	} {
		sh(t, a.Root, left)
		if commit, err := a.HandOver(context.Background(), chainA); err == nil || commit != "" || !strings.Contains(err.Error(), "on no branch") {
			t.Errorf("%s: %q, %v", left, commit, err)
		}
		sh(t, a.Root, `git rebase --abort 2>/dev/null || true; git checkout -q -f `+a.Branch)
	}
	if got := sh(t, remote, `git for-each-ref refs/taskonimo`); got != "" {
		t.Errorf("in the remote: %s", got)
	}
}

// TestRefusedPush: what the remote refused is not handed over, and the address stays here.
func TestRefusedPush(t *testing.T) {
	remote, sites := newSites(t, "strong")
	s, ctx := sites[0], context.Background()
	c := s.prepare(t, "WEB-1", runA)
	sh(t, c.Root, `echo two > a.txt`)
	sh(t, remote, `printf '#!/bin/sh\necho too large >&2\nexit 1\n' > hooks/pre-receive; chmod +x hooks/pre-receive`)
	commit, err := c.HandOver(ctx, chainA)
	if commit != "" || err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("%q, %v", commit, err)
	}
	if gone, err := RemoveCopy(ctx, c, chainA); gone || err != nil || wasHanded(ctx, s.folder, chainA) {
		t.Errorf("work that is only here was removed: %v, %v", gone, err)
	}
}

func TestWithoutAddress(t *testing.T) {
	folder := newRepo(t)
	if got := withoutAddress(context.Background(), folder, "open "+folder+"/.git/worktrees/x: denied"); got != "open <project>/.git/worktrees/x: denied" {
		t.Error(got)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for url, said := range map[string]string{
		"https://me:key@git.acme.test/acme/secret.git": "fatal: unable to access 'https://git.acme.test/acme/secret.git/': Could not resolve host: git.acme.test",
		"git@git.acme.test:acme/secret":                "ERROR: Permission to acme/secret.git denied to bob.\nTo git.acme.test:acme/secret.git",
		"git@git.acme.test:acme/secret.git":            "ssh: Could not resolve hostname git.acme.test: no\ngit@git.acme.test: Permission denied",
		home + "/acme/secret.git":                      "fatal: '" + home + "/acme/secret.git' does not appear to be a git repository in " + home + "/x",
	} {
		sh(t, folder, `git remote remove origin 2>/dev/null || true; git remote add origin '`+url+`'`)
		got := withoutAddress(context.Background(), folder, said)
		if strings.Contains(got, "acme") || strings.Contains(got, home) || !strings.Contains(got, "<remote>") {
			t.Errorf("%s: %s", url, got)
		}
	}
}

// TestChangeInTheSameSecond: a file that changed right after Git wrote its index, and kept its size, goes along.
func TestChangeInTheSameSecond(t *testing.T) {
	_, sites := newSites(t, "strong")
	c := sites[0].prepare(t, "WEB-1", runA)
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	sh(t, c.Root, `echo old > a.txt; git add a.txt; echo new > a.txt`)
	time.Sleep(1100 * time.Millisecond)
	if got := sh(t, c.Root, `git show `+handOver(t, c)+`:a.txt`); got != "new" {
		t.Errorf("handed over %q", got)
	}
}

// TestUnfinishedMerge: conflicts and a rebase that an agent left do not stop the way of the code.
func TestUnfinishedMerge(t *testing.T) {
	_, sites := newSites(t, "strong", "weak")
	strong, weak := sites[0], sites[1]
	a := strong.prepare(t, "WEB-1", runA)
	conflict := `echo left > a.txt; git commit -qam left; git branch side HEAD~1; git checkout -q side; echo right > a.txt; git commit -qam right; git checkout -q -; git merge side >/dev/null 2>&1 || true`
	sh(t, a.Root, conflict)
	b, _, err := weak.take(Copy{}, runB, handOver(t, a), a.Branch)
	if err != nil {
		t.Fatal(err)
	}
	if got := sh(t, b.Root, `cat a.txt; git status --porcelain`); !strings.Contains(got, "<<<<<<<") || !strings.HasSuffix(got, "M a.txt") {
		t.Errorf("arrived:\n%s", got)
	}
	sh(t, b.Root, `echo solved > a.txt; git commit -qam solved`)
	if _, _, err := strong.take(a, runA, handOver(t, b), b.Branch); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, a.Root, `cat a.txt; git status`); !strings.HasPrefix(got, "solved") || strings.Contains(got, "merging") || !strings.Contains(got, "nothing to commit") {
		t.Errorf("back:\n%s", got)
	}
}

// TestChainAcrossComputers: two helpers and one server do the stages of a task by turns.
func TestChainAcrossComputers(t *testing.T) {
	remote, sites := newSites(t, "strong", "weak")
	strong, weak := sites[0], sites[1]
	begin := func(s site) *fakeServer {
		f := newFakeServer(t, s.folder)
		f.links = []proto.Link{{ID: "9d1f7c40-1c1d-4c67-9d0b-6d7f0c3b2a11", Folder: s.folder}, {ID: "9d1f7c40-1c1d-4c67-9d0b-6d7f0c3b2a12", Folder: filepath.Join(s.folder, "nowhere")}}
		return f
	}
	chain := func(f *fakeServer, c proto.Chain) {
		f.set(func() { f.more = func(_ string, out *proto.ClaimAnswer) { out.Chain = &c } })
	}
	one, two := begin(strong), begin(weak)
	chain(one, proto.Chain{ID: chainA, First: true, Carry: true})
	next(t, strong.Home, `echo code > code.txt; `+result(answerDone))
	startHelper(t, strong.Home, one)
	until(t, "it says what it can carry", func() bool {
		one.mu.Lock()
		defer one.mu.Unlock()
		last := one.asked[max(0, len(one.asked)-1):]
		return len(last) == 1 && len(last[0].Carries) == 1 && last[0].Carries[0] == one.links[0].ID
	})
	one.give(runA, "WEB-1")
	until(t, "the first stage", func() bool { return len(one.run(runA).ends) == 1 })
	e := one.run(runA).ends[0]
	if !commitID.MatchString(e.Code) || e.CodeFailure != "" || e.Branch != "taskonimo/web-1-7b1e" {
		t.Fatalf("the end %+v", e)
	}

	chain(two, proto.Chain{ID: chainA, Carry: true, From: &proto.From{Commit: e.Code, Branch: e.Branch}})
	next(t, weak.Home, `cat code.txt >> "$DIR/seen"; echo review >> code.txt; `+result(answerQuestion))
	startHelper(t, weak.Home, two)
	two.give(runB, "WEB-1")
	until(t, "the second stage", func() bool { return len(two.run(runB).ends) == 1 })
	if got := text(weak.Home, "seen"); got != "code\n" {
		t.Errorf("the second stage saw %q: %+v", got, two.run(runB).ends)
	}
	// The same commit again, as after a crash: the work done since stays.
	two.give(runB, "WEB-1", "Go on")
	until(t, "its second turn", func() bool { return len(two.run(runB).ends) == 2 })
	if got := text(weak.Home, "seen"); got != "code\ncode\nreview\n" {
		t.Errorf("the next turn saw %q", got)
	}

	back := two.run(runB).ends[1]
	chain(one, proto.Chain{ID: chainA, Carry: true, From: &proto.From{Commit: back.Code, Branch: back.Branch}})
	next(t, strong.Home, `cp code.txt "$DIR/seen"; `+result(answerDone))
	one.give(runA, "WEB-1")
	until(t, "back at the first", func() bool { return len(one.run(runA).ends) == 2 })
	if got := text(strong.Home, "seen"); got != "code\nreview\nreview\n" || one.run(runA).workdir == "" {
		t.Errorf("back at the first: %q, %+v", got, one.run(runA).ends[1])
	}

	// The remote goes away: the turn ends all the same, and says why the code is only here.
	sh(t, filepath.Dir(remote), `mv remote.git away.git`)
	chain(one, proto.Chain{ID: chainA, Carry: true})
	one.give(runA, "WEB-1")
	until(t, "a turn without the remote", func() bool { return len(one.run(runA).ends) == 3 })
	if e := one.run(runA).ends[2]; e.Status != proto.Ready || e.Code != "" || !strings.Contains(e.CodeFailure, "<remote>") {
		t.Errorf("the end %+v", e)
	}
	chain(two, proto.Chain{ID: chainA, From: &proto.From{Commit: e.Code, Branch: e.Branch}})
	next(t, weak.Home, `touch "$DIR/started"; `+result(answerDone))
	two.give(runC, "WEB-1")
	until(t, "a stage without the code", func() bool { return len(two.run(runC).ends) == 1 })
	if e := two.run(runC).ends[0]; e.Failure != "code_not_received" || e.Code != "" || text(weak.Home, "started") != "" {
		t.Errorf("the end %+v", e)
	}
	sh(t, filepath.Dir(remote), `mv away.git remote.git`)
	one.set(func() { one.runs[runA].state = "closed" })
	until(t, "the remote is clean", func() bool { return sh(t, remote, `git for-each-ref refs/taskonimo`) == "" })
}
