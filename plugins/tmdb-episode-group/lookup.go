package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

// Keep the search DTO out of the much larger episode inventories.
type hostSeries struct {
	ID, Name, OriginalTitle, Type, LibraryID, ParentID string
	ProductionYear                                     int
	ProviderIDs                                        map[string]string
}
type lookupResult struct {
	SeriesID   string        `json:"seriesId"`
	LibraryID  string        `json:"libraryId"`
	Name       string        `json:"name"`
	Year       int           `json:"year,omitempty"`
	TV         int           `json:"tv"`
	Scanned    bool          `json:"scanned"`
	Class      string        `json:"class,omitempty"`
	GroupID    string        `json:"groupId,omitempty"`
	Ignored    bool          `json:"ignored"`
	NeedsGroup bool          `json:"needsGroup"`
	Stale      bool          `json:"stale"`
	Written    *writeSummary `json:"written,omitempty"`
}

func (v hostSeries) tvID() int {
	n, err := strconv.Atoi(integration.TMDBID(v.ProviderIDs))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
func (v hostSeries) matches(term string) bool {
	if strings.Contains(strings.ToLower(v.Name), term) || strings.Contains(strings.ToLower(v.OriginalTitle), term) {
		return true
	}
	return term[0] >= '1' && term[0] <= '9' && strconv.Itoa(v.tvID()) == term
}
func (v virtualFolder) libraryID() string {
	if v.ItemID != "" {
		return v.ItemID
	}
	return v.ID
}

func (a *App) handleLookup(_ *sdk.Host, r *sdk.Request) *sdk.Response {
	term := strings.TrimSpace(r.Query.Get("q"))
	if term == "" || utf8.RuneCountInString(term) > 100 {
		return apiErr(400, "BAD_QUERY", "请输入 1 至 100 个字符的剧名、原名或 TMDB ID", false)
	}
	limit, _ := strconv.Atoi(r.Query.Get("limit"))
	limit = bounded(limit, 20, 50)
	cfg, tm := a.settings()
	hc, err := cfg.hostClient()
	if err != nil {
		return apiErr(400, "NOT_CONFIGURED", err.Error(), false)
	}
	ctx, cancel := context.WithTimeout(r.Context, 18*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, scanKey{}, &scanCounters{httpSlots: tm.sem})
	items, err := hc.lookup(ctx, term, limit)
	if err != nil {
		if ctx.Err() != nil {
			return apiErr(504, "TIMEOUT", "搜索 NovaEmby 媒体库超时或已取消", true)
		}
		return apiErr(502, "HOST_ERROR", "搜索 NovaEmby 媒体库失败："+err.Error(), true)
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if tm != a.tmdb {
		return apiErr(409, "CONFIG_CHANGED", "配置已变化，请重新搜索", true)
	}
	for i := range items {
		v := &items[i]
		s := a.state.Series[v.SeriesID]
		if s == nil || s.LibraryID != v.LibraryID || s.TV != v.TV {
			continue
		}
		v.Scanned = true
		v.Class, v.GroupID, v.Ignored, v.NeedsGroup, v.Stale, v.Written = s.Class, s.GroupID, s.Ignored, s.NeedsGroup, s.Stale, s.Written
	}
	return sdk.JSON(200, map[string]any{"items": items})
}

// Try one indexed query first. Some hosts ignore SearchTerm, don't index
// original titles/provider IDs, or omit library IDs. Only then walk Series
// pages, keeping no per-library index in memory.
func (hc *HostClient) lookup(ctx context.Context, query string, limit int) ([]lookupResult, error) {
	term := strings.ToLower(query)
	out := make([]lookupResult, 0, limit)
	seen := map[string]bool{}
	add := func(v hostSeries, id string) {
		if len(out) < limit && !seen[v.ID] && v.matches(term) {
			seen[v.ID] = true
			out = append(out, lookupResult{SeriesID: v.ID, LibraryID: id, TV: v.tvID(), Name: v.Name, Year: v.ProductionYear})
		}
	}
	q := url.Values{"IncludeItemTypes": {"Series"}, "Recursive": {"true"}, "Fields": {"ProviderIds,OriginalTitle,ParentId"}, "SearchTerm": {query}, "Limit": {strconv.Itoa(limit)}}
	type page struct {
		Items            []hostSeries
		TotalRecordCount *int
	}
	var hits page
	err := hc.do(ctx, "GET", "/emby/Items", q, nil, &hits)
	var transient transientHostError
	if errors.Is(err, errHostAuth) || errors.As(err, &transient) {
		return nil, err
	}
	good := err == nil && len(hits.Items) > 0 && len(hits.Items) <= limit && (hits.TotalRecordCount == nil || *hits.TotalRecordCount >= len(hits.Items))
	known := true
	for _, v := range hits.Items {
		if !v.valid() || !v.matches(term) {
			good = false
			break
		}
		if v.LibraryID == "" {
			known = false
		}
	}
	if good && known {
		for _, v := range hits.Items {
			add(v, v.LibraryID)
		}
		return out, nil
	}
	libs, err := hc.VirtualFolders(ctx)
	if err != nil {
		return nil, err
	}
	if good {
		for _, v := range hits.Items {
			id := v.LibraryID
			if id == "" {
				id, _ = parentLibrary(libs, v.ParentID)
			}
			if id == "" {
				good = false
				break
			}
			add(v, id)
		}
		if good {
			return out, nil
		}
	}
	// Reuse one local read buffer across the fallback pages.
	client := *hc
	client.scratch = new(bytes.Buffer)
	q.Del("SearchTerm")
	q.Set("Limit", "500")
	for _, lib := range libs {
		id := lib.libraryID()
		if id == "" {
			continue
		}
		q.Set("ParentId", id)
		first := ""
		for offset := 0; ; {
			q.Set("StartIndex", strconv.Itoa(offset))
			var p page
			if err := client.do(ctx, "GET", "/emby/Items", q, nil, &p); err != nil {
				return nil, err
			}
			n := len(p.Items)
			if p.Items == nil || n > 500 || n > 0 && p.Items[0].ID == first || offset >= 200000 ||
				p.TotalRecordCount != nil && (*p.TotalRecordCount < offset+n || n == 0 && offset < *p.TotalRecordCount) {
				return nil, errors.New("宿主剧目分页不完整，请重试")
			}
			if n == 0 {
				break
			}
			first = p.Items[0].ID
			for _, v := range p.Items {
				if !v.valid() {
					return nil, errors.New("NovaEmby 返回了无效的剧集条目")
				}
				add(v, id)
				if len(out) == limit {
					return out, nil
				}
			}
			offset += n
			if p.TotalRecordCount != nil && offset >= *p.TotalRecordCount || p.TotalRecordCount == nil && n < 500 {
				break
			}
		}
	}
	return out, nil
}

func (v hostSeries) valid() bool {
	return v.ID != "" && (v.Type == "" || strings.EqualFold(v.Type, "Series"))
}

func parentLibrary(libs []virtualFolder, parent string) (string, string) {
	for _, lib := range libs {
		if k := lib.libraryID(); k != "" && (k == parent || len(libs) == 1) {
			return k, lib.Name
		}
	}
	return "", ""
}

// Fetch the actual item, never a full library. An Ids-filtered membership
// query is needed only for older hosts without an explicit library ID.
func (hc *HostClient) singleTarget(ctx context.Context, id string) (scanTarget, error) {
	var v hostSeries
	if err := hc.do(ctx, "GET", "/emby/Items/"+url.PathEscape(id), url.Values{"Fields": {"ProviderIds,ParentId"}}, nil, &v); err != nil {
		return scanTarget{}, fmt.Errorf("读取目标剧集失败：%w", err)
	}
	if v.ID != id || !v.valid() {
		return scanTarget{}, errors.New("目标剧集不存在或不是剧集条目")
	}
	if v.tvID() == 0 {
		return scanTarget{}, errors.New("请先在 NovaEmby 中补全 TMDB ID")
	}
	t := scanTarget{libID: v.LibraryID, hs: seriesIdentity{ID: id, Name: v.Name, ProductionYear: v.ProductionYear}, tv: v.tvID()}
	if t.libID != "" {
		return t, nil
	}
	libs, err := hc.VirtualFolders(ctx)
	if err != nil {
		return scanTarget{}, err
	}
	t.libID, t.libName = parentLibrary(libs, v.ParentID)
	if t.libID != "" {
		return t, nil
	}
	for _, lib := range libs {
		if lib.libraryID() == "" {
			continue
		}
		q := url.Values{"Ids": {id}, "ParentId": {lib.libraryID()}, "Recursive": {"true"}, "IncludeItemTypes": {"Series"}, "Limit": {"1"}}
		var page struct{ Items []hostSeries }
		if err := hc.do(ctx, "GET", "/emby/Items", q, nil, &page); err != nil {
			return scanTarget{}, err
		}
		if len(page.Items) == 1 && page.Items[0].ID == id {
			t.libID, t.libName = lib.libraryID(), lib.Name
			return t, nil
		}
	}
	return scanTarget{}, errors.New("无法确认该剧所属的 NovaEmby 媒体库")
}

func (a *App) startSingle(req detectRequest) *sdk.Response {
	id := strings.TrimSpace(req.SeriesIDs[0])
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, ",/\\") || len(id) > 256 {
		return apiErr(400, "BAD_SERIES", "请指定有效的剧集 ID", false)
	}
	a.detectMu.Lock()
	defer a.detectMu.Unlock()
	if a.jobs.latest("single").running() {
		return apiErr(409, "BUSY", "已有单剧检测正在进行", true)
	}
	a.scanWG.Add(1)
	job := a.startJob("single", func(ctx context.Context, j *Job) {
		defer a.scanWG.Done()
		a.jobs.update(j, func(j *Job) { j.Total = 1; j.Mode = req.Mode; j.Message = "正在读取目标剧集" })
		if err := a.runSingle(ctx, j, id, req.Mode == "force"); err != nil && ctx.Err() == nil {
			a.jobs.update(j, func(j *Job) { j.Failed = 1 })
			a.jobs.fail(j, err.Error())
		}
	})
	return sdk.JSON(200, map[string]any{"started": true, "jobId": job.ID, "state": job.State, "total": 1})
}

// Single jobs share network slots and the TMDB limiter, but never open or
// supersede the bulk checkpoint. Transient failures leave the last result intact.
func (a *App) runSingle(parent context.Context, j *Job, id string, force bool) error {
	cfg, tm := a.settings()
	hc, err := cfg.hostClient()
	if err != nil {
		return err
	}
	if cfg.TMDBKey == "" {
		return errors.New("请先配置 TMDB 凭据")
	}
	defer tm.finishScan()
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	stats := &scanCounters{httpSlots: tm.sem, pause: stop}
	ctx = context.WithValue(ctx, scanKey{}, stats)
	t, err := hc.singleTarget(ctx, id)
	if err != nil {
		return err
	}
	a.jobs.update(j, func(j *Job) { j.Message = "正在检测 " + t.hs.Name + "…" })
	k := mapping.Scope{Library: t.libID, Series: id, TV: t.tv}
	rec := a.store.Get(k)
	if rec.Ignored {
		return errors.New("该剧已忽略，请先取消忽略")
	}
	s, snap, err := scanSeries(ctx, hc, tm, t.libID, t.hs, t.tv, cfg.Language, false, force)
	if cause := context.Cause(ctx); cause != nil {
		if cause == errRatePause {
			return errors.New("TMDB 限流，请在冷却结束后重新检测此剧")
		}
		if cause == errServerPause {
			return errors.New("TMDB 服务暂不可用，请稍后重新检测此剧")
		}
		return cause
	}
	if err != nil {
		return fmt.Errorf("读取该剧分集失败：%w", err)
	}
	if s.Temporary {
		return errors.New(s.Note)
	}
	s.LibraryName = t.libName
	s.ScannedAt = time.Now().Unix()
	a.mu.Lock()
	defer a.mu.Unlock()
	if tm != a.tmdb || rec != a.store.Get(k) || parent.Err() != nil {
		return errors.New("配置或映射已变化，请重新检测此剧")
	}
	if old := a.state.Series[id]; old != nil && old.scope() != k && old.GroupID != "" {
		return errors.New("该剧的媒体库或 TMDB ID 已变化，请先复核原映射")
	}
	if err := a.bindLocked(s, snap, rec); err != nil {
		return err
	}
	if _, err := a.publishScanLocked(s); err != nil {
		return err
	}
	a.rebuildEpIndexLocked()
	if err := a.persistLocked(); err != nil {
		return errors.New("单剧结果保存失败，请检查插件数据目录")
	}
	a.jobs.update(j, func(j *Job) {
		j.committed = true
		j.Checked = 1
		if s.dataIssue() {
			j.Incomplete, j.Skipped = 1, 1
			j.Message = "单剧检测完成，数据不完整：" + s.Note
			return
		}
		j.OK = 1
		j.Message = "单剧检测完成"
		if s.NeedsGroup {
			j.Found = 1
		}
	})
	return nil
}
