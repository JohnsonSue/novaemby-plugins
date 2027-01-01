package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

var simSize = flag.Int("sim-size", 0, "synthetic library size (800, 2000, 10000 or 20000)")

var simControl = flag.Bool("sim-control", false, "measure idle test process and warmed mock services only")

func simRSS() string {
	b, _ := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	return strings.TrimSpace(string(b))
}

// Opt-in, isolated process. The synthetic host lives in this process too.
// Large mode advances only the mock network budget to avoid measuring a
// long network wait. Small mode uses the real token bucket without advancing simulated time.
func TestScanSimulation(t *testing.T) {
	n := *simSize
	if n != 20000 && n != 10000 && n != 2000 && n != 800 {
		t.Skip("set -sim-size=800, 2000, 10000 or 20000")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	defer debug.SetGCPercent(debug.SetGCPercent(50))
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(192 << 20))
	dir := t.TempDir()
	if *simControl {
		logResident(t, "driver")
	}
	const episodes = 18
	var pause atomic.Bool
	cut := n * 2 / 5
	pause.Store(n >= 10000)
	var local, bulk, series, tv, groups, detail, english atomic.Int64
	visits := make([]atomic.Int32, n+1)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emby/Library/VirtualFolders" {
			fmt.Fprint(w, `[{"ItemId":"L","Name":"动画"}]`)
			return
		}
		q := r.URL.Query()
		off, _ := strconv.Atoi(q.Get("StartIndex"))
		limit, _ := strconv.Atoi(q.Get("Limit"))
		isSeries := q.Get("IncludeItemTypes") == "Series"
		id, _ := strconv.Atoi(q.Get("ParentId"))
		count := episodes
		switch {
		case isSeries:
			count = n
			series.Add(1)
		case id == 0:
			count = n * episodes
			bulk.Add(1)
		case pause.Load() && id > cut:
			<-r.Context().Done()
			return
		default:
			local.Add(1)
		}
		fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[`, count)
		for i := off; i < min(count, off+limit); i++ {
			if i > off {
				fmt.Fprint(w, ",")
			}
			if isSeries {
				fmt.Fprintf(w, `{"Id":"%d","Name":"示例剧集 %d","ProviderIds":{"Tmdb":"%d"}}`, i+1, i+1, i+1)
				continue
			}
			parent := id
			if parent == 0 {
				parent = i/episodes + 1
			}
			e := i%episodes + 1
			fmt.Fprintf(w, `{"Id":"e%d-%d","SeriesId":"%d","Name":"第%d集","ParentIndexNumber":1,"IndexNumber":%d}`, parent, e, parent, e, e)
		}
		fmt.Fprint(w, "]}")
	}))
	defer host.Close()
	cfg := sdk.Config{"serverUrl": host.URL, "tmdbKey": "mock", "apiKey": "mock"}
	restart := func() *App {
		start := time.Now()
		a := testApp(t, dir)
		delete(a.state.Series, "s")
		a.applyConfig(cfg)
		a.rebuildEpIndexLocked()
		a.rootCtx, a.rootCancel = context.WithCancel(t.Context())
		tm := a.tmdb
		tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			if n >= 10000 {
				tm.mu.Lock()
				tm.refill = time.Now().Add(-time.Second)
				tm.mu.Unlock()
			}
			path := r.URL.Path
			if r.URL.Query().Get("language") == "en-US" {
				english.Add(1)
			}
			var id int
			var b strings.Builder
			if strings.Contains(path, "/episode_group/") {
				detail.Add(1)
				fmt.Sscanf(path, "/3/tv/episode_group/%x", &id)
				fmt.Fprintf(&b, `{"id":"%024x","name":"Seasons","groups":[{"order":1,"episodes":[`, id)
				for i := 0; i < episodes; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, `{"order":%d,"id":%d,"show_id":%d,"name":"标题","overview":"简介","air_date":"2024-01-01"}`, i, i+1, id)
				}
				b.WriteString("]}]}")
			} else {
				fmt.Sscanf(path, "/3/tv/%d", &id)
				if strings.HasSuffix(path, "/episode_groups") {
					groups.Add(1)
					fmt.Fprintf(&b, `{"results":[{"id":"%024x"}]}`, id)
				} else {
					tv.Add(1)
					visits[id].Add(1)
					size := episodes
					if id%4 == 0 {
						size++
					}
					fmt.Fprintf(&b, `{"id":%d,"seasons":[{"season_number":1,"episode_count":%d}]}`, id, size)
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b.String()))}, nil
		})
		t.Logf("load+index %d shows %d rows %s", len(a.state.Series), len(a.epIndex), time.Since(start))
		return a
	}
	storage := func() {
		files, err := filepath.Glob(filepath.Join(dir, "series-*.bin"))
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, path := range files {
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			total += st.Size()
		}
		t.Logf("shards=%d shardBytes=%d", len(files), total)
	}
	a := restart()
	if *simControl {
		for i := range visits {
			visits[i].Store(1)
		}
		logResident(t, "empty App + mocks")
		// Warm the host connection and JSON formatting without growing the library.
		for i := 0; i < 4; i++ {
			res, err := http.Get(host.URL + "/emby/Items?IncludeItemTypes=Series&Limit=500")
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		logResident(t, "empty App + warm host")
		runtime.KeepAlive(a)
		runtime.KeepAlive(visits)
		return
	}
	initial := simRSS()
	t.Logf("start=%s emptyRSSKiB=%s", time.Now().Format(time.RFC3339), initial)
	rounds := 1
	idle := func(i int) {
		time.Sleep(time.Minute)
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("round=%d idle60 RSSKiB=%s heap=%d objects=%d goroutines=%d", i, simRSS(), m.HeapAlloc, m.HeapObjects, runtime.NumGoroutine())
	}
	run := func(mode string, resume bool) {
		start, cpu := time.Now(), processCPU()
		last, prev, peak := start, cpu, 0.0
		job, _ := a.detect(detectRequest{Mode: mode, Resume: resume})
		next := 2000
		if resume {
			next += cut
		}
		for job.running() {
			time.Sleep(25 * time.Millisecond)
			job = a.jobs.get(job.ID)
			if job.Checked >= next {
				t.Logf("progress %d/%d elapsed=%.1fs RSS_KiB=%s", job.Checked, n, time.Since(start).Seconds(), simRSS())
				next += 2000
			}
			if pause.Load() && job.Checked == cut {
				a.jobs.cancel(job.ID)
			}
			if time.Since(last) >= 2*time.Second {
				now, cur := time.Now(), processCPU()
				peak = max(peak, 100*float64(cur-prev)/float64(now.Sub(last)))
				last, prev = now, cur
			}
			if time.Since(start) > 30*time.Minute {
				a.jobs.cancel(job.ID)
				t.Fatal("scan timeout")
			}
		}
		// A single 360k-episode library exceeds the host paging guard.
		// This must fall back to per-series reads, retaining the TMDB cache.
		if n == 20000 && mode == "full" && (job.Checked != n || job.Reused != 0 || bulk.Load() != 1 || local.Load() != int64(n) || tv.Load()+groups.Load()+detail.Load() != 0) {
			t.Errorf("unexpected full scan %v", job)
		}
		var usage syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		elapsed := time.Since(start)
		t.Logf("%s resume=%t %s checked=%d reused=%d failed=%d elapsed=%.3fs cpu=%.3f%% peak2s=%.3f%% RSS_KiB=%s MaxRSS_raw=%d heap=%d host series=%d episodes=%d bulk=%d TMDB tv=%d lists=%d details=%d en=%d", mode, resume, job.State, job.Checked, job.Reused, job.Failed, elapsed.Seconds(), 100*float64(processCPU()-cpu)/float64(elapsed), peak, simRSS(), usage.Maxrss, mem.HeapAlloc, series.Swap(0), local.Swap(0), bulk.Swap(0), tv.Swap(0), groups.Swap(0), detail.Swap(0), english.Swap(0))
		if pause.Load() {
			cp := readCheckpoint(dir)
			if job.State != "cancelled" || cp == nil || cp.Checked != cut || cp.Total != n || cp.Failed != 0 {
				t.Fatal("checkpoint", job, cp)
			}
			var size int64
			for i := 0; i <= cp.Parts; i++ {
				fi, err := os.Stat(partFile(dir, i))
				if err != nil {
					t.Fatal(err)
				}
				size += fi.Size()
			}
			storage()
			t.Logf("checkpoint checked=%d parts=%d partBytes=%d", cp.Checked, cp.Parts, size)
		} else if job.State != "done" || job.Failed != 0 || job.Checked+job.Reused != n || readCheckpoint(dir) != nil {
			t.Fatal(job)
		}
	}
	if n == 800 {
		rounds = 3
		for round := 1; round <= rounds; round++ {
			t.Logf("round=%d start=%s", round, time.Now().Format(time.RFC3339))
			run("force", false)
			run("full", false)
			run("incremental", false)
			idle(round)
		}
	} else {
		run("force", false)
		if pause.Load() {
			pause.Store(false)
			a = nil
			debug.FreeOSMemory()
			a = restart()
			if len(a.state.Series) != cut || len(a.epIndex) != cut*episodes {
				t.Fatal("partial restore failed")
			}
			run("force", true)
			idle(1)
			if info, err := os.Stat(stateFile(dir)); err == nil {
				t.Logf("first snapshot=%d", info.Size())
			} else {
				t.Fatal(err)
			}
			storage()
			if n == 10000 {
				rounds = 2
				run("force", false)
			} else {
				run("full", false)
			}
			idle(2)
		}
	}
	for i := 1; i <= n; i++ {
		s := a.getSeriesState(strconv.Itoa(i))
		if visits[i].Load() != int32(rounds) || s == nil || s.Aligned != (i%4 != 0) || s.NeedsGroup != (i%4 == 0) {
			t.Fatalf("id=%d visits=%d state=%+v", i, visits[i].Load(), s)
		}
	}
	info, err := os.Stat(stateFile(dir))
	if err != nil {
		t.Fatal(err)
	}
	a.enter()
	a.mu.Lock()
	start := time.Now()
	err = a.persistLocked()
	a.mu.Unlock()
	a.leave(false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("state bytes=%d atomic encode=%s", info.Size(), time.Since(start))
	storage()
	a = nil
	debug.FreeOSMemory()
	a = restart()
	if len(a.epIndex) != n*episodes {
		t.Fatal("lost positions")
	}
	var peak syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &peak)
	t.Logf("validated %d unique TV IDs, visits each=%d aligned=%d needs=%d, after reload RSS_KiB=%s MaxRSS_raw=%d", n, rounds, n*3/4, n/4, simRSS(), peak.Maxrss)
	// Check the full on-disk payload after RSS sampling, one series at a time.
	for i := 1; i <= n; i++ {
		s := *a.state.Series[strconv.Itoa(i)]
		if s.Ref == nil || s.Rows != nil || s.Decision.Groups != nil || s.GroupMeta != nil {
			t.Fatalf("resident detail %d", i)
		}
		rows, err := s.positions(dir)
		if err != nil || len(rows) != episodes || rows[0].ItemID != fmt.Sprintf("e%d-1", i) {
			t.Fatalf("positions %d: %v", i, err)
		}
		if err = s.loadGroups(dir); err != nil || (len(s.Decision.Groups) > 0) != (i%4 == 0) {
			t.Fatalf("groups %d: %v", i, err)
		}
	}
	t.Logf("verified %d on-demand series records; index payload=%d bytes, lookup keys=%d bytes", n, 8*len(a.epIndex), 4*len(a.epIndex))
	if n == 20000 {
		measureCompression(t, []string{stateFile(dir)})
		measureCandidateStorage(t, a)
	}
	runtime.KeepAlive(a)
}

// Exercise both paths against the same synthetic library. The target is
// deliberately last, so the fallback cannot stop after the first page.
func TestLookupSimulation(t *testing.T) {
	if *simSize != 20000 {
		t.Skip("set -sim-size=20000")
	}
	const n = 20000
	const target = `{"Id":"20000","Name":"诛仙","OriginalTitle":"Jade Dynasty","Type":"Series","LibraryId":"L","ProviderIds":{"Tmdb":"20000"}}`
	var calls, pages atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emby/Library/VirtualFolders" {
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/emby/Items" || q.Get("IncludeItemTypes") != "Series" {
			t.Error("unexpected host read")
			w.WriteHeader(400)
			return
		}
		if q.Has("SearchTerm") {
			if q.Get("SearchTerm") == "诛仙" {
				fmt.Fprint(w, `{"Items":[`, target, `]}`)
			} else {
				fmt.Fprint(w, `{"Items":[]}`)
			}
			return
		}
		pages.Add(1)
		off, _ := strconv.Atoi(q.Get("StartIndex"))
		limit, _ := strconv.Atoi(q.Get("Limit"))
		fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[`, n)
		for i := off + 1; i <= min(n, off+limit); i++ {
			if i > off+1 {
				fmt.Fprint(w, ",")
			}
			if i == n {
				fmt.Fprint(w, target)
				break
			}
			fmt.Fprintf(w, `{"Id":"%d","Name":"示例 %d","Type":"Series","OriginalTitle":"Series %d","ProviderIds":{"Tmdb":"%d"}}`, i, i, i, i)
		}
		fmt.Fprint(w, "]}")
	}))
	defer host.Close()
	a := testApp(t, t.TempDir())
	a.applyConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "mock"})
	a.tmdb.hc.Transport = transport(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected TMDB lookup")
		return mockReply(500, ""), nil
	})
	for _, term := range []string{"诛仙", "jade", "缺失的标题"} {
		var resp struct{ Items []lookupResult }
		start, cpu := time.Now(), processCPU()
		request(t, a, "lookup?q="+term, nil, 200, &resp)
		elapsed, used := time.Since(start), processCPU()-cpu
		requests, reads := calls.Swap(0), pages.Swap(0)
		t.Logf("term=%s elapsed=%s cpu=%s host=%d seriesPages=%d hits=%d", term, elapsed, used, requests, reads, len(resp.Items))
		if term == "诛仙" && requests != 1 || term != "诛仙" && (requests != 42 || reads != 40) {
			t.Fatal("unexpected paging")
		}
		if term == "缺失的标题" {
			if len(resp.Items) != 0 {
				t.Fatal("unexpected hit")
			}
		} else if len(resp.Items) != 1 || resp.Items[0].TV != n || resp.Items[0].Scanned {
			t.Fatal(resp)
		}
	}
}
