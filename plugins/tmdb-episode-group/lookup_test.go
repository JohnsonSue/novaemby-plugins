package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestLibraryLookup(t *testing.T) {
	a := testApp(t, t.TempDir())
	s := a.state.Series["s"]
	s.GroupID = testGroup
	s.Stale = true
	s.Written = &writeSummary{Skipped: 2}

	var native, fallback, remote atomic.Int32
	var fail atomic.Bool
	records := []hostSeries{
		{ID: "a", LibraryID: "L", Type: "Series", Name: "无职转生", OriginalTitle: "Mushoku Tensei", ProductionYear: 2021, ProviderIDs: map[string]string{"Tmdb": "94664"}},
		{ID: "b", Name: "无职转生 特别篇", Type: "Series"},
		{ID: "s", Name: "Money Heist", Type: "Series", ParentID: "L", ProviderIDs: map[string]string{"tmdb": "71446"}},
	}
	for i := 0; i < 60; i++ {
		records = append(records, hostSeries{ID: fmt.Sprint(i), Name: "测试剧"})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/VirtualFolders") {
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/emby/Items" || q.Get("IncludeItemTypes") != "Series" || !strings.Contains(q.Get("Fields"), "OriginalTitle") {
			t.Error(r.URL.Path)
		}
		if q.Has("SearchTerm") {
			native.Add(1)
			switch q.Get("SearchTerm") {
			case "转生":
				json.NewEncoder(w).Encode(map[string]any{"Items": records[:2]})
			case "无职":
				json.NewEncoder(w).Encode(map[string]any{"Items": records[:1]})
			case "tEnSeI":
				w.WriteHeader(400)
			case "71446":
				fmt.Fprint(w, `{"Items":[]}`)
			default:
				json.NewEncoder(w).Encode(map[string]any{"Items": records[:3]})
			}
			return
		}
		if q.Get("ParentId") != "L" {
			t.Error("missing library scope")
		}
		fallback.Add(1)
		off, _ := strconv.Atoi(q.Get("StartIndex"))
		json.NewEncoder(w).Encode(map[string]any{"Items": records[off:min(off+15, len(records))], "TotalRecordCount": len(records)})
	}))
	defer server.Close()
	a.applyConfig(sdk.Config{"serverUrl": server.URL, "apiKey": "host"})
	a.tmdb.hc.Transport = transport(func(*http.Request) (*http.Response, error) { remote.Add(1); return mockReply(500, ""), nil })
	before, _ := json.Marshal(a.state)
	lookup := func(term string, limit int, n int) []lookupResult {
		t.Helper()
		var result struct{ Items []lookupResult }
		request(t, a, "lookup?q="+url.QueryEscape(term)+"&limit="+strconv.Itoa(limit), nil, 200, &result)
		if len(result.Items) != n {
			t.Fatal(term, result)
		}
		return result.Items
	}
	for _, q := range []string{" ", "", strings.Repeat("剧", 101)} {
		request(t, a, "lookup?q="+url.QueryEscape(q), nil, 400, nil)
	}
	if native.Load() != 0 {
		t.Fatal("invalid input reached host")
	}
	v := lookup("  无职  ", 0, 1)[0]
	if v.TV != 94664 || v.Year != 2021 || v.Scanned || fallback.Load() != 0 || native.Load() != 1 {
		t.Fatal(v)
	}
	if v := lookup("转生", 20, 2)[1]; v.TV != 0 || v.LibraryID != "L" {
		t.Fatal("missing local entry", v)
	}
	if v := lookup("tEnSeI", 0, 1)[0]; v.Name != "无职转生" {
		t.Fatal(v)
	}
	if v := lookup("71446", 1, 1)[0]; !v.Scanned || !v.Stale || v.GroupID != testGroup || v.Written == nil {
		t.Fatal(v)
	}
	lookup("money HEIST", 5, 1)
	lookup("测试", 0, 20)
	lookup("测试", 200, 50)
	lookup("测试", 1, 1)
	lookup("不存在", 20, 0)
	fail.Store(true)
	request(t, a, "lookup?q=x", nil, 502, nil)
	after, _ := json.Marshal(a.state)
	if !bytes.Equal(before, after) || remote.Load() != 0 {
		t.Fatal("search mutated state or used TMDB")
	}
}

func TestSingleDetect(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	var episodes, other, tv, lists, details atomic.Int32
	var throttle, block atomic.Bool
	entered := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Items/target":
			fmt.Fprint(w, `{"Id":"target","Name":"无职转生","ProductionYear":2021,"Type":"Series","LibraryId":"L","ProviderIds":{"Tmdb":"94664"}}`)
		case "/emby/Items/missing":
			w.WriteHeader(404)
		case "/emby/Items/none":
			fmt.Fprint(w, `{"Id":"none","Type":"Series"}`)
		case "/emby/Items/bad":
			w.WriteHeader(500)
		case "/emby/Items":
			q := r.URL.Query()
			if q.Get("ParentId") != "target" || q.Get("IncludeItemTypes") != "Episode" {
				other.Add(1)
				w.WriteHeader(400)
				return
			}
			episodes.Add(1)
			if block.Load() {
				entered <- struct{}{}
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `{"TotalRecordCount":1,"Items":[{"Id":"episode","SeriesId":"target","ParentIndexNumber":1,"IndexNumber":1}]}`)
		default:
			other.Add(1)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	a.applyConfig(sdk.Config{"serverUrl": server.URL, "apiKey": "host", "tmdbKey": "mock"})
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/3/tv/94664":
			tv.Add(1)
			if throttle.Load() {
				h := mockReply(429, "")
				h.Header.Set("Retry-After", "0")
				return h, nil
			}
			return mockReply(200, `{"id":94664,"seasons":[{"season_number":1,"episode_count":1}]}`), nil
		case "/3/tv/94664/episode_groups":
			lists.Add(1)
			return mockReply(200, fmt.Sprintf(`{"results":[{"id":"%s"}]}`, testGroup)), nil
		case "/3/tv/episode_group/" + testGroup:
			details.Add(1)
			return mockReply(200, fmt.Sprintf(`{"id":"%s","name":"TV","groups":[{"order":1,"episodes":[{"order":0,"id":9,"show_id":94664,"name":"分集","overview":"简介","air_date":"2021-01-01"}]}]}`, testGroup)), nil
		}
		other.Add(1)
		return mockReply(400, ""), nil
	})
	orig := a.state.Series["s"]
	if err := a.store.SetIgnored(orig.scope(), 0, true); err != nil {
		t.Fatal(err)
	}
	a.restoreRecords()
	saved := a.store.Get(orig.scope())
	start := func(mode, id string) Job {
		var reply struct {
			JobID   string
			Started bool
		}
		request(t, a, "detect", detectRequest{Mode: mode, SeriesIDs: []string{id}}, 200, &reply)
		if !reply.Started {
			t.Fatal(reply)
		}
		return Job{ID: reply.JobID}
	}
	for id, msg := range map[string]string{"none": "补全 TMDB ID", "missing": "已删除", "bad": "读取目标剧集失败"} {
		result := waitJob(t, a, start("full", id))
		if result.State != "failed" || result.Failed != 1 || !strings.Contains(result.Error, msg) || a.getSeriesState(id) != nil {
			t.Fatal(result)
		}
	}
	if tv.Load() != 0 || episodes.Load() != 0 || readCheckpoint(dir) != nil {
		t.Fatal("invalid target queried")
	}
	block.Store(true)
	job := start("full", "target")
	select {
	case <-entered:
	case <-time.After(time.Second):
		a.jobs.cancel(job.ID)
		t.Fatal("not entered")
	}
	request(t, a, "detect", detectRequest{SeriesIDs: []string{"target"}}, 409, nil)
	a.jobs.cancel(job.ID)
	if j := waitJob(t, a, job); j.State != "cancelled" || a.getSeriesState("target") != nil || readCheckpoint(dir) != nil {
		t.Fatal(j)
	}
	block.Store(false)
	// Keep a real resumable manifest and a different running bulk job intact.
	cp, _, err := a.beginScan(&detectRequest{Mode: "incremental"}, a.cfg, a.tmdb)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(scanFile(dir))
	bulk := a.jobs.start(t.Context(), "detect", func(ctx context.Context, j *Job) { <-ctx.Done() })
	defer a.jobs.cancel(bulk.ID)
	for _, mode := range []string{"full", "incremental", "force"} {
		j := waitJob(t, a, start(mode, "target"))
		if j.State != "done" || j.Checked != 1 || j.Total != 1 || j.Kind != "single" {
			t.Fatal(j)
		}
	}
	var page struct {
		Items []SeriesState
		Total int
	}
	request(t, a, "series?filter=all&seriesId=target", nil, 200, &page)
	if page.Total != 1 || page.Items[0].Name != "无职转生" || page.Items[0].Year != 2021 || page.Items[0].Class != "aligned" || len(page.Items[0].Decision.Groups) != 1 || page.Items[0].Decision.AutoID != "" {
		t.Fatal(page)
	}
	if tv.Load() != 2 || lists.Load() != 2 || details.Load() != 2 || episodes.Load() != 4 || other.Load() != 0 {
		t.Fatal("unexpected traffic", tv.Load(), lists.Load(), details.Load(), episodes.Load(), other.Load())
	}
	if a.jobs.latest("detect").ID != bulk.ID || a.state.Series["s"] != orig || a.store.Get(orig.scope()) != saved {
		t.Fatal("bulk or sibling changed")
	}
	var st struct{ Counts map[string]int }
	request(t, a, "status", nil, 200, &st)
	if st.Counts["aligned"] != 1 || st.Counts["total"] != 2 || st.Counts["ignored"] != 1 {
		t.Fatal(st)
	}
	// The overlapping bulk worker skips groups on aligned shows. It must
	// not remove the candidates just returned by the single job.
	target := scanTarget{libID: "L", hs: seriesIdentity{ID: "target", Name: "无职转生", ProductionYear: 2021}, tv: 94664}
	hc, _ := a.cfg.hostClient()
	bctx := context.WithValue(t.Context(), scanKey{}, &scanCounters{started: bulk.StartedAt, httpSlots: a.tmdb.sem})
	if result, ok := a.scanOne(bctx, hc, a.tmdb, a.cfg, target, false); !ok || result.Failed || result.found || !a.getSeriesState("target").hasGroups() {
		t.Fatal("bulk scan lost single candidates", result)
	}
	if lists.Load() != 2 || details.Load() != 2 || episodes.Load() != 5 || tv.Load() != 2 {
		t.Fatal("aligned bulk scan requested new details")
	}
	if restored := loadState(dir).Series["target"]; restored == nil || restored.loadGroups(dir) != nil || len(restored.Decision.Groups) != 1 {
		t.Fatal("single result did not survive restart")
	}
	before, _ := json.Marshal(a.getSeriesState("target"))
	throttle.Store(true)
	j := waitJob(t, a, start("force", "target"))
	after, _ := json.Marshal(a.getSeriesState("target"))
	now, _ := os.ReadFile(scanFile(dir))
	if j.State != "failed" || !strings.Contains(j.Error, "限流") || tv.Load() != 5 || !bytes.Equal(before, after) || !bytes.Equal(raw, now) || readCheckpoint(dir).ID != cp.ID {
		t.Fatal(j)
	}
}
