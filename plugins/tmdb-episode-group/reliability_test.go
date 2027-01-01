package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

func mockReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestWrittenReceipts(t *testing.T) {
	for _, tc := range []string{"current", "mixed", "locked", "forbidden", "cancel", "failed", "special", "field", "currentLocked", "position", "partialLock", "config", "revision"} {
		t.Run(tc, func(t *testing.T) {
			a := testApp(t, t.TempDir())
			s := a.state.Series["s"]
			g := mapping.Group{ID: testGroup, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{{Order: 0, ID: 1, Show: s.TV}}}}}
			snap := mapping.Snapshot{TV: s.TV, LocalComplete: true, ListComplete: true, IDs: []string{g.ID}, Rows: []mapping.Local{{Pos: mapping.Pos{Season: 1, Number: 1}}}, Details: map[string]mapping.Group{g.ID: g}}
			s.Fingerprint = boundFingerprint(s.TV, nil, g)
			if err := a.store.Assign(s.scope(), 0, snap, g.ID, s.Fingerprint); err != nil {
				t.Fatal(err)
			}
			rec := a.store.Get(s.scope())
			applyRecord(s, rec)
			a.cfg = Config{HostRoot: "http://example.invalid", WriteMode: "fill"}
			a.tmdb = newTMDB(a.cfg)
			op := operation{rec: rec, tm: a.tmdb, cfg: a.cfg, hc: newHostClient(a.cfg.HostRoot, "")}
			plan := selectionPlan{series: a.getSeriesState("s")}
			for i := 1; i <= 2; i++ {
				plan.work = append(plan.work, scrapeWork{row: LocalRow{Season: 1, Number: i, ItemID: strconv.Itoa(i)}, ep: mapping.Episode{ID: i, Title: "标题"}})
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			updated := false
			op.hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "POST" {
					if tc == "forbidden" {
						return mockReply(403, ""), nil
					}
					updated = true
					return mockReply(204, ""), nil
				}
				id := strings.TrimPrefix(r.URL.Path, "/emby/Items/")
				cur := hostItem{ID: id, Name: "标题", ProviderIDs: map[string]string{"Tmdb": id}}
				switch tc {
				case "cancel":
					cancel()
				case "config":
					a.tmdb = newTMDB(a.cfg)
				case "revision":
					_ = a.store.SetIgnored(s.scope(), rec.Rev, true)
				case "locked":
					cur.LockData = true
				case "position":
					cur.SeriesID = "other"
				case "field", "partialLock", "currentLocked":
					cur.LockedFields = []string{"Name"}
					if tc == "field" || tc == "partialLock" && id == "1" {
						cur.Name = ""
					}
				case "failed":
					return mockReply(500, ""), nil
				case "mixed", "forbidden":
					if id == "1" && !updated {
						cur.Name = ""
					}
				}
				b, _ := json.Marshal(cur)
				return mockReply(200, string(b)), nil
			})
			if tc == "special" {
				plan.work = nil
				plan.skipped = 2
			}
			j := &Job{}
			a.runScrape(ctx, j, &op, &plan)
			w := testApp(t, a.stateDir).state.Series["s"].Written
			switch tc {
			case "current", "currentLocked":
				if w == nil || w.OK != 0 || w.Skipped != 2 || w.Images != 0 || j.Message != "全部 2 集已是最新，无需更新" || !strings.Contains(j.Results[0].Message, "无需更新") {
					t.Fatal(w, j)
				}
			case "mixed":
				if w == nil || w.OK != 1 || w.Skipped != 1 || !strings.Contains(j.Message, "文字成功 1") {
					t.Fatal(w, j)
				}
			default:
				if s.Written != nil || w != nil {
					t.Fatal(w, j)
				}
				if tc == "field" && !strings.Contains(j.Results[0].Message, "锁定") {
					t.Fatal(j)
				}
			}
		})
	}
}

func TestScanRestartAndPause(t *testing.T) {
	for _, mode := range []string{"force", "incremental", "full", "shutdown", "429", "500", "config", "discard", "rev"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			var first, second, attempts atomic.Int32
			var allow atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				q := r.URL.Query()
				switch {
				case strings.HasSuffix(r.URL.Path, "VirtualFolders"):
					fmt.Fprint(w, `[{"ItemId":"L","Name":"电视剧"}]`)
				case q.Get("IncludeItemTypes") == "Series":
					fmt.Fprint(w, `{"Items":[{"Id":"a","Name":"A","ProviderIds":{"Tmdb":"1"}},{"Id":"b","Name":"B","ProviderIds":{"Tmdb":"2"}}]}`)
				default:
					id := q.Get("ParentId")
					if id == "a" {
						first.Add(1)
					} else {
						if !allow.Load() && mode != "429" && mode != "500" {
							<-r.Context().Done()
							return
						}
						second.Add(1)
					}
					fmt.Fprintf(w, `{"Items":[{"Id":"e%s","SeriesId":"%s","IndexNumber":1,"ParentIndexNumber":1}]}`, id, id)
				}
			}))
			defer server.Close()
			cfg := sdk.Config{"serverUrl": server.URL, "apiKey": "test", "tmdbKey": "secret-value"}
			setup := func() *App {
				a := testApp(t, dir)
				delete(a.state.Series, "s")
				a.rootCtx, a.rootCancel = context.WithCancel(t.Context())
				a.applyConfig(cfg)
				a.tmdb.sem = make(chan struct{}, 1)
				a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
					id := strings.TrimPrefix(r.URL.Path, "/3/tv/")
					if id == "2" && !allow.Load() {
						attempts.Add(1)
						status, _ := strconv.Atoi(mode)
						res := mockReply(status, "")
						res.Header.Set("Retry-After", "0")
						return res, nil
					}
					return mockReply(200, fmt.Sprintf(`{"id":%s,"seasons":[{"season_number":1,"episode_count":1}]}`, id)), nil
				})
				return a
			}
			a := setup()
			kind := mode
			if kind != "incremental" && kind != "full" {
				kind = "force"
			}
			j, _ := a.detect(detectRequest{Mode: kind})
			if mode != "429" && mode != "500" {
				end := time.Now().Add(2 * time.Second)
				for a.jobs.get(j.ID).Checked != 1 {
					if time.Now().After(end) {
						a.jobs.cancel(j.ID)
						t.Fatal("first show timeout")
					}
					time.Sleep(time.Millisecond)
				}
				if mode == "shutdown" {
					a.shutdown(nil)
				} else {
					a.jobs.cancel(j.ID)
				}
			}
			result := waitJob(t, a, *j)
			cp := readCheckpoint(dir)
			if cp == nil || cp.Checked != 1 || cp.Total != 2 || cp.Mode != kind {
				t.Fatal(result, cp)
			}
			if mode == "429" || mode == "500" {
				if cp.Failed != 1 || result.State != "paused" || attempts.Load() != 3 || !strings.Contains(cp.Message, "已暂停") {
					t.Fatal(result, attempts.Load())
				}
			}
			b, _ := os.ReadFile(scanFile(dir))
			if strings.Contains(string(b), "secret-value") {
				t.Fatal("exposed credential")
			}
			a = setup()
			var status struct {
				Resumable *progress
				Counts    map[string]int
			}
			request(t, a, "status", nil, 200, &status)
			if status.Resumable == nil || status.Resumable.Checked != 1 || status.Counts["aligned"] != 1 {
				t.Fatal(status)
			}
			if mode == "config" || mode == "discard" {
				if mode == "config" {
					cfg["cacheDays"] = "7"
					a.applyConfig(cfg)
				} else {
					request(t, a, "detect/stop", map[string]bool{"discard": true}, 200, nil)
				}
				if readCheckpoint(dir) != nil || loadState(dir).Series["a"] == nil {
					t.Fatal("discard lost state or retained checkpoint")
				}
				request(t, a, "detect", detectRequest{Resume: true}, 409, nil)
				return
			}
			if mode == "rev" {
				request(t, a, "ignore", map[string]any{"seriesId": "a", "ignored": true}, 200, nil)
				request(t, a, "ignore", map[string]any{"seriesId": "a", "ignored": false}, 200, nil)
			}
			allow.Store(true)
			var reply struct{ JobID string }
			request(t, a, "detect", detectRequest{Resume: true}, 200, &reply)
			result = waitJob(t, a, Job{ID: reply.JobID})
			want := int32(1)
			if mode == "rev" {
				want = 2
			}
			if result.State != "done" || result.Checked != 2 || result.Failed != 0 || first.Load() != want || readCheckpoint(dir) != nil {
				t.Fatal(result, first.Load(), second.Load())
			}
			if fs, _ := filepath.Glob(filepath.Join(dir, "scan-*")); len(fs) != 0 {
				t.Fatal(fs)
			}
			st := loadState(dir)
			if len(st.Series) != 2 || st.Series["a"].Class != "aligned" || st.Series["b"].Class != "aligned" || len(a.epIndex) != 2 {
				t.Fatal(st)
			}
		})
	}
}

func TestSharedRateBudget(t *testing.T) {
	tm := newTMDB(Config{})
	tm.sem = make(chan struct{}, 8)
	var calls atomic.Int32
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return mockReply(200, `{"id":1}`), nil
	})
	start := time.Now()
	errs := make(chan error, 21)
	for range 21 {
		go func() {
			_, _, err := tm.TV(t.Context(), 1, "zh-CN", true)
			errs <- err
		}()
	}
	for range 21 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) < time.Second || calls.Load() != 21 || tm.active != 0 {
		t.Fatal(time.Since(start), calls.Load())
	}
	if _, _, err := tm.TV(t.Context(), 1, "zh-CN", false); err != nil || calls.Load() != 21 {
		t.Fatal("cache miss", err)
	}
	if err := tm.admit(t.Context()); err != nil {
		t.Fatal(err)
	}
	tm.finishHTTP(nil, 429, "180")
	if time.Until(tm.cooldown) < 179*time.Second || tm.rate != 6 {
		t.Fatal(tm.cooldown, tm.rate)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	if err := tm.admit(ctx); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
}

func TestMappedLayoutAndFallback(t *testing.T) {
	a := testApp(t, t.TempDir())
	a.cfg = Config{TMDBKey: "k", Language: "zh-CN"}
	a.tmdb = newTMDB(a.cfg)
	tm := a.tmdb
	hc := newHostClient("http://mock.invalid", "host")
	hs := seriesIdentity{ID: "s", Name: "纸房子"}
	var extra, broken, moved, changed, local bool
	hc.hc.Transport = transport(func(*http.Request) (*http.Response, error) {
		n := 1
		if local {
			n = 2
		}
		return mockReply(200, fmt.Sprintf(`{"Items":[{"Id":"e","SeriesId":"s","ParentIndexNumber":1,"IndexNumber":%d}]}`, n)), nil
	})
	var en int
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/3/tv/71446":
			return mockReply(200, `{"id":71446,"networks":[{"id":213,"name":"Netflix"}],"seasons":[{"season_number":1,"episode_count":3}]}`), nil
		case "/3/tv/71446/episode_groups":
			more := ""
			if extra {
				more = fmt.Sprintf(`,{"id":"%s"}`, otherGroup)
			}
			return mockReply(200, fmt.Sprintf(`{"results":[{"id":"%s","network":{"id":213,"name":"Netflix"}}%s]}`, testGroup, more)), nil
		case "/3/tv/episode_group/" + otherGroup:
			if broken {
				return mockReply(500, ""), nil
			}
			return mockReply(200, fmt.Sprintf(`{"id":"%s","name":"Extra","groups":[]}`, otherGroup)), nil
		}
		ep, season := 10, 1
		if changed {
			ep++
		}
		if moved {
			season++
		}
		still := ""
		if r.URL.Query().Get("language") == "en-US" {
			en++
			still = `,"still_path":"/test.jpg"`
		}
		return mockReply(200, fmt.Sprintf(`{"id":"%s","name":"Parts","groups":[{"order":%d,"episodes":[{"order":0,"show_id":71446,"id":%d,"name":"标题","overview":"故事","air_date":"2025-01-01"%s}]}]}`, testGroup, season, ep, still)), nil
	})
	scan := func() (*SeriesState, mapping.Snapshot) {
		ctx := context.WithValue(t.Context(), scanKey{}, &scanCounters{httpSlots: tm.sem})
		s, snap, err := scanSeries(ctx, hc, tm, "L", hs, 71446, "zh-CN", false, true)
		if err != nil {
			t.Fatal(err)
		}
		return s, snap
	}
	s, snap := scan()
	if en != 0 || s.Decision.AutoID != testGroup || !s.GroupMeta[testGroup].PlatformMatch || classify(s) != "needs" {
		t.Fatal("still-only fallback changed detection", en, s)
	}
	if gd, e := tm.Group(t.Context(), testGroup, "zh-CN", true); e != nil || en != 1 || gd.Group.Parts[0].Episodes[0].Still != "/test.jpg" {
		t.Fatal("preview missing fallback", e)
	}
	// A v1 manual selection with a real all-candidate digest and a write receipt.
	k := s.scope()
	if err := a.store.Assign(k, 0, snap, testGroup, s.Fingerprint); err != nil {
		t.Fatal(err)
	}
	rec, err := a.publishScanLocked(s)
	if err != nil {
		t.Fatal(err)
	}
	a.state.Series["s"].Written = &writeSummary{OK: 1}
	publish := func() mapping.Record {
		fresh, snapshot := scan()
		if err := a.bindLocked(fresh, snapshot, a.store.Get(k)); err != nil {
			t.Fatal(err)
		}
		r, err := a.publishScanLocked(fresh)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	extra = true
	broken = true
	if r := publish(); r != rec || a.state.Series["s"].Written == nil || a.state.Series["s"].ListComplete || a.state.Series["s"].Fingerprint != rec.Fingerprint {
		t.Fatal("500 damaged mapping", r)
	}
	broken = false
	rec = publish()
	if rec.Stale || rec.Rev != 1 || !strings.HasPrefix(rec.Fingerprint, "v2:") || a.state.Series["s"].Written == nil {
		t.Fatal("unrelated candidate caused review", rec)
	}
	if _, ok := a.CachedGroup(t.Context(), rec, "zh-CN"); !ok {
		t.Fatal("unchanged metadata denied")
	}
	moved = true
	if _, e := tm.Group(t.Context(), testGroup, "zh-CN", true); e != nil {
		t.Fatal(e)
	}
	if _, ok := a.CachedGroup(t.Context(), rec, "zh-CN"); ok {
		t.Fatal("season renumber accepted")
	}
	moved = false
	changed = true
	if r := publish(); !r.Stale || a.state.Series["s"].Written != nil {
		t.Fatal("selected episode change missed", r)
	}
	changed = false
	s, snap = scan()
	if err := a.store.Assign(k, a.store.Get(k).Rev, snap, testGroup, rec.Fingerprint); err != nil {
		t.Fatal(err)
	}
	local = true
	if r := publish(); !r.Stale {
		t.Fatal("local layout change missed", r)
	}
}

func TestFilteredForceScope(t *testing.T) {
	a := testApp(t, t.TempDir())
	delete(a.state.Series, "s")
	for i := 0; i < 120; i++ {
		id := strconv.Itoa(i)
		a.state.Series[id] = &SeriesState{LibraryID: strconv.Itoa(i % 2), SeriesID: id, Name: "Show", Ignored: i == 1, Class: "subset"}
	}
	var scopes struct {
		All, Filtered int
		Libraries     []scopeLibrary
	}
	request(t, a, "series?scope=1&filter=all&q=SHOW", nil, 200, &scopes)
	if scopes.All != 119 || scopes.Filtered != 119 || len(scopes.Libraries) != 2 {
		t.Fatal(scopes)
	}
	for _, tc := range []struct {
		req detectRequest
		n   int
	}{
		{detectRequest{Scope: "all"}, 119}, {detectRequest{Scope: "library", LibraryID: "1"}, 59},
		{detectRequest{Scope: "selected", SeriesIDs: []string{"1", "2"}}, 1},
		{detectRequest{Scope: "filter", Filter: "all", Q: "show"}, 119},
		{detectRequest{Scope: "filter", Filter: "all", Q: "nothing"}, 0},
		{detectRequest{Scope: "selected"}, 0}, {detectRequest{Scope: "unrecognized"}, 0},
	} {
		ok := a.resolveScope(&tc.req)
		if ok != (tc.n > 0) || len(tc.req.SeriesIDs) != tc.n {
			t.Fatal(tc, ok)
		}
	}
}
