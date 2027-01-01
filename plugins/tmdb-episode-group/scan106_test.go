package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestScanPace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, slots := range []int{4, 6, 8} {
		p := newPace(slots)
		if p.factor != 14 {
			t.Fatalf("%d slots: pace %d", slots, p.factor)
		}
		p.at = time.Now().Add(time.Second)
		if err := p.pause(ctx); err != context.Canceled {
			t.Fatalf("%d slots: cancellation returned %v", slots, err)
		}
	}
}

func TestIncompleteScanAndResume(t *testing.T) {
	dir := t.TempDir()
	var transient, fixed, brokenList atomic.Bool
	var visits [17]atomic.Int32
	local := []string{"",
		`"ParentIndexNumber":1,"IndexNumber":0,"Name":"第 0 集"`,
		`"IndexNumber":1`, `"ParentIndexNumber":1`,
		`"ParentIndexNumber":-1,"IndexNumber":1`, `"ParentIndexNumber":1,"IndexNumber":-1`,
		`"ParentIndexNumber":1,"IndexNumber":3,"IndexNumberEnd":1`,
		`"ParentIndexNumber":1,"IndexNumber":1,"IndexNumberEnd":52`,
		`"ParentIndexNumber":0,"IndexNumber":0,"Name":"花絮"`,
		`"ParentIndexNumber":null,"IndexNumber":1`, `"ParentIndexNumber":1,"IndexNumber":null`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		series := func(i int) {
			fmt.Fprintf(w, `{"Id":"%d","Type":"Series","Name":"剧 %d","LibraryId":"L","ProviderIds":{"Tmdb":"%d"}}`, i, i, i)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "VirtualFolders"):
			fmt.Fprint(w, `[{"ItemId":"L","Name":"国产剧集"}]`)
		case strings.HasPrefix(r.URL.Path, "/emby/Items/"):
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/emby/Items/"))
			series(n)
		case q.Get("IncludeItemTypes") == "Series":
			fmt.Fprint(w, `{"TotalRecordCount":16,"Items":[`)
			for i := 1; i <= 16; i++ {
				if i > 1 {
					fmt.Fprint(w, ",")
				}
				series(i)
			}
			fmt.Fprint(w, `]}`)
		default:
			i, _ := strconv.Atoi(q.Get("ParentId"))
			visits[i].Add(1)
			if i == 16 && transient.Load() {
				w.WriteHeader(503)
				return
			}
			fmt.Fprintf(w, `{"Items":[{"Id":"e%d","ParentIndexNumber":1,"IndexNumber":1}`, i)
			if i < 11 && !fixed.Load() {
				fmt.Fprintf(w, `,{"Id":"bad%d",%s}`, i, local[i])
			}
			if i == 16 {
				fmt.Fprint(w, `,{"Id":"extra","Name":"花絮","ParentIndexNumber":0,"IndexNumber":1}`)
			}
			fmt.Fprint(w, `]}`)
		}
	}))
	defer server.Close()
	setup := func() *App {
		a := testApp(t, dir)
		delete(a.state.Series, "s")
		a.applyConfig(sdk.Config{"serverUrl": server.URL, "apiKey": "test", "tmdbKey": "mock", "language": "en-US"})
		a.tmdb.rate = 1e6 // No real network in this functional fixture.
		a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			path := r.URL.Path
			var i int
			if strings.Contains(path, "/episode_group/") {
				fmt.Sscanf(path, "/3/tv/episode_group/%x", &i)
				switch i {
				case 111, 112:
					return mockReply(404, `{"message":"untrusted"}`), nil
				case 113:
					return mockReply(200, fmt.Sprintf(`{"id":"%024x","group_count":1,"groups":[]}`, i)), nil
				case 114:
					return mockReply(200, `{"id":"wrong","groups":[]}`), nil
				case 115:
					return mockReply(200, fmt.Sprintf(`{"id":"%024x","name":"异常组","groups":[{"order":1,"episodes":[{"id":5,"show_id":15,"order":2}]}]}`, i)), nil
				}
				return mockReply(200, fmt.Sprintf(`{"id":"%024x","name":"可用组","groups":[{"order":1,"episodes":[{"id":5,"show_id":%d,"order":0}]}]}`, i, i)), nil
			}
			fmt.Sscanf(path, "/3/tv/%d", &i)
			if strings.HasSuffix(path, "/episode_groups") {
				if brokenList.Load() {
					return mockReply(200, `{}`), nil
				}
				list := `{"results":[]}`
				if i > 10 && i < 16 {
					list = fmt.Sprintf(`{"results":[{"id":"%024x","name":"异常组"},{"id":"%024x","name":"可用组"}]}`, i+100, i)
				}
				return mockReply(200, list), nil
			}
			count := 1
			if i > 10 && i < 16 {
				count = 2
			}
			return mockReply(200, fmt.Sprintf(`{"id":%d,"seasons":[{"season_number":1,"episode_count":%d}]}`, i, count)), nil
		})
		return a
	}
	a := setup()
	run := func(resume bool) *Job {
		t.Helper()
		j, ok := a.detect(detectRequest{Mode: "force", Resume: resume})
		if !ok {
			t.Fatal("busy")
		}
		return waitJob(t, a, *j)
	}
	check := func(j *Job) {
		t.Helper()
		if j.State != "done" || j.Checked != 16 || j.Total != 16 || j.Failed != 0 || j.Incomplete != 15 || j.Skipped != 15 || !strings.Contains(j.Message, "15 部数据不完整") || readCheckpoint(dir) != nil {
			t.Fatal(j)
		}
		var st struct {
			Counts    map[string]int
			Detect    Job
			Resumable *progress
		}
		request(t, a, "status", nil, 200, &st)
		if st.Counts["incomplete"] != 15 || st.Detect.Incomplete != 15 || st.Resumable != nil {
			t.Fatal(st)
		}
	}
	check(run(false))
	check(run(false))
	var page struct {
		Items []SeriesState
		Total int
	}
	request(t, a, "series?filter=incomplete&offset=12&limit=4", nil, 200, &page)
	if page.Total != 15 || len(page.Items) != 3 || page.Items[0].Note == "" || page.Items[0].Name == "" {
		t.Fatal(page)
	}
	for i, why := range []string{"第 0 集（S1E0）集号无效", "缺少季号", "缺少集号", "季号无效", "集号无效", "连集范围无效", "连集范围无效", "S0E0", "缺少季号", "缺少集号", "HTTP 404", "HTTP 404", "分组数据不完整", "ID 不符", "集序不连续"} {
		id := strconv.Itoa(i + 1)
		request(t, a, "series?filter=all&seriesId="+id, nil, 200, &page)
		s := page.Items[0]
		if s.complete() || s.Decision.AutoID != "" || !strings.Contains(s.Note, why) || strings.Contains(s.Note, "untrusted") {
			t.Fatalf("%s: %+v", id, s)
		}
		if i >= 10 {
			g := s.Decision.Groups
			if s.ListComplete || len(g) != 2 || g[0].Unavailable || !g[0].Exact || !g[1].Unavailable || g[1].Name != "异常组" || !strings.Contains(g[1].Reason, why) || !strings.Contains(s.Note, g[1].ID) {
				t.Fatal(s, g)
			}
		}
	}
	if s := a.getSeriesState("16"); !s.HasSpecials || !s.complete() || !s.Aligned || len(s.LocalCounts) != 1 || s.LocalCounts[1] != 1 {
		t.Fatal(s)
	}
	transient.Store(true)
	if j := run(false); j.State != "paused" || j.Incomplete != 15 || j.Failed != 1 || j.Checked != 15 {
		t.Fatal(j)
	}
	if cp := readCheckpoint(dir); cp == nil || cp.Incomplete != 15 || cp.Failed != 1 {
		t.Fatal(cp)
	}
	transient.Store(false)
	a = setup()
	check(run(true))
	for i := 1; i <= 16; i++ {
		want := int32(3)
		if i == 16 {
			want++
		}
		if visits[i].Load() != want {
			t.Fatal("unexpected retry", i, visits[i].Load())
		}
	}
	hc, _ := a.cfg.hostClient()
	if a.autoOne(t.Context(), hc, "11").Status == "applied" || a.getSeriesState("11").GroupID != "" {
		t.Fatal("auto-selection on incomplete data")
	}
	valid := fmt.Sprintf("%024x", 11)
	b := selection{SeriesID: "11", GroupID: valid}
	request(t, a, "preview", selection{SeriesID: "11", GroupID: fmt.Sprintf("%024x", 111)}, 422, nil)
	request(t, a, "preview", selection{SeriesID: "1", GroupID: valid}, 422, nil)
	brokenList.Store(true)
	request(t, a, "preview", b, 422, nil)
	brokenList.Store(false)
	var pv Preview
	request(t, a, "preview", b, 200, &pv)
	b.PreviewID = pv.ID
	request(t, a, "assign", b, 200, nil)
	mapped := a.getSeriesState("11")
	if mapped.GroupID != valid || mapped.Mode != "manual" || mapped.Stale || mapped.complete() || !strings.Contains(mapped.Note, "404") {
		t.Fatal(mapped)
	}
	b.PreviewID = ""
	request(t, a, "preview", b, 200, &pv)
	b.PreviewID = pv.ID
	for _, route := range []string{"apply", "scrape"} {
		var started Job
		request(t, a, route, b, 202, &started)
		got := waitJob(t, a, started)
		if got.State != "failed" || !strings.Contains(got.Error, "详情仍有缺失") || got.Checked != 0 || a.getSeriesState("11").Written != nil {
			t.Fatal(route, got)
		}
	}
	a.mu.Lock()
	a.state.Series["11"].Written = &writeSummary{Images: 130, Skipped: 130}
	a.mu.Unlock()
	check(run(false))
	a = setup()
	kept := a.getSeriesState("11")
	if kept.GroupID != valid || kept.Fingerprint != mapped.Fingerprint || kept.Rev != mapped.Rev || kept.Written == nil || kept.Written.Images != 130 || kept.Stale {
		t.Fatal(kept)
	}
	for _, ok := range []bool{false, true} {
		fixed.Store(ok)
		var started struct{ JobID string }
		request(t, a, "detect", detectRequest{Mode: "force", SeriesIDs: []string{"1"}}, 200, &started)
		j := waitJob(t, a, Job{ID: started.JobID})
		if j.State != "done" || j.Failed != 0 || j.Incomplete+j.OK != 1 || (j.OK == 1) != ok || a.getSeriesState("1").complete() != ok || readCheckpoint(dir) != nil {
			t.Fatal(j)
		}
	}
}

func TestLibraryNameRefresh(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/VirtualFolders") {
			t.Error(r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		calls.Add(1)
		fmt.Fprint(w, `[{"ItemId":"1","Name":" 国产剧集 "},{"Id":"23286","Name":"日韩剧集"},{"ItemId":"item","Id":"28648","Name":"欧美剧集"},{"ItemId":"74781","Name":" "}]`)
	}))
	defer server.Close()
	a := testApp(t, t.TempDir())
	delete(a.state.Series, "s")
	a.applyConfig(sdk.Config{"serverUrl": server.URL, "apiKey": "test", "tmdbKey": "mock"})
	names := map[string]string{"1": "国产剧集", "23286": "日韩剧集", "28648": "欧美剧集", "74781": "未命名媒体库"}
	for id := range names {
		a.state.Series[id] = &SeriesState{LibraryID: id, SeriesID: id}
	}
	a.state.Series["1"].LibraryName = "库 1"
	a.state.Series["b"] = &SeriesState{LibraryID: "1", SeriesID: "b", LibraryName: "旧名称"}
	var scope struct{ Libraries []scopeLibrary }
	request(t, a, "series?scope=1", nil, 200, &scope)
	if len(scope.Libraries) != 4 || calls.Load() != 1 {
		t.Fatal(scope)
	}
	for _, lib := range scope.Libraries {
		if lib.Name != names[lib.ID] || lib.ID == "1" && lib.Count != 2 || a.state.Series[lib.ID].LibraryName != lib.Name {
			t.Fatal(lib)
		}
	}
	a.state.Series["23286"].LibraryName = ""
	for range 2 {
		request(t, a, "status?libraries=1", nil, 200, nil)
	}
	if calls.Load() != 2 || a.state.Series["23286"].LibraryName != "日韩剧集" {
		t.Fatal("missing or repeated host request")
	}
	a.flushScan()
	if loadState(a.stateDir).Series["b"].LibraryName != "国产剧集" {
		t.Fatal("library name not persisted")
	}
}

func TestTemporaryClassification(t *testing.T) {
	if !temporaryError(context.DeadlineExceeded) || !temporaryError(transientHostError{error: context.DeadlineExceeded}) || !temporaryError(transientTMDBError{fmt.Errorf("503")}) || temporaryError(errTMDBAuth) || temporaryError(errHostAuth) {
		t.Fatal("incorrect temporary error classification")
	}
}
