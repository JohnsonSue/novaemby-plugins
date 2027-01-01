package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

type JobResult struct {
	ImageStatus  string `json:"imageStatus,omitempty"`
	ImageMessage string `json:"imageMessage,omitempty"`
	SeriesID     string `json:"seriesId,omitempty"`
	Name         string `json:"name,omitempty"`
	Status       string `json:"status"`
	Message      string `json:"message,omitempty"`
	GroupID      string `json:"groupId,omitempty"`
	GroupName    string `json:"groupName,omitempty"`
}

type Job struct {
	Incomplete   int     `json:"incomplete,omitempty"`
	UpToDate     int     `json:"upToDate,omitempty"`
	Mode         string  `json:"mode,omitempty"`
	Reused       int     `json:"reused,omitempty"`
	Ignored      int     `json:"ignored,omitempty"`
	Elapsed      float64 `json:"elapsed,omitempty"`
	ImagesOK     int     `json:"imagesOk"`
	ImagesFailed int     `json:"imagesFailed"`
	ImagesTotal  int     `json:"imagesTotal"`

	ID         string      `json:"id"`
	Kind       string      `json:"kind"`
	State      string      `json:"state"` // queued / running / cancelling / done / failed / cancelled
	Message    string      `json:"message,omitempty"`
	Error      string      `json:"error,omitempty"`
	StartedAt  int64       `json:"startedAt,omitempty"`
	FinishedAt int64       `json:"finishedAt,omitempty"`
	Checked    int         `json:"checked"`
	Total      int         `json:"total"`
	OK         int         `json:"ok"`
	Skipped    int         `json:"skipped"`
	Failed     int         `json:"failed"`
	Found      int         `json:"found,omitempty"`
	Results    []JobResult `json:"results,omitempty"`

	cancel    context.CancelFunc
	committed bool
}

type JobManager struct {
	writer, images chan struct{}
	mu             sync.Mutex
	jobs           map[string]*Job
	seq            []string
}

func newJobManager() *JobManager {
	return &JobManager{jobs: map[string]*Job{}, writer: make(chan struct{}, 1), images: make(chan struct{}, 4)}
}

func (m *JobManager) start(parent context.Context, kind string, fn func(ctx context.Context, j *Job)) *Job {
	var ctx context.Context
	var cancel context.CancelFunc
	if kind == "apply" || kind == "scrape" {
		ctx, cancel = context.WithTimeout(parent, 20*time.Minute)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	j := &Job{ID: "job-" + randomHex(6), Kind: kind, State: "queued", StartedAt: time.Now().Unix(), cancel: cancel}
	m.mu.Lock()
	m.jobs[j.ID] = j
	m.seq = append(m.seq, j.ID)
	m.mu.Unlock()
	go func() {
		defer m.prune(j)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				m.update(j, func(j *Job) {
					j.State = "failed"
					j.Error = "内部错误"
					j.FinishedAt = time.Now().Unix()
				})
			}
		}()
		m.update(j, func(j *Job) {
			if j.State == "queued" {
				j.State = "running"
			}
		})
		fn(ctx, j)
		m.update(j, func(j *Job) {
			if j.running() {
				if j.committed {
					j.State = "done"
				} else if ctx.Err() == context.DeadlineExceeded {
					j.State = "failed"
					j.Message = "写回任务超时，已停止。已完成的更新会保留。"
					j.Error = j.Message
				} else if ctx.Err() != nil || j.State == "cancelling" {
					j.State = "cancelled"
					j.Message = fmt.Sprintf("已取消，已处理 %d / %d", j.Checked, j.Total)
				} else {
					j.State = "done"
				}
				j.FinishedAt = time.Now().Unix()
			}
		})
	}()
	return m.get(j.ID)
}

// Keep recent details for the final UI poll. Never evict a running job.
func (m *JobManager) prune(finished *Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	finished.cancel = nil
	// Completion order keeps slow jobs available for their first final poll.
	if i := slices.Index(m.seq, finished.ID); i >= 0 {
		m.seq = append(slices.Delete(m.seq, i, i+1), finished.ID)
	}
	completed := 0
	for i := len(m.seq) - 1; i >= 0; i-- {
		id := m.seq[i]
		j := m.jobs[id]
		if j.running() || j.cancel != nil {
			continue
		}
		completed++
		if completed > 30 {
			delete(m.jobs, id)
			m.seq = slices.Delete(m.seq, i, i+1)
		} else if completed > 5 || time.Now().Unix()-j.FinishedAt > 300 {
			j.Results = nil
		}
	}
}

func (a *App) startJob(kind string, run func(context.Context, *Job)) *Job {
	return a.jobs.start(a.rootCtx, kind, func(ctx context.Context, j *Job) {
		a.enter()
		defer a.leave(true)
		run(ctx, j)
	})
}

func (m *JobManager) update(j *Job, fn func(j *Job)) {
	m.mu.Lock()
	fn(j)
	m.mu.Unlock()
}

func cloneJob(j *Job) *Job {
	if j == nil {
		return nil
	}
	cp := *j
	cp.cancel = nil
	cp.Results = append([]JobResult(nil), j.Results...)
	return &cp
}
func (m *JobManager) get(id string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneJob(m.jobs[id])
}
func (j *Job) running() bool {
	return j != nil && (j.State == "queued" || j.State == "running" || j.State == "cancelling")
}
func (m *JobManager) latest(kind string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.seq) - 1; i >= 0; i-- {
		if j := m.jobs[m.seq[i]]; j != nil && j.Kind == kind {
			return cloneJob(j)
		}
	}
	return nil
}

func (m *JobManager) cancel(id string) bool {
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil {
		m.mu.Unlock()
		return false
	}
	if !j.committed && (j.State == "queued" || j.State == "running") {
		j.State = "cancelling"
	}
	cancel := j.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

func (m *JobManager) fail(j *Job, msg string) {
	m.update(j, func(j *Job) {
		j.State = "failed"
		j.Error = msg
		j.Message = msg
		j.FinishedAt = time.Now().Unix()
	})
}

// ───── detect ─────

type seriesIdentity struct {
	ID, Name       string
	ProductionYear int
}

type scanTarget struct {
	libName  string
	verified string
	libID    string
	hs       seriesIdentity
	tv       int
}

func (a *App) detect(req detectRequest) (*Job, bool) {
	a.detectMu.Lock()
	defer a.detectMu.Unlock()
	if j := a.jobs.latest("detect"); j.running() {
		return j, false
	}
	a.scanWG.Add(1)
	job := a.startJob("detect", func(ctx context.Context, j *Job) {
		defer a.scanWG.Done()
		a.runDetect(ctx, j, req)
	})
	return job, true
}

func (a *App) collectTargets(ctx context.Context, hc *HostClient, filter []string) ([]scanTarget, error) {
	libs, err := hc.VirtualFolders(ctx)
	if err != nil {
		return nil, err
	}
	names := a.updateLibraryNames(hc, libs)
	want := map[string]bool{}
	for _, id := range filter {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	seen := map[string]bool{}
	var out []scanTarget
	for _, lib := range libs {
		libID := lib.libraryID()
		if libID == "" {
			continue
		}
		err := hc.pages(ctx, libID, "Series", "ProviderIds", false, func(series []hostItem) error {
			for _, hs := range series {
				if seen[hs.ID] {
					continue
				}
				tv, perr := strconv.Atoi(integration.TMDBID(hs.ProviderIDs))
				if perr != nil || tv <= 0 {
					continue
				}
				if len(want) > 0 && !want[hs.ID] {
					continue
				}
				seen[hs.ID] = true
				out = append(out, scanTarget{libName: names[libID], libID: libID, hs: hs.identity(), tv: tv})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Sample process CPU per batch, without a background ticker. An unavailable
// usage counter leaves the normal worker and connection limits in effect.
func processCPU() time.Duration {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

type scanOutcome struct {
	incomplete bool
	mark
	found bool
}

func (a *App) scanOne(ctx context.Context, client *HostClient, tm *TMDBClient, cfg Config, t scanTarget, force bool) (scanOutcome, bool) {
	scope := mapping.Scope{Library: t.libID, Series: t.hs.ID, TV: t.tv}
	before := a.store.Get(scope)
	result := scanOutcome{mark: mark{ID: t.hs.ID, Rev: before.Rev, Ignored: before.Ignored}}
	if before.Ignored || t.verified != "" && before.GroupID == "" && a.verifyAligned(ctx, tm, cfg, t, before) {
		return result, true
	}
	s, snap, err := scanSeries(ctx, client, tm, t.libID, t.hs, t.tv, cfg.Language, before.GroupID == "", force)
	a.mu.Lock()
	defer a.mu.Unlock()
	if tm != a.tmdb {
		scanStats(ctx).pause(errCheckpoint)
		return result, false
	}
	cause := context.Cause(ctx)
	if cause != nil && cause != errRatePause && cause != errServerPause {
		return result, false
	}
	result.Failed = true
	if cause != nil {
		return result, true
	}
	if err != nil {
		scanStats(ctx).pause(err)
		return result, false
	}
	if a.store.Get(scope) != before {
		scanStats(ctx).pause(mapping.ErrConflict)
		return result, false
	}
	// A concurrent lookup can finish first. An aligned bulk scan skips
	// group details, so keep those just verified for the same structure.
	if before.GroupID == "" && s.Decision.State == "aligned" && s.complete() {
		old := a.state.Series[t.hs.ID]
		if old != nil && old.ScannedAt >= scanStats(ctx).started && old.scope() == scope &&
			old.Source == s.Source && old.LocalStamp == s.LocalStamp && old.Aligned && old.complete() &&
			old.hasGroups() && old.Name == s.Name && old.Year == s.Year {
			old.LibraryName = t.libName
			result.Failed = false
			return result, true
		}
	}
	s.LibraryName = t.libName
	if err := a.bindLocked(s, snap, before); err != nil {
		scanStats(ctx).pause(errCheckpoint)
		return result, false
	}
	rec, err := a.publishScanLocked(s)
	if err != nil {
		scanStats(ctx).pause(errCheckpoint)
		return result, false
	}
	result.Rev = rec.Rev
	result.Failed = s.Temporary
	result.incomplete = s.dataIssue()
	result.found = s.NeedsGroup
	return result, true
}

func (a *App) runDetect(ctx context.Context, j *Job, req detectRequest) {
	started := time.Now()
	cfg, tm := a.settings()
	hc, err := cfg.hostClient()
	if err != nil {
		a.jobs.fail(j, err.Error())
		return
	}
	cp, done, err := a.beginScan(&req, cfg, tm)
	if err != nil {
		a.jobs.fail(j, "无法读取或创建识别进度，请检查数据目录或重新识别")
		return
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	stats := &scanCounters{started: started.Unix(), pause: stop, httpSlots: tm.sem}
	ctx = context.WithValue(ctx, scanKey{}, stats)
	if a.h != nil {
		a.logBudget("识别", tm.budget)
		defer a.measureScan(started, req.Mode, stats)()
	}
	defer func() { a.jobs.update(j, func(j *Job) { j.Elapsed = time.Since(started).Seconds() }) }()
	a.jobs.update(j, func(j *Job) { j.Mode = req.Mode; j.Message = "正在核对媒体库清单" })
	tm.prepareDisk(a.stateDir)
	defer tm.finishScan()
	targets, err := a.collectTargets(ctx, hc, req.SeriesIDs)
	if err != nil || len(targets) == 0 {
		if ctx.Err() == nil {
			msg := "没有找到带 TMDB ID 的剧集"
			if err != nil {
				msg = "读取 NovaEmby 媒体库失败：" + err.Error()
			}
			a.jobs.fail(j, msg)
		}
		return
	}
	n := len(targets)
	var checked, ignored, incomplete, found, reused int
	if len(done) > 0 {
		todo := targets[:0]
		a.mu.RLock()
		for _, t := range targets {
			m, ok := done[t.hs.ID]
			old := a.state.Series[t.hs.ID]
			k := mapping.Scope{Library: t.libID, Series: t.hs.ID, TV: t.tv}
			if !ok || m.Failed || old == nil || old.damaged() || old.scope() != k || a.store.Get(k).Rev != m.Rev || old.Name != t.hs.Name || old.Year != t.hs.ProductionYear {
				todo = append(todo, t)
				continue
			}
			if m.Reused {
				reused++
				continue
			}
			checked++
			if m.Ignored {
				ignored++
			} else {
				if old.dataIssue() {
					incomplete++
				}
				if old.NeedsGroup {
					found++
				}
			}
		}
		a.mu.RUnlock()
		targets = todo
	} else if req.Mode != "force" && len(req.SeriesIDs) == 0 {
		targets = a.inventory(ctx, hc, cfg, targets, tm.ttl, req.Mode == "full")
		reused = n - len(targets)
	}
	if ctx.Err() != nil {
		return
	}
	a.jobs.update(j, func(j *Job) {
		j.Total = n - reused
		j.Reused = reused
		j.Checked = checked
		j.Ignored = ignored
		j.Incomplete = incomplete
		j.Skipped = ignored + incomplete
		j.Found = found
	})
	if a.h != nil {
		a.h.Info(fmt.Sprintf("识别 范围=%s 部数=%d 恢复=%t 已完成=%d", req.Scope, n, req.Resume, checked))
	}
	batch := stats.reused
	stats.reused = nil
	if len(targets) > 0 {
		if err := cp.commit(a, tm, j, batch); err != nil {
			a.jobs.fail(j, "无法保存识别进度")
			return
		}
	}
	batch = nil
	// Count series workers and borrowed detail workers against the same budget.
	limit := cap(tm.sem)
	workers := min(limit, len(targets))
	stats.extra = make(chan struct{}, limit)
	for range workers {
		stats.extra <- struct{}{}
	}
	ch := make(chan scanTarget)
	out := make(chan scanOutcome, 8)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-stats.extra }()
			client := *hc
			client.scratch = new(bytes.Buffer)
			for t := range ch {
				if ctx.Err() != nil {
					return
				}
				result, ok := a.scanOne(ctx, &client, tm, cfg, t, req.Mode == "force")
				if !ok {
					return
				}
				out <- result
			}
		}()
	}
	go func() {
		defer close(ch)
		budget := newPace(limit)
		for i, t := range targets {
			if i > 0 && i%16 == 0 {
				// Coalesce one short interval on a cache-only full pass. Any
				// network miss restores normal pacing. Keep the same CPU budget.
				if req.Mode != "full" || i%32 == 0 || stats.remote.count.Load() != 0 {
					if budget.pause(ctx) != nil {
						return
					}
				}
			}
			select {
			case ch <- t:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()

	last := time.Now()
	size := min(200, max(64, n/8))
	var diskErr error
	for o := range out {
		a.jobs.update(j, func(j *Job) {
			if o.Failed {
				j.Failed++
				return
			}
			j.Checked++
			if o.Ignored {
				j.Ignored++
				j.Skipped++
			}
			if o.incomplete {
				j.Incomplete++
				j.Skipped++
			}
			if o.found {
				j.Found++
			}
		})
		batch = append(batch, o.mark)
		if diskErr == nil && (len(batch) >= size || time.Since(last) >= 5*time.Second) {
			diskErr = cp.commit(a, tm, j, batch)
			if diskErr != nil {
				stop(diskErr)
			}
			batch = batch[:0]
			last = time.Now()
		}
	}
	a.mu.Lock()
	a.rebuildEpIndexLocked()
	if tm != a.tmdb {
		a.mu.Unlock()
		a.jobs.fail(j, "配置已改变，请重新识别")
		return
	}
	success := diskErr == nil && ctx.Err() == nil && j.Failed == 0 && j.Checked == j.Total
	if success {
		if cp.Parts == 0 && j.Checked > j.Ignored {
			diskErr = a.persistLocked()
		}
		if diskErr == nil {
			diskErr = a.discardLocked(cp)
		}
	}
	a.mu.Unlock()
	if !success && diskErr == nil {
		cp.Message = "识别已暂停，可继续"
		if j.Failed > 0 {
			cp.Message = fmt.Sprintf("识别已暂停，%d 部临时失败，可继续重试", j.Failed)
		}
		if cause := context.Cause(ctx); cause != nil && cause != context.Canceled && cause != context.DeadlineExceeded {
			cp.Message = cause.Error()
		}
		diskErr = cp.commit(a, tm, j, batch)
		if a.h != nil {
			a.h.Info(fmt.Sprintf("识别暂停 %s 已检查=%d/%d", cp.Message, j.Checked, j.Total))
		}
	}
	if diskErr != nil {
		a.jobs.fail(j, "保存识别进度失败，请检查数据目录")
		return
	}
	a.jobs.update(j, func(j *Job) {
		if !success {
			if cause := context.Cause(ctx); cause != nil && cause != context.Canceled && cause != context.DeadlineExceeded && cause != errRatePause && cause != errServerPause {
				j.State, j.Error, j.Message, j.FinishedAt = "failed", cp.Message, cp.Message, time.Now().Unix()
				return
			}
			if ctx.Err() == nil || context.Cause(ctx) == errRatePause || context.Cause(ctx) == errServerPause {
				j.State = "paused"
				j.Message = cp.Message
				j.FinishedAt = time.Now().Unix()
			}
			return
		}
		if j.Incomplete > 0 {
			j.Message = fmt.Sprintf("已完成，%d 部数据不完整，已跳过自动采用", j.Incomplete)
			return
		}
		if j.Total == 0 {
			j.Message = "未发现变化"
			return
		}
		j.Message = fmt.Sprintf("检查 %d 部，复用 %d 部，忽略 %d 部，失败 %d 部", j.Checked-j.Ignored, j.Reused, j.Ignored, j.Failed)
	})
}

// ───── autoapply ─────

func (a *App) startAutoapply(seriesIDs []string) (*Job, error) {
	cfg, _ := a.settings()
	hc, err := cfg.hostClient()
	if err != nil {
		return nil, err
	}
	a.mu.RLock()
	if len(seriesIDs) == 0 {
		for id, s := range a.state.Series {
			if !s.Ignored && s.Class == "needs" && (s.Mode == "open" || s.Mode == "auto") {
				seriesIDs = append(seriesIDs, id)
			}
		}
		sort.Strings(seriesIDs)
	}
	a.mu.RUnlock()
	seen := map[string]bool{}
	var ids []string
	for _, id := range seriesIDs {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("没有可自动采用的剧集")
	}
	const autoApplyLimit = 20
	if len(ids) > autoApplyLimit {
		return nil, fmt.Errorf("单次自动采用最多 %d 部剧集，请分批操作", autoApplyLimit)
	}
	job := a.startJob("autoapply", func(ctx context.Context, j *Job) {
		a.runAutoapply(ctx, j, hc, ids)
	})
	return job, nil
}

func (a *App) runAutoapply(ctx context.Context, j *Job, hc *HostClient, ids []string) {
	a.jobs.update(j, func(j *Job) { j.Total = len(ids) })
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		a.appendJobResult(j, a.autoOne(ctx, hc, id))
	}
	a.flushScan()
	a.jobs.update(j, func(j *Job) {
		j.Message = fmt.Sprintf("处理 %d 部，采用 %d，跳过 %d，失败 %d", j.Checked, j.OK, j.Skipped, j.Failed)
	})
}

func (a *App) autoOne(ctx context.Context, hc *HostClient, id string) JobResult {
	s := a.getSeriesState(id)
	res := JobResult{SeriesID: id}
	result := func(status, msg string) JobResult { res.Status = status; res.Message = msg; return res }
	if s == nil {
		return result("missing", "尚未检测该剧")
	}
	res.Name = s.Name
	k := s.scope()
	before := a.store.Get(k)
	switch {
	case before.Ignored:
		return result("ignored", "已忽略")
	case before.Mode == "manual":
		res.GroupID = before.GroupID
		return result("manual", "手动选择不会被替换")
	case before.Mode == "disabled":
		return result("disabled", "已手动取消，需先恢复自动")
	}
	cfg, tm := a.settings()
	if hc == nil || hc.base != cfg.HostRoot || hc.key != cfg.HostKey {
		return result("stale", "宿主配置已变化")
	}
	fresh, snap, err := s.refresh(ctx, hc, tm, cfg.Language)
	if err != nil {
		return result("failed", err.Error())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.state.Series[id]
	if cur == nil || cur.scope() != k || a.tmdb != tm || a.store.Get(k) != before || ctx.Err() != nil {
		return result("stale", "版本或手动状态已变化")
	}
	if err := a.bindLocked(fresh, snap, before); err != nil {
		return result("failed", "保存映射失败")
	}
	before = a.store.Get(k)
	err = mapping.ErrReview
	if fresh.complete() && classify(fresh) == "needs" && fresh.Decision.AutoID != "" {
		fresh.Fingerprint = boundFingerprint(fresh.TV, fresh.Rows, snap.Details[fresh.Decision.AutoID])
		err = a.store.Auto(k, before.Rev, snap, fresh.Fingerprint)
	}
	rec, saveErr := a.publishScanLocked(fresh)
	if saveErr != nil || (err != nil && !errors.Is(err, mapping.ErrReview)) {
		return result("failed", "保存映射失败")
	}
	res.GroupID = rec.GroupID
	res.GroupName = fresh.GroupName
	switch {
	case err == nil && rec == before:
		return result("unchanged", "映射未变化")
	case err == nil:
		return result("applied", "已保存全季匹配的剧集组："+res.GroupName)
	case fresh.NeedsConfirm:
		return result("needs_confirm", fresh.Warning)
	case fresh.Decision.State == "ambiguous":
		return result("ambiguous", "多个全季匹配组，需手动选择")
	case fresh.Decision.State == "incomplete":
		return result("incomplete", "候选或本地数据不完整")
	default:
		return result("no_exact", "无需自动采用，或没有全季完全匹配的组")
	}
}

func (a *App) appendJobResult(j *Job, res JobResult) {
	a.jobs.update(j, func(j *Job) {
		j.Checked++
		switch res.Status {
		case "applied", "ok":
			j.OK++
		case "failed":
			j.Failed++
		default:
			j.Skipped++
		}
		if len(j.Results) < 500 {
			j.Results = append(j.Results, res)
		}
	})
}

// ───── scrape ─────

type scrapeWork struct {
	row LocalRow
	ep  mapping.Episode
}

func (a *App) runScrape(ctx context.Context, j *Job, op *operation, plan *selectionPlan) {
	a.jobs.update(j, func(j *Job) {
		j.Total = len(plan.work) + plan.skipped
		j.Skipped, j.Checked = plan.skipped, plan.skipped
		j.Message = "正在写回分集元数据"
	})
	var images []int
	blocked := plan.blocked
	for i, w := range plan.work {
		if ctx.Err() != nil {
			return
		}
		status, msg, still, protected := a.updateEpisode(ctx, op, w)
		if ctx.Err() != nil {
			return
		}
		blocked = blocked || protected
		if status == "stale" {
			a.jobs.fail(j, msg)
			return
		}
		res := JobResult{SeriesID: plan.series.SeriesID, Name: plan.series.Name, Status: status,
			Message: fmt.Sprintf("S%02dE%02d %s", w.row.Season, w.row.Number, msg)}
		if still {
			images = append(images, i)
			res.ImageStatus = "pending"
		}
		a.appendJobResult(j, res)
	}
	if len(images) > 0 {
		a.jobs.update(j, func(j *Job) { j.ImagesTotal = len(images); j.Message = "正在下载分集剧照" })
		a.downloadStills(ctx, j, op, plan.work, images)
	}
	a.jobs.update(j, func(j *Job) {
		j.Message = fmt.Sprintf("文字成功 %d，跳过 %d，失败 %d。剧照成功 %d，未下载 %d", j.OK, j.Skipped, j.Failed, j.ImagesOK, j.ImagesFailed)
	})
	// Persist a receipt only for the mapping actually checked and written.
	if j.Failed+j.ImagesFailed != 0 || j.Checked != j.Total || j.ImagesOK != j.ImagesTotal || len(plan.work) == 0 || blocked {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state.Series[plan.series.SeriesID]
	if ctx.Err() == nil && s != nil && s.scope() == plan.series.scope() && a.tmdb == op.tm && a.store.Get(s.scope()) == op.rec &&
		s.Rev == op.rec.Rev && !s.Stale && !s.Ignored && s.GroupID != "" && s.Fingerprint == plan.series.Fingerprint && s.Source == plan.series.Source {
		a.jobs.update(j, func(j *Job) {
			if ctx.Err() != nil || j.State == "cancelling" {
				return
			}
			if j.OK+j.ImagesOK == 0 {
				j.UpToDate = len(plan.work)
				j.Message = fmt.Sprintf("全部 %d 集已是最新，无需更新", j.UpToDate)
			}
			s.Written = &writeSummary{OK: j.OK, Skipped: j.Skipped, Images: j.ImagesOK, UpToDate: j.UpToDate}
			// A cancellation accepted before this point precludes the receipt.
			j.committed = true
		})
		if j.committed {
			a.saveStateLocked()
		}
	}
}

// The global image slots are independent of the metadata writer. Each worker
// updates only its own result, under the same lock used by polling snapshots.
func (a *App) downloadStills(ctx context.Context, j *Job, op *operation, work []scrapeWork, images []int) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, i := range images {
		select {
		case <-ctx.Done():
			return
		case a.jobs.images <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-a.jobs.images }()
			w := work[i]
			err := op.hc.DownloadRemoteImage(ctx, w.row.ItemID, w.ep.Still, func() error {
				cur, err := a.currentItem(ctx, op, w.row)
				if err != nil {
					return err
				}
				if !canSetImage(cur) {
					return errors.New("剧照已锁定")
				}
				return nil
			})
			if ctx.Err() != nil {
				return
			}
			a.jobs.update(j, func(j *Job) {
				status, msg := "ok", "剧照已更新"
				if err != nil {
					j.ImagesFailed++
					status, msg = "failed", err.Error()
				} else {
					j.ImagesOK++
				}
				if i < len(j.Results) {
					j.Results[i].ImageStatus, j.Results[i].ImageMessage = status, msg
				}
			})
		}()
	}
}

func validDate(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

const noUpdate = "无需更新"

var errItemChanged = errors.New("条目锁定或位置已变化，跳过更新")

func (a *App) currentItem(ctx context.Context, op *operation, row LocalRow) (*hostItem, error) {
	if cfg, _ := a.settings(); cfg.HostRoot != op.cfg.HostRoot || cfg.HostKey != op.cfg.HostKey || a.store.Get(op.rec.Scope) != op.rec {
		return nil, stalePreview
	}
	cur, err := op.hc.GetItem(ctx, row.ItemID)
	if err != nil {
		return nil, err
	}
	if cur.LockData || (cur.SeriesID != "" && cur.SeriesID != op.rec.Scope.Series) ||
		(cur.SeasonNumber != nil && *cur.SeasonNumber != row.Season) ||
		(cur.EpisodeNum != nil && *cur.EpisodeNum != row.Number) ||
		(cur.IndexEnd != nil && *cur.IndexEnd != row.Number) {
		return nil, errItemChanged
	}
	if a.store.Get(op.rec.Scope) != op.rec {
		return nil, stalePreview
	}
	return cur, ctx.Err()
}

func (a *App) updateEpisode(ctx context.Context, op *operation, w scrapeWork) (string, string, bool, bool) {
	select {
	case <-ctx.Done():
		return "skipped", "已停止", false, true
	case a.jobs.writer <- struct{}{}:
		defer func() { <-a.jobs.writer }()
	}
	cur, err := a.currentItem(ctx, op, w.row)
	switch err {
	case stalePreview:
		return "stale", "映射或宿主配置变化，停止写回", false, true
	case errItemChanged:
		return "skipped", err.Error(), false, true
	case nil:
	default:
		return "failed", err.Error(), false, true
	}
	patch, img := episodePatch(cur, w.ep, op.cfg.WriteMode, op.cfg.WriteStills)
	blocked := false
	if len(cur.LockedFields) > 0 {
		unlocked := *cur
		unlocked.LockedFields = nil
		want, picture := episodePatch(&unlocked, w.ep, op.cfg.WriteMode, op.cfg.WriteStills)
		blocked = len(want) > len(patch) || picture != img
	}
	if len(patch) == 0 {
		if blocked {
			return "skipped", "需要更新的字段已锁定", img != "", true
		}
		return "skipped", noUpdate, img != "", false
	}
	if err := op.hc.UpdateItem(ctx, w.row.ItemID, patch); err != nil {
		if errors.Is(err, errWriteForbidden) {
			return "skipped", err.Error(), false, true
		}
		return "failed", err.Error(), false, true
	}
	back, err := op.hc.GetItem(ctx, w.row.ItemID)
	if err != nil {
		return "failed", "写回后回读失败", false, true
	}
	_, providerChanged := patch["ProviderIds"]
	if v, ok := patch["Name"].(string); ok && back.Name != v {
		return "failed", "回读名称不一致", false, true
	}
	if v, ok := patch["Overview"].(string); ok && back.Overview != v {
		return "failed", "回读简介不一致", false, true
	}
	if v, ok := patch["PremiereDate"].(string); ok {
		bd := back.PremiereDate
		if len(bd) > 10 {
			bd = bd[:10]
		}
		if bd != v {
			return "failed", "回读播出日期不一致", false, true
		}
	}
	if providerChanged && integration.TMDBID(back.ProviderIDs) != strconv.Itoa(w.ep.ID) {
		return "failed", "回读 TMDB 集 ID 不一致", false, true
	}
	if blocked {
		return "ok", "已更新部分字段，其余字段已锁定", img != "", true
	}
	return "ok", "已更新", img != "", false
}

func canSetImage(cur *hostItem) bool {
	for _, f := range cur.LockedFields {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case "images", "primary":
			return false
		}
	}
	return !cur.LockData
}

func episodePatch(cur *hostItem, ep mapping.Episode, mode string, stills bool) (map[string]any, string) {
	if cur.LockData {
		return nil, ""
	}
	locked := map[string]bool{}
	for _, f := range cur.LockedFields {
		locked[strings.ToLower(strings.TrimSpace(f))] = true
	}
	replace := mode == "replace"
	patch := map[string]any{}

	if t := strings.TrimSpace(ep.Title); t != "" && cur.Name != t && (replace || strings.TrimSpace(cur.Name) == "") && !locked["name"] {
		patch["Name"] = t
	}
	if o := strings.TrimSpace(ep.Overview); o != "" && cur.Overview != o && (replace || strings.TrimSpace(cur.Overview) == "") && !locked["overview"] {
		patch["Overview"] = o
	}
	if validDate(ep.AirDate) {
		curDate := cur.PremiereDate
		if len(curDate) > 10 {
			curDate = curDate[:10]
		}
		if curDate != ep.AirDate && (replace || strings.TrimSpace(cur.PremiereDate) == "") && !locked["premieredate"] {
			patch["PremiereDate"] = ep.AirDate
		}
	}
	wantID := ""
	if ep.ID > 0 {
		wantID = strconv.Itoa(ep.ID)
	}
	curTmdb := integration.TMDBID(cur.ProviderIDs)

	if wantID != "" && curTmdb != wantID && (replace || curTmdb == "") && !locked["providerids"] {
		merged := map[string]string{"Tmdb": wantID}
		for k, v := range cur.ProviderIDs {
			if !strings.EqualFold(k, "Tmdb") {
				merged[k] = v
			}
		}
		patch["ProviderIds"] = merged
	}

	imageURL := ""
	if stills && canSetImage(cur) {
		imageURL = integration.StillURL(ep.Still)
	}
	return patch, imageURL
}
