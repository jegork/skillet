package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/jegork/skillet/internal/store"
)

const defaultSyncMessage = "chore(skills): sync"

// runSync handles skillet sync [-m MESSAGE] [--push]: the TUI's capture,
// commit and push without the diff review. Capture refuses on stale paths,
// so a newer store source is never overwritten.
func runSync(st store.Store, args []string) error {
	fs := flag.NewFlagSet("skillet sync", flag.ContinueOnError)
	message := fs.String("m", defaultSyncMessage, "commit message")
	push := fs.Bool("push", false, "push after committing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("sync takes no arguments, got %q", fs.Args())
	}
	if strings.TrimSpace(*message) == "" {
		return fmt.Errorf("commit message is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := st.Capture(ctx); err != nil {
		return err
	}
	diff, err := st.Diff(ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(diff) == "" {
		fmt.Println("nothing to commit")
	} else {
		if err := st.Commit(ctx, *message); err != nil {
			return err
		}
		fmt.Println("committed")
	}
	if !*push {
		return nil
	}
	// a push that failed last time leaves commits behind with no new diff
	status, err := st.Status(ctx)
	if err != nil {
		return err
	}
	if status.Ahead == 0 {
		fmt.Println("nothing to push")
		return nil
	}
	if err := st.Push(ctx); err != nil {
		return fmt.Errorf("push failed, the commit is kept: %w", err)
	}
	fmt.Println("pushed")
	return nil
}

type statusJSON struct {
	Branch string `json:"branch"`
	// commits not yet pushed, -1 without an upstream
	Ahead       int          `json:"ahead"`
	Uncaptured  []changeJSON `json:"uncaptured"`
	Stale       []staleJSON  `json:"stale"`
	Uncommitted []string     `json:"uncommitted"`
}

type changeJSON struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type staleJSON struct {
	Path     string `json:"path"`
	Conflict bool   `json:"conflict"`
	Take     string `json:"take"`
	Keep     string `json:"keep"`
}

func statusToJSON(s store.Status) ([]byte, error) {
	out := statusJSON{
		Branch: s.Branch, Ahead: s.Ahead,
		Uncaptured: []changeJSON{}, Stale: []staleJSON{}, Uncommitted: append([]string{}, s.Uncommitted...),
	}
	for _, c := range s.Uncaptured {
		out.Uncaptured = append(out.Uncaptured, changeJSON{c.Path, c.Kind.String()})
	}
	for _, c := range s.Stale {
		out.Stale = append(out.Stale, staleJSON(c))
	}
	return json.Marshal(out)
}
