package chezmoi

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jegork/skillet/internal/store"
)

type drift struct {
	uncaptured []store.Change
	stale      []store.Stale
	emptyDirs  []string          // absolute, unmanaged dirs holding no files
	records    map[string]string // see outdated
}

// entry is one side of the comparison; the zero value means absent. Only the
// mode bits chezmoi can encode in a source name take part.
type entry struct {
	typ                        string
	sum                        string
	private, readonly, execute bool
}

// desired is what the source describes, with the exact mode chezmoi applies.
type desired struct {
	entry
	mode fs.FileMode
}

func newEntry(typ, sum string, mode fs.FileMode) entry {
	e := entry{typ: typ, sum: sum}
	if typ != "symlink" {
		p := mode.Perm()
		e.private = p&0o077 == 0
		e.readonly = p&0o222 == 0
		e.execute = p&0o111 != 0
	}
	return e
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// drift is a three-way comparison. The base is chezmoi's entry state, which
// both apply and add write, so it is what $HOME and the source last agreed on.
// A difference is safe to capture only while the source still equals the base.
func (s *Store) drift(ctx context.Context, managedRoots []string) (drift, error) {
	var d drift
	base, err := s.base(ctx)
	if err != nil {
		return d, err
	}
	target, err := s.target(ctx, managedRoots)
	if err != nil {
		return d, err
	}
	if d.records, err = s.outdated(base, target); err != nil {
		return d, err
	}

	removed := map[string]bool{} // dirs already reported as stale
	if len(managedRoots) > 0 {
		out, err := s.run(ctx, append([]string{"status", "--path-style=relative"}, managedRoots...)...)
		if err != nil {
			return d, err
		}
		for _, line := range lines(out) {
			if len(line) < 4 {
				continue
			}
			rel := line[3:]
			abs := filepath.Join(s.Home, rel)
			var kind store.ChangeKind
			switch line[1] {
			case 'M':
				kind = store.Modified
			case 'A':
				kind = store.Deleted
			case 'D':
				kind = store.Added
			default:
				continue
			}
			info, err := os.Lstat(abs)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return d, err
			}
			// a dir where the source has nothing, or something else
			if kind == store.Added || err == nil && info.IsDir() && target[abs].typ != "dir" {
				files, err := s.files(abs)
				if err != nil {
					return d, err
				}
				if kind == store.Added && len(files) == 0 {
					d.emptyDirs = append(d.emptyDirs, abs)
					continue
				}
				stale, conflict := baseOf(base, abs) != target[abs].entry, false
				for _, f := range files {
					home, err := readEntry(f)
					if err != nil {
						return d, err
					}
					b := baseOf(base, f)
					stale = stale || b != (entry{})
					conflict = conflict || b != home
				}
				if stale && !s.excluded(rel) {
					st := store.Stale{Path: rel, Conflict: conflict, Take: "chezmoi apply", Keep: "chezmoi add"}
					if kind == store.Added {
						removed[abs] = true
					} else {
						// adding a dir over a source file fails at random in
						// chezmoi, its files are reported as unmanaged below
						st.Keep = "chezmoi forget"
					}
					d.stale = append(d.stale, st)
					continue
				}
			} else if b := baseOf(base, abs); b != target[abs].entry && (kind == store.Deleted || !s.excluded(rel)) {
				home, err := readEntry(abs)
				if err != nil {
					return d, err
				}
				st := store.Stale{Path: rel, Conflict: home != b, Take: "chezmoi apply", Keep: "chezmoi add"}
				switch {
				case kind == store.Deleted:
					st.Keep = "chezmoi forget"
				case home.typ == "dir":
					// adding a dir would drop its exact_ attribute
					st.Take = "chezmoi apply --recursive=false"
					st.Keep = "chezmoi chattr " + home.attributes()
				}
				d.stale = append(d.stale, st)
				continue
			}
			d.uncaptured = append(d.uncaptured, store.Change{Path: rel, Kind: kind})
		}
	}

	if present := s.presentRoots(); len(present) > 0 {
		out, err := s.run(ctx, append([]string{"unmanaged", "--path-style=relative"}, present...)...)
		if err != nil {
			return d, err
		}
		for _, rel := range lines(out) {
			abs := filepath.Join(s.Home, rel)
			if s.excluded(rel) || below(abs, removed) {
				continue
			}
			files, err := s.files(abs)
			if err != nil {
				return d, err
			}
			if len(files) == 0 {
				d.emptyDirs = append(d.emptyDirs, abs)
				continue
			}
			// apply leaves files it no longer manages alone outside exact_
			// dirs, so these have to be deleted by hand
			var fresh []store.Change
			for _, f := range files {
				frel, err := filepath.Rel(s.Home, f)
				if err != nil {
					return d, err
				}
				b := baseOf(base, f)
				if b == (entry{}) {
					fresh = append(fresh, store.Change{Path: frel, Kind: store.Added})
					continue
				}
				home, err := readEntry(f)
				if err != nil {
					return d, err
				}
				d.stale = append(d.stale, store.Stale{Path: frel, Conflict: home != b, Take: "rm", Keep: "chezmoi add"})
			}
			if len(fresh) == len(files) {
				fresh = []store.Change{{Path: rel, Kind: store.Added}}
			}
			d.uncaptured = append(d.uncaptured, fresh...)
		}
	}
	d.uncaptured = collapse(d.uncaptured)
	d.stale = collapseStale(d.stale)
	return d, nil
}

func (e entry) attributes() string {
	private, readonly := "noprivate", "noreadonly"
	if e.private {
		private = "private"
	}
	if e.readonly {
		readonly = "readonly"
	}
	return private + "," + readonly
}

// base reads the state chezmoi recorded for every entry it applied or added.
func (s *Store) base(ctx context.Context) (map[string]entry, error) {
	out, err := s.run(ctx, "state", "dump", "--format=json")
	if err != nil {
		return nil, err
	}
	var dump struct {
		EntryState map[string]struct {
			Type string      `json:"type"`
			Mode fs.FileMode `json:"mode"`
			Sum  string      `json:"contentsSHA256"`
		} `json:"entryState"`
	}
	if err := json.Unmarshal([]byte(out), &dump); err != nil {
		return nil, err
	}
	m := make(map[string]entry, len(dump.EntryState))
	for p, e := range dump.EntryState {
		m[p] = newEntry(e.Type, e.Sum, e.Mode)
	}
	return m, nil
}

// baseOf resolves a recorded entry. Removing a dir is recorded on the dir
// only, its children keep their last state.
func baseOf(base map[string]entry, abs string) entry {
	for p := abs; ; p = filepath.Dir(p) {
		if base[p].typ == "remove" {
			return entry{}
		}
		if p == filepath.Dir(p) {
			return base[abs]
		}
	}
}

// target renders what the source currently describes, by absolute path.
func (s *Store) target(ctx context.Context, managedRoots []string) (map[string]desired, error) {
	m := map[string]desired{}
	if len(managedRoots) == 0 {
		return m, nil
	}
	out, err := s.run(ctx, append([]string{"archive", "--format=tar", "--exclude=scripts"}, managedRoots...)...)
	if err != nil {
		return nil, err
	}
	for r := tar.NewReader(strings.NewReader(out)); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return m, nil
		} else if err != nil {
			return nil, err
		}
		p := filepath.Join(s.Home, h.Name)
		mode := h.FileInfo().Mode()
		switch h.Typeflag {
		case tar.TypeDir:
			m[p] = desired{newEntry("dir", "", mode), mode}
		case tar.TypeSymlink:
			m[p] = desired{newEntry("symlink", digest([]byte(h.Linkname)), mode), mode}
		default:
			b, err := io.ReadAll(r)
			if err != nil {
				return nil, err
			}
			m[p] = desired{newEntry("file", digest(b), mode), mode}
		}
	}
}

func readEntry(abs string) (entry, error) {
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, nil
	} else if err != nil {
		return entry{}, err
	}
	switch {
	case info.IsDir():
		return newEntry("dir", "", info.Mode()), nil
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(abs)
		return newEntry("symlink", digest([]byte(link)), info.Mode()), err
	}
	b, err := os.ReadFile(abs)
	return newEntry("file", digest(b), info.Mode()), err
}

// files lists every non-dir at or below abs, skipping excluded children.
func (s *Store) files(abs string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(abs, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(s.Home, p); err != nil {
			return err
		} else if p != abs && s.excluded(rel) {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !e.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

// outdated maps each path where $HOME and the source agree but the record does
// not to the record it should have, empty for none. Agreement takes the exact
// mode: a group-writable file still differs to chezmoi.
func (s *Store) outdated(base map[string]entry, target map[string]desired) (map[string]string, error) {
	out := map[string]string{}
	owned := func(p string) bool {
		rel, err := filepath.Rel(s.Home, p)
		return err == nil && s.underRoot(p) && !s.excluded(rel)
	}
	for p, t := range target {
		if !owned(p) || baseOf(base, p) == t.entry {
			continue
		}
		home, err := readEntry(p)
		if err != nil {
			return nil, err
		}
		if home != t.entry {
			continue
		}
		rec := struct {
			Type string      `json:"type"`
			Mode fs.FileMode `json:"mode,omitempty"`
			Sum  string      `json:"contentsSHA256,omitempty"`
		}{t.typ, t.mode, t.sum}
		if t.typ == "symlink" {
			rec.Mode = 0
		} else if info, err := os.Lstat(p); err != nil || info.Mode().Perm() != t.mode.Perm() {
			continue
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		out[p] = string(b)
	}
	for p, b := range base {
		if !owned(p) || out[p] != "" {
			continue
		}
		// a child's record shadowed by a removed parent is void, it must not
		// come back to life when the parent gets a new record
		if b.typ != "remove" && baseOf(base, p) == (entry{}) {
			out[p] = ""
			continue
		}
		if target[p].entry == (entry{}) {
			if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
				out[p] = ""
			}
		}
	}
	return out, nil
}

// refreshBudget keeps a large backlog from eating the caller's timeout, the
// rest is written next time.
const refreshBudget = 3 * time.Second

// refresh brings chezmoi's records up to date where both sides agree, so that
// a match made outside chezmoi becomes the next base. It is best effort, a
// failure only costs precision later. It observes everything a second time
// and writes what both passes found, so that a side changing in between is
// not recorded as agreement.
func (s *Store) refresh(ctx context.Context, managedRoots []string, records map[string]string) {
	if len(records) == 0 {
		return
	}
	base, err := s.base(ctx)
	if err != nil {
		return
	}
	target, err := s.target(ctx, managedRoots)
	if err != nil {
		return
	}
	again, err := s.outdated(base, target)
	if err != nil {
		return
	}
	var paths []string
	for p, v := range records {
		if w, ok := again[p]; ok && v == w {
			paths = append(paths, p)
		}
	}
	// deepest first, a removed dir shadows its children until it is rewritten
	sort.Sort(sort.Reverse(sort.StringSlice(paths)))
	for start, i := time.Now(), 0; i < len(paths) && time.Since(start) < refreshBudget; i++ {
		p := paths[i]
		args := []string{"state", "delete", "--bucket=entryState", "--key=" + p}
		if v := records[p]; v != "" {
			args = []string{"state", "set", "--bucket=entryState", "--key=" + p, "--value=" + v}
		}
		if _, err := s.run(ctx, args...); err != nil {
			return
		}
	}
}

func below(abs string, dirs map[string]bool) bool {
	for p := abs; p != filepath.Dir(p); p = filepath.Dir(p) {
		if dirs[p] {
			return true
		}
	}
	return false
}

// collapseStale drops paths nested under another reported path resolved
// the same way, so a dir added in the source is one line.
func collapseStale(stale []store.Stale) []store.Stale {
	sort.Slice(stale, func(i, j int) bool { return stale[i].Path < stale[j].Path })
	var out []store.Stale
	for _, c := range stale {
		nested := false
		for _, o := range out {
			nested = nested || o.Take == c.Take && o.Keep == c.Keep && o.Conflict == c.Conflict && strings.HasPrefix(c.Path, o.Path+"/")
		}
		if !nested {
			out = append(out, c)
		}
	}
	return out
}
