package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

// LocalRow is one local episode position stored from a host episode item.
type LocalRow struct {
	current *hostItem // transient list fields for write previews only
	ItemID  string    `json:"itemId"`
	Season  int       `json:"season"`
	Number  int       `json:"number"`
	Range   bool      `json:"range,omitempty"`
	Title   string    `json:"title,omitempty"`
	TmdbID  string    `json:"tmdbId,omitempty"`
}

type GroupInfo struct {
	NetworkID     int    `json:"networkId"`
	NetworkName   string `json:"networkName"`
	PlatformMatch bool   `json:"platformMatch"`
	PlatformName  string `json:"platformName"`
	Description   string `json:"description"`
	SpecialCount  int    `json:"specialCount"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          int    `json:"type,omitempty"`
	TypeName      string `json:"typeName,omitempty"`
	EpisodeCount  int    `json:"episodeCount,omitempty"`
	GroupCount    int    `json:"groupCount,omitempty"`
}

type writeSummary struct {
	UpToDate int `json:"upToDate,omitempty"`
	OK       int `json:"ok"`
	Skipped  int `json:"skipped"`
	Images   int `json:"images"`
}

// SeriesState is the persisted scan result for one series.
type SeriesState struct {
	Temporary     bool                 `json:"temporary,omitempty"`
	HasSpecials   bool                 `json:"hasSpecials,omitempty"`
	Ref           *seriesRef           `json:"ref,omitempty"`
	LibraryName   string               `json:"libraryName,omitempty"`
	Written       *writeSummary        `json:"written,omitempty"`
	Source        string               `json:"source,omitempty"`
	LocalStamp    string               `json:"localStamp,omitempty"`
	FreshUntil    int64                `json:"freshUntil,omitempty"`
	Warning       string               `json:"warning"`
	NeedsConfirm  bool                 `json:"needsConfirm"`
	Class         string               `json:"class"`
	Ignored       bool                 `json:"ignored"`
	LibraryID     string               `json:"libraryId"`
	SeriesID      string               `json:"seriesId"`
	TV            int                  `json:"tv"`
	Name          string               `json:"name"`
	Year          int                  `json:"year,omitempty"`
	LocalCounts   mapping.Vector       `json:"localCounts"`
	MainCounts    mapping.Vector       `json:"mainCounts,omitempty"`
	LocalComplete bool                 `json:"localComplete"`
	ListComplete  bool                 `json:"listComplete"`
	Aligned       bool                 `json:"aligned,omitempty"`
	Rows          []LocalRow           `json:"rows,omitempty"`
	Decision      mapping.Decision     `json:"decision"`
	GroupMeta     map[string]GroupInfo `json:"groupMeta,omitempty"`
	ScannedAt     int64                `json:"scannedAt"`
	Note          string               `json:"note,omitempty"`
	Mode          string               `json:"mode"`
	GroupID       string               `json:"groupId,omitempty"`
	GroupName     string               `json:"groupName,omitempty"`
	Rev           uint64               `json:"rev"`
	Stale         bool                 `json:"stale,omitempty"`
	Fingerprint   string               `json:"fingerprint,omitempty"`
	NeedsGroup    bool                 `json:"needsGroup"`
	Suspicious    bool                 `json:"suspicious"`
}

type State struct {
	loadErr   error
	ScanID    string                  `json:"scanId,omitempty"`
	Parts     int                     `json:"parts,omitempty"`
	CacheDays int                     `json:"cacheDays,omitempty"` // Legacy scan preference, read only for TTL migration.
	BaseHours int                     `json:"baseHours,omitempty"`
	Version   int                     `json:"version"`
	Series    map[string]*SeriesState `json:"series"`
}

func newState() *State {
	return &State{Version: 2, Series: map[string]*SeriesState{}}
}

func stateFile(dir string) string { return filepath.Join(dir, "state-v2.json") }

// Decode one series at a time. Reader memory is bounded by the largest
// record, including when opening older monolithic v1 snapshots.
func decodeState(r io.Reader, st *State, dir string) error {
	var legacy []*SeriesState
	dec := json.NewDecoder(bufio.NewReaderSize(r, 64<<10))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errCheckpoint
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		if key == "series" {
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				return errCheckpoint
			}
			for dec.More() {
				id, err := dec.Token()
				if err != nil {
					return err
				}
				var s SeriesState
				if err := dec.Decode(&s); err != nil {
					return err
				}
				if id == s.SeriesID {
					if needsPack(&s) {
						// Migrate large legacy files in bounded batches. Keep the
						// original snapshot untouched until a v2 save succeeds.
						s.normalizePlatforms()
						s.Class = classify(&s)
						legacy = append(legacy, &s)
						if len(legacy) == 200 {
							if err := packSeries(dir, legacy); err != nil {
								return err
							}
							legacy = legacy[:0]
						}
					}
					st.Series[s.SeriesID] = &s
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			continue
		}
		var dst any
		switch key {
		case "version":
			dst = &st.Version
		case "baseHours":
			dst = &st.BaseHours
		case "cacheDays":
			dst = &st.CacheDays
		case "scanId":
			dst = &st.ScanID
		case "parts":
			dst = &st.Parts
		default:
			dst = new(json.RawMessage)
		}
		if err := dec.Decode(dst); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	return packSeries(dir, legacy)
}
func loadState(dir string) *State {
	st := newState()
	f, err := os.Open(stateFile(dir))
	if os.IsNotExist(err) {
		f, err = os.Open(filepath.Join(dir, "state-v1.json"))
	}
	if err == nil {
		st.Version = 0
		err = decodeState(f, st, dir)
		f.Close()
		if err != nil || st.Version != 1 && st.Version != 2 {
			st.loadErr = errors.New("无法加载或迁移剧集状态，请检查数据文件和可用空间")
			return st
		}
	} else if !os.IsNotExist(err) {
		st.loadErr = err
		return st
	}
	st.Version = 2
	if c := readCheckpoint(dir); c != nil {
		if err := c.replay(dir, st); err != nil {
			st.loadErr = errCheckpoint
			return st
		}
	}
	sizes := map[string]int64{}
	for id, s := range st.Series {
		if s == nil || id != s.SeriesID {
			delete(st.Series, id)
			continue
		}
		s.normalizePlatforms()
		if s.Ref == nil && s.Decision.Groups == nil {
			s.Decision.Groups = []mapping.Candidate{}
		}
		if s.Ref != nil {
			s.Ref.check(dir, sizes)
			s.Decision.Local = nil
		}
		if maps.Equal(s.MainCounts, s.LocalCounts) {
			s.MainCounts = s.LocalCounts
		}
		if s.LocalCounts == nil {
			s.LocalCounts = mapping.Vector{}
		}
	}
	return st
}

func (s *SeriesState) normalizePlatforms() {
	// v1 caches written before 1.0.2 may label a partial group as a platform hit.
	for _, c := range s.Decision.Groups {
		if info, ok := s.GroupMeta[c.ID]; ok && !c.Exact {
			info.PlatformMatch, info.PlatformName = false, ""
			s.GroupMeta[c.ID] = info
		}
	}
}

func (a *App) saveStateLocked() {
	if a.stateDir == "" || a.state == nil {
		return
	}

	if err := a.persistLocked(); err != nil && a.h != nil {
		a.h.Warn("保存扫描状态失败")
	}
}

func (a *App) persistLocked() error {
	if a.state.loadErr != nil {
		return a.state.loadErr
	}
	if err := a.packPendingLocked(); err != nil {
		return err
	}
	_, err := mapping.SaveAtomic(stateFile(a.stateDir), a.state.encode)
	if err == nil {
		a.pruneShardsLocked()
	}
	return err
}

// Stream the summary snapshot without a full-library encoding buffer.
func (st *State) encode(out io.Writer) error {
	w := bufio.NewWriterSize(out, 64<<10)
	enc := json.NewEncoder(w)
	fmt.Fprintf(w, `{"version":%d,"baseHours":%d,"scanId":%q,"parts":%d,"series":{`, st.Version, st.BaseHours, st.ScanID, st.Parts)
	first := true
	for id, s := range st.Series {
		if !first {
			w.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(id)
		w.Write(key)
		w.WriteByte(':')
		if err := enc.Encode(s); err != nil {
			return err
		}
	}
	w.WriteString("}}")
	return w.Flush()
}

func toMappingRows(rows []LocalRow) []mapping.Local {
	out := make([]mapping.Local, 0, len(rows))
	for _, r := range rows {
		out = append(out, mapping.Local{Pos: mapping.Pos{Season: r.Season, Number: r.Number}, Title: r.Title, Range: r.Range})
	}
	return out
}

type fpGroup struct {
	ID    string  `json:"id"`
	Parts [][]int `json:"parts"` // each part: flattened [order, id, show, order, id, show...] sorted
}

type fpPayload struct {
	TV     int       `json:"tv"`
	Rows   [][3]int  `json:"rows"` // season, number, range(0/1)
	IDs    []string  `json:"ids"`
	Groups []fpGroup `json:"groups"`
}

// layoutFingerprint hashes the checked structure: local positions, candidate
// IDs and each group's layout. Titles and dates are intentionally excluded.
func layoutFingerprint(tv int, rows []LocalRow, ids []string, details map[string]mapping.Group) string {
	p := fpPayload{TV: tv}
	if len(rows) > 0 {
		p.Rows = make([][3]int, 0, len(rows))
	}
	for _, r := range rows {
		k := [3]int{r.Season, r.Number, 0}
		if r.Range {
			k[2] = 1
		}
		p.Rows = append(p.Rows, k)
	}
	sort.Slice(p.Rows, func(i, j int) bool {
		a, b := p.Rows[i], p.Rows[j]
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		if a[1] != b[1] {
			return a[1] < b[1]
		}
		return a[2] < b[2]
	})
	p.Rows = slices.Compact(p.Rows)
	p.IDs = append(p.IDs, ids...)
	sort.Strings(p.IDs)
	p.IDs = slices.Compact(p.IDs)
	for _, id := range p.IDs {
		g, ok := details[id]
		if !ok {
			continue
		}
		fg := fpGroup{ID: id}
		parts := append([]mapping.Part(nil), g.Parts...)
		sort.Slice(parts, func(i, j int) bool { return parts[i].Order < parts[j].Order })
		for _, part := range parts {
			eps := append([]mapping.Episode(nil), part.Episodes...)
			sort.Slice(eps, func(i, j int) bool {
				if eps[i].Order != eps[j].Order {
					return eps[i].Order < eps[j].Order
				}
				return eps[i].ID < eps[j].ID
			})
			flat := make([]int, 0, len(eps)*3)
			for _, e := range eps {
				flat = append(flat, e.Order, e.ID, e.Show)
			}
			fg.Parts = append(fg.Parts, flat)
		}
		p.Groups = append(p.Groups, fg)
	}
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func appendNote(note, add string) string {
	if add == "" {
		return note
	}
	if note == "" {
		return add
	}
	return note + "；" + add
}

// applyRecord mirrors the authoritative Store record into the UI state and
// computes the needs/suspicious flags.
func applyRecord(s *SeriesState, rec mapping.Record) {
	if s == nil {
		return
	}
	if rec.GroupID == "" || rec.Stale || s.GroupID != rec.GroupID || s.Rev != rec.Rev && s.Ignored == rec.Ignored || s.Fingerprint != rec.Fingerprint {
		s.Written = nil
	}
	if s.Ignored && !rec.Ignored {
		s.LocalStamp = ""
	}
	mode := rec.Mode
	if mode == "" {
		mode = "open"
	}
	s.Mode = mode
	if s.Ref == nil || s.GroupID != rec.GroupID {
		s.GroupName = s.GroupMeta[rec.GroupID].Name
	}
	s.GroupID = rec.GroupID
	s.Rev = rec.Rev
	s.Stale = rec.Stale
	s.Ignored = rec.Ignored
	if s.Ref == nil {
		s.Class = classify(s)
	}
	s.Aligned = s.Class == "aligned"
	pending := !rec.Ignored && s.GroupID == "" && mode == "open"
	s.NeedsGroup = pending && s.Class == "needs"
	s.Suspicious = pending && s.Class == "suspicious"
}

func (s *SeriesState) scope() mapping.Scope {
	return mapping.Scope{Library: s.LibraryID, Series: s.SeriesID, TV: s.TV}
}

// v2 binds only the selected group, including actual season numbers, and
// local positions. A legacy all-candidate digest can be upgraded only when
// reproduced against the previously known list.
func boundFingerprint(tv int, rows []LocalRow, g mapping.Group) string {
	h := sha256.New()
	fmt.Fprint(h, layoutFingerprint(tv, rows, []string{g.ID}, map[string]mapping.Group{g.ID: g}))
	var orders []int
	for _, p := range g.Parts {
		orders = append(orders, p.Order)
	}
	sort.Ints(orders)
	fmt.Fprint(h, orders)
	return "v2:" + hex.EncodeToString(h.Sum(nil))
}
func (s *SeriesState) dataIssue() bool {
	return !s.Ignored && !s.Temporary && s.Note != ""
}

func temporaryError(err error) bool {
	var host transientHostError
	var tm transientTMDBError
	return errors.As(err, &host) || errors.As(err, &tm) || errors.Is(err, context.DeadlineExceeded)
}

func (s *SeriesState) complete() bool {
	return s.LocalComplete && s.ListComplete && len(s.MainCounts) > 0 && s.Note == "" && !s.damaged()
}
func (a *App) bindLocked(s *SeriesState, snap mapping.Snapshot, rec mapping.Record) error {
	if !s.complete() || rec.GroupID == "" {
		return nil
	}
	g, ok := snap.Details[rec.GroupID]
	if !ok {
		return nil
	}
	fp := boundFingerprint(s.TV, s.Rows, g)
	if !strings.HasPrefix(rec.Fingerprint, "v2:") && !rec.Stale {
		old := a.state.Series[s.SeriesID]
		legacy := s.Fingerprint
		if old != nil && old.scope() == s.scope() && old.Fingerprint == rec.Fingerprint && legacy != rec.Fingerprint {
			var ids []string
			view := *old
			if err := view.loadGroups(a.stateDir); err != nil {
				return err
			}
			for _, c := range view.Decision.Groups {
				ids = append(ids, c.ID)
			}
			if len(ids) > 0 {
				legacy = layoutFingerprint(s.TV, s.Rows, ids, snap.Details)
			}
		}
		if legacy == rec.Fingerprint {
			if err := a.store.UpgradeFingerprint(rec, fp); err != nil {
				return err
			}
			if old != nil && old.Fingerprint == legacy {
				old.Fingerprint = fp
			}
		}
	}
	s.Fingerprint = fp
	return nil
}

// Only the current scope and revision may publish a scan. The caller holds a.mu.
func (a *App) publishScanLocked(s *SeriesState) (mapping.Record, error) {
	return a.publishLocked(s, false)
}

// Only commitPlan can confirm a freshly checked manual choice when an
// unrelated candidate is unavailable. A scan cannot replace a bound layout.
func (a *App) publishLocked(s *SeriesState, confirmed bool) (mapping.Record, error) {
	k := s.scope()
	rec := a.store.Get(k)
	if old := a.state.Series[s.SeriesID]; old != nil && old.scope() == k {
		if s.LibraryName == "" {
			s.LibraryName = old.LibraryName
		}
		if !s.complete() && rec.GroupID != "" && !confirmed {
			old.Note, old.Temporary, old.ListComplete = s.Note, s.Temporary, false
			old.Decision.AutoID = ""
			if old.Note == "" {
				old.Note = "本次识别数据不完整，已保留原映射"
			}
			// Refresh the alternatives without replacing the local positions,
			// selected layout, or receipt. Keep legacy upgrade evidence intact.
			if !s.Temporary && s.LocalComplete && len(s.Decision.Groups) > 0 && strings.HasPrefix(rec.Fingerprint, "v2:") {
				if rows, err := old.positions(a.stateDir); err == nil {
					old.Rows, old.Ref = rows, nil
					old.GroupMeta, old.Decision.Groups = s.GroupMeta, s.Decision.Groups
				}
			}
			return rec, nil
		}
	}
	if rec.GroupID != "" && !s.complete() {
		// A stored selection may outlive its local UI snapshot.
		s.Fingerprint = rec.Fingerprint
		if s.Note == "" {
			s.Note = "本次识别数据不完整，已保留原映射"
		}
	}
	review := rec.Mode == "auto" && s.Decision.AutoID != rec.GroupID
	if s.complete() && rec.GroupID != "" && !rec.Stale && (rec.Fingerprint != s.Fingerprint || review) {
		if err := a.store.Invalidate(k, rec.Rev); err != nil {
			return rec, err
		}
		rec = a.store.Get(k)
	}
	for i := range s.Rows {
		s.Rows[i].current = nil
		s.Rows[i].Title, s.Rows[i].TmdbID = "", "" // refreshed from the host before any preview
	}
	applyRecord(s, rec)
	if maps.Equal(s.LocalCounts, s.MainCounts) {
		s.MainCounts = s.LocalCounts
	}
	old := a.state.Series[s.SeriesID]
	cp := *s
	if old != nil && old.sameRows(s.Rows) {
		if old.scope() == k && old.Rev == rec.Rev && old.GroupID == rec.GroupID && !rec.Stale && old.Fingerprint == s.Fingerprint && old.Source == s.Source {
			s.Written = old.Written
		}
		cp.Written = s.Written
		if old.Ref != nil && old.Note == "" && !old.damaged() {
			g, err := packCandidates(s)
			if err != nil {
				return rec, err
			}
			if len(g) == old.Ref.Groups && (len(g) == 0 || bytes.Equal(old.Ref.GroupHash, digest(g))) {
				cp.Ref = old.Ref
				cp.Rows, cp.GroupMeta, cp.Decision.Groups, cp.Decision.Local = nil, nil, nil, nil
			}
		} else if old.Ref == nil {
			cp.Rows = old.Rows
		}
		prev := *old
		prev.ScannedAt = s.ScannedAt
		if reflect.DeepEqual(&prev, &cp) {
			old.ScannedAt = s.ScannedAt
			return rec, nil
		}
	} else {
		a.indexDirty = true
	}
	a.state.Series[s.SeriesID] = &cp
	return rec, nil
}

func (a *App) flushScan() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rebuildEpIndexLocked()
	a.saveStateLocked()
}

func (a *App) restoreRecords() {
	if a.h != nil {
		a.logBudget("启动", a.tmdb.budget)
	}
	for _, s := range a.state.Series {
		applyRecord(s, a.store.Get(s.scope()))
	}
}

func regular(v mapping.Vector) (mapping.Vector, int) {
	m := mapping.Vector{}
	total := 0
	for season, n := range v {
		if season > 0 && n > 0 {
			m[season] = n
			total += n
		}
	}
	return m, total
}

// Class describes structure only. Selection and visibility are independent.
func classify(s *SeriesState) string {
	local, total := regular(s.LocalCounts)
	main, _ := regular(s.MainCounts)
	if total == 0 || len(main) == 0 {
		return "unknown"
	}
	if maps.Equal(local, main) {
		return "aligned"
	}
	if s.Decision.ExactCount > 0 {
		return "needs"
	}
	subset := true
	for season, n := range local {
		if n > main[season] {
			subset = false
			break
		}
	}
	if subset {
		return "subset"
	}
	for _, g := range s.Decision.Groups {
		if g.Unavailable {
			continue
		}
		counts, sum := regular(g.Counts)
		// Ignore the values when comparing season key sets.
		if sum == total || maps.EqualFunc(counts, local, func(int, int) bool { return true }) {
			return "suspicious"
		}
	}
	return "unmatched"
}

func (s *SeriesState) matches(filter string) bool {
	switch filter {
	case "incomplete":
		return s.dataIssue()
	case "ignored":
		return s.Ignored
	case "needs":
		return !s.Ignored && s.NeedsGroup
	case "suspicious":
		return !s.Ignored && s.Suspicious
	case "configured":
		return !s.Ignored && (s.Mode == "manual" || s.Mode == "auto") && s.GroupID != ""
	default:
		return true
	}
}

func (s *SeriesState) refresh(ctx context.Context, hc *HostClient, tm *TMDBClient, lang string) (*SeriesState, mapping.Snapshot, error) {
	parent, err := hc.GetItem(ctx, s.SeriesID)
	if err != nil {
		return nil, mapping.Snapshot{}, err
	}
	if integration.TMDBID(parent.ProviderIDs) != strconv.Itoa(s.TV) {
		return nil, mapping.Snapshot{}, errors.New("剧集 TMDB ID 已改变或缺失，请重新检测")
	}
	return scanSeries(ctx, hc, tm, s.LibraryID, parent.identity(), s.TV, lang, false, true)
}

// scanSeries fetches a fresh local snapshot and TMDB candidates for one series.
// It does not write to the Store.
func scanSeries(ctx context.Context, hc *HostClient, tm *TMDBClient, libID string, hs seriesIdentity, tv int, lang string, alignedSkip, force bool) (*SeriesState, mapping.Snapshot, error) {
	// Only detection overlaps the two reads. Join the request before this
	// worker moves to another series, including on cancellation.
	expiry := time.Now().Add(tm.ttl).Unix()
	ctx = context.WithValue(ctx, expiryKey{}, &expiry)
	var main mapping.Vector
	var networks []mapping.Network
	var tvErr error
	loadTV := func() { main, networks, tvErr = tm.TV(ctx, tv, lang, force) }
	var done chan struct{}
	stats := scanStats(ctx)
	if stats != nil {
		select {
		case stats.extra <- struct{}{}:
			done = make(chan struct{})
			go func() { loadTV(); <-stats.extra; close(done) }()
		default:
		}
	}
	rows, localNote, err := hc.ListEpisodes(ctx, hs.ID, force && stats == nil)
	if done != nil {
		<-done
	} else if err == nil {
		loadTV()
	}
	if err != nil {
		if errors.Is(err, errHostAuth) || ctx.Err() != nil {
			return nil, mapping.Snapshot{}, err
		}
		localNote = "本地分集读取失败：" + err.Error()
		return &SeriesState{LibraryID: libID, SeriesID: hs.ID, TV: tv, Name: hs.Name, Year: hs.ProductionYear,
			Note: localNote, Temporary: temporaryError(err), ScannedAt: time.Now().Unix(), Source: scanSource(hc.base, lang),
			Decision: mapping.Decision{State: "incomplete"}}, mapping.Snapshot{}, nil
	}
	localComplete := localNote == ""
	if ctx.Err() != nil {
		return nil, mapping.Snapshot{}, ctx.Err()
	}
	snap := mapping.Snapshot{TV: tv, Rows: toMappingRows(rows), LocalComplete: localComplete, ListComplete: true, Details: map[string]mapping.Group{}}
	// Titles only contribute to candidate comparison, never to shape.
	for i := range snap.Rows {
		snap.Rows[i].Title = ""
	}
	local := mapping.Evaluate(snap)
	for i := range snap.Rows {
		snap.Rows[i].Title = rows[i].Title
	}
	s := &SeriesState{
		LibraryID:     libID,
		SeriesID:      hs.ID,
		TV:            tv,
		Name:          hs.Name,
		Year:          hs.ProductionYear,
		LocalCounts:   local.Local,
		Note:          localNote,
		LocalComplete: localComplete,
		Rows:          rows,
		GroupMeta:     map[string]GroupInfo{},
		ScannedAt:     time.Now().Unix(),
		Mode:          "open",
		Decision:      local,
	}

	for _, r := range rows {
		if r.Season == 0 {
			s.HasSpecials = true
			break
		}
	}
	if len(local.Local) == 0 && localComplete {
		s.Note = "本地分集异常：没有可核对的正片"
		s.LocalComplete, snap.LocalComplete = false, false
	}
	snap.Main, snap.Networks = main, networks
	s.MainCounts = snap.Main
	if tvErr != nil {
		if errors.Is(tvErr, errTMDBAuth) {
			return nil, snap, tvErr
		}
		snap.ListComplete = false
		s.Temporary = temporaryError(tvErr)
		s.Note = appendNote(s.Note, "TMDB 主条目获取失败："+tvErr.Error())
	} else if len(main) == 0 {
		s.Note = appendNote(s.Note, "TMDB 主条目缺少正片分季数据")
	}
	var detailIssue bool
	if alignedSkip && local.State != "incomplete" && maps.Equal(local.Local, s.MainCounts) {
		s.Decision.State = "aligned"
	} else {
		refs, err := tm.GroupList(ctx, tv, lang, force)
		if err != nil {
			if errors.Is(err, errTMDBAuth) {
				return nil, snap, err
			}
			snap.ListComplete = false
			s.Temporary = s.Temporary || temporaryError(err)
			s.Note = appendNote(s.Note, "剧集组列表获取失败："+err.Error())
		}
		groups := readGroups(ctx, tm, refs, lang, force, &expiry)
		var failed map[string]int
		for i, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, snap, err
			}
			snap.IDs = append(snap.IDs, ref.ID)
			gd := groups[i]
			if gd.err != nil {
				if failed == nil {
					failed = make(map[string]int)
				}
				failed[ref.ID] = i
				if errors.Is(gd.err, errTMDBAuth) {
					return nil, snap, gd.err
				}
				if temporaryError(gd.err) {
					s.Temporary = true
					snap.ListComplete = false
				}
				continue
			}
			g := gd.Group
			if g.Type == 0 {
				g.Type = ref.Type
			}
			if g.Name == "" {
				g.Name = ref.Name
			}
			if g.Network.ID == 0 {
				g.Network.ID = ref.Network.ID
			}
			if g.Network.Name == "" && g.Network.ID == ref.Network.ID {
				g.Network.Name = ref.Network.Name
			}
			if g.Description == "" {
				g.Description = ref.Description
			}
			snap.Details[ref.ID] = g
			info := GroupInfo{ID: g.ID, Name: g.Name, Type: g.Type, TypeName: groupTypeName(g.Type),
				Description: g.Description, NetworkID: g.Network.ID, NetworkName: g.Network.Name, EpisodeCount: gd.EpisodeCount, GroupCount: gd.GroupCount}
			for _, part := range g.Parts {
				if part.Order == 0 {
					info.SpecialCount += len(part.Episodes)
				}
			}
			s.GroupMeta[ref.ID] = info
		}
		s.evaluate(snap)
		// Membership can be verified even if one member cannot be loaded.
		// Keep all reasons on the candidates, but bound the resident summary.
		failures := 0
		for i := range s.Decision.Groups {
			c := &s.Decision.Groups[i]
			if !c.Unavailable {
				continue
			}
			if g, ok := snap.Details[c.ID]; ok && g.Parts != nil && len(g.Parts) == 0 {
				continue
			}
			if j, ok := failed[c.ID]; ok {
				c.Name, c.Reason = refs[j].Name, groups[j].err.Error()
			}
			failures++
			if failures > 3 {
				continue
			}
			name := c.ID
			if c.Name != "" {
				name += fmt.Sprintf("（%.100s）", c.Name)
			}
			s.Note = appendNote(s.Note, "候选组 "+name+" 详情获取失败："+c.Reason)
		}
		detailIssue = failures > 0
		if failures > 3 {
			s.Note = appendNote(s.Note, fmt.Sprintf("另有 %d 个异常组，详见候选列表", failures-3))
		}
	}
	s.ListComplete = snap.ListComplete && !detailIssue
	if s.Note != "" {
		s.Decision.AutoID = ""
	}
	s.Fingerprint = layoutFingerprint(tv, rows, snap.IDs, snap.Details)
	s.Source = scanSource(hc.base, lang)
	s.FreshUntil = expiry
	if localComplete && len(rows) > 0 {
		var stamp localStamp
		for i := range rows {
			stamp.add(rows[i])
		}
		s.LocalStamp = stamp.text()
	}
	return s, snap, ctx.Err()
}

// Only detection can borrow spare workers. Network reads still acquire tm.sem.
// Keep results in TMDB list order and never renew an earlier cache deadline.
func readGroups(ctx context.Context, tm *TMDBClient, refs []groupRef, lang string, force bool, expiry *int64) []groupData {
	groups := make([]groupData, len(refs))
	stats := scanStats(ctx)
	until := make([]int64, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		if ctx.Err() != nil {
			break
		}
		until[i] = *expiry
		read := func() {
			local := context.WithValue(ctx, expiryKey{}, &until[i])
			gd, err := tm.Group(local, ref.ID, lang, force)
			gd.err = err
			groups[i] = gd
		}
		if stats != nil && i+1 < len(refs) {
			select {
			case stats.extra <- struct{}{}:
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-stats.extra }()
					read()
				}()
				continue
			default:
			}
		}
		read()
	}
	wg.Wait()
	for _, v := range until {
		*expiry = min(*expiry, v)
	}
	return groups
}

func seasonText(v mapping.Vector) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(v)) {
		parts = append(parts, fmt.Sprintf("S%d×%d", k, v[k]))
	}
	return fmt.Sprintf("%d 季（%s）", len(v), strings.Join(parts, " · "))
}

func (s *SeriesState) evaluate(snap mapping.Snapshot) {
	d := mapping.Evaluate(snap)
	s.Decision, s.NeedsConfirm = d, d.NeedsConfirm
	s.Warning = ""
	var groups, names []string
	for _, c := range d.Groups {
		info, ok := s.GroupMeta[c.ID]
		if !ok {
			continue
		}
		info.PlatformName, info.PlatformMatch = c.PlatformName, c.PlatformName != ""
		s.GroupMeta[c.ID] = info
		if c.Exact && d.NeedsConfirm {
			kind := info.TypeName
			if info.Type == 2 {
				kind += "（绝对集序）"
			}
			groups = append(groups, "「"+c.Name+"」"+kind)
		}
	}
	if !s.NeedsConfirm {
		return
	}
	for _, n := range snap.Networks {
		if n.Name != "" {
			names = append(names, n.Name)
		}
	}
	if len(names) == 0 {
		names = append(names, "未知")
	}
	s.Warning = fmt.Sprintf("本地分季与 TMDB 主条目不一致。TMDB 主条目（%s）为 %s，本地只有 %s。匹配到的剧集组为 %s。请确认是否确实要按该剧集组刮削。",
		strings.Join(names, "、"), seasonText(snap.Main), seasonText(d.Local), strings.Join(groups, "、"))
}

// Local implements integration.Sources: it only uses local state and the
// persisted mapping, never the network.
func (a *App) Local(library, item string, tv int, p mapping.Pos) (mapping.Record, bool) {
	if a.store == nil {
		return mapping.Record{}, false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	s := a.localSeriesLocked(item, p)
	if s == nil || s.LibraryID != library || s.TV != tv {
		return mapping.Record{}, false
	}
	rec := a.store.Get(s.scope())
	return rec, rec.GroupID != "" && !rec.Stale && rec.Fingerprint != "" && rec.Fingerprint == s.Fingerprint
}

// CachedGroup implements integration.Sources using TMDB only.
func (a *App) CachedGroup(ctx context.Context, rec mapping.Record, lang string) (mapping.Group, bool) {
	cfg, tm := a.settings()
	if cfg.TMDBKey == "" || rec.GroupID == "" || rec.Scope.TV <= 0 || !strings.HasPrefix(rec.Fingerprint, "v2:") {
		return mapping.Group{}, false
	}
	if lang == "" {
		lang = cfg.Language
	}
	gd, err := tm.Group(ctx, rec.GroupID, lang, false)
	if err != nil || gd.Group.ID != rec.GroupID {
		return mapping.Group{}, false
	}
	for _, part := range gd.Group.Parts {
		for _, ep := range part.Episodes {
			if ep.Show != rec.Scope.TV {
				return mapping.Group{}, false
			}
		}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	s := a.state.Series[rec.Scope.Series]
	if tm != a.tmdb || s == nil || s.scope() != rec.Scope || rec.Stale || a.store.Get(rec.Scope) != rec || rec.Fingerprint != s.Fingerprint {
		return mapping.Group{}, false
	}
	rows, err := s.positions(a.stateDir)
	if err != nil || boundFingerprint(s.TV, rows, gd.Group) != rec.Fingerprint {
		return mapping.Group{}, false
	}
	return gd.Group, true
}

var errNotConfigured = errors.New("请先配置 NovaEmby 地址与管理员 API 密钥")
