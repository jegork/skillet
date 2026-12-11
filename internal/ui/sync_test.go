package ui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/jegork/skillet/internal/store"
)

type staleStore struct {
	store.Store
	stale []store.Stale
}

func (s staleStore) Status(context.Context) (store.Status, error) {
	return store.Status{Stale: s.stale, Branch: "main"}, nil
}

func (s staleStore) Capture(context.Context) error { return &store.StaleError{Stale: s.stale} }

func TestSyncBlockedByStalePaths(t *testing.T) {
	m := newTestModel(t)
	m.cfg.Store = staleStore{stale: []store.Stale{
		{Path: ".agents/skills/alpha", Take: "chezmoi apply", Keep: "chezmoi add"},
		{Path: ".agents/skills/beta/x.md", Conflict: true, Take: "rm", Keep: "chezmoi add"},
	}}
	m = apply(m, tea.WindowSizeMsg{Width: 60, Height: 40})
	m = apply(m, loadStatus(m.cfg.Store)())
	if out := ansi.Strip(view(m)); !strings.Contains(out, "2 stale") || strings.Contains(out, "store: clean") {
		t.Errorf("status bar hides stale paths:\n%s", out)
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: 's', Text: "s"})
	m = apply(next.(Model), cmd())
	out := ansi.Strip(view(m))
	for _, want := range []string{"sync blocked", "stale    .agents/skills/alpha", "conflict .agents/skills/beta/x.md", "chezmoi apply ~/.agents/skills/alpha", "chezmoi add ~/.agents/skills/alpha", "replace or delete the $HOME copy"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	m = press(m, "enter")
	if m.mode != modeSync || m.sync.step != syncBlocked {
		t.Error("enter must not commit a blocked sync")
	}
	if m = press(m, "esc"); m.mode != modeList {
		t.Error("esc must close the blocked view")
	}
}

func TestSyncCancelWarnsAboutDiscarding(t *testing.T) {
	m := newTestModel(t)
	m.cfg.Store = staleStore{}
	m = apply(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	m.mode, m.sync = modeSync, newSyncState()
	m = apply(m, capturedMsg{diff: "diff"})
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if out := ansi.Strip(view(next.(Model))); !strings.Contains(out, "capture stays staged") || !strings.Contains(out, "discarding it in the source makes its paths stale") {
		t.Errorf("flash:\n%s", out)
	}
}
