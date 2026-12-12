package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jegork/skillet/internal/store"
)

type fakeStore struct {
	diff                string
	status              store.Status
	captureErr, pushErr error
	calls               []string
}

func (f *fakeStore) Status(context.Context) (store.Status, error) { return f.status, nil }
func (f *fakeStore) Capture(context.Context) error {
	f.calls = append(f.calls, "capture")
	return f.captureErr
}
func (f *fakeStore) Diff(context.Context) (string, error) { return f.diff, nil }
func (f *fakeStore) Commit(_ context.Context, m string) error {
	f.calls = append(f.calls, "commit "+m)
	f.status.Ahead++
	return nil
}
func (f *fakeStore) Push(context.Context) error {
	f.calls = append(f.calls, "push")
	return f.pushErr
}

func TestRunSync(t *testing.T) {
	stale := &store.StaleError{Stale: []store.Stale{{Path: ".agents/skills/a/SKILL.md", Take: "chezmoi apply", Keep: "chezmoi add"}}}
	for name, tc := range map[string]struct {
		st      *fakeStore
		args    []string
		calls   string
		out     string
		wantErr string
	}{
		"commits without pushing by default": {
			st: &fakeStore{diff: "+x"}, calls: "capture,commit chore(skills): sync", out: "committed\n",
		},
		"commits with a message and pushes": {
			st: &fakeStore{diff: "+x"}, args: []string{"-m", "feat: y", "--push"},
			calls: "capture,commit feat: y,push", out: "committed\npushed\n",
		},
		"nothing changed makes no empty commit": {
			st: &fakeStore{diff: "  \n"}, args: []string{"--push"}, calls: "capture", out: "nothing to commit\nnothing to push\n",
		},
		"pushes the commit an earlier failed push left": {
			st: &fakeStore{status: store.Status{Ahead: 1}}, args: []string{"--push"}, calls: "capture,push", out: "nothing to commit\npushed\n",
		},
		"stale source stops before committing": {
			st: &fakeStore{diff: "+x", captureErr: stale}, args: []string{"--push"}, calls: "capture", wantErr: "nothing captured",
		},
		"a failed push says the commit is kept": {
			st: &fakeStore{diff: "+x", pushErr: errors.New("offline")}, args: []string{"--push"},
			calls: "capture,commit chore(skills): sync,push", out: "committed\n", wantErr: "commit is kept: offline",
		},
		"an empty message changes nothing": {
			st: &fakeStore{diff: "+x"}, args: []string{"-m", " "}, wantErr: "message is empty",
		},
		"a stray argument changes nothing": {
			st: &fakeStore{diff: "+x"}, args: []string{"push"}, wantErr: "takes no arguments",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			out := captureStdout(t, func() { err = runSync(tc.st, tc.args) })
			if got := strings.Join(tc.st.calls, ","); got != tc.calls {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
			if out.String() != tc.out {
				t.Errorf("output = %q, want %q", out, tc.out)
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestStatusJSONHasNoNullLists(t *testing.T) {
	b, err := statusToJSON(store.Status{Branch: "main", Ahead: -1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "null") {
		t.Errorf("null list in %s", b)
	}
	b, _ = statusToJSON(store.Status{Uncaptured: []store.Change{{Path: "a", Kind: store.Deleted}}, Stale: []store.Stale{{Path: "b", Conflict: true}}})
	var got statusJSON
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Uncaptured[0].Kind != "D" || !got.Stale[0].Conflict {
		t.Errorf("got %+v", got)
	}
}
