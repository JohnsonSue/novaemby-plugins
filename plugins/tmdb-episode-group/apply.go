package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

// Preview, assign, apply and scrape share a fresh, server-owned plan. A preview ID never
// grants permission to write a different series, group, revision or layout.
type selection struct {
	SeriesID    string  `json:"seriesId"`
	GroupID     string  `json:"groupId"`
	PreviewID   string  `json:"previewId"`
	WriteMode   *string `json:"writeMode"`
	WriteStills *bool   `json:"writeStills"`
}

type selectionPlan struct {
	series   *SeriesState
	snapshot mapping.Snapshot
	preview  *Preview
	work     []scrapeWork
	skipped  int
	blocked  bool
}

type operation struct {
	request  selection
	previous *Preview
	series   *SeriesState
	rec      mapping.Record
	cfg      Config
	tm       *TMDBClient
	hc       *HostClient
	kind     string
}

func (a *App) selectionHandler(kind string) sdk.HandlerFunc {
	return func(_ *sdk.Host, r *sdk.Request) *sdk.Response { return a.selectGroup(r, kind) }
}

var stalePreview = errors.New("预览已过期、映射或分集已变化，请重新预览")
var invalidGroup = errors.New("剧集组 ID 无效或不属于当前剧集")
var invalidGroupData = errors.New("该剧集组数据异常，无法用于写回，请换一个剧集组")
var incompletePlan = errors.New("本地分集或候选数据不完整，请重新检测后再试")

func planError(err error) *sdk.Response {
	switch {
	case errors.Is(err, stalePreview), errors.Is(err, mapping.ErrConflict):
		return apiErr(409, "STALE_PREVIEW", stalePreview.Error(), false)
	case errors.Is(err, invalidGroup):
		return apiErr(400, "BAD_GROUP", err.Error(), false)
	case errors.Is(err, invalidGroupData):
		return apiErr(422, "INVALID_GROUP", err.Error(), false)
	case errors.Is(err, incompletePlan), errors.Is(err, mapping.ErrReview):
		return apiErr(422, "NOT_ASSIGNABLE", err.Error(), true)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return apiErr(504, "TIMEOUT", "校验超时或已取消", true)
	default:
		return apiErr(502, "UPSTREAM_ERROR", "读取宿主或 TMDB 数据失败，请检查配置后重试", true)
	}
}

func (a *App) selectGroup(r *sdk.Request, kind string) *sdk.Response {
	var b selection
	if err := readBody(r, &b); err != nil {
		return apiErr(400, "BAD_REQUEST", err.Error(), false)
	}
	b.SeriesID = strings.TrimSpace(b.SeriesID)
	b.GroupID = strings.TrimSpace(b.GroupID)
	if b.SeriesID == "" {
		return apiErr(400, "BAD_REQUEST", "请指定剧集", false)
	}
	cfg, tm := a.settings()
	if !cfg.HostEnabled || cfg.TMDBKey == "" {
		return apiErr(400, "NOT_CONFIGURED", "请配置宿主和 TMDB 凭据", false)
	}
	if b.WriteMode != nil {
		if *b.WriteMode != "fill" && *b.WriteMode != "replace" {
			return apiErr(400, "BAD_WRITE_MODE", "写回方式必须是 fill 或 replace", false)
		}
		cfg.WriteMode = *b.WriteMode
	}
	if b.WriteStills != nil {
		cfg.WriteStills = *b.WriteStills
	}
	s := a.getSeriesState(b.SeriesID)
	if s == nil {
		return apiErr(404, "NOT_FOUND", "尚未检测该剧集", false)
	}
	rec := a.store.Get(s.scope())
	if rec.Ignored {
		return apiErr(409, "IGNORED", "请先取消忽略", false)
	}
	if kind == "scrape" {
		if rec.GroupID == "" || rec.Stale || b.PreviewID == "" {
			return planError(stalePreview)
		}
		b.GroupID = rec.GroupID
	}
	if b.GroupID == "" {
		return planError(invalidGroup)
	}
	var pv *Preview
	if b.PreviewID != "" {
		pv = a.getPreview(b.PreviewID)
		if pv == nil || pv.scope != s.scope() || pv.SeriesID != s.SeriesID || pv.Rev != rec.Rev {
			return planError(stalePreview)
		}
		if _, err := mapping.ParseRef(b.GroupID, s.TV, []string{pv.GroupID}); err != nil {
			return planError(stalePreview)
		}
	}
	op := operation{request: b, previous: pv, series: s, rec: rec, cfg: cfg, tm: tm, hc: newHostClient(cfg.HostRoot, cfg.HostKey), kind: kind}
	if kind == "apply" || kind == "scrape" {
		return a.startWrite(&op)
	}
	ctx, cancel := context.WithTimeout(r.Context, 25*time.Second)
	defer cancel()
	plan, err := op.prepare(ctx)
	if err != nil {
		return planError(err)
	}
	if kind == "preview" {
		if _, current := a.settings(); a.store.Get(s.scope()) != rec || current != tm {
			return planError(stalePreview)
		}
		a.addPreview(plan.preview)
		return sdk.JSON(200, plan.preview)
	}
	if err = a.commitPlan(ctx, &op, plan); err != nil {
		return planError(err)
	}
	return sdk.JSON(200, map[string]any{"seriesId": s.SeriesID, "groupId": op.rec.GroupID, "groupName": plan.preview.GroupName, "mode": op.rec.Mode, "rev": op.rec.Rev})
}

func (op *operation) prepare(ctx context.Context) (*selectionPlan, error) {
	s := op.series
	fresh, snap, err := s.refresh(ctx, op.hc, op.tm, op.cfg.Language)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if len(snap.Main) == 0 || !snap.LocalComplete || !snap.ListComplete {
		return nil, incompletePlan
	}
	id, err := mapping.ParseRef(op.request.GroupID, s.TV, snap.IDs)
	if err != nil {
		return nil, invalidGroup
	}
	g, ok := snap.Details[id]
	if !ok || len(g.Parts) == 0 {
		return nil, invalidGroupData
	}
	if !mapping.ValidGroup(s.TV, g) {
		return nil, invalidGroupData
	}
	// A deterministic failure of another member does not invalidate a
	// fresh, explicit selection. Never relax the list or local checks.
	if !fresh.ListComplete {
		// A missing response used to block both write endpoints. The manual
		// selection exception only permits previewing and saving a mapping.
		if (op.kind == "apply" || op.kind == "scrape") && len(snap.Details) != len(snap.IDs) {
			return nil, errors.New("候选组详情仍有缺失，已停止写回。请补全后重新预览。")
		}
		if fresh.Temporary || !slices.ContainsFunc(fresh.Decision.Groups, func(c mapping.Candidate) bool {
			return c.ID == id && !c.Unavailable
		}) {
			return nil, incompletePlan
		}
	}
	return makePlan(fresh, snap, g, op.rec, op.cfg), nil
}

// Commit is short and serialized with detect/ignore/autoapply. Do not hold
// the state lock across network operations. The writer checks revision per item.
func (a *App) commitPlan(ctx context.Context, op *operation, p *selectionPlan) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, pv := p.series, p.preview
	k := s.scope()
	cur := a.state.Series[s.SeriesID]
	if err := ctx.Err(); err != nil {
		return err
	}
	if cur == nil || cur.scope() != k || a.tmdb != op.tm || a.store.Get(k) != op.rec || op.rec.Ignored {
		return stalePreview
	}
	if prev := op.previous; prev != nil && (prev.ExpiresAt <= time.Now().Unix() || prev.Rev != op.rec.Rev || prev.digest != pv.digest) {
		return stalePreview
	}
	if err := a.bindLocked(s, p.snapshot, op.rec); err != nil {
		return err
	}
	op.rec = a.store.Get(k)
	s.Fingerprint = boundFingerprint(s.TV, s.Rows, p.snapshot.Details[pv.GroupID])
	same := op.rec.GroupID == pv.GroupID && !op.rec.Stale && op.rec.Fingerprint == s.Fingerprint &&
		(op.rec.Mode == "manual" || s.Decision.AutoID == pv.GroupID)
	if op.kind == "scrape" && !same {
		return stalePreview
	}
	// A changed layout requires explicit administrator review, even for the same ID.
	if op.kind == "apply" && op.rec.GroupID == pv.GroupID && !same && op.previous == nil {
		return stalePreview
	}
	if op.kind == "assign" || !same {
		if err := a.store.Assign(k, op.rec.Rev, p.snapshot, pv.GroupID, s.Fingerprint); err != nil {
			if errors.Is(err, mapping.ErrReview) || errors.Is(err, mapping.ErrConflict) {
				return err
			}
			return errors.New("保存映射失败，未开始写回")
		}
		op.rec = a.store.Get(k)
	}
	if op.rec.GroupID != pv.GroupID || op.rec.Stale || op.rec.Ignored {
		return stalePreview
	}
	if _, err := a.publishLocked(s, true); err != nil {
		return err
	}
	a.rebuildEpIndexLocked()
	a.saveStateLocked()
	return nil
}

func makePlan(s *SeriesState, snap mapping.Snapshot, g mapping.Group, rec mapping.Record, cfg Config) *selectionPlan {
	now := time.Now()
	pv := &Preview{GroupMeta: s.GroupMeta[g.ID], Warning: s.Warning, NeedsConfirm: s.NeedsConfirm,
		ID: "pv-" + randomHex(12), SeriesID: s.SeriesID, GroupID: g.ID, GroupName: g.Name, Rev: rec.Rev,
		ExpiresAt: now.Add(15 * time.Minute).Unix(), WriteMode: cfg.WriteMode, WriteStills: cfg.WriteStills, scope: s.scope(), Entries: []PreviewEntry{}}
	plan := &selectionPlan{series: s, snapshot: snap, preview: pv}
	rows := append([]LocalRow(nil), s.Rows...)
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Season != b.Season {
			return a.Season < b.Season
		}
		if a.Number != b.Number {
			return a.Number < b.Number
		}
		return a.ItemID < b.ItemID
	})
	resolve := mapping.Resolver(s.TV, g)
	for i := 0; i < len(rows); {
		first := rows[i]
		end := i + 1
		for end < len(rows) && rows[end].Season == first.Season && rows[end].Number == first.Number {
			end++
		}
		versions := rows[i:end]
		i = end
		ent := plan.addPosition(versions, resolve)
		pv.Entries = append(pv.Entries, ent)
		fields := ent.Fill
		if cfg.WriteMode == "replace" {
			fields = ent.Replace
		}
		if ent.Status == "ok" && (len(fields) > 0 || cfg.WriteStills && ent.StillURL != "") {
			pv.Writable++
		}
	}
	pv.Total = len(pv.Entries)
	pv.Skipped = pv.Total - pv.Writable
	plan.skipped = len(rows) - len(plan.work)
	// Bind the short-lived preview
	// additionally to concrete local IDs, order and actual target values.
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode([]string{cfg.HostRoot, cfg.Language, boundFingerprint(s.TV, s.Rows, g), g.ID})
	_ = enc.Encode(pv.GroupMeta)
	_ = enc.Encode(pv.Warning)
	_ = enc.Encode(rows)
	_ = enc.Encode(pv.Entries)
	for _, w := range plan.work {
		_ = enc.Encode(w.row.current)
		_ = enc.Encode(w.ep)
	}
	copy(pv.digest[:], h.Sum(nil))
	return plan
}

func addFields(names []string, patch map[string]any) []string {
	for _, key := range []string{"Name", "Overview", "PremiereDate", "ProviderIds"} {
		if _, ok := patch[key]; !ok {
			continue
		}
		if !slices.Contains(names, key) {
			names = append(names, key)
		}
	}
	return names
}

func (a *App) startWrite(op *operation) *sdk.Response {
	s := op.series
	if _, busy := a.active.LoadOrStore(s.SeriesID, true); busy {
		return apiErr(409, "BUSY", "该剧已有写回任务", true)
	}
	job := a.startJob(op.kind, func(ctx context.Context, j *Job) {
		defer a.active.Delete(s.SeriesID)
		a.jobs.update(j, func(j *Job) { j.Message = "正在复核本地分集与 TMDB 候选" })
		plan, err := op.prepare(ctx)
		if err == nil {
			err = a.commitPlan(ctx, op, plan)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.jobs.fail(j, err.Error())
			return
		}
		a.jobs.update(j, func(j *Job) { j.Message = "映射已确认，正在写回" })
		a.runScrape(ctx, j, op, plan)
	})
	return sdk.JSON(202, job)
}

func (plan *selectionPlan) addPosition(versions []LocalRow, resolve func(mapping.Pos) (mapping.Episode, bool)) PreviewEntry {
	first := versions[0]
	ent := PreviewEntry{Season: first.Season, Number: first.Number, LocalName: first.Title, ItemID: first.ItemID, CurrentTmdb: first.TmdbID, Versions: len(versions)}
	ep, ok := resolve(mapping.Pos{Season: first.Season, Number: first.Number})
	switch {
	case first.Season <= 0 || first.Number <= 0:
		ent.Status = "special"
		ent.Note = "特别篇或未知集号"
	case !ok:
		ent.Status = "conflict"
		ent.Note = "位置缺失或对应多个 TMDB 集 ID"
	default:
		ent.TargetID = ep.ID
		ent.TargetName = ep.Title
		ent.TargetAirDate = ep.AirDate
		ent.TargetOverview = ep.Overview
		ent.Status = "range"
		ent.Note = "连集文件"
		for _, r := range versions {
			if r.Range {
				continue
			}
			current := r.current
			if current == nil {
				continue
			}
			if current.LockData {
				plan.blocked = true
				if ent.Status != "ok" {
					ent.Status = "locked"
					ent.Note = "条目已锁定"
				}
				continue
			}
			ent.Status = "ok"
			ent.Note = ""
			if r.TmdbID != "" && r.TmdbID != strconv.Itoa(ep.ID) {
				ent.Note = "当前 TMDB 集 ID 与目标不同"
			}
			fill, img := episodePatch(current, ep, "fill", true)
			replace, _ := episodePatch(current, ep, "replace", false)
			ent.Fill = addFields(ent.Fill, fill)
			ent.Replace = addFields(ent.Replace, replace)
			if img != "" {
				ent.StillURL = img
			}
			plan.work = append(plan.work, scrapeWork{row: r, ep: ep})
		}
	}

	return ent
}
