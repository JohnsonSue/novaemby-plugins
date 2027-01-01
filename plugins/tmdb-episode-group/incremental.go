package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

// Commutative across pages and sort orders. Host item IDs are checked for
// duplicates by pages. Each range position is a distinct local row.
type localStamp [32]byte

func (d *localStamp) add(r LocalRow) {
	// Length-prefix the strings. Most rows fit entirely on the stack.
	var buf [192]byte
	line := binary.AppendVarint(buf[:0], int64(r.Season))
	line = binary.AppendVarint(line, int64(r.Number))
	if r.Range {
		line = append(line, 1)
	} else {
		line = append(line, 0)
	}
	for _, v := range [...]string{r.ItemID, r.Title, r.TmdbID} {
		line = binary.AppendUvarint(line, uint64(len(v)))
		line = append(line, v...)
	}
	h := sha256.Sum256(line)
	for i, b := range h {
		d[i] ^= b
	}
}

func (d localStamp) text() string { return hex.EncodeToString(d[:]) }

func scanSource(root, lang string) string {
	sum := sha256.Sum256([]byte(root + "\n" + lang))
	return hex.EncodeToString(sum[:12])
}

func validDays(d int) bool { return d == 1 || d == 3 || d == 7 }

type detectRequest struct {
	Resume    bool     `json:"resume,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	LibraryID string   `json:"libraryId,omitempty"`
	Filter    string   `json:"filter,omitempty"`
	Q         string   `json:"q,omitempty"`
	SeriesIDs []string `json:"seriesIds"`
	Mode      string   `json:"mode"`
	CacheDays int      `json:"cacheDays"` // Accept older pages without overriding the server setting.
}

// Wait only between batches. Account for CPU time spent in the Go process,
// not the time waiting for the network. No background timer or busy loop.
type pace struct {
	cpu    time.Duration
	at     time.Time
	factor time.Duration
}

func newPace(_ int) pace {
	// Use the same single-core budget at every worker tier. Leave room
	// under 8% for setup and the last batch outside the pacing loop.
	return pace{cpu: processCPU(), at: time.Now(), factor: 14}
}
func (p *pace) pause(ctx context.Context) error {
	now := processCPU()
	p.at = p.at.Add((now - p.cpu) * p.factor)
	p.cpu = now
	if d := time.Until(p.at); d > 0 {
		if err := waitFor(ctx, d); err != nil {
			return err
		}
		p.at = time.Now()
	} else if d < -500*time.Millisecond {
		p.at = time.Now().Add(-500 * time.Millisecond)
	}
	return ctx.Err()
}

// Read a library in bounded pages only if some previous scans can be reused.
// Missing SeriesId, incomplete pagination or host incompatibility means a
// normal per-series scan. Never reuse a partial inventory.
func (a *App) inventory(ctx context.Context, hc *HostClient, cfg Config, targets []scanTarget, ttl time.Duration, full bool) []scanTarget {
	source := scanSource(hc.base, cfg.Language)
	now := time.Now()
	eligible := 0
	byLibrary := map[string]map[string]*localStamp{}
	a.mu.RLock()
	for _, t := range targets {
		s := a.state.Series[t.hs.ID]
		if s == nil || s.Ignored || s.LibraryID != t.libID || s.TV != t.tv || s.Name != t.hs.Name || s.Year != t.hs.ProductionYear ||
			s.LocalStamp == "" || s.GroupID != "" && !strings.HasPrefix(s.Fingerprint, "v2:") || s.Source != source || s.FreshUntil <= now.Unix() || s.ScannedAt > now.Unix() || now.Sub(time.Unix(s.ScannedAt, 0)) >= ttl ||
			!s.complete() || s.Decision.State == "incomplete" || needsReview(s) {
			continue
		}
		if full && (!s.Aligned || s.GroupID != "" || s.Decision.State != "aligned" || s.hasGroups()) {
			continue
		}
		eligible++
		if byLibrary[t.libID] == nil {
			byLibrary[t.libID] = map[string]*localStamp{}
		}
		byLibrary[t.libID][t.hs.ID] = new(localStamp)
	}
	a.mu.RUnlock()
	// Cold scans already overlap local and remote requests. Avoid an extra
	// bulk pass unless most checks can use the existing local inventory.
	if full && (eligible < 16 || eligible*2 < len(targets)) {
		return targets
	}
	budget := newPace(cap(scanStats(ctx).httpSlots))
	for lib, stamps := range byLibrary {
		err := hc.pages(ctx, lib, "Episode", episodeFields, true, func(items []hostItem) error {
			var buf [1]LocalRow
			for i := range items {
				id := items[i].SeriesID
				if id == "" {
					return errors.New("缺少分集所属剧集")
				}
				if d := stamps[id]; d != nil {
					rows, ok := episodeRows(buf[:0], items[i:i+1], false)
					if !ok {
						delete(stamps, id)
						continue
					}
					for _, r := range rows {
						d.add(r)
					}
				}
			}
			return budget.pause(ctx)
		})
		if err != nil {
			delete(byLibrary, lib)
			if stats := scanStats(ctx); stats != nil {
				stats.fallback.Add(1)
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
	out := targets[:0]
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, t := range targets {
		d := byLibrary[t.libID][t.hs.ID]
		old := a.state.Series[t.hs.ID]
		if d != nil && old != nil && old.complete() && old.LocalStamp == d.text() && !old.Ignored && !needsReview(old) && old.FreshUntil > time.Now().Unix() {
			if !full {
				if stats := scanStats(ctx); stats != nil {
					stats.reused = append(stats.reused, mark{ID: t.hs.ID, Rev: old.Rev, Reused: true})
				}
				continue
			}
			t.verified = old.LocalStamp
		}
		out = append(out, t)
	}
	return out
}

// A full scan still checks the TMDB main entry for every non-ignored show.
// A changed main entry or revision falls back to normal group evaluation.
func (a *App) verifyAligned(ctx context.Context, tm *TMDBClient, cfg Config, t scanTarget, before mapping.Record) bool {
	expiry := time.Now().Add(tm.ttl).Unix()
	main, _, err := tm.TV(context.WithValue(ctx, expiryKey{}, &expiry), t.tv, cfg.Language, false)
	if err != nil || len(main) == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state.Series[t.hs.ID]
	if ctx.Err() != nil || tm != a.tmdb || s == nil || s.LibraryID != t.libID || s.TV != t.tv || s.LocalStamp != t.verified || !s.Aligned ||
		s.GroupID != "" || s.Ignored || needsReview(s) || !s.complete() || !maps.Equal(main, s.LocalCounts) || a.store.Get(s.scope()) != before {
		return false
	}
	if t.libName != "" {
		s.LibraryName = t.libName
	}
	s.ScannedAt, s.FreshUntil = time.Now().Unix(), expiry
	return true
}

type scanKey struct{}
type requestStats struct{ count, nanos atomic.Int64 }
type scanCounters struct {
	responseBuffers                                sync.Pool
	started                                        int64
	reused                                         []mark
	pause                                          context.CancelCauseFunc
	tv, lists, details, english, limited, failures atomic.Int64
	extra, httpSlots                               chan struct{}
	host, remote                                   requestStats
	ram, disk, retries, fallback                   atomic.Int64
}

func scanStats(ctx context.Context) *scanCounters {
	st, _ := ctx.Value(scanKey{}).(*scanCounters)
	return st
}
func (r *requestStats) add(start time.Time) { r.nanos.Add(int64(time.Since(start))); r.count.Add(1) }
func (r *requestStats) meanMS() float64 {
	return float64(r.nanos.Load()) / float64(max(1, r.count.Load())) / 1e6
}

func (a *App) logBudget(stage string, b cpuBudget) {
	a.h.Info(fmt.Sprintf("%s availableCores=%g effectiveCores=%g 实际并发=%d", stage, b.available, b.effective, b.limit))
}

// Linux RSS and process CPU, sampled only while a detection job is active.
func (a *App) measureScan(start time.Time, mode string, stats *scanCounters) func() {
	rss := func() float64 {
		b, err := os.ReadFile("/proc/self/statm")
		var size, resident int64
		if err != nil {
			return -1
		}
		if _, err = fmt.Sscan(string(b), &size, &resident); err != nil {
			return -1
		}
		return float64(resident*int64(os.Getpagesize())) / (1 << 20)
	}
	initial, cpu := rss(), processCPU()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(2 * time.Second)
		defer timer.Stop()
		prev, last, peakRSS, peakCPU := start, cpu, initial, 0.0
		for {
			select {
			case <-timer.C:
				now, used := time.Now(), processCPU()
				peakCPU = max(peakCPU, 100*float64(used-last)/float64(now.Sub(prev)))
				peakRSS = max(peakRSS, rss())
				prev, last = now, used
			case <-stop:
				elapsed := time.Since(start)
				avg := 100 * float64(processCPU()-cpu) / float64(elapsed)
				a.h.Info(fmt.Sprintf("TMDB 请求 TV=%d 剧集组列表=%d 组详情=%d 英文回退=%d HTTP429=%d", stats.tv.Load(), stats.lists.Load(), stats.details.Load(), stats.english.Load(), stats.limited.Load()))
				a.h.Info(fmt.Sprintf("识别请求 宿主 %d 次均值 %.1fms TMDB %d 次均值 %.1fms 重试 %d 内存命中 %d 磁盘命中 %d 整库分页回退 %d", stats.host.count.Load(), stats.host.meanMS(), stats.remote.count.Load(), stats.remote.meanMS(), stats.retries.Load(), stats.ram.Load(), stats.disk.Load(), stats.fallback.Load()))
				a.h.Info(fmt.Sprintf("识别性能 %s %.2fs CPU均值 %.2f%% 两秒峰值 %.2f%% RSS起始/峰值 %.1f/%.1f MiB", mode, elapsed.Seconds(), avg, max(avg, peakCPU), initial, max(peakRSS, rss())))
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}
