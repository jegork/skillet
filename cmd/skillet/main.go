package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jegork/skillet/internal/config"
	"github.com/jegork/skillet/internal/doctor"
	"github.com/jegork/skillet/internal/explore"
	"github.com/jegork/skillet/internal/inventory"
	"github.com/jegork/skillet/internal/project"
	"github.com/jegork/skillet/internal/readme"
	"github.com/jegork/skillet/internal/registry"
	"github.com/jegork/skillet/internal/remove"
	"github.com/jegork/skillet/internal/skill"
	"github.com/jegork/skillet/internal/store"
	"github.com/jegork/skillet/internal/store/chezmoi"
	"github.com/jegork/skillet/internal/store/gitrepo"
	"github.com/jegork/skillet/internal/ui"
	"github.com/jegork/skillet/internal/upstream"
)

var version = "dev"

var roots = []store.Root{
	{Rel: ".agents/skills"},
	{Rel: ".agents/.skill-lock.json"},
	{Rel: ".claude/skills"},
	{Rel: ".codex/skills", Exclude: []string{".system"}},
	{Rel: ".omp/agent/config.yml"},
}

func main() {
	home, _ := os.UserHomeDir()
	storeName := "chezmoi"
	storeSet := false
	fs := flag.NewFlagSet("skillet", flag.ExitOnError)
	fs.StringVar(&home, "home", home, "home directory to manage")
	fs.Func("store", "store backend: chezmoi or git", func(s string) error {
		if s != "chezmoi" && s != "git" {
			return fmt.Errorf("unknown store %q (want chezmoi or git)", s)
		}
		storeName, storeSet = s, true
		return nil
	})
	showVersion := fs.Bool("version", false, "print version")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: skillet [--home DIR] [--store chezmoi|git] [config|doctor|status|sync|readme|install|outdated|remove|explore|store init]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(os.Args[1:])
	if *showVersion {
		fmt.Println("skillet", version)
		return
	}
	cfg, err := config.Load(home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "skillet:", err)
		os.Exit(1)
	}
	// precedence: flag, then config, then the chezmoi default
	if !storeSet && cfg.Store != "" {
		storeName = cfg.Store
	}
	handled, err := dispatch(home, storeName, cfg, fs.Args())
	if !handled {
		fs.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "skillet:", err)
		os.Exit(1)
	}
}

// dispatch runs the verb in args[0]; handled is false for an unknown verb.
func dispatch(home, storeName string, cfg config.Config, args []string) (handled bool, err error) {
	verb, rest := "", args
	if len(args) > 0 {
		verb, rest = args[0], args[1:]
	}
	switch verb {
	case "config":
		err = runConfig(home, rest)
	case "doctor":
		err = runDoctor(home)
	case "status":
		err = runStatus(newStore(storeName, home, cfg.GitStore.Dir), rest)
	case "sync":
		err = runSync(newStore(storeName, home, cfg.GitStore.Dir), rest)
	case "readme":
		err = runReadme(home)
	case "outdated":
		err = runOutdated(home, &upstream.GitHub{})
	case "explore":
		err = runExplore(home, rest, &upstream.GitHub{})
	case "install":
		err = runInstall(home, rest)
	case "remove":
		err = runRemove(home, rest)
	case "store":
		err = runStore(home, cfg, rest)
	case "":
		err = runTUI(home, newStore(storeName, home, cfg.GitStore.Dir), config.Path(home))
	default:
		return false, nil
	}
	return true, err
}

// newStore builds the selected backend; gitDir empty means the default
// ~/.agents/.skillet-store.git.
func newStore(name, home, gitDir string) store.Store {
	if name == "git" {
		if gitDir == "" {
			gitDir = filepath.Join(home, ".agents", ".skillet-store.git")
		}
		return gitrepo.New(home, gitDir, roots)
	}
	return chezmoi.New(home, roots)
}

func runTUI(home string, st store.Store, cfgPath string) error {
	cfg, err := tuiConfig(home, st, cfgPath, &upstream.GitHub{})
	if err != nil {
		return err
	}
	_, err = tea.NewProgram(ui.New(cfg)).Run()
	return err
}

func tuiConfig(home string, st store.Store, cfgPath string, f upstream.Fetcher) (ui.Config, error) {
	inv, err := inventory.Load(home)
	if err != nil {
		return ui.Config{}, err
	}
	return ui.Config{
		Inventory:  inv,
		Load:       func() (inventory.Inventory, error) { return inventory.Load(home) },
		Store:      st,
		Consumers:  inventory.Consumers(home),
		ConfigPath: cfgPath,
		Find:       registry.Find,
		Install: func(ctx context.Context, source, skill string) error {
			return registry.Add(ctx, home, source, skill)
		},
		UpdateCmd: func(name string) *exec.Cmd {
			return registry.UpdateCmd(home, name)
		},
		Upstream: func(ctx context.Context, force bool) error {
			inv, err := inventory.Load(home)
			if err != nil {
				return err
			}
			return upstream.Refresh(ctx, upstream.Path(home), explore.Locks(inv), f, force)
		},
		Vendors: func() []explore.Skill {
			inv, err := inventory.Load(home)
			if err != nil {
				return nil
			}
			return explore.List(upstream.ReadCache(upstream.Path(home)), inv)
		},
		RemoveCmd: func(name string) *exec.Cmd {
			return remove.Cmd(home, name)
		},
	}, nil
}

// runRemove handles skillet remove <name> [--project ROOT] -y. -y is parsed
// but required only in spirit: the CLI verb is already non-interactive.
func runRemove(home string, args []string) error {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	projectRoot := fs.String("project", "", "project root the skill lives in (default: global skills dir)")
	_ = fs.Bool("y", false, "skip confirmation (accepted, nothing to confirm)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: skillet [--home DIR] remove <name> [--project ROOT] -y")
	}
	// flag parsing stops at the positional, so flags after it are split
	// out by hand, like runInstall
	var name string
	var rest []string
	for _, a := range args {
		if name == "" && !strings.HasPrefix(a, "-") {
			name = a
			continue
		}
		rest = append(rest, a)
	}
	_ = fs.Parse(rest)
	if name == "" {
		fs.Usage()
		os.Exit(2)
	}
	in := remove.Input{Home: skill.Paths{Home: home}}
	s := skill.Skill{Name: name}
	if *projectRoot != "" {
		root, err := filepath.Abs(*projectRoot)
		if err != nil {
			return err
		}
		cfg, err := config.Load(home)
		if err != nil {
			return err
		}
		projects, err := project.Discover(home, cfg)
		if err != nil {
			return err
		}
		var found *project.Project
		for _, p := range projects {
			if p.Root == root {
				found = &p
			}
		}
		if found == nil {
			return fmt.Errorf("no project with skills at %s (check projects.roots/paths)", root)
		}
		s.Dir = filepath.Join(found.SkillsDir(), name)
		s.Scope = root
	} else {
		s.Dir = filepath.Join(home, ".agents", "skills", name)
	}
	// origin decides vendored handling; read the lock for the global scope
	if s.Scope == "" {
		lock, err := skill.ReadLock(in.Home.LockFile())
		if err != nil {
			return err
		}
		if entry, ok := lock.Skills[name]; ok {
			s.Origin = skill.Origin{Vendored: true, Source: entry.Source}
		}
	} else {
		lock, err := skill.ReadProjectLock(filepath.Join(s.Scope, "skills-lock.json"))
		if err != nil {
			return err
		}
		if entry, ok := lock.Skills[name]; ok {
			s.Origin = skill.Origin{Vendored: true, Source: entry.Source}
		}
	}
	if err := remove.Remove(in, s); err != nil {
		return err
	}
	fmt.Printf("removed %s\n", name)
	return nil
}

// runConfig handles skillet config path|get|set|edit.
func runConfig(home string, args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: skillet config path|get [key]|set key value...|edit")
		os.Exit(2)
	}
	switch args[0] {
	case "path":
		fmt.Println(config.Path(home))
	case "get":
		if len(args) > 2 {
			fmt.Fprintln(os.Stderr, "usage: skillet config get [key]")
			os.Exit(2)
		}
		if len(args) == 1 {
			return printAll(home)
		}
		values, err := config.Get(home, args[1])
		if err != nil {
			return err
		}
		for _, v := range values {
			fmt.Println(v)
		}
	case "set":
		if len(args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: skillet config set key value...")
			os.Exit(2)
		}
		return config.Set(home, args[1], args[2:])
	case "edit":
		if err := config.Ensure(home); err != nil {
			return err
		}
		editor := os.Getenv("VISUAL")
		if editor == "" {
			editor = os.Getenv("EDITOR")
		}
		if editor == "" {
			editor = "vi"
		}
		c := exec.Command("sh", "-c", editor+` "$1"`, "sh", config.Path(home))
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		return c.Run()
	default:
		fmt.Fprintf(os.Stderr, "skillet: unknown config command %q\n", args[0])
		os.Exit(2)
	}
	return nil
}

// printAll prints every settable key with its stored values.
func printAll(home string) error {
	for _, key := range config.KnownKeys {
		values, err := config.Get(home, key)
		if err != nil {
			return err
		}
		if len(values) == 0 {
			fmt.Printf("%s:\n", key)
			continue
		}
		for _, v := range values {
			fmt.Printf("%s: %s\n", key, v)
		}
	}
	return nil
}

func runDoctor(home string) error {
	inv, err := inventory.Load(home)
	if err != nil {
		return err
	}
	vendored, projects := 0, 0
	for _, s := range inv.Skills {
		if s.Origin.Vendored {
			vendored++
		}
		if s.Scope != "" {
			projects++
		}
	}
	fmt.Printf("%d skills (%d own, %d vendored, %d project)\n", len(inv.Skills), len(inv.Skills)-vendored, vendored, projects)
	for _, c := range inv.Consumers {
		n := 0
		for _, on := range inv.Reports[c].Enabled {
			if on {
				n++
			}
		}
		fmt.Printf("  %-6s %d enabled\n", c, n)
	}
	for _, p := range inv.Projects {
		unit := "skills"
		if len(p.Skills) == 1 {
			unit = "skill"
		}
		fmt.Printf("  project %s (%d %s)\n", filepath.Base(p.Root), len(p.Skills), unit)
	}
	if len(inv.Findings) == 0 {
		fmt.Println("doctor: no findings")
		return nil
	}
	fmt.Println()
	failed := false
	for _, f := range inv.Findings {
		if f.Severity == doctor.Error {
			failed = true
		}
		subject := f.Skill
		if f.Project != "" {
			subject = filepath.Base(f.Project)
			if f.Skill != "" {
				subject += "/" + f.Skill
			}
		} else if subject == "" {
			subject = "(global)"
		}
		fmt.Printf("%-5s %-14s %-28s %s\n", f.Severity, f.Check, subject, f.Message)
	}
	if failed {
		return fmt.Errorf("doctor found errors")
	}
	return nil
}

func runReadme(home string) error {
	inv, err := inventory.Load(home)
	if err != nil {
		return err
	}
	res, err := readme.Regenerate(inv.Paths.Readme(), inv.Skills)
	if err != nil {
		return err
	}
	fmt.Printf("README index regenerated: +%d -%d\n", res.Added, res.Removed)
	return nil
}

func runStatus(st store.Store, args []string) error {
	asJSON := len(args) == 1 && args[0] == "--json"
	if len(args) > 0 && !asJSON {
		return fmt.Errorf("usage: skillet status [--json]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status, err := st.Status(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		b, err := statusToJSON(status)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	ahead := "no upstream"
	if status.Ahead >= 0 {
		ahead = fmt.Sprintf("+%d", status.Ahead)
	}
	fmt.Printf("branch %s (%s)\n", status.Branch, ahead)
	fmt.Printf("uncaptured: %d\n", len(status.Uncaptured))
	for _, c := range status.Uncaptured {
		fmt.Printf("  %s %s\n", c.Kind, c.Path)
	}
	if len(status.Stale) > 0 {
		fmt.Printf("stale: %d (source is newer than $HOME, sync is blocked)\n", len(status.Stale))
		fmt.Println(store.StaleReport(status.Stale))
	}
	fmt.Printf("uncommitted: %d\n", len(status.Uncommitted))
	if len(status.Uncommitted) > 0 {
		fmt.Println("  " + strings.Join(status.Uncommitted, "\n  "))
	}
	return nil
}

// runOutdated prints vendored skills whose upstream repo moved since the
// lock was written, one tab-separated name/source pair per line. Offline or
// rate limited repos fall back to the cache, so the list degrades to the
// last known state instead of failing.
func runOutdated(home string, f upstream.Fetcher) error {
	inv, err := inventory.Load(home)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := upstream.Refresh(ctx, upstream.Path(home), inv.Lock, f, false); err != nil {
		return err
	}
	infos := upstream.Evaluate(inv.Lock, upstream.ReadCache(upstream.Path(home)))
	var names []string
	for name, info := range infos {
		if info.State == upstream.Outdated {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("%s\t%s\n", name, inv.Lock.Skills[name].Source)
	}
	return nil
}

// runExplore prints the vendor listing for scripts: name, vendor and
// installed/available, one tab-separated line per skill, optionally narrowed
// to one owner/repo. It refreshes the upstream cache first; a repo whose
// fetch fails keeps its cache entry, so the listing degrades gracefully.
func runExplore(home string, args []string, f upstream.Fetcher) error {
	inv, err := inventory.Load(home)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := upstream.Refresh(ctx, upstream.Path(home), explore.Locks(inv), f, false); err != nil {
		return err
	}
	var only string
	if len(args) > 0 {
		only = args[0]
	}
	for _, s := range explore.List(upstream.ReadCache(upstream.Path(home)), inv) {
		if only != "" && s.Vendor != only {
			continue
		}
		state := "available"
		if s.Installed {
			state = "installed"
		}
		fmt.Printf("%s\t%s\t%s\n", s.Name, s.Vendor, state)
	}
	return nil
}

func runInstall(home string, args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	name := fs.String("skill", "", "skill to install (default: every skill in the source)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: skillet [--home DIR] install <source> [--skill NAME]")
	}
	// flag parsing stops at the source positional, so flags after it are
	// split out by hand
	var source string
	var rest []string
	for _, a := range args {
		if source == "" && !strings.HasPrefix(a, "-") {
			source = a
			continue
		}
		rest = append(rest, a)
	}
	_ = fs.Parse(rest)
	if source == "" {
		fs.Usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := registry.Add(ctx, home, source, *name); err != nil {
		return err
	}
	inv, err := inventory.Load(home)
	if err != nil {
		return err
	}
	if *name != "" && *name != "*" {
		for _, c := range inventory.Consumers(home) {
			if c.Name() == "claude" {
				if err := c.Enable(*name); err != nil {
					return fmt.Errorf("claude stub: %w", err)
				}
			}
		}
	}
	var installed []string
	for _, s := range inv.Skills {
		if s.Origin.Vendored && s.Origin.Source == source {
			installed = append(installed, s.Name)
		}
	}
	if _, err := readme.Regenerate(inv.Paths.Readme(), inv.Skills); err != nil {
		return err
	}
	fmt.Printf("installed %s from %s\n", strings.Join(installed, ", "), source)
	return nil
}

func runStore(home string, cfg config.Config, args []string) error {
	if len(args) == 0 || args[0] != "init" {
		fmt.Fprintln(os.Stderr, "usage: skillet store init [--git-dir DIR] [--remote URL]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("skillet store init", flag.ExitOnError)
	gitDir := fs.String("git-dir", "", "git dir for the store repo (default from git_store.dir or ~/.agents/.skillet-store.git)")
	remote := fs.String("remote", "", "origin remote to add")
	_ = fs.Parse(args[1:])
	dir := *gitDir
	if dir == "" {
		dir = cfg.GitStore.Dir
	}
	if dir == "" {
		dir = filepath.Join(home, ".agents", ".skillet-store.git")
	}
	if err := gitrepo.Init(home, dir, *remote); err != nil {
		return err
	}
	if err := config.Set(home, "git_store.dir", []string{dir}); err != nil {
		return err
	}
	if *remote != "" {
		if err := config.Set(home, "git_store.remote", []string{*remote}); err != nil {
			return err
		}
	}
	fmt.Printf("git store initialized at %s\n", dir)
	return nil
}
