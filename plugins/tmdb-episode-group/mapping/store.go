package mapping

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// Exactly one Store instance per plugin process. Scope = library + local Series ID + TMDB TV ID.
type Scope struct {
	Library, Series string
	TV              int
}
type Record struct {
	Scope                      Scope
	Mode, GroupID, Fingerprint string
	Rev                        uint64
	Stale                      bool
	Ignored                    bool
}
type disk struct {
	Version int
	Items   map[string]Record
}
type Store struct {
	mu    sync.Mutex
	file  string
	items map[string]Record
}

func key(k Scope) string { b, _ := json.Marshal(k); return string(b) }
func valid(k Scope) bool { return k.Library != "" && k.Series != "" && k.TV > 0 }
func Open(dir string) (*Store, error) {
	f := filepath.Join(dir, "episode-mappings-v1.json")
	st := &Store{file: f, items: map[string]Record{}}
	b, e := os.ReadFile(f)
	if errors.Is(e, os.ErrNotExist) {
		return st, nil
	}
	if e != nil {
		return nil, e
	}
	var d disk
	bad := errors.New("映射文件损坏或版本不兼容，暂停写入")
	if json.Unmarshal(b, &d) != nil || d.Version != 1 || d.Items == nil {
		return nil, bad
	}
	for k, r := range d.Items {
		if k != key(r.Scope) || !valid(r.Scope) || r.Rev == 0 {
			return nil, bad
		}
		switch r.Mode {
		case "manual", "auto":
			if !gid.MatchString(r.GroupID) || r.Fingerprint == "" {
				return nil, bad
			}
		case "disabled", "open":
			if r.GroupID != "" {
				return nil, bad
			}
		default:
			return nil, bad
		}
	}
	st.items = d.Items
	return st, nil
}
func (s *Store) Get(k Scope) Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.items[key(k)]; ok {
		return r
	}
	return Record{Scope: k, Mode: "open"}
}

var ErrConflict = errors.New("版本已变化或手动设置优先")
var ErrReview = errors.New("候选未核实或需要管理员选择")

// Snapshot must be freshly fetched server-side. fp represents the checked structure,
// group layout and scope, never a token accepted directly from the browser.
func (s *Store) Auto(k Scope, rev uint64, snap Snapshot, fp string) error {
	d := Evaluate(snap)
	if k.TV != snap.TV || d.NeedsConfirm || d.AutoID == "" || fp == "" {
		return ErrReview
	}
	return s.change(k, rev, "auto", d.AutoID, fp)
}

// Caller verifies preview, consent, fresh membership and selected write subset.
// Partial selection is allowed, but missing episodes are never synthesized.
func (s *Store) Assign(k Scope, rev uint64, snap Snapshot, id, fp string) error {
	if k.TV != snap.TV || !snap.ListComplete || !snap.LocalComplete || fp == "" {
		return ErrReview
	}
	id, err := ParseRef(id, k.TV, snap.IDs)
	if err != nil {
		return err
	}
	g := snap.Details[id]
	idx, ok := build(k.TV, g)
	if !ok || g.ID != id {
		return ErrReview
	}
	for _, r := range snap.Rows {
		if r.Season > 0 && len(idx[r.Pos]) == 1 && !r.Range {
			return s.change(k, rev, "manual", id, fp)
		}
	}
	return ErrReview
}
func (s *Store) Unassign(k Scope, rev uint64) error   { return s.change(k, rev, "disabled", "", "") }
func (s *Store) Resume(k Scope, rev uint64) error     { return s.change(k, rev, "open", "", "") }
func (s *Store) Invalidate(k Scope, rev uint64) error { return s.change(k, rev, "stale", "", "") }

// SetIgnored is independent of selection policy. A change invalidates pending previews.
func (s *Store) SetIgnored(k Scope, rev uint64, ignored bool) error {
	if ignored {
		return s.change(k, rev, "ignore", "", "")
	}
	return s.change(k, rev, "restore", "", "")
}
func (s *Store) change(k Scope, rev uint64, mode, id, fp string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.items[key(k)]
	if !valid(k) || old.Rev != rev {
		return ErrConflict
	}
	if old.Ignored && mode != "restore" && mode != "ignore" && mode != "stale" {
		return ErrConflict
	}
	if mode == "auto" && (old.Mode == "manual" || old.Mode == "disabled") {
		return ErrConflict
	}
	if mode == "open" && old.Mode != "disabled" {
		return ErrConflict
	}
	r := Record{Scope: k, Rev: rev + 1, Mode: mode, GroupID: id, Fingerprint: fp}
	if mode == "ignore" || mode == "restore" {
		if old.Ignored == (mode == "ignore") {
			return nil
		}
		if old.Mode == "" {
			old.Mode = "open"
			old.Scope = k
		}
		r = old
		r.Ignored = mode == "ignore"
		r.Rev++
	}
	if mode == "stale" {
		if old.GroupID == "" || old.Stale {
			return nil
		}
		r = old
		r.Stale = true
		r.Rev++
	}
	if old.Ignored == r.Ignored && old.Mode == r.Mode && old.GroupID == r.GroupID && old.Fingerprint == r.Fingerprint && old.Stale == r.Stale {
		return nil
	}
	return s.save(r)
}
func (s *Store) save(r Record) error {
	next := maps.Clone(s.items)
	next[key(r.Scope)] = r
	committed, err := SaveAtomic(s.file, func(w io.Writer) error { return json.NewEncoder(w).Encode(disk{1, next}) })
	if committed {
		s.items = next
	}
	return err
}

// UpgradeFingerprint replaces a verified legacy digest without changing
// the mapping revision or invalidating existing write receipts.
func (s *Store) UpgradeFingerprint(old Record, fp string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items[key(old.Scope)] != old {
		return ErrConflict
	}
	old.Fingerprint = fp
	return s.save(old)
}

// SaveAtomic reports whether rename committed, including when directory sync fails.
func SaveAtomic(path string, encode func(io.Writer) error) (bool, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	if err = encode(f); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return false, err
	}
	df, err := os.Open(dir)
	if err != nil {
		return true, err
	}
	defer df.Close()
	return true, df.Sync()
}
