package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

type PreviewEntry struct {
	Fill           []string `json:"fillFields"`
	Replace        []string `json:"replaceFields"`
	ItemID         string   `json:"itemId"`
	Season         int      `json:"season"`
	Number         int      `json:"number"`
	LocalName      string   `json:"localName"`
	CurrentTmdb    string   `json:"currentTmdb,omitempty"`
	TargetID       int      `json:"targetId,omitempty"`
	TargetName     string   `json:"targetName,omitempty"`
	TargetAirDate  string   `json:"targetAirDate,omitempty"`
	TargetOverview string   `json:"targetOverview,omitempty"`
	StillURL       string   `json:"stillUrl,omitempty"`
	Status         string   `json:"status"` // ok / conflict / locked / range / special
	Note           string   `json:"note,omitempty"`
	Versions       int      `json:"versions,omitempty"`
}

type Preview struct {
	Warning      string    `json:"warning"`
	NeedsConfirm bool      `json:"needsConfirm"`
	GroupMeta    GroupInfo `json:"groupMeta"`
	scope        mapping.Scope
	digest       [32]byte

	ID          string         `json:"previewId"`
	SeriesID    string         `json:"seriesId"`
	GroupID     string         `json:"groupId"`
	GroupName   string         `json:"groupName"`
	Rev         uint64         `json:"revision"`
	ExpiresAt   int64          `json:"expiresAt"`
	Entries     []PreviewEntry `json:"entries"`
	Total       int            `json:"total"`
	Writable    int            `json:"writable"`
	Skipped     int            `json:"skipped"`
	WriteMode   string         `json:"writeMode"`
	WriteStills bool           `json:"writeStills"`
}

func (a *App) getPreview(id string) *Preview {
	if id == "" {
		return nil
	}
	a.previewM.Lock()
	defer a.previewM.Unlock()
	p := a.previews[id]
	if p != nil && time.Now().Unix() >= p.ExpiresAt {
		delete(a.previews, id)
		return nil
	}
	return p
}

func (a *App) addPreview(p *Preview) {
	a.previewM.Lock()
	defer a.previewM.Unlock()
	a.expirePreviewsLocked()
	if len(a.previews) >= 50 {
		var oldest *Preview
		for _, entry := range a.previews {
			if oldest == nil || entry.ExpiresAt < oldest.ExpiresAt {
				oldest = entry
			}
		}
		delete(a.previews, oldest.ID)
	}
	// An operation keeps its own immutable reference even after cache eviction.
	a.previews[p.ID] = &Preview{ID: p.ID, scope: p.scope, digest: p.digest, SeriesID: p.SeriesID, GroupID: p.GroupID, Rev: p.Rev, ExpiresAt: p.ExpiresAt}
}

func (a *App) expirePreviewsLocked() {
	now := time.Now().Unix()
	for id, old := range a.previews {
		if now >= old.ExpiresAt {
			delete(a.previews, id)
		}
	}
}

func (a *App) getSeriesState(id string) *SeriesState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	s := a.state.Series[id]
	if s == nil {
		return nil
	}
	cp := *s
	cp.Rows = nil
	return &cp
}

func apiErr(status int, code, msg string, retryable bool) *sdk.Response {
	return sdk.JSON(status, map[string]any{"error": map[string]any{
		"code": code, "message": msg, "retryable": retryable,
	}})
}

func readBody(r *sdk.Request, v any) error {
	if len(r.Body) == 0 {
		return nil
	}
	if len(r.Body) > 1<<20 {
		return errors.New("请求体过大")
	}
	if err := json.Unmarshal(r.Body, v); err != nil {
		return errors.New("请求内容不是合法 JSON")
	}
	return nil
}

func requireAdmin(r *sdk.Request) *sdk.Response {
	if r.User == nil || !r.User.IsAdmin {
		return apiErr(http.StatusForbidden, "FORBIDDEN", "需要管理员权限", false)
	}
	return nil
}

func (a *App) routes() map[string]sdk.HandlerFunc {
	routes := map[string]sdk.HandlerFunc{
		"GET /api/tvgroup/lookup":            a.handleLookup,
		"GET /api/tvgroup/page":              a.handlePage,
		"GET /api/tvgroup/status":            a.handleStatus,
		"GET /api/tvgroup/series":            a.handleSeries,
		"POST /api/tvgroup/detect":           a.handleDetect,
		"POST /api/tvgroup/detect/stop":      a.handleDetectStop,
		"POST /api/tvgroup/preview":          a.selectionHandler("preview"),
		"POST /api/tvgroup/apply":            a.selectionHandler("apply"),
		"POST /api/tvgroup/ignore":           a.mappingAction("ignore"),
		"POST /api/tvgroup/assign":           a.selectionHandler("assign"),
		"POST /api/tvgroup/unassign":         a.mappingAction("unassign"),
		"POST /api/tvgroup/autoapply":        a.handleAutoapply,
		"POST /api/tvgroup/scrape":           a.selectionHandler("scrape"),
		"GET /api/tvgroup/jobs/{id}":         a.handleJob,
		"POST /api/tvgroup/jobs/{id}/cancel": a.handleJobCancel,
		"POST /api/tvgroup/resume-auto":      a.mappingAction("resume-auto"),
	}
	for key, handler := range routes {
		routes[key] = func(h *sdk.Host, r *sdk.Request) *sdk.Response {
			if resp := requireAdmin(r); resp != nil {
				return resp
			}
			a.enter()
			defer a.leave(false)
			return handler(h, r)
		}
	}
	return routes
}

func (a *App) handlePage(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	return sdk.Bytes(http.StatusOK, "text/html; charset=utf-8", pageHTML)
}

func (a *App) handleStatus(h *sdk.Host, r *sdk.Request) *sdk.Response {
	cfg, _ := a.settings()
	if r.Query.Get("libraries") == "1" {
		a.mu.RLock()
		missing := false
		for _, s := range a.state.Series {
			if s.LibraryID != "" && libraryLabel(s.LibraryID, s.LibraryName) != s.LibraryName {
				missing = true
				break
			}
		}
		a.mu.RUnlock()
		if missing {
			a.refreshLibraryNames(r.Context, cfg)
		}
	}
	a.mu.RLock()
	counts := map[string]int{"incomplete": 0, "total": len(a.state.Series), "aligned": 0, "needs": 0, "configured": 0, "ignored": 0, "suspicious": 0}
	type upgradeStatus struct {
		Pending int `json:"pending"`
		Review  int `json:"review"`
		Ignored int `json:"ignored"`
	}
	var upgrade upgradeStatus
	for _, s := range a.state.Series {
		if s.GroupID != "" && (s.Stale || !strings.HasPrefix(s.Fingerprint, "v2:")) {
			if rec := a.store.Get(s.scope()); rec.GroupID != "" && !strings.HasPrefix(rec.Fingerprint, "v2:") {
				switch {
				case rec.Ignored:
					upgrade.Ignored++
				case rec.Stale:
					upgrade.Review++
				default:
					upgrade.Pending++
				}
			}
		}
		for _, filter := range []string{"needs", "suspicious", "configured", "ignored"} {
			if s.matches(filter) {
				counts[filter]++
			}
		}
		if s.dataIssue() {
			counts["incomplete"]++
		}
		if s.Class == "aligned" && s.complete() && s.Decision.State != "incomplete" {
			counts["aligned"]++
		}
	}
	var resume *progress
	j := a.jobs.latest("detect")
	if !j.running() {
		if cp := readCheckpoint(a.stateDir); cp.valid(cfg) {
			resume = &cp.progress
		}
	}
	a.mu.RUnlock()
	if j == nil {
		j = &Job{}
	}
	detect := map[string]any{"message": j.Message, "incomplete": j.Incomplete, "mode": j.Mode, "reused": j.Reused, "ignored": j.Ignored, "elapsed": j.Elapsed, "failed": j.Failed, "running": j.running(), "checked": j.Checked, "total": j.Total, "found": j.Found, "jobId": j.ID, "startedAt": j.StartedAt, "finishedAt": j.FinishedAt, "error": j.Error, "state": j.State}
	return sdk.JSON(http.StatusOK, map[string]any{
		"configured":  map[string]bool{"tmdb": cfg.TMDBKey != "", "server": cfg.HostRoot != "", "host": cfg.HostKey != ""},
		"hostEnabled": cfg.HostEnabled,
		"counts":      counts,
		"upgrade":     upgrade,
		"resumable":   resume,
		"detect":      detect,
		"writeMode":   cfg.WriteMode,
		"writeStills": cfg.WriteStills,
		"language":    cfg.Language,
		"cacheHours":  cfg.CacheHours,
		"version":     h.Version(),
	})
}

func needsReview(s *SeriesState) bool {
	return s.Stale || s.GroupID == "" && (s.NeedsConfirm || s.Warning != "")
}

func (s *SeriesState) matchesQuery(filter, q string) bool {
	return s.matches(filter) && (q == "" || strings.Contains(strings.ToLower(s.Name), q) || strings.Contains(strconv.Itoa(s.TV), q) || strings.Contains(strings.ToLower(s.SeriesID), q))
}

type scopeLibrary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

const unnamedLibrary = "未命名媒体库"

func libraryLabel(id, name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == id || name == "库 "+id {
		return unnamedLibrary
	}
	return name
}

// Use both host identifiers to cover snapshots from earlier server versions.
// Persist with the next normal save, never rewrite the snapshot on a GET.
func (a *App) updateLibraryNames(hc *HostClient, libs []virtualFolder) map[string]string {
	names := make(map[string]string, len(libs))
	for _, lib := range libs {
		for _, id := range []string{lib.ItemID, lib.ID} {
			if id != "" {
				names[id] = libraryLabel(id, lib.Name)
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg.HostRoot == hc.base && a.cfg.HostKey == hc.key {
		for _, s := range a.state.Series {
			if name, ok := names[s.LibraryID]; ok {
				s.LibraryName = name
			}
		}
	}
	return names
}
func (a *App) refreshLibraryNames(ctx context.Context, cfg Config) {
	hc, err := cfg.hostClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if libs, err := hc.VirtualFolders(ctx); err == nil {
		a.updateLibraryNames(hc, libs)
	}
}

func (a *App) scanScope(ctx context.Context, filter, q string) *sdk.Response {
	cfg, _ := a.settings()
	a.refreshLibraryNames(ctx, cfg)
	a.mu.RLock()
	defer a.mu.RUnlock()
	byID := map[string]*scopeLibrary{}
	var all, filtered int
	for _, s := range a.state.Series {
		if s.Ignored {
			continue
		}
		all++
		if s.matchesQuery(filter, q) {
			filtered++
		}
		if byID[s.LibraryID] == nil {
			byID[s.LibraryID] = &scopeLibrary{ID: s.LibraryID, Name: unnamedLibrary}
		}
		if name := libraryLabel(s.LibraryID, s.LibraryName); name != unnamedLibrary {
			byID[s.LibraryID].Name = name
		}
		byID[s.LibraryID].Count++
	}
	libs := make([]*scopeLibrary, 0, len(byID))
	for _, l := range byID {
		libs = append(libs, l)
	}
	sort.Slice(libs, func(i, j int) bool { return libs[i].ID < libs[j].ID })
	return sdk.JSON(200, map[string]any{"all": all, "filtered": filtered, "libraries": libs})
}

// Freeze the confirmed selection across all pages, including for resume.
// An empty filter must never fall through to an unrestricted refresh.
func (a *App) resolveScope(r *detectRequest) bool {
	if r.Scope == "" && len(r.SeriesIDs) == 0 {
		r.Scope = "all"
		return true
	}
	if r.Scope == "" {
		r.Scope = "selected"
	}
	if r.Scope == "filter" {
		switch r.Filter {
		case "needs", "suspicious", "configured", "all", "ignored":
		default:
			return false
		}
	}
	if r.Scope == "library" && r.LibraryID == "" {
		return false
	}
	want := map[string]bool{}
	for _, id := range r.SeriesIDs {
		want[id] = true
	}
	q := strings.ToLower(strings.TrimSpace(r.Q))
	r.SeriesIDs = nil
	a.mu.RLock()
	defer a.mu.RUnlock()
	for id, s := range a.state.Series {
		if s.Ignored {
			continue
		}
		if r.Scope == "selected" && want[id] || r.Scope == "filter" && s.matchesQuery(r.Filter, q) || r.Scope == "library" && s.LibraryID == r.LibraryID || r.Scope == "all" {
			r.SeriesIDs = append(r.SeriesIDs, id)
		}
	}
	return len(r.SeriesIDs) > 0
}

func (a *App) handleSeries(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	filter := r.Query.Get("filter")

	q := strings.ToLower(strings.TrimSpace(r.Query.Get("q")))
	if r.Query.Get("scope") == "1" {
		return a.scanScope(r.Context, filter, q)
	}
	offset, _ := strconv.Atoi(r.Query.Get("offset"))
	limit, _ := strconv.Atoi(r.Query.Get("limit"))
	limit = bounded(limit, 40, 100)
	a.mu.RLock()
	var items []*SeriesState
	if id := r.Query.Get("seriesId"); filter == "all" && id != "" {
		if s := a.state.Series[id]; s != nil {
			items = append(items, s)
		}
	} else {
		items = make([]*SeriesState, 0, len(a.state.Series))
		for _, s := range a.state.Series {
			if s.matchesQuery(filter, q) {
				items = append(items, s)
			}
		}
	}
	// Sort references before slicing. Copy only the visible page under the read lock.
	pin := filter == "configured" || filter == "all" || filter == "needs"
	sort.Slice(items, func(i, j int) bool {
		if filter == "configured" && (items[i].Written == nil) != (items[j].Written == nil) {
			return items[i].Written == nil
		}
		if pin && needsReview(items[i]) != needsReview(items[j]) {
			return needsReview(items[i])
		}
		if items[i].Name != items[j].Name {
			return items[i].Name < items[j].Name
		}
		return items[i].SeriesID < items[j].SeriesID
	})
	total := len(items)
	offset = min(max(offset, 0), total)
	out := items[offset:min(total, offset+limit)]
	if filter == "incomplete" {
		type issue struct {
			ID   string `json:"seriesId"`
			Name string `json:"name"`
			Note string `json:"note"`
		}
		issues := make([]issue, len(out))
		for i, item := range out {
			issues[i] = issue{item.SeriesID, item.Name, item.Note}
		}
		a.mu.RUnlock()
		return sdk.JSON(http.StatusOK, map[string]any{"total": total, "items": issues})
	}
	for i, item := range out {
		cp := *item
		cp.LibraryName = libraryLabel(cp.LibraryID, cp.LibraryName)
		if err := cp.loadGroups(a.stateDir); err != nil || cp.damaged() {
			cp.Note = errShard.Error()
			cp.ListComplete = false
			cp.Decision.Groups = []mapping.Candidate{}
		}
		cp.Ref = nil
		cp.Rows = nil
		cp.LocalStamp, cp.Source, cp.FreshUntil = "", "", 0
		out[i] = &cp
	}
	a.mu.RUnlock()
	return sdk.JSON(http.StatusOK, map[string]any{"total": total, "items": out})
}

func (a *App) handleDetect(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	var body detectRequest
	if err := readBody(r, &body); err != nil {
		return apiErr(http.StatusBadRequest, "BAD_REQUEST", err.Error(), false)
	}
	if cfg, _ := a.settings(); !cfg.HostEnabled {
		return apiErr(http.StatusBadRequest, "NOT_CONFIGURED", errNotConfigured.Error(), false)
	}
	if body.Mode == "" {
		body.Mode = "full"
	}
	if (body.Mode != "full" && body.Mode != "force" && body.Mode != "incremental") || (body.CacheDays != 0 && !validDays(body.CacheDays)) {
		return apiErr(400, "BAD_REQUEST", "识别方式或缓存时长无效", false)
	}
	if !body.Resume && body.Scope == "" && len(body.SeriesIDs) == 1 {
		return a.startSingle(body)
	}
	if body.Resume {
		cfg, _ := a.settings()
		c := readCheckpoint(a.stateDir)
		if !c.valid(cfg) {
			return apiErr(409, "NO_PROGRESS", errCheckpoint.Error(), false)
		}
		body.Mode = c.Mode
	} else if !a.resolveScope(&body) {
		return apiErr(400, "EMPTY_SCOPE", "没有可识别的剧集，请重新选择范围", false)
	}
	j, started := a.detect(body)
	return sdk.JSON(http.StatusOK, map[string]any{"started": started, "jobId": j.ID, "state": j.State, "checked": j.Checked, "total": j.Total})
}

func (a *App) handleDetectStop(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	var body struct{ Discard bool }
	if err := readBody(r, &body); err != nil {
		return apiErr(400, "BAD_REQUEST", err.Error(), false)
	}
	a.detectMu.Lock()
	defer a.detectMu.Unlock()
	if body.Discard {
		if a.jobs.latest("detect").running() {
			return apiErr(409, "BUSY", "请先暂停当前识别", false)
		}
		a.mu.Lock()
		err := a.discardLocked(readCheckpoint(a.stateDir))
		a.mu.Unlock()
		if err != nil {
			return apiErr(500, "SAVE_ERROR", "保存识别状态失败，已保留进度", true)
		}
		return sdk.JSON(200, map[string]bool{"discarded": true})
	}
	j := a.jobs.latest("detect")
	if !j.running() {
		return sdk.JSON(http.StatusOK, map[string]any{"cancelling": false})
	}
	a.jobs.cancel(j.ID)
	return sdk.JSON(http.StatusOK, map[string]any{"cancelling": true, "jobId": j.ID})
}

func (a *App) mappingAction(action string) sdk.HandlerFunc {
	return func(_ *sdk.Host, r *sdk.Request) *sdk.Response {
		var b struct {
			SeriesID       string
			Ignored        *bool
			IncompleteOnly bool
		}
		if err := readBody(r, &b); err != nil || strings.TrimSpace(b.SeriesID) == "" {
			return apiErr(400, "BAD_REQUEST", "请指定剧集并检查请求参数", false)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		s := a.state.Series[strings.TrimSpace(b.SeriesID)]
		if s == nil {
			return apiErr(404, "NOT_FOUND", "尚未检测该剧集", false)
		}
		scope := s.scope()
		rec := a.store.Get(scope)
		var err error
		switch action {
		case "ignore":
			ignore := b.Ignored == nil || *b.Ignored
			// A scan can resolve an issue while the administrator confirms the batch.
			if b.IncompleteOnly && ignore && !s.dataIssue() {
				return apiErr(409, "CONFLICT", "该剧已不在识别不完整列表中", false)
			}
			err = a.store.SetIgnored(scope, rec.Rev, ignore)
		case "unassign":
			err = a.store.Unassign(scope, rec.Rev)
		case "resume-auto":
			err = a.store.Resume(scope, rec.Rev)
		}
		if errors.Is(err, mapping.ErrConflict) {
			return apiErr(409, "CONFLICT", "当前状态不允许该操作或版本已变化", false)
		}
		if err != nil {
			return apiErr(500, "STORE_ERROR", "保存映射失败", false)
		}
		applyRecord(s, a.store.Get(scope))
		a.saveStateLocked()
		return sdk.JSON(200, map[string]any{"seriesId": s.SeriesID, "ignored": s.Ignored, "mode": s.Mode, "groupId": s.GroupID, "rev": s.Rev})
	}
}

func (a *App) handleAutoapply(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	var body struct {
		SeriesIDs []string `json:"seriesIds"`
	}
	if err := readBody(r, &body); err != nil {
		return apiErr(http.StatusBadRequest, "BAD_REQUEST", err.Error(), false)
	}
	job, err := a.startAutoapply(body.SeriesIDs)
	if err != nil {
		status := http.StatusBadRequest
		code := "BAD_REQUEST"
		if errors.Is(err, errNotConfigured) {
			code = "NOT_CONFIGURED"
		}
		return apiErr(status, code, err.Error(), false)
	}
	return sdk.JSON(http.StatusAccepted, job)
}

func (a *App) handleJob(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	j := a.jobs.get(r.Params["id"])
	if j == nil {
		return apiErr(http.StatusNotFound, "NOT_FOUND", "任务不存在或已过期", false)
	}
	return sdk.JSON(http.StatusOK, j)
}

func (a *App) handleJobCancel(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	id := r.Params["id"]
	if !a.jobs.cancel(id) {
		return apiErr(http.StatusNotFound, "NOT_FOUND", "任务不存在或已过期", false)
	}
	return sdk.JSON(http.StatusOK, map[string]any{"cancelling": true, "jobId": id})
}
