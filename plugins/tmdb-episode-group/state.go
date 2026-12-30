package main

import (
	"bufio"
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
	OK      int `json:"ok"`
	Skipped int `json:"skipped"`
	Images  int `json:"images"`
}

// SeriesState is the persisted scan result for one series.
type SeriesState struct {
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
	CacheDays int                     `json:"cacheDays,omitempty"` // Legacy scan preference, read only for TTL migration.
	BaseHours int                     `json:"baseHours,omitempty"`
	Version   int                     `json:"version"`
	Series    map[string]*SeriesState `json:"series"`
}

func newState() *State {
	return &State{Version: 1, Series: map[string]*SeriesState{}}
}

func stateFile(dir string) string { return filepath.Join(dir, "state-v1.json") }

func loadState(dir string) *State {
	b, err := os.ReadFile(stateFile(dir))
	if err != nil {
		return newState()
	}
	var st State
	if json.Unmarshal(b, &st) != nil || st.Version != 1 || st.Series == nil {
		return newState()
	}
	for id, s := range st.Series {
		if s == nil || id != s.SeriesID {
			delete(st.Series, id)
			continue
		}
		// v1 caches written before 1.0.2 may label a partial group as a platform hit.
		for _, c := range s.Decision.Groups {
			if info, ok := s.GroupMeta[c.ID]; ok && !c.Exact {
				info.PlatformMatch, info.PlatformName = false, ""
				s.GroupMeta[c.ID] = info
			}
		}
		if s.Decision.Groups == nil {
			s.Decision.Groups = []mapping.Candidate{}
		}
		if s.LocalCounts == nil {
			s.LocalCounts = mapping.Vector{}
		}
	}
	return &st
}

func (a *App) saveStateLocked() {
	if a.stateDir == "" || a.state == nil {
		return
	}

	if _, err := mapping.SaveAtomic(stateFile(a.stateDir), a.state.encode); err != nil && a.h != nil {
		a.h.Warn("保存扫描状态失败")
	}
}

// Stream one series at a time, keeping the v1 disk format without a
// full-library encoding buffer in the JSON encoder pool.
func (st *State) encode(out io.Writer) error {
	w := bufio.NewWriterSize(out, 64<<10)
	enc := json.NewEncoder(w)
	fmt.Fprintf(w, `{"version":%d,"baseHours":%d,"series":{`, st.Version, st.BaseHours)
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
	s.GroupID = rec.GroupID
	s.Rev = rec.Rev
	s.Stale = rec.Stale
	s.GroupName = s.GroupMeta[rec.GroupID].Name
	s.Ignored = rec.Ignored
	s.Class = classify(s)
	s.Aligned = s.Class == "aligned"
	pending := !rec.Ignored && s.GroupID == "" && mode == "open"
	s.NeedsGroup = pending && s.Class == "needs"
	s.Suspicious = pending && s.Class == "suspicious"
}

func (s *SeriesState) scope() mapping.Scope {
	return mapping.Scope{Library: s.LibraryID, Series: s.SeriesID, TV: s.TV}
}

// Only the current scope and revision may publish a scan. The caller holds a.mu.
func (a *App) publishScanLocked(s *SeriesState) (mapping.Record, error) {
	k := s.scope()
	rec := a.store.Get(k)
	review := rec.Mode == "auto" && s.Decision.AutoID != rec.GroupID
	if rec.GroupID != "" && !rec.Stale && (rec.Fingerprint != s.Fingerprint || review) {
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
	if old := a.state.Series[s.SeriesID]; old != nil && slices.Equal(old.Rows, s.Rows) {
		// Reuse the existing maps and row storage on an unchanged rescan.
		s.Rows = old.Rows
		if old.scope() == k && old.Rev == rec.Rev && old.GroupID == rec.GroupID && !rec.Stale && old.Fingerprint == s.Fingerprint && old.Source == s.Source {
			s.Written = old.Written
		}
		prev := *old
		prev.ScannedAt = s.ScannedAt
		if reflect.DeepEqual(&prev, s) {
			old.ScannedAt = s.ScannedAt
			return rec, nil
		}
	} else {
		a.indexDirty = true
	}
	cp := *s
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
	return scanSeries(ctx, hc, tm, s.LibraryID, *parent, s.TV, lang, false, true)
}

// scanSeries fetches a fresh local snapshot and TMDB candidates for one series.
// It does not write to the Store.
func scanSeries(ctx context.Context, hc *HostClient, tm *TMDBClient, libID string, hs hostItem, tv int, lang string, alignedSkip, force bool) (*SeriesState, mapping.Snapshot, error) {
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
	rows, localComplete, err := hc.ListEpisodes(ctx, hs.ID, force && stats == nil)
	if done != nil {
		<-done
	} else if err == nil {
		loadTV()
	}
	if err != nil {
		return nil, mapping.Snapshot{}, err
	}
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
		LocalComplete: localComplete,
		Rows:          rows,
		GroupMeta:     map[string]GroupInfo{},
		ScannedAt:     time.Now().Unix(),
		Mode:          "open",
		Decision:      local,
	}

	snap.Main, snap.Networks = main, networks
	s.MainCounts = snap.Main
	if tvErr != nil {
		s.Note = "TMDB 主条目获取失败：" + tvErr.Error()
	}
	if alignedSkip && local.State != "incomplete" && maps.Equal(local.Local, s.MainCounts) {
		s.Decision.State = "aligned"
	} else {
		refs, err := tm.GroupList(ctx, tv, lang, force)
		if err != nil {
			snap.ListComplete = false
			s.Note = appendNote(s.Note, "剧集组列表获取失败："+err.Error())
		}
		groups := readGroups(ctx, tm, refs, lang, force, &expiry)
		for i, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, snap, err
			}
			snap.IDs = append(snap.IDs, ref.ID)
			gd := groups[i]
			if gd.Group.ID == "" {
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
	}
	s.ListComplete = snap.ListComplete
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
			groups[i], _ = tm.Group(local, ref.ID, lang, force)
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
	ref, ok := a.epIndex[item]
	s := a.state.Series[ref.seriesID]
	if !ok || s == nil || s.LibraryID != library || s.TV != tv || ref.pos != p {
		return mapping.Record{}, false
	}
	rec := a.store.Get(s.scope())
	return rec, rec.GroupID != "" && !rec.Stale && rec.Fingerprint != "" && rec.Fingerprint == s.Fingerprint
}

// CachedGroup implements integration.Sources using TMDB only.
func (a *App) CachedGroup(ctx context.Context, rec mapping.Record, lang string) (mapping.Group, bool) {
	cfg, tm := a.settings()
	if cfg.TMDBKey == "" || rec.GroupID == "" || rec.Scope.TV <= 0 {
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
	return gd.Group, true
}

type epRef struct {
	seriesID string
	pos      mapping.Pos
}

func (a *App) rebuildEpIndexLocked() {
	if a.epIndex != nil && !a.indexDirty {
		return
	}
	a.indexDirty = false
	n := 0
	for _, s := range a.state.Series {
		n += len(s.Rows)
	}
	idx := a.epIndex
	if idx == nil || n*2 < len(idx) {
		idx = make(map[string]epRef, n)
	} else {
		clear(idx)
	}
	for _, s := range a.state.Series {
		for _, r := range s.Rows {
			if r.Range || r.Season <= 0 || r.Number <= 0 {
				continue
			}
			ref := epRef{s.SeriesID, mapping.Pos{Season: r.Season, Number: r.Number}}
			if prev, ok := idx[r.ItemID]; ok && prev != ref {
				ref = epRef{}
			}
			idx[r.ItemID] = ref
		}
	}
	a.epIndex = idx
}

var errNotConfigured = errors.New("请先配置 NovaEmby 地址与管理员 API 密钥")
