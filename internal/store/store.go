// Package store persists a fixed set of $HOME paths somewhere durable.
// It is sync only: what changed, capture it, record it, publish it.
package store

import (
	"context"
	"sort"
	"strings"
)

// Root is a $HOME-relative path the store tracks. Exclude lists child
// basenames that must never be captured.
type Root struct {
	Rel     string
	Exclude []string
}

type ChangeKind int

const (
	Modified ChangeKind = iota
	Added
	Deleted
)

func (k ChangeKind) String() string {
	switch k {
	case Modified:
		return "M"
	case Added:
		return "A"
	case Deleted:
		return "D"
	}
	return "?"
}

// Change is a $HOME-relative path whose working copy differs from the store.
type Change struct {
	Path string
	Kind ChangeKind
}

// Stale is a $HOME-relative path the store working copy changed since it last
// agreed with $HOME. Capturing it would lose that change. Both commands take
// the path.
type Stale struct {
	Path     string
	Conflict bool   // $HOME changed too
	Take     string // replaces or deletes the $HOME copy
	Keep     string // keeps the $HOME copy, replacing the source's
}

// StaleError is returned by Capture, which then changed nothing.
type StaleError struct{ Stale []Stale }

func (e *StaleError) Error() string {
	return "store source differs from what $HOME last matched, nothing captured\n" + StaleReport(e.Stale)
}

// StaleReport lists stale paths and the commands that resolve them.
func StaleReport(stale []Stale) string {
	var b strings.Builder
	section := func(conflict bool, label, title string) {
		take, keep := map[string]string{}, map[string]string{}
		for _, s := range stale {
			if s.Conflict != conflict {
				continue
			}
			b.WriteString("  " + label + s.Path + "\n")
			take[s.Take] += " " + shellPath(s.Path)
			keep[s.Keep] += " " + shellPath(s.Path)
		}
		if len(take) == 0 {
			return
		}
		b.WriteString(title + "\n")
		b.WriteString("use the source, these replace or delete the $HOME copy (it may be the only one):\n" + commandLines(take))
		b.WriteString("keep $HOME, these may replace or delete the source version (only recoverable if committed):\n" + commandLines(keep))
	}
	section(false, "stale    ", "the source changed, or a capture was discarded there (then keep $HOME)")
	section(true, "conflict ", "both sides changed: pick one per path, or edit both to match")
	return strings.TrimRight(b.String(), "\n")
}

// commandLines sorts in reverse so that forget comes before add: a path whose
// type changed needs both.
func commandLines(args map[string]string) string {
	var out []string
	for c, a := range args {
		out = append(out, "  "+c+a+"\n")
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return strings.Join(out, "")
}

// shellPath leaves the tilde unquoted so that the shell still expands it.
func shellPath(rel string) string {
	if strings.Trim(rel, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-/") == "" {
		return "~/" + rel
	}
	return "~/'" + strings.ReplaceAll(rel, "'", `'\''`) + "'"
}

type Status struct {
	Uncaptured  []Change // $HOME differs from the store working copy
	Stale       []Stale  // the store working copy is newer, Capture refuses
	Uncommitted []string // store working copy differs from its last commit
	Branch      string
	Ahead       int // commits not yet pushed; -1 when there is no upstream
}

func (s Status) Clean() bool {
	return len(s.Uncaptured) == 0 && len(s.Stale) == 0 && len(s.Uncommitted) == 0
}

type Store interface {
	Status(ctx context.Context) (Status, error)
	Capture(ctx context.Context) error
	Diff(ctx context.Context) (string, error)
	Commit(ctx context.Context, message string) error
	Push(ctx context.Context) error
}
