package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestBulkPageLimit(t *testing.T) {
	for _, total := range []int{199999, 200000, 200001} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			hc := newHostClient("http://host", "test")
			calls, visited := 0, 0
			hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if q.Get("StartIndex") != strconv.Itoa(visited) || q.Get("Limit") != "320" {
					t.Fatalf("unexpected page %v", q)
				}
				var b strings.Builder
				fmt.Fprintf(&b, `{"TotalRecordCount":%d,"Items":[`, total)
				for i := visited; i < min(visited+320, total); i++ {
					if i > visited {
						b.WriteByte(',')
					}
					b.WriteString(`{"Id":"` + strconv.Itoa(i) + `"}`)
				}
				b.WriteString("]}")
				return mockReply(200, b.String()), nil
			})
			err := hc.pages(t.Context(), "L", "Episode", episodeFields, true, func(items []hostItem) error {
				visited += len(items)
				return nil
			})
			if total > 200000 {
				if err == nil || calls != 1 || visited != 0 {
					t.Fatalf("oversized inventory: calls=%d visited=%d err=%v", calls, visited, err)
				}
			} else if err != nil || calls != 625 || visited != total {
				t.Fatalf("calls=%d visited=%d err=%v", calls, visited, err)
			}
		})
	}
	t.Run("non-bulk", func(t *testing.T) {
		hc := newHostClient("http://host", "test")
		calls := 0
		hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return mockReply(200, `{"TotalRecordCount":200001,"Items":[{"Id":"s"}]}`), nil
			}
			return mockReply(200, `{"TotalRecordCount":200001,"Items":[]}`), nil
		})
		if _, err := hc.items(t.Context(), "L", "Series", "ProviderIds"); err == nil || calls != 2 {
			t.Fatalf("ordinary pagination: calls=%d err=%v", calls, err)
		}
	})
}

func TestIncrementalInventory(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	var calls, single, bulk, version atomic.Int32
	var incomplete atomic.Bool
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/emby/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
		case q.Get("IncludeItemTypes") == "Series":
			fmt.Fprint(w, `{"Items":[{"Id":"s","Name":"纸房子","ProviderIds":{"Tmdb":"71446"}}]}`)
		default:
			if q.Get("ParentId") == "L" {
				bulk.Add(1)
				if incomplete.Load() {
					fmt.Fprint(w, `{"TotalRecordCount":1,"Items":[]}`)
					return
				}
			} else {
				single.Add(1)
			}
			fmt.Fprintf(w, `{"TotalRecordCount":1,"Items":[{"Id":"e%d","SeriesId":"s","ParentIndexNumber":1,"IndexNumber":1}]}`, version.Load())
		}
	}))
	defer host.Close()
	cfg := sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "key"}
	setup := func() {
		a.applyConfig(cfg)
		a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":71446,"seasons":[{"season_number":1,"episode_count":1}]}`))}, nil
		})
	}
	setup()
	run := func(mode string, days, expectReuse int, net, local, pages int32) {
		t.Helper()
		var reply struct{ JobID string }
		request(t, a, "detect", detectRequest{Mode: mode, CacheDays: days}, 200, &reply)
		j := waitJob(t, a, Job{ID: reply.JobID})
		if j.State != "done" || j.Mode != mode || j.Failed != 0 || j.Reused != expectReuse || j.Checked+expectReuse != 1 || calls.Load() != net || single.Load() != local || bulk.Load() != pages {
			t.Fatalf("%+v net=%d single=%d bulk=%d", j, calls.Load(), single.Load(), bulk.Load())
		}
		calls.Store(0)
		single.Store(0)
		bulk.Store(0)
	}
	request(t, a, "detect", detectRequest{Mode: "unsafe"}, 400, nil)
	request(t, a, "detect", detectRequest{CacheDays: 2}, 400, nil)
	cfg["cacheDays"] = "7"
	setup()
	run("incremental", 1, 0, 1, 1, 0)
	a = testApp(t, dir)
	setup()
	if a.tmdb.ttl != 168*time.Hour {
		t.Fatal("7 days lost on restart")
	}
	run("incremental", 0, 1, 0, 0, 1)
	version.Store(1)
	run("incremental", 0, 0, 0, 1, 1)
	incomplete.Store(true)
	run("incremental", 0, 0, 0, 1, 1)
	incomplete.Store(false)
	cfg["cacheDays"] = "3"
	setup()
	run("full", 0, 0, 0, 1, 0)
	cfg["cacheDays"] = "1"
	setup()
	run("force", 7, 0, 1, 1, 0)
	if a.tmdb.ttl != 24*time.Hour {
		t.Fatal("1 day")
	}
	a.mu.Lock()
	a.state.Series["s"].FreshUntil = time.Now().Unix()
	a.mu.Unlock()
	run("incremental", 0, 0, 0, 1, 0)
	delete(cfg, "cacheDays")
	cfg["cacheHours"] = float64(12)
	setup()
	if a.tmdb.ttl != 72*time.Hour {
		t.Fatal("host preference ignored")
	}
	var page struct{ Items []SeriesState }
	request(t, a, "series?filter=all", nil, 200, &page)
	if len(page.Items) != 1 || page.Items[0].LocalStamp != "" || page.Items[0].Rows != nil || page.Items[0].Source != "" || page.Items[0].FreshUntil != 0 {
		t.Fatal("internal fields in list")
	}
}

// A full scan may batch local reads, but it must still consult every TV
// record and must fall back when either side changes.
func TestFullInventory(t *testing.T) {
	const n = 16
	a := testApp(t, t.TempDir())
	delete(a.state.Series, "s")
	var singles, pages, remote, lists atomic.Int32
	var changed atomic.Bool
	var fault atomic.Value
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emby/Library/VirtualFolders" {
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
			return
		}
		q := r.URL.Query()
		if q.Get("IncludeItemTypes") == "Series" {
			fmt.Fprint(w, `{"Items":[`)
			for i := 1; i <= n; i++ {
				if i > 1 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"Id":"%d","Name":"show","ProductionYear":2021,"ProviderIds":{"Tmdb":"%d"}}`, i, i)
			}
			fmt.Fprint(w, "]}")
			return
		}
		id, _ := strconv.Atoi(q.Get("ParentId"))
		count, limit := 1, 1
		if id == 0 {
			pages.Add(1)
			offset, _ := strconv.Atoi(q.Get("StartIndex"))
			id = offset + 1
			count, limit = n, n/2
			switch fault.Load() {
			case "duplicate":
				id = 1
			case "oversized":
				count = 360000
			case "changed":
				if offset == 0 {
					count++ // The second page would otherwise look complete.
				}
			case "missing":
				count = -1
			case "missing later":
				if offset > 0 {
					count = -1
				}
			}
		} else {
			singles.Add(1)
		}
		if count < 0 {
			fmt.Fprint(w, `{"Items":[`)
		} else {
			fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[`, count)
		}
		for i := 0; i < limit; i++ {
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			extra := ""
			if id == 1 {
				extra = `,"ProviderIds":{"Tmdb":"7"},"Name":"special title"`
			}
			name := fmt.Sprintf("e%d", id)
			if id == 2 && changed.Load() {
				name = "replaced"
			}
			fmt.Fprintf(w, `{"SeriesId":"%d","Id":"%s","IndexNumber":1,"ParentIndexNumber":1%s}`, id, name, extra)
			id++
		}
		fmt.Fprint(w, "]}")
	}))
	defer host.Close()
	a.applyConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "key", "language": "en-US"})
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		id := strings.TrimPrefix(r.URL.Path, "/3/tv/")
		var b string
		if strings.HasSuffix(id, "/episode_groups") {
			lists.Add(1)
			b = `{"results":[]}`
		} else {
			remote.Add(1)
			num := 1
			if id == "3" && changed.Load() {
				num = 2
			}
			b = fmt.Sprintf(`{"id":%s,"seasons":[{"season_number":1,"episode_count":%d}]}`, id, num)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
	})
	check := func(mode string, local, bulk, tv, groups int32, reused int) {
		t.Helper()
		j, _ := a.detect(detectRequest{Mode: mode})
		got := waitJob(t, a, *j)
		if got.State != "done" || got.Failed != 0 || got.Reused != reused || got.Checked+reused != n || singles.Load() != local || pages.Load() != bulk || remote.Load() != tv || lists.Load() != groups {
			t.Fatalf("job %+v local=%d bulk=%d remote=%d lists=%d", got, singles.Load(), pages.Load(), remote.Load(), lists.Load())
		}
		singles.Store(0)
		pages.Store(0)
		remote.Store(0)
		lists.Store(0)
	}
	check("full", n, 0, n, 0, 0)
	if s := a.getSeriesState("1"); s.Name != "show" || s.Year != 2021 || s.TV != 1 {
		t.Fatalf("lost series identity: %+v", s)
	}
	check("incremental", 0, 2, 0, 0, n)
	// The first page alone matches half the cached shows. A failed inventory
	// must discard those matches for both full and incremental scans.
	fault.Store("oversized")
	check("full", n, 1, 0, 0, 0)
	check("incremental", n, 1, 0, 0, 0)
	fault.Store("missing")
	check("incremental", n, 1, 0, 0, 0)
	fault.Store("missing later")
	check("incremental", n, 2, 0, 0, 0)
	fault.Store("changed")
	check("incremental", n, 2, 0, 0, 0)
	fault.Store("")
	check("incremental", 0, 2, 0, 0, n)
	// Simulate eviction of just the response cache while state remains intact.
	a.tmdb.trim(0, 0)
	changed.Store(true)
	a.tmdb.diskMu.Lock()
	a.tmdb.dir = t.TempDir()
	a.tmdb.diskMu.Unlock()
	check("full", 2, 2, n, 1, 0)
	if a.getSeriesState("3").Class != "subset" {
		t.Fatal("TMDB change missed")
	}
	fault.Store("duplicate")
	check("incremental", n, 2, 0, 0, 0)
	check("force", n, 0, n, 1, 0)
}

func TestParallelGroupReads(t *testing.T) {
	tm := newTMDB(Config{TMDBKey: "test"})
	tm.sem = make(chan struct{}, 3)
	st := &scanCounters{extra: make(chan struct{}, 2)}
	ctx := context.WithValue(t.Context(), scanKey{}, st)
	var refs []groupRef
	for i := range 7 {
		refs = append(refs, groupRef{ID: fmt.Sprintf("%024d", i+1)})
	}
	var active, peak atomic.Int32
	gate := make(chan struct{})
	var release sync.Once
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		id := strings.TrimPrefix(r.URL.Path, "/3/tv/episode_group/")
		now := active.Add(1)
		defer active.Add(-1)
		if now == 3 {
			peak.Store(now)
			release.Do(func() { close(gate) })
		}
		if now > 3 {
			t.Errorf("too many requests: %d", now)
		}
		select {
		case <-gate:
		case <-time.After(time.Second):
			t.Error("no parallelism")
		}
		b := fmt.Sprintf(`{"id":"%s","groups":[]}`, id)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
	})
	expiry := time.Now().Add(time.Hour).Unix()
	result := readGroups(ctx, tm, refs, "en-US", true, &expiry)
	for i, g := range result {
		if g.Group.ID != refs[i].ID {
			t.Fatal("wrong order")
		}
	}
	if peak.Load() != 3 || len(tm.sem) != 0 || len(st.extra) != 0 || st.remote.count.Load() != 7 {
		t.Fatal("limit or cleanup")
	}
	readGroups(ctx, tm, refs, "en-US", false, &expiry)
	if st.ram.Load() != 7 {
		t.Fatal("group cache")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	readGroups(cancelCtx, tm, refs, "en-US", true, &expiry)
	if st.remote.count.Load() != 7 || len(st.extra) != 0 {
		t.Fatal("cancel leaked work")
	}
}
