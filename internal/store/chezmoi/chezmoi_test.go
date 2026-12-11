package chezmoi_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jegork/skillet/internal/store"
	"github.com/jegork/skillet/internal/store/chezmoi"
)

var roots = []store.Root{
	{Rel: ".agents/skills"},
	{Rel: ".agents/.skill-lock.json"},
	{Rel: ".claude/skills"},
	{Rel: ".codex/skills", Exclude: []string{".system"}},
}

type fixture struct {
	t      *testing.T
	home   string
	source string
	remote string
	store  *chezmoi.Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("chezmoi"); err != nil {
		t.Skip("chezmoi not on PATH")
	}
	// chezmoi refuses to add anything under the dir holding its config, so
	// every piece lives in its own temp dir
	f := &fixture{t: t, home: t.TempDir(), source: t.TempDir(), remote: t.TempDir()}
	base := t.TempDir()
	cfg := filepath.Join(base, "chezmoi.toml")
	if err := os.WriteFile(cfg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.store = &chezmoi.Store{
		Bin: "chezmoi", Home: f.home, Roots: roots,
		Args: []string{
			"--source", f.source, "--destination", f.home, "--config", cfg,
			"--persistent-state", filepath.Join(base, "state.boltdb"), "--cache", filepath.Join(base, "cache"),
		},
		Env: gitEnv(),
	}

	f.sourceFile("dot_agents/exact_skills/a/SKILL.md", "---\nname: a\ndescription: A\n---\n")
	f.sourceFile("dot_claude/exact_skills/symlink_a", "../../.agents/skills/a\n")
	f.sourceFile("dot_codex/skills/symlink_a", "../../.agents/skills/a\n")
	f.sourceFile("dot_zshrc", "# zsh\n")
	f.git("init", "-b", "main")
	f.git("add", "-A")
	f.git("commit", "-m", "init")
	f.git("-C", f.remote, "init", "--bare", "-b", "main")
	f.git("remote", "add", "origin", f.remote)
	f.git("push", "-u", "origin", "main")

	f.chezmoi("apply")
	f.homeFile(".codex/skills/.system/marker", "system\n")
	return f
}

func gitEnv() []string {
	return []string{
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	}
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.source
	cmd.Env = append(os.Environ(), gitEnv()...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (f *fixture) chezmoi(args ...string) {
	f.t.Helper()
	cmd := exec.Command("chezmoi", append(append([]string{"--no-pager", "--no-tty"}, f.store.Args...), args...)...)
	cmd.Env = append(os.Environ(), gitEnv()...)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("chezmoi %v: %v\n%s", args, err, out)
	}
}

func (f *fixture) sourceFile(rel, content string) { f.write(filepath.Join(f.source, rel), content) }
func (f *fixture) homeFile(rel, content string)   { f.write(filepath.Join(f.home, rel), content) }

func (f *fixture) write(p, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) homeStub(consumerDir, name string) {
	f.t.Helper()
	p := filepath.Join(f.home, consumerDir, name)
	if err := os.Symlink("../../.agents/skills/"+name, p); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sourceExists(rel string) bool {
	_, err := os.Lstat(filepath.Join(f.source, rel))
	return err == nil
}

func (f *fixture) status() store.Status {
	f.t.Helper()
	st, err := f.store.Status(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *fixture) capture() {
	f.t.Helper()
	if err := f.store.Capture(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func changes(st store.Status) map[string]store.ChangeKind {
	out := map[string]store.ChangeKind{}
	for _, c := range st.Uncaptured {
		out[c.Path] = c.Kind
	}
	return out
}

func TestRoundTrip(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// the lock file is a root but not managed yet: only that shows up
	st := f.status()
	if got := changes(st); len(got) != 0 || len(st.Uncommitted) != 0 {
		t.Fatalf("fresh fixture not clean: %+v", st)
	}
	if st.Branch != "main" || st.Ahead != 0 {
		t.Errorf("branch %q ahead %d", st.Branch, st.Ahead)
	}

	f.homeFile(".agents/skills/a/SKILL.md", "---\nname: a\ndescription: A2\n---\n")
	f.homeFile(".agents/.skill-lock.json", "{\"version\":3,\"skills\":{}}\n")
	f.homeFile(".agents/skills/b/SKILL.md", "---\nname: b\ndescription: B\n---\n")
	f.homeStub(".claude/skills", "b")
	f.homeStub(".codex/skills", "b")

	got := changes(f.status())
	want := map[string]store.ChangeKind{
		".agents/skills/a/SKILL.md": store.Modified,
		".agents/.skill-lock.json":  store.Added,
		".agents/skills/b":          store.Added,
		".claude/skills/b":          store.Added,
		".codex/skills/b":           store.Added,
	}
	for p, k := range want {
		if got[p] != k {
			t.Errorf("%s: got %v want %v (all: %v)", p, got[p], k, got)
		}
	}
	if _, ok := got[".codex/skills/.system"]; ok {
		t.Error("excluded .system reported as uncaptured")
	}
	if _, ok := got[".agents/skills/b/SKILL.md"]; ok {
		t.Error("child of a new dir should be collapsed into the dir")
	}

	f.capture()
	for _, rel := range []string{
		"dot_agents/exact_skills/b/SKILL.md",
		"dot_agents/dot_skill-lock.json",
		"dot_claude/exact_skills/symlink_b",
		"dot_codex/skills/symlink_b",
	} {
		if !f.sourceExists(rel) {
			t.Errorf("missing in source after capture: %s", rel)
		}
	}
	for _, rel := range []string{"dot_agents/skills", "dot_codex/skills/dot_system"} {
		if f.sourceExists(rel) {
			t.Errorf("must not exist in source: %s", rel)
		}
	}
	st = f.status()
	if len(st.Uncaptured) != 0 {
		t.Errorf("uncaptured after capture: %v", st.Uncaptured)
	}
	if len(st.Uncommitted) == 0 {
		t.Error("expected uncommitted changes after capture")
	}

	// unrelated dirty file in the source must stay out of diff and commit
	f.sourceFile("dot_zshrc", "# changed\n")
	diff, err := f.store.Diff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "symlink_b") || strings.Contains(diff, "dot_zshrc") {
		t.Errorf("diff scope wrong:\n%s", diff)
	}
	if err := f.store.Commit(ctx, "chore(skills): add b"); err != nil {
		t.Fatal(err)
	}
	if out := f.git("status", "--porcelain"); strings.TrimRight(out, "\n") != " M dot_zshrc" {
		t.Errorf("unexpected git status after commit:\n%s", out)
	}
	st = f.status()
	if st.Ahead != 1 || len(st.Uncommitted) != 0 {
		t.Errorf("after commit: %+v", st)
	}
	if err := f.store.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if st = f.status(); st.Ahead != 0 {
		t.Errorf("after push ahead=%d", st.Ahead)
	}

	// deleting a skill and its stubs is captured as a forget
	for _, rel := range []string{".agents/skills/a", ".claude/skills/a", ".codex/skills/a"} {
		if err := os.RemoveAll(filepath.Join(f.home, rel)); err != nil {
			t.Fatal(err)
		}
	}
	got = changes(f.status())
	if got[".agents/skills/a"] != store.Deleted || got[".claude/skills/a"] != store.Deleted || got[".codex/skills/a"] != store.Deleted {
		t.Errorf("deletions not reported: %v", got)
	}
	f.capture()
	for _, rel := range []string{"dot_agents/exact_skills/a", "dot_claude/exact_skills/symlink_a", "dot_codex/skills/symlink_a"} {
		if f.sourceExists(rel) {
			t.Errorf("still in source after forget: %s", rel)
		}
	}
	if st = f.status(); len(st.Uncaptured) != 0 {
		t.Errorf("uncaptured after forget: %v", st.Uncaptured)
	}
}

func TestBrokenBinaryReturnsError(t *testing.T) {
	s := chezmoi.New(t.TempDir(), roots)
	s.Bin = "definitely-not-chezmoi"
	if _, err := s.Status(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func staleOf(st store.Status) map[string]store.Stale {
	out := map[string]store.Stale{}
	for _, s := range st.Stale {
		out[s.Path] = s
	}
	return out
}

func (f *fixture) removeHome(rels ...string) {
	f.t.Helper()
	for _, rel := range rels {
		if err := os.RemoveAll(filepath.Join(f.home, rel)); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) removeSource(rels ...string) {
	f.t.Helper()
	for _, rel := range rels {
		if err := os.RemoveAll(filepath.Join(f.source, rel)); err != nil {
			f.t.Fatal(err)
		}
	}
}

// commitSource checkpoints the source, so any later difference in it is one
// that Capture made.
func (f *fixture) commitSource() {
	f.t.Helper()
	f.git("add", "-A")
	f.git("commit", "--allow-empty", "-m", "checkpoint")
}

// blocked asserts that the stale set is exactly want (path to command, empty
// for a conflict) and that Capture refuses without touching the source.
func (f *fixture) blocked(want map[string]string) {
	f.t.Helper()
	f.commitSource()
	got := staleOf(f.status())
	if len(got) != len(want) {
		f.t.Errorf("stale: got %v want %v", got, want)
	}
	for p, cmd := range want {
		s, ok := got[p]
		if !ok || (cmd != "" && s.Take != cmd) || s.Conflict != (cmd == "") {
			f.t.Errorf("%s: got %+v (present %v) want command %q", p, s, ok, cmd)
		}
	}
	err := f.store.Capture(context.Background())
	var stale *store.StaleError
	if !errors.As(err, &stale) {
		f.t.Errorf("capture: got %v want a StaleError", err)
	} else {
		for p, cmd := range want {
			if msg := err.Error(); !strings.Contains(msg, p) || !strings.Contains(msg, cmd) {
				f.t.Errorf("message misses %q or %q:\n%s", p, cmd, msg)
			}
		}
	}
	if out := f.git("status", "--porcelain"); out != "" {
		f.t.Errorf("capture touched the source:\n%s", out)
	}
}

// captured asserts that nothing is stale, captures, and that the store agrees
// with $HOME afterwards.
func (f *fixture) captured() {
	f.t.Helper()
	if st := f.status(); len(st.Stale) != 0 {
		f.t.Errorf("unexpected stale: %v", st.Stale)
	}
	f.capture()
	if st := f.status(); len(st.Uncaptured) != 0 || len(st.Stale) != 0 {
		f.t.Errorf("not clean after capture: %+v", st)
	}
}

const (
	homeA = ".agents/skills/a/SKILL.md"
	srcA  = "dot_agents/exact_skills/a/SKILL.md"
)

func TestModifiedInSource(t *testing.T) {
	f := newFixture(t)
	f.sourceFile(srcA, "source\n")
	f.blocked(map[string]string{homeA: "chezmoi apply"})
	f.chezmoi("apply", filepath.Join(f.home, homeA))
	f.captured()
	f.homeFile(homeA, "home\n")
	f.captured()
}

func TestBothModified(t *testing.T) {
	f := newFixture(t)
	f.sourceFile(srcA, "source\n")
	f.homeFile(homeA, "home\n")
	f.blocked(map[string]string{homeA: ""})

	// merged by hand: equal sides are clean and become the new base
	f.homeFile(homeA, "merged\n")
	f.sourceFile(srcA, "merged\n")
	f.captured()
	f.homeFile(homeA, "later\n")
	f.captured()
}

func TestDeletedInHomeModifiedInSource(t *testing.T) {
	f := newFixture(t)
	f.sourceFile(srcA, "source\n")
	f.removeHome(homeA)
	f.blocked(map[string]string{homeA: ""})
}

func TestAddedInSource(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/b/SKILL.md", "b\n")
	f.sourceFile("dot_agents/exact_skills/a/references/x.md", "x\n")
	f.sourceFile("dot_claude/exact_skills/symlink_b", "../../.agents/skills/b\n")
	f.blocked(map[string]string{
		".agents/skills/b":            "chezmoi apply",
		".agents/skills/a/references": "chezmoi apply",
		".claude/skills/b":            "chezmoi apply",
	})
}

func TestBothAddedWithoutBase(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/b/SKILL.md", "source\n")
	f.homeFile(".agents/skills/b/SKILL.md", "home\n")
	f.blocked(map[string]string{".agents/skills/b/SKILL.md": ""})
}

func TestRemovedSkillWithStubs(t *testing.T) {
	f := newFixture(t)
	f.removeSource("dot_agents/exact_skills/a", "dot_claude/exact_skills/symlink_a", "dot_codex/skills/symlink_a")
	f.sourceFile("dot_agents/exact_skills/keep/SKILL.md", "k\n")
	f.sourceFile("dot_claude/exact_skills/.keep", "")
	f.sourceFile("dot_codex/skills/.keep", "")
	f.blocked(map[string]string{
		".agents/skills/a":    "chezmoi apply",
		".agents/skills/keep": "chezmoi apply",
		".claude/skills/a":    "chezmoi apply",
		// not exact_, so apply leaves it behind
		".codex/skills/a": "rm",
	})
	f.chezmoi("apply", filepath.Join(f.home, ".agents/skills/a"), filepath.Join(f.home, ".agents/skills/keep"), filepath.Join(f.home, ".claude/skills/a"))
	f.removeHome(".codex/skills/a")
	if st := f.status(); !st.Clean() {
		t.Errorf("remedy did not resolve: %+v", st)
	}

	// reinstalling the skill later is a plain $HOME addition
	f.homeFile(homeA, "reinstalled\n")
	f.homeStub(".claude/skills", "a")
	f.captured()
	if !f.sourceExists(srcA) {
		t.Error("reinstalled skill not captured")
	}
}

func TestRemovedInSourceEditedInHome(t *testing.T) {
	for name, rel := range map[string]string{"edit": homeA, "new file": ".agents/skills/a/new.md"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.removeSource("dot_agents/exact_skills/a")
			f.sourceFile("dot_agents/exact_skills/.keep", "")
			f.homeFile(rel, "home\n")
			f.blocked(map[string]string{".agents/skills/a": ""})
		})
	}
}

func TestMovedNestedFile(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/references/x.md", "x\n")
	f.sourceFile("dot_agents/exact_skills/b/SKILL.md", "b\n")
	f.commitSource()
	f.chezmoi("apply")
	f.removeSource("dot_agents/exact_skills/a/references")
	f.sourceFile("dot_agents/exact_skills/b/references/x.md", "x\n")
	// a new sibling next to the removed file is still a legitimate addition
	f.homeFile(".agents/skills/a/references/new.md", "new\n")
	if got := changes(f.status()); len(got) != 1 || got[".agents/skills/a/references/new.md"] != store.Added {
		t.Errorf("uncaptured: %v", got)
	}
	f.blocked(map[string]string{
		".agents/skills/a/references/x.md": "rm",
		".agents/skills/b/references":      "chezmoi apply",
	})
	f.removeHome(".agents/skills/a/references/x.md", ".agents/skills/a/references/new.md")
	f.chezmoi("apply", filepath.Join(f.home, ".agents/skills/b/references"))

	// the leftover empty dir is not a change and must not come back as .keep
	if st := f.status(); len(st.Uncaptured) != 0 || len(st.Stale) != 0 {
		t.Errorf("empty dir reported: %+v", st)
	}
	f.captured()
	if f.sourceExists("dot_agents/exact_skills/a/references") {
		t.Error("empty dir captured")
	}

	// the same path can be created again after the removal was synced
	f.homeFile(".agents/skills/a/references/x.md", "again\n")
	f.captured()
}

func TestMovedNestedFileEditedInHome(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/x.md", "x\n")
	f.chezmoi("apply")
	f.removeSource("dot_agents/exact_skills/a/x.md")
	f.homeFile(".agents/skills/a/x.md", "home\n")
	f.blocked(map[string]string{".agents/skills/a/x.md": ""})
}

func TestAddedNeverApplied(t *testing.T) {
	f := newFixture(t)
	rel := ".agents/skills/b/SKILL.md"
	f.homeFile(rel, "one\n")
	f.captured()
	f.homeFile(rel, "two\n")
	f.captured()
	f.sourceFile("dot_agents/exact_skills/b/SKILL.md", "three\n")
	f.blocked(map[string]string{rel: "chezmoi apply"})
	f.homeFile(rel, "four\n")
	f.blocked(map[string]string{rel: ""})
}

func TestForgottenSkillCanComeBack(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/b/nested/x.md", "x\n")
	f.chezmoi("apply")
	f.removeHome(".agents/skills/b")
	f.captured()
	f.homeFile(".agents/skills/b/nested/x.md", "y\n")
	f.captured()
}

func TestMixedStaleAndHomeEdit(t *testing.T) {
	f := newFixture(t)
	f.sourceFile(srcA, "source\n")
	f.homeFile(".agents/skills/b/SKILL.md", "b\n")
	f.removeHome(".claude/skills/a")
	f.homeFile(".agents/.skill-lock.json", "{}\n")
	f.blocked(map[string]string{homeA: "chezmoi apply"})
}

func TestModes(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/executable_r.sh", "#!/bin/sh\n")
	f.sourceFile("dot_agents/exact_skills/a/private_p", "p\n")
	f.sourceFile("dot_agents/exact_skills/a/bin", "\x00\xff\xfe")
	f.commitSource()
	f.chezmoi("apply")
	f.captured()
	f.homeFile(".agents/skills/a/r.sh", "#!/bin/sh\necho\n")
	f.homeFile(".agents/skills/a/bin", "\x00\xff")
	f.captured()
	if !f.sourceExists("dot_agents/exact_skills/a/executable_r.sh") {
		t.Error("executable attribute lost")
	}

	// group bits have no source encoding, they must not look like a change
	if err := os.Chmod(filepath.Join(f.home, homeA), 0o664); err != nil {
		t.Fatal(err)
	}
	f.capture()
	f.homeFile(homeA, "edited\n")
	f.capture()

	f.commitSource()
	f.chezmoi("apply", "--force")
	f.git("mv", "dot_agents/exact_skills/a/executable_r.sh", "dot_agents/exact_skills/a/r.sh")
	f.blocked(map[string]string{".agents/skills/a/r.sh": "chezmoi apply"})
	f.chezmoi("apply")
	if err := os.Chmod(filepath.Join(f.home, ".agents/skills/a/r.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.captured()
}

func TestSymlinkRetargetedInSource(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_claude/exact_skills/symlink_a", "../../.agents/skills/other\n")
	f.blocked(map[string]string{".claude/skills/a": "chezmoi apply"})
}

func TestExcludedChildrenNeverBlock(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_codex/skills/dot_system/marker", "source\n")
	f.commitSource()
	f.chezmoi("apply", "--force")
	f.sourceFile("dot_codex/skills/dot_system/marker", "newer\n")
	f.homeFile(homeA, "home\n")
	if st := f.status(); len(st.Stale) != 0 {
		t.Errorf("excluded child is stale: %v", st.Stale)
	}
	f.capture()
	if out := f.git("status", "--porcelain"); !strings.Contains(out, "dot_agents/exact_skills/a") || strings.Contains(f.git("diff", "HEAD"), "-newer") {
		t.Errorf("capture result:\n%s", out)
	}
}

func TestNewEmptyDirIsIgnored(t *testing.T) {
	f := newFixture(t)
	for _, d := range []string{".agents/skills/a/one/two", ".agents/skills/empty"} {
		if err := os.MkdirAll(filepath.Join(f.home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := changes(f.status()); len(got) != 0 {
		t.Errorf("empty dirs reported: %v", got)
	}
	f.captured()
	if out := f.git("status", "--porcelain"); out != "" {
		t.Errorf("empty dirs captured:\n%s", out)
	}
}

func TestRemovedLockFile(t *testing.T) {
	f := newFixture(t)
	f.homeFile(".agents/.skill-lock.json", "{}\n")
	f.captured()
	f.removeSource("dot_agents/dot_skill-lock.json")
	f.blocked(map[string]string{".agents/.skill-lock.json": "rm"})
}

func TestTemplateEditedInSource(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/t.tmpl", "{{ 1 }}\n")
	f.chezmoi("apply")
	if st := f.status(); len(st.Stale) != 0 {
		t.Errorf("applied template is stale: %v", st.Stale)
	}
	f.sourceFile("dot_agents/exact_skills/a/t.tmpl", "{{ 2 }}\n")
	f.blocked(map[string]string{".agents/skills/a/t": "chezmoi apply"})
}

// runReport executes the printed commands whose first two words are in verbs,
// the way a user pasting them would.
func (f *fixture) runReport(report string, verbs ...string) {
	f.t.Helper()
	ran := 0
	for _, line := range strings.Split(report, "\n") {
		line = strings.TrimSpace(line)
		for _, v := range verbs {
			if !strings.HasPrefix(line, v+" ") {
				continue
			}
			ran++
			cmd := exec.Command("sh", "-c", `chezmoi() { command chezmoi "$@"; }; `+strings.Replace(line, "chezmoi ", "chezmoi --no-tty --force "+strings.Join(f.store.Args, " ")+" ", 1))
			cmd.Env = append(append(os.Environ(), gitEnv()...), "HOME="+f.home)
			cmd.Dir = f.home
			if out, err := cmd.CombinedOutput(); err != nil {
				f.t.Errorf("%s: %v\n%s", line, err, out)
			}
		}
	}
	if ran == 0 {
		f.t.Errorf("no %v command in report:\n%s", verbs, report)
	}
}

func (f *fixture) homeTree() string {
	f.t.Helper()
	out, err := exec.Command("sh", "-c", `cd "$1" && find . -exec ls -ld {} \; | awk '{print $1, $NF}' && find . -type f -exec cksum {} \;`, "sh", f.home).Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return string(out)
}

func TestKeepHomeCommands(t *testing.T) {
	skill := "dot_agents/exact_skills/b"
	for name, tc := range map[string]struct {
		setup  func(f *fixture) // before the sides agree
		change func(f *fixture)
	}{
		"modified in source": {change: func(f *fixture) { f.sourceFile(srcA, "source\n") }},
		"discarded edit": {change: func(f *fixture) {
			f.homeFile(homeA, "only copy\n")
			f.capture()
			f.git("restore", "--staged", "--worktree", ".")
		}},
		"discarded new skill": {change: func(f *fixture) {
			f.homeFile(".agents/skills/b/nested/x.md", "only copy\n")
			f.homeStub(".claude/skills", "b")
			f.homeStub(".codex/skills", "b")
			f.capture()
			f.git("restore", "--staged", "--worktree", ".")
			f.git("clean", "-fdq")
		}},
		"discarded new file": {change: func(f *fixture) {
			f.homeFile(".agents/skills/a/my notes' $x.md", "only copy\n")
			f.capture()
			f.git("restore", "--staged", "--worktree", ".")
			f.git("clean", "-fdq")
		}},
		"discarded deletion": {change: func(f *fixture) {
			f.removeHome(".agents/skills/a", ".codex/skills/a")
			f.capture()
			f.git("restore", "--staged", "--worktree", ".")
		}},
		"added in source": {change: func(f *fixture) {
			f.sourceFile(skill+"/SKILL.md", "b\n")
			f.sourceFile(skill+"/exact_n/executable_x", "b\n")
			f.sourceFile("dot_agents/exact_skills/a/new.md", "n\n")
			f.sourceFile("dot_claude/exact_skills/symlink_b", "../../.agents/skills/b\n")
		}},
		"removed nested exact child": {
			setup: func(f *fixture) {
				f.sourceFile(skill+"/exact_n/x", "x\n")
				f.sourceFile(skill+"/exact_n/executable_y", "y\n")
			},
			change: func(f *fixture) { f.removeSource(skill + "/exact_n/executable_y") },
		},
		"removed whole nested dir": {
			setup:  func(f *fixture) { f.sourceFile(skill+"/n/x", "x\n"); f.sourceFile(skill+"/SKILL.md", "b\n") },
			change: func(f *fixture) { f.removeSource(skill + "/n") },
		},
		"removed whole root": {change: func(f *fixture) { f.removeSource("dot_codex") }},
		"executable in source": {
			setup:  func(f *fixture) { f.sourceFile(skill+"/r.sh", "x\n") },
			change: func(f *fixture) { f.git("mv", skill+"/r.sh", skill+"/executable_r.sh") },
		},
		"retargeted stub": {change: func(f *fixture) { f.sourceFile("dot_claude/exact_skills/symlink_a", "other\n") }},
		"dir mode": {
			setup:  func(f *fixture) { f.sourceFile(skill+"/exact_private_n/x", "x\n") },
			change: func(f *fixture) { f.git("mv", skill+"/exact_private_n", skill+"/exact_n") },
		},
		"root mode": {change: func(f *fixture) { f.git("mv", "dot_agents/exact_skills", "dot_agents/exact_private_skills") }},
		"dir became file": {
			setup: func(f *fixture) { f.sourceFile(skill+"/z/x", "x\n") },
			change: func(f *fixture) {
				f.removeSource(skill + "/z")
				f.sourceFile(skill+"/z", "file\n")
			},
		},
		"template": {
			setup:  func(f *fixture) { f.sourceFile(skill+"/t.tmpl", "{{ 1 }}\n") },
			change: func(f *fixture) { f.sourceFile(skill+"/t.tmpl", "{{ 2 }}\n") },
		},
		"conflict": {change: func(f *fixture) {
			f.sourceFile(srcA, "source\n")
			f.homeFile(homeA, "home\n")
		}},
		"deleted in home, modified in source": {change: func(f *fixture) {
			f.sourceFile(srcA, "source\n")
			f.removeHome(homeA)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if tc.setup != nil {
				tc.setup(f)
				f.commitSource()
				f.chezmoi("apply", "--force")
			}
			tc.change(f)
			st := f.status()
			if len(st.Stale) == 0 {
				t.Fatal("nothing stale")
			}
			report := store.StaleReport(st.Stale)
			for _, want := range []string{"replace or delete the $HOME copy", "keep $HOME", "replace or delete the source version", "only recoverable if committed"} {
				if !strings.Contains(report, want) {
					t.Errorf("report misses %q:\n%s", want, report)
				}
			}
			before := f.homeTree()
			f.runReport(report, "chezmoi add", "chezmoi forget", "chezmoi chattr")
			if after := f.homeTree(); after != before {
				t.Errorf("$HOME changed:\n%s\n%s", before, after)
			}
			if name == "dir mode" && !f.sourceExists(skill+"/exact_private_n") {
				t.Error("exact_ lost by the keep command")
			}
			f.captured()
			if after := f.homeTree(); after != before {
				t.Errorf("$HOME changed by capture:\n%s", after)
			}
			f.chezmoi("apply", "--force")
			if after := f.homeTree(); after != before {
				t.Errorf("source does not hold the $HOME version:\n%s\n%s", before, after)
			}
		})
	}
}

// chezmoi status itself fails on this shape, so nothing may be captured.
func TestFileBecameDirInSource(t *testing.T) {
	f := newFixture(t)
	f.removeSource(srcA)
	f.sourceFile(srcA+"/x", "x\n")
	f.commitSource()
	if err := f.store.Capture(context.Background()); err == nil {
		t.Error("expected an error")
	}
	if out := f.git("status", "--porcelain"); out != "" {
		t.Errorf("capture touched the source:\n%s", out)
	}
}

// status only: chezmoi add itself fails at random on this shape.
func TestFileBecameDirInHome(t *testing.T) {
	f := newFixture(t)
	f.removeHome(homeA)
	f.homeFile(homeA+"/x", "x\n")
	if st := f.status(); len(st.Stale) != 0 || len(st.Uncaptured) == 0 {
		t.Errorf("got %+v", st)
	}
}

func TestTakeSourceCommands(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/my file.md", "x\n")
	f.chezmoi("apply")
	f.removeSource("dot_agents/exact_skills/a/my file.md")
	f.sourceFile("dot_agents/exact_skills/a/new file.md", "x\n")
	f.homeFile("file.md", "bystander\n")
	f.runReport(store.StaleReport(f.status().Stale), "chezmoi apply", "rm")
	if st := f.status(); len(st.Stale)+len(st.Uncaptured) != 0 {
		t.Errorf("not resolved: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(f.home, "file.md")); err != nil {
		t.Error("rm hit an unrelated file")
	}
}

func (f *fixture) record(rel string) string {
	f.t.Helper()
	cmd := exec.Command("chezmoi", append(append([]string{"--no-tty"}, f.store.Args...),
		"state", "get", "--bucket=entryState", "--key="+filepath.Join(f.home, rel))...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("state get: %v\n%s", err, out)
	}
	return string(out)
}

func (f *fixture) both(homeRel, sourceRel, content string) {
	f.t.Helper()
	f.homeFile(homeRel, content)
	f.sourceFile(sourceRel, content)
}

func TestMatchedByHandThenEdited(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(f *fixture)
		want map[string]string
	}{
		"home":   {func(f *fixture) { f.homeFile(homeA, "later\n") }, nil},
		"delete": {func(f *fixture) { f.removeHome(homeA) }, nil},
		"source": {func(f *fixture) { f.sourceFile(srcA, "later\n") }, map[string]string{homeA: "chezmoi apply"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.both(homeA, srcA, "matched\n")
			before, src := f.homeTree(), f.git("status", "--porcelain")
			f.status()
			if f.homeTree() != before || f.git("status", "--porcelain") != src {
				t.Error("status wrote to $HOME or the source")
			}
			tc.edit(f)
			if tc.want == nil {
				f.captured()
			} else {
				f.blocked(tc.want)
			}
		})
	}
}

func TestMatchedRecordEqualsWhatApplyWrites(t *testing.T) {
	f := newFixture(t)
	rels := []string{homeA, ".agents/skills/b", ".agents/skills/b/r.sh", ".agents/skills/b/p", ".claude/skills/a", ".agents/skills/b/t"}
	f.both(homeA, srcA, "matched\n")
	f.both(".agents/skills/b/r.sh", "dot_agents/exact_skills/b/executable_r.sh", "r\n")
	f.both(".agents/skills/b/p", "dot_agents/exact_skills/b/private_p", "p\xff\n")
	f.homeFile(".agents/skills/b/t", "1\n")
	f.sourceFile("dot_agents/exact_skills/b/t.tmpl", "{{ 1 }}\n")
	for p, m := range map[string]os.FileMode{"r.sh": 0o755, "p": 0o600} {
		if err := os.Chmod(filepath.Join(f.home, ".agents/skills/b", p), m); err != nil {
			t.Fatal(err)
		}
	}
	f.removeHome(".claude/skills/a")
	if err := os.Symlink("../other", filepath.Join(f.home, ".claude/skills/a")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("dot_claude/exact_skills/symlink_a", "../other\n")
	f.status()
	got := map[string]string{}
	for _, rel := range rels {
		got[rel] = f.record(rel)
	}
	f.chezmoi("apply")
	for _, rel := range rels {
		if want := f.record(rel); got[rel] != want || want == "" {
			t.Errorf("%s: got %s want %s", rel, got[rel], want)
		}
	}
}

func TestMatchedStubThenRetargeted(t *testing.T) {
	f := newFixture(t)
	link := func(target string) {
		f.removeHome(".claude/skills/a")
		if err := os.Symlink(target, filepath.Join(f.home, ".claude/skills/a")); err != nil {
			t.Fatal(err)
		}
	}
	link("../other")
	f.sourceFile("dot_claude/exact_skills/symlink_a", "../other\n")
	f.status()
	link("../third")
	f.captured()
}

func TestMatchedModeOnly(t *testing.T) {
	f := newFixture(t)
	f.git("mv", srcA, "dot_agents/exact_skills/a/executable_SKILL.md")
	if err := os.Chmod(filepath.Join(f.home, homeA), 0o755); err != nil {
		t.Fatal(err)
	}
	f.status()
	f.homeFile(homeA, "later\n")
	f.captured()
}

func TestMatchedNewSkillThenDeleted(t *testing.T) {
	f := newFixture(t)
	f.both(".agents/skills/b/n/x", "dot_agents/exact_skills/b/n/x", "x\n")
	f.status()
	f.removeHome(".agents/skills/b")
	f.captured()
}

func TestRecreatedAfterAppliedRemoval(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/b/x", "x1\n")
	f.sourceFile("dot_agents/exact_skills/b/y", "y1\n")
	f.commitSource()
	f.chezmoi("apply")
	f.removeSource("dot_agents/exact_skills/b")
	f.chezmoi("apply")
	// x matches, y holds its dead record on the source side only
	f.both(".agents/skills/b/x", "dot_agents/exact_skills/b/x", "x2\n")
	f.homeFile(".agents/skills/b/y", "y2\n")
	f.sourceFile("dot_agents/exact_skills/b/y", "y1\n")
	f.blocked(map[string]string{".agents/skills/b/y": ""})
	f.homeFile(".agents/skills/b/x", "x3\n")
	f.sourceFile("dot_agents/exact_skills/b/y", "y2\n")
	f.captured()
}

func TestRemovedOnBothSidesThenRecreated(t *testing.T) {
	f := newFixture(t)
	f.sourceFile("dot_agents/exact_skills/a/x.md", "x\n")
	f.chezmoi("apply")
	f.removeSource("dot_agents/exact_skills/a/x.md")
	f.removeHome(".agents/skills/a/x.md")
	f.status()
	f.homeFile(".agents/skills/a/x.md", "x\n")
	f.captured()
}

func TestDifferingSidesKeepTheRecord(t *testing.T) {
	for name, change := range map[string]func(f *fixture){
		"home":   func(f *fixture) { f.homeFile(homeA, "home\n") },
		"source": func(f *fixture) { f.sourceFile(srcA, "source\n") },
		"both":   func(f *fixture) { f.homeFile(homeA, "home\n"); f.sourceFile(srcA, "source\n") },
		"content agrees, mode does not": func(f *fixture) {
			f.both(homeA, srcA, "same\n")
			f.git("mv", srcA, "dot_agents/exact_skills/a/executable_SKILL.md")
		},
		"content agrees, group bits do not": func(f *fixture) {
			f.both(homeA, srcA, "same\n")
			if err := os.Chmod(filepath.Join(f.home, homeA), 0o664); err != nil {
				f.t.Fatal(err)
			}
		},
		"type": func(f *fixture) {
			f.homeFile(homeA, "../x")
			f.git("mv", srcA, "dot_agents/exact_skills/a/symlink_SKILL.md")
			f.sourceFile("dot_agents/exact_skills/a/symlink_SKILL.md", "../x\n")
		},
		"missing in home": func(f *fixture) { f.removeHome(homeA) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			before := f.record(homeA)
			change(f)
			f.status()
			if got := f.record(homeA); got != before {
				t.Errorf("record changed from %s to %s", before, got)
			}
		})
	}
}

func TestMatchedExcludedChildKeepsTheRecord(t *testing.T) {
	f := newFixture(t)
	f.both(".codex/skills/.system/marker", "dot_codex/skills/dot_system/marker", "v1\n")
	f.status()
	if got := f.record(".codex/skills/.system/marker"); got != "" {
		t.Errorf("excluded child recorded: %s", got)
	}
}

func TestRefreshFailureKeepsStatusWorking(t *testing.T) {
	state := func(f *fixture) string {
		for i, a := range f.store.Args {
			if a == "--persistent-state" {
				return f.store.Args[i+1]
			}
		}
		return ""
	}
	for name, breakIt := range map[string]func(f *fixture){
		"read only": func(f *fixture) {
			if err := os.Chmod(state(f), 0o444); err != nil {
				f.t.Fatal(err)
			}
		},
		// what a concurrent reader holds: reads work, writes time out
		"locked": func(f *fixture) {
			file, err := os.Open(state(f))
			if err != nil {
				f.t.Fatal(err)
			}
			f.t.Cleanup(func() { _ = file.Close() })
			if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			before := f.record(homeA)
			f.both(homeA, srcA, "matched\n")
			f.homeFile(".agents/skills/b/SKILL.md", "b\n")
			breakIt(f)
			if got := changes(f.status()); len(got) != 1 {
				t.Errorf("uncaptured: %v", got)
			}
			if got := f.record(homeA); got != before {
				t.Errorf("refresh was expected to fail: %s", got)
			}
		})
	}
}
