package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

const testGroup = "5eb730dfca7ec6001f7beb51"
const otherGroup = "69bd6362156643fd018c216c"

func TestClassify(t *testing.T) {
	type V = mapping.Vector
	main := V{1: 17, 2: 6}
	eight := V{1: 1, 2: 1, 3: 1, 4: 1, 5: 1, 6: 1, 7: 1, 8: 1}
	nine := V{1: 1, 2: 1, 3: 1, 4: 1, 5: 1, 6: 1, 7: 1, 8: 1, 9: 1}
	for _, tt := range []struct {
		name                   string
		local, main, candidate V
		exact                  int
		class                  string
	}{
		{"same ignoring specials", V{0: 10, 1: 17, 2: 6}, main, nil, 0, "aligned"},
		{"8 of 9 seasons", eight, nine, nil, 0, "subset"},
		{"missing episodes", V{1: 12}, main, V{1: 14}, 0, "subset"},
		{"Seasons", V{1: 12}, V{1: 17}, V{1: 12}, 1, "needs"},
		{"CN", V{1: 25, 2: 26, 3: 24, 4: 26, 5: 13}, V{1: 52, 2: 78, 3: 78, 4: 78, 5: 39}, nil, 1, "needs"},
		{"non consecutive seasons", V{2: 6}, main, nil, 0, "subset"},
		{"two exact", V{1: 18}, main, V{1: 18}, 2, "needs"},
		{"same season keys", V{1: 18}, main, V{1: 12}, 0, "suspicious"},
		{"same total", V{1: 20}, main, V{1: 15, 2: 5}, 0, "suspicious"},
		{"prefix alone", V{1: 18}, main, V{1: 18, 2: 6}, 0, "unmatched"},
		{"Andor", V{1: 12}, V{1: 12, 2: 12}, V{1: 12, 2: 12}, 0, "subset"},
		{"unrelated", V{1: 18}, main, V{1: 17, 2: 6}, 0, "unmatched"},
		{"none", V{1: 18}, main, nil, 0, "unmatched"},
		{"no main", V{1: 1}, nil, nil, 0, "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := SeriesState{LocalCounts: tt.local, MainCounts: tt.main, Decision: mapping.Decision{ExactCount: tt.exact, Groups: []mapping.Candidate{{Counts: tt.candidate}}}}
			applyRecord(&s, mapping.Record{Mode: "open"})
			if s.Class != tt.class || s.NeedsGroup != (tt.class == "needs") || s.Suspicious != (tt.class == "suspicious") {
				t.Fatal(s)
			}
			applyRecord(&s, mapping.Record{Mode: "open", Ignored: true})
			if s.NeedsGroup || s.Suspicious || !s.matches("ignored") {
				t.Fatal("ignored leaked")
			}
		})
	}
}

func testApp(t *testing.T, dir string) *App {
	t.Helper()
	st, err := mapping.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{stateDir: dir, store: st, state: loadState(dir), jobs: newJobManager(), previews: map[string]*Preview{}, rootCtx: t.Context()}
	if a.state.Series["s"] == nil {
		a.state.Series["s"] = &SeriesState{LibraryID: "L", SeriesID: "s", TV: 71446, Name: "纸房子", LocalCounts: mapping.Vector{1: 1}, MainCounts: mapping.Vector{1: 2}}
	}
	a.restoreRecords()
	return a
}

func request(t *testing.T, a *App, route string, body any, want int, out any) {
	t.Helper()
	path, q, _ := strings.Cut(route, "?")
	query, _ := url.ParseQuery(q)
	method := "GET"
	var data []byte
	if body != nil {
		method = "POST"
		data, _ = json.Marshal(body)
	}
	h := a.routes()[method+" /api/tvgroup/"+path]
	if h == nil {
		t.Fatalf("missing route %s", path)
	}
	ctx, disconnect := context.WithCancel(t.Context())
	resp := h(&sdk.Host{}, &sdk.Request{User: &sdk.User{IsAdmin: true}, Body: data, Query: query, Context: ctx})
	disconnect() // Simulate the page going away immediately after the response.
	if resp.Status != want {
		t.Fatalf("%s status=%d expected=%d %s", route, resp.Status, want, resp.Body)
	}
	if out != nil {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIgnoredUpgradeAndFilters(t *testing.T) {
	dir := t.TempDir()
	// Literal pre-1.0.0 record without Ignored.
	raw := `{"Version":1,"Items":{"{\"Library\":\"L\",\"Series\":\"s\",\"TV\":71446}":{"Scope":{"Library":"L","Series":"s","TV":71446},"Mode":"manual","GroupID":"5eb730dfca7ec6001f7beb51","Fingerprint":"layout","Rev":4,"Stale":false}}}`
	if e := os.WriteFile(filepath.Join(dir, "episode-mappings-v1.json"), []byte(raw), 0600); e != nil {
		t.Fatal(e)
	}
	a := testApp(t, dir)
	check := func(ignored, configured int) {
		t.Helper()
		var st struct{ Counts map[string]int }
		request(t, a, "status", nil, 200, &st)
		for filter, n := range map[string]int{"ignored": ignored, "configured": configured, "needs": 0, "suspicious": 0, "all": 1} {
			var got struct{ Total int }
			request(t, a, "series?filter="+filter, nil, 200, &got)
			if got.Total != n || filter != "all" && st.Counts[filter] != n {
				t.Fatal(filter, got, st)
			}
		}
	}
	check(0, 1)
	request(t, a, "ignore", map[string]any{"seriesId": "s"}, 200, nil)
	a = testApp(t, dir)
	check(1, 0)
	s := a.state.Series["s"]
	if s.GroupID != testGroup || s.Mode != "manual" || s.Rev != 5 {
		t.Fatal(s)
	}
	j := &Job{}
	a.runAutoapply(t.Context(), j, nil, []string{"s"})
	if j.Skipped != 1 || j.Results[0].Status != "ignored" {
		t.Fatal(j)
	}
	request(t, a, "ignore", map[string]any{"seriesId": "s", "ignored": false}, 200, nil)
	check(0, 1)
	request(t, a, "unassign", map[string]string{"seriesId": "s"}, 200, nil)
	for _, v := range []bool{true, false} {
		request(t, a, "ignore", map[string]any{"seriesId": "s", "ignored": v}, 200, nil)
	}
	if a.store.Get(s.scope()).Mode != "disabled" {
		t.Fatal("ignore reset disabled mapping")
	}
	request(t, a, "resume-auto", map[string]string{"seriesId": "s"}, 200, nil)
	check(0, 0)
}

func TestManifestRoutes(t *testing.T) {
	var d struct {
		Version, Author, ID, MinServerVersion string
		Config                                []struct {
			Key, Type, Description string
			Required               bool
		}
		Routes []struct {
			Path, Method, Auth string
			TimeoutSec         int
		}
	}
	b, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`).MatchString(d.Version) || d.Author != "sirie" || d.ID != "tmdb-episode-group" || d.MinServerVersion != "0.18.12" {
		t.Fatal("manifest identity")
	}
	keys := []string{"tmdbKey", "apiKey", "serverUrl", "language", "cacheDays"}
	types := []string{"secret", "secret", "string", "select", "select"}
	if len(d.Config) != len(keys) {
		t.Fatal("unexpected number of settings", len(d.Config))
	}
	for i, c := range d.Config {
		if c.Key != keys[i] || c.Type != types[i] || c.Required != (i == 0 || i >= 3) || c.Description == "" || strings.Contains(c.Description, "默认") || strings.Contains(c.Description, "范围") {
			t.Fatalf("invalid setting: %+v", c)
		}
	}
	routes := (&App{}).routes()
	for _, r := range d.Routes {
		key := r.Method + " " + r.Path
		h := routes[key]
		if h == nil || r.Auth != "admin" || h(nil, &sdk.Request{User: &sdk.User{}}).Status != 403 {
			t.Fatal(key)
		}
		if (strings.HasSuffix(r.Path, "/ignore") || strings.HasSuffix(r.Path, "/apply")) && r.TimeoutSec != 10 {
			t.Fatal(r)
		}
		delete(routes, key)
	}
	if len(routes) != 0 {
		t.Fatal("undeclared routes")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func waitJob(t *testing.T, a *App, j Job) *Job {
	t.Helper()
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); {
		got := a.jobs.get(j.ID)
		if got != nil && !got.running() {
			return got
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("job timeout")
	return nil
}

func TestApplyEndToEnd(t *testing.T) {
	// Mock TMDB returns a valid group and a known empty one.
	a := testApp(t, t.TempDir())
	var writes, images atomic.Int32
	var missing, changed, partial, readonly, extraEpisode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-Emby-Token") != "host" {
			t.Error("host credential")
		}
		item := map[string]any{"Id": "e", "SeriesId": "s", "Name": "old", "ParentIndexNumber": 1, "IndexNumber": 1, "ProviderIds": map[string]string{"Imdb": "tt123"}}
		if writes.Load() > 0 {
			item["Name"] = "new"
			item["Overview"] = "plot"
			item["PremiereDate"] = "2020-01-01"
			item["ProviderIds"] = map[string]string{"Tmdb": "101", "Imdb": "tt123"}
		}
		switch r.URL.Path {
		case "/emby/Items/s":
			io.WriteString(w, `{"Id":"s","Name":"纸房子","ProviderIds":{"Tmdb":"71446"}}`)
		case "/emby/Items":
			n := 1
			if partial.Load() {
				n++
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{item}, "TotalRecordCount": n})
		case "/emby/Items/e":
			if r.Method == "POST" {
				if readonly.Load() {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				var patch hostItem
				if json.NewDecoder(r.Body).Decode(&patch) != nil || patch.Name != "new" || patch.ProviderIDs["Imdb"] != "tt123" || patch.ProviderIDs["Tmdb"] != "101" {
					t.Error("unexpected patch", patch)
				}
				writes.Add(1)
				w.WriteHeader(204)
				return
			}
			_ = json.NewEncoder(w).Encode(item)
		case "/emby/Items/e/RemoteImages/Download":
			if r.URL.Query().Get("ImageUrl") != "https://image.tmdb.org/t/p/w780/test.jpg" {
				t.Error("bad still")
			}
			images.Add(1)
			w.WriteHeader(204)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	a.cfg = parseConfig(sdk.Config{"serverUrl": srv.URL, "apiKey": "host", "tmdbKey": "tmdb", "language": "en-US", "writeMode": "replace", "writeStills": true})
	a.tmdb = newTMDB(a.cfg)
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.themoviedb.org" || r.Header.Get("X-Emby-Token") != "" {
			t.Error("unexpected target")
		}
		var b string
		switch r.URL.Path {
		case "/3/tv/71446":
			b = `{"id":71446,"networks":[{"id":213,"name":"Netflix"}],"seasons":[{"season_number":1,"episode_count":2}]}`
		case "/3/tv/71446/episode_groups":
			b = fmt.Sprintf(`{"results":[{"id":"%s","network":{"id":213,"name":"Netflix"},"type":4,"description":"B站版本 在emby中显示"},{"id":"%s","name":"Temporadas"}]}`, testGroup, otherGroup)
			if missing.Load() {
				b = `{"results":[]}`
			}
		case "/3/tv/episode_group/" + otherGroup:
			b = fmt.Sprintf(`{"id":"%s","groups":[],"episode_count":0,"group_count":0}`, otherGroup)
		case "/3/tv/episode_group/" + testGroup:
			id := 101
			if changed.Load() {
				id++
			}
			b = fmt.Sprintf(`{"id":"%s","name":"Parts","groups":[{"order":0,"episodes":[{"order":0,"id":3,"show_id":71446},{"order":1,"id":4,"show_id":71446}]},{"order":2,"name":"Extras & Behind the Scenes","episodes":[]},{"order":1,"episodes":[{"id":%d,"name":"new","overview":"plot","order":0,"show_id":71446,"air_date":"2020-01-01","still_path":"/test.jpg"}]}]}`, testGroup, id)
			if extraEpisode.Load() {
				b = strings.Replace(b, `"still_path":"/test.jpg"}`, `"still_path":"/test.jpg"},{"order":1,"id":102,"show_id":71446}`, 1)
			}
		default:
			t.Error(r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
	})
	b := map[string]any{"seriesId": "s", "groupId": testGroup}
	var pv Preview
	preview := func() {
		delete(b, "previewId")
		request(t, a, "preview", b, 200, &pv)
		b["previewId"] = pv.ID
	}
	apply := func() *Job {
		var job Job
		request(t, a, "apply", b, 202, &job)
		return waitJob(t, a, job)
	}
	var bad struct {
		Error struct{ Code, Message string }
	}
	request(t, a, "preview", map[string]string{"seriesId": "s", "groupId": otherGroup}, 422, &bad)
	if bad.Error.Code != "INVALID_GROUP" || !strings.Contains(bad.Error.Message, "该剧集组数据异常") {
		t.Fatal(bad)
	}
	// Even a network ID hit is irrelevant if the candidate has an extra episode.
	extraEpisode.Store(true)
	var nonExact Preview
	request(t, a, "preview", b, 200, &nonExact)
	if gm := nonExact.GroupMeta; gm.PlatformMatch || gm.PlatformName != "" || gm.NetworkID != 213 {
		t.Fatal(gm)
	}
	extraEpisode.Store(false)
	preview()
	if gm := pv.GroupMeta; gm.TypeName != "Digital" || !gm.PlatformMatch || gm.NetworkID != 213 || gm.SpecialCount != 2 || gm.Description != "B站版本 在emby中显示" {
		t.Fatal(gm)
	}
	b["writeMode"] = "invalid"
	request(t, a, "apply", b, 400, nil)
	delete(b, "writeMode")
	b["writeStills"] = "yes"
	request(t, a, "apply", b, 400, nil)
	delete(b, "writeStills")
	b["groupId"] = otherGroup
	request(t, a, "apply", b, 409, nil)
	b["groupId"] = testGroup
	for _, flag := range []*atomic.Bool{&missing, &partial, &changed} {
		flag.Store(true)
		if j := apply(); j.State != "failed" || writes.Load() != 0 || a.getSeriesState("s").GroupID != "" {
			t.Fatal(j)
		}
		flag.Store(false)
	}
	for _, v := range []bool{true, false} {
		request(t, a, "ignore", map[string]any{"seriesId": "s", "ignored": v}, 200, nil)
	}
	request(t, a, "apply", b, 409, nil)
	preview()
	a.previews[pv.ID].ExpiresAt = 0
	request(t, a, "apply", b, 409, nil)
	preview()
	b["writeMode"] = "replace"
	b["writeStills"] = true
	if j := apply(); j.State != "done" || j.OK != 1 || j.ImagesOK != 1 || j.ImagesFailed != 0 || j.Results[0].ImageStatus != "ok" || writes.Load() != 1 || images.Load() != 1 {
		t.Fatal(j)
	}
	first := a.getSeriesState("s")
	if w := testApp(t, a.stateDir).getSeriesState("s").Written; w == nil || w.OK != 1 || w.Images != 1 {
		t.Fatal("missing persisted write result", w)
	}
	if first.Mode != "manual" || first.GroupID != testGroup || a.cfg.WriteMode != "fill" || a.cfg.WriteStills {
		t.Fatal("mapping or defaults")
	}
	var page struct{ Items []SeriesState }
	request(t, a, "series?filter=configured", nil, 200, &page)
	if len(page.Items) != 1 || page.Items[0].GroupMeta[testGroup] != pv.GroupMeta || !page.Items[0].Decision.Groups[1].Unavailable {
		t.Fatal(page)
	}
	delete(b, "writeMode")
	delete(b, "writeStills")
	preview()
	if pv.WriteMode != "fill" || pv.WriteStills {
		t.Fatal("temporary preferences persisted")
	}
	if j := apply(); j.State != "done" || j.Skipped != 1 || a.getSeriesState("s").Rev != first.Rev || images.Load() != 1 {
		t.Fatal(j)
	}
	var job Job
	request(t, a, "scrape", b, 202, &job)
	if j := waitJob(t, a, job); j.State != "done" || writes.Load() != 1 {
		t.Fatal(j)
	}
	writes.Store(0)
	readonly.Store(true)
	preview()
	if j := apply(); j.Skipped != 1 || j.OK != 0 || writes.Load() != 0 || !strings.Contains(j.Results[0].Message, "只读") {
		t.Fatal(j)
	}
}

func TestFieldProtection(t *testing.T) {
	item := &hostItem{Name: "keep", LockedFields: []string{"Overview", "Images", "ProviderIds"}}
	ep := mapping.Episode{ID: 42, Title: "new", Overview: "text", Still: "/x.jpg"}
	patch, img := episodePatch(item, ep, "fill", true)
	if len(patch) != 0 || img != "" {
		t.Fatal(patch, img)
	}
	item.LockData = true
	patch, img = episodePatch(item, ep, "replace", true)
	if len(patch) != 0 || img != "" {
		t.Fatal("locked")
	}
}

func TestCancelJob(t *testing.T) {
	m := newJobManager()
	j := m.start(t.Context(), "apply", func(ctx context.Context, j *Job) { <-ctx.Done() })
	if !m.cancel(j.ID) {
		t.Fatal("missing job")
	}
	if got := waitJob(t, &App{jobs: m}, *j); got.State != "cancelled" {
		t.Fatal(got.State)
	}
}

func TestSeasonCollapseUpgrade(t *testing.T) {
	a := testApp(t, t.TempDir())
	s := a.state.Series["s"]
	s.TV = 296834
	const id = "68997bba0c851e75ae92f368"
	var items []map[string]any
	var episodes []map[string]int
	for i := 1; i <= 30; i++ {
		items = append(items, map[string]any{"Id": fmt.Sprint(i), "IndexNumber": i, "ParentIndexNumber": 1})
		episodes = append(episodes, map[string]int{"order": i - 1, "id": 100 + i, "show_id": s.TV})
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Items/s":
			io.WriteString(w, `{"Id":"s","Name":"华山论剑","ProviderIds":{"Tmdb":"296834"}}`)
		case "/emby/Items":
			json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": 30})
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer host.Close()
	a.cfg = parseConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "key", "language": "en-US"})
	a.tmdb = newTMDB(a.cfg)
	var collapsed atomic.Bool
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/3/tv/296834":
			seasons := `[{"season_number":1,"episode_count":31}]`
			if collapsed.Load() {
				seasons = `[{"season_number":0,"episode_count":3},{"season_number":1,"episode_count":8},{"season_number":2,"episode_count":8},{"season_number":3,"episode_count":8},{"season_number":4,"episode_count":6}]`
			}
			body = fmt.Sprintf(`{"id":296834,"networks":[{"id":2007,"name":"Tencent Video"}],"seasons":%s}`, seasons)
		case "/3/tv/296834/episode_groups":
			body = fmt.Sprintf(`{"results":[{"id":"%s","type":2,"description":"正片合集","network":null}]}`, id)
		case "/3/tv/episode_group/" + id:
			b, _ := json.Marshal(episodes)
			body = fmt.Sprintf(`{"id":"%s","name":"华山论剑","groups":[{"order":1,"episodes":%s}]}`, id, b)
		default:
			t.Error(r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	auto := func(want string) JobResult {
		t.Helper()
		var job Job
		request(t, a, "autoapply", map[string]any{"seriesIds": []string{"s"}}, 202, &job)
		j := waitJob(t, a, job)
		if j.State != "done" || len(j.Results) != 1 || j.Results[0].Status != want {
			t.Fatal(j)
		}
		return j.Results[0]
	}
	auto("applied")
	original := a.getSeriesState("s")
	collapsed.Store(true)
	res := auto("needs_confirm")
	got := a.getSeriesState("s")
	if !got.Stale || got.GroupID != id || got.Mode != "auto" || !got.NeedsConfirm || got.Rev != original.Rev+1 || got.Warning != res.Message {
		t.Fatal(got, res)
	}
	for _, text := range []string{"Tencent Video", "4 季", "S1×8 · S2×8 · S3×8 · S4×6", "1 季", "S1×30", "华山论剑", "Absolute"} {
		if !strings.Contains(got.Warning, text) {
			t.Fatal(text, got.Warning)
		}
	}
	b := map[string]any{"seriesId": "s", "groupId": id}
	var pv Preview
	request(t, a, "preview", b, 200, &pv)
	if !pv.NeedsConfirm || pv.Warning != got.Warning || pv.GroupMeta.Description != "正片合集" || pv.GroupMeta.PlatformMatch {
		t.Fatal(pv)
	}
	b["previewId"] = pv.ID
	request(t, a, "assign", b, 200, nil)
	auto("manual")
	got = a.getSeriesState("s")
	if got.Stale || got.Mode != "manual" || !got.NeedsConfirm || got.GroupID != id {
		t.Fatal(got)
	}
}

func TestWriteLifetime(t *testing.T) {
	a := testApp(t, t.TempDir())
	for _, kind := range []string{"scrape", "apply"} {
		root, stop := context.WithCancel(t.Context())
		ready := make(chan time.Time, 1)
		j := a.jobs.start(root, kind, func(ctx context.Context, j *Job) {
			deadline, _ := ctx.Deadline()
			ready <- deadline
			<-ctx.Done()
		})
		if d := time.Until(<-ready); d > 20*time.Minute || d < 19*time.Minute {
			t.Fatalf("deadline %s", d)
		}
		stop()
		if got := waitJob(t, a, *j); got.State != "cancelled" {
			t.Fatal(got)
		}
	}
	// A shorter parent deadline exercises the same timeout and unlock path.
	hc := newHostClient("http://example.invalid", "host")
	hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	op := operation{hc: hc, rec: a.store.Get(a.state.Series["s"].scope())}
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	j := a.jobs.start(ctx, "apply", func(ctx context.Context, j *Job) {
		a.updateEpisode(ctx, &op, scrapeWork{row: LocalRow{ItemID: "e"}})
	})
	got := waitJob(t, a, *j)
	if got.State != "failed" || !strings.Contains(got.Error, "超时") || len(a.jobs.writer) != 0 {
		t.Fatal(got)
	}
}

func TestImageRetry(t *testing.T) {
	hc := newHostClient("http://example.invalid", "secret")
	check := func() error { return nil }
	var attempts []time.Time
	hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		attempts = append(attempts, time.Now())
		if len(attempts) == 1 {
			return nil, fmt.Errorf("temporary failure secret")
		}
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	})
	err := hc.DownloadRemoteImage(t.Context(), "e", "/a.jpg", check)
	if err == nil || strings.Contains(err.Error(), "secret") || len(attempts) != 3 ||
		attempts[1].Sub(attempts[0]) < time.Second || attempts[2].Sub(attempts[1]) < 2*time.Second {
		t.Fatal(err, attempts)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1150*time.Millisecond)
	defer cancel()
	attempts = nil
	hc.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		attempts = append(attempts, time.Now())
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"8"}}, Body: http.NoBody}, nil
	})
	if err := hc.DownloadRemoteImage(ctx, "e", "/a.jpg", check); err != context.DeadlineExceeded || len(attempts) != 1 {
		t.Fatal(err, attempts)
	}
}

func TestImagesAfterText(t *testing.T) {
	a := testApp(t, t.TempDir())
	s := a.state.Series["s"]
	plan := selectionPlan{series: s}
	const n = 8
	var writes, photos, active atomic.Int32
	allFour := make(chan struct{})
	updated := make([]atomic.Bool, n+1)
	for i := 1; i <= n; i++ {
		plan.work = append(plan.work, scrapeWork{row: LocalRow{ItemID: fmt.Sprint(i), Season: 1, Number: i}, ep: mapping.Episode{ID: i, Title: "new", Still: "/x.jpg"}})
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscanf(r.URL.Path, "/emby/Items/%d", &id)
		switch {
		case r.Method == "GET":
			w.Header().Set("Content-Type", "application/json")
			item := hostItem{ID: fmt.Sprint(id)}
			if updated[id].Load() {
				item.Name = "new"
				item.ProviderIDs = map[string]string{"Tmdb": fmt.Sprint(id)}
			}
			json.NewEncoder(w).Encode(item)
		case strings.HasSuffix(r.URL.Path, "/RemoteImages/Download"):
			if writes.Load() != n || len(a.jobs.writer) != 0 {
				t.Error("images started before metadata completed or with writer held")
			}
			photos.Add(1)
			count := active.Add(1)
			defer active.Add(-1)
			if count > 4 {
				t.Error("image limit exceeded")
			}
			if count == 4 && photos.Load() == 4 {
				close(allFour)
			}
			select {
			case <-allFour:
			case <-time.After(2 * time.Second):
				t.Error("four downloads never started")
			}
			if id == 1 {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(204)
		default:
			writes.Add(1)
			updated[id].Store(true)
			w.WriteHeader(204)
		}
	}))
	defer host.Close()
	hc := newHostClient(host.URL, "key")
	a.cfg = Config{HostRoot: host.URL, HostKey: "key", WriteStills: true, WriteMode: "replace"}
	op := operation{hc: hc, cfg: a.cfg, rec: a.store.Get(s.scope())}
	j := a.jobs.start(a.rootCtx, "apply", func(ctx context.Context, j *Job) { a.runScrape(ctx, j, &op, &plan) })
	got := waitJob(t, a, *j)
	if got.State != "done" || got.OK != n || got.Failed != 0 || got.ImagesOK != n-1 || got.ImagesFailed != 1 || photos.Load() != n ||
		s.Written != nil || got.Results[0].Status != "ok" || got.Results[0].ImageStatus != "failed" || !updated[1].Load() {
		t.Fatal(got)
	}
}

// Opt-in full lifecycle measurement. Use a dedicated non-race process for RSS.
func TestMemoryWorkload(t *testing.T) {
	if os.Getenv("TVGROUP_MEMTEST") == "" {
		t.Skip("set TVGROUP_MEMTEST=1 for two scans and a 48-episode write")
	}
	defer debug.SetGCPercent(debug.SetGCPercent(50))
	const shows = 820
	a := testApp(t, t.TempDir())
	delete(a.state.Series, "s")
	var writes, reads atomic.Int32
	var updated [49]atomic.Bool
	size := func(id int) int {
		if id == 1 {
			return 48
		}
		return 12 + id%13
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
		case "/emby/Items":
			q := r.URL.Query()
			var id, offset int
			fmt.Sscan(q.Get("StartIndex"), &offset)
			series := q.Get("IncludeItemTypes") == "Series"
			total := shows
			if !series {
				fmt.Sscan(q.Get("ParentId"), &id)
				total = size(id)
			}
			fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[`, total)
			for i := offset + 1; i <= min(total, offset+500); i++ {
				if i != offset+1 {
					fmt.Fprint(w, ",")
				}
				if series {
					fmt.Fprintf(w, `{"Id":"%d","Name":"示例剧集 %d","ProviderIds":{"Tmdb":"%d"}}`, i, i, i)
				} else {
					fmt.Fprintf(w, `{"Id":"e%d-%d","SeriesId":"%d","Name":"第%d集","IndexNumber":%d,"ParentIndexNumber":1}`, id, i, id, i, i)
				}
			}
			fmt.Fprint(w, "]}")
		case "/emby/Items/1":
			fmt.Fprint(w, `{"Id":"1","Name":"示例剧集 1","ProviderIds":{"Tmdb":"1"}}`)
		default:
			var n int
			if _, err := fmt.Sscanf(r.URL.Path, "/emby/Items/e1-%d", &n); err != nil || n < 1 || n > 48 {
				t.Error("unexpected host path")
				w.WriteHeader(404)
				return
			}
			if r.Method == "POST" {
				var patch hostItem
				if json.NewDecoder(r.Body).Decode(&patch) != nil || patch.Name != "分集标题" || patch.ProviderIDs["Tmdb"] != fmt.Sprint(n) {
					t.Error("patch")
				}
				updated[n].Store(true)
				writes.Add(1)
				w.WriteHeader(204)
				return
			}
			item := hostItem{ID: fmt.Sprintf("e1-%d", n), Name: "旧名称"}
			if updated[n].Load() {
				reads.Add(1)
				item.Name = "分集标题"
				item.ProviderIDs = map[string]string{"Tmdb": fmt.Sprint(n)}
				item.Overview = strings.Repeat("合成简介", 64)
			}
			json.NewEncoder(w).Encode(item)
		}
	}))
	defer host.Close()
	a.cfg = parseConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "tmdb", "language": "en-US"})
	a.tmdb = newTMDB(a.cfg)
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		var b strings.Builder
		var id int
		if strings.HasPrefix(r.URL.Path, "/3/tv/episode_group/") {
			fmt.Sscanf(r.URL.Path, "/3/tv/episode_group/%x", &id)
			fmt.Fprintf(&b, `{"id":"%024x","name":"Seasons","type":7,"groups":[{"order":1,"episodes":[`, id)
			for i := 1; i <= size(id); i++ {
				if i > 1 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"order":%d,"id":%d,"show_id":%d,"name":"分集标题","overview":"%s"}`, i-1, i, id, strings.Repeat("合成简介", 64))
			}
			b.WriteString("]}]}")
		} else {
			fmt.Sscanf(r.URL.Path, "/3/tv/%d", &id)
			if strings.HasSuffix(r.URL.Path, "episode_groups") {
				fmt.Fprintf(&b, `{"results":[{"id":"%024x"}]}`, id)
			} else {
				fmt.Fprintf(&b, `{"id":%d,"seasons":[{"season_number":1,"episode_count":%d}]}`, id, size(id)+1)
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b.String()))}, nil
	})
	stats := func(phase string) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		fmt.Printf("MEM %s %d %d %d %d %d\n", phase, m.HeapAlloc, m.HeapSys, m.Sys, m.HeapInuse, m.HeapReleased)
	}
	stats("baseline")
	for _, phase := range []string{"scan1", "scan2", "write48"} {
		stats(phase + "-start")
		var j *Job
		if phase == "write48" {
			var pv Preview
			b := map[string]any{"seriesId": "1", "groupId": fmt.Sprintf("%024x", 1)}
			request(t, a, "preview", b, 200, &pv)
			b["previewId"], b["writeMode"] = pv.ID, "replace"
			j = &Job{}
			request(t, a, "apply", b, 202, j)
		} else {
			j, _ = a.detect(detectRequest{Mode: "full"})
		}
		var peak, m runtime.MemStats
		for j.running() {
			time.Sleep(5 * time.Millisecond)
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.HeapAlloc {
				peak = m
			}
			j = a.jobs.get(j.ID)
		}
		fmt.Printf("MEM %s-peak %d %d %d %d %d\n", phase, peak.HeapAlloc, peak.HeapSys, peak.Sys, peak.HeapInuse, peak.HeapReleased)
		if j.State != "done" || j.Failed != 0 || len(a.state.Series) != shows {
			t.Fatal(j.State, j.Failed, len(a.state.Series))
		}
		if phase == "write48" {
			if j.OK != 48 || writes.Load() != 48 || reads.Load() != 48 {
				t.Fatal(j.OK, writes.Load(), reads.Load())
			}
		} else if j.Checked != shows || j.Found != shows {
			t.Fatal(j.Checked, j.Found)
		}
		stats(phase + "-done")
		time.Sleep(60 * time.Second)
		stats(phase + "-60s")
		if rows, err := a.state.Series["1"].positions(a.stateDir); err != nil || len(a.epIndex) < 14000 || len(rows) != 48 {
			t.Fatal("lost index")
		}
	}
	runtime.KeepAlive(a)
}

func TestMemoryBounds(t *testing.T) {
	a := testApp(t, t.TempDir())
	tm := newTMDB(Config{})
	a.tmdb = tm
	for i := range 64 {
		tm.cachePut(fmt.Sprint(i), []byte("ok"))
	}
	tm.cached(t.Context(), "0")
	tm.cachePut("64", []byte("ok"))
	if _, ok := tm.cached(t.Context(), "1"); ok {
		t.Fatal("not LRU")
	}
	if _, ok := tm.cached(t.Context(), "0"); !ok {
		t.Fatal("lost recent hit")
	}
	tm.cachePut("oversize", make([]byte, (8<<20)+1))
	if tm.cacheBytes > 8<<20 || len(tm.cache) > 64 {
		t.Fatal("cache limit")
	}
	var workers sync.WaitGroup
	for i := range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for n := range 24 {
				id := fmt.Sprintf("%d-%d", i, n)
				a.addPreview(&Preview{ID: id, ExpiresAt: time.Now().Unix() + 900, Entries: make([]PreviewEntry, 50)})
				a.getPreview(id)
				tm.cachePut(id, make([]byte, 128<<10))
				tm.cached(t.Context(), id)
				tm.trim(32, 4<<20)
			}
		}()
	}
	workers.Wait()
	if len(a.previews) != 50 || tm.cacheBytes > 4<<20 || len(tm.cache) > 32 {
		t.Fatal("cache growth")
	}
	for _, p := range a.previews {
		if p.Entries != nil {
			t.Fatal("entries retained")
		}
	}
	m := a.jobs
	for i := range 41 {
		id := fmt.Sprint(i)
		j := &Job{ID: id, State: "done", Results: []JobResult{{Status: "ok"}}, FinishedAt: time.Now().Unix()}
		m.seq = append(m.seq, id)
		m.jobs[id] = j
		if i == 0 {
			j.State = "running"
		} else {
			m.prune(j)
		}
	}
	if len(m.jobs) != 31 || len(m.jobs["0"].Results) != 1 || m.jobs["20"].Results != nil || len(m.jobs["40"].Results) != 1 {
		t.Fatal("job retention")
	}
	a.enter()
	a.enter()
	a.leave(true)
	if !a.pendingGC || a.collecting != nil {
		t.Fatal("GC during request")
	}
	a.leave(false)
	a.enter()
	defer a.leave(false)
	if a.pendingGC || len(tm.cache) > 16 || tm.cacheBytes > 1<<20 {
		t.Fatal("idle cleanup")
	}
}

func TestReviewOrderBeforePagination(t *testing.T) {
	a := testApp(t, t.TempDir())
	list := map[string]*SeriesState{}
	for id, name := range map[string]string{"a": "A Show", "y": "Y Show", "b": "Z Show", "c": "Z Show", "d": "D Example"} {
		list[id] = &SeriesState{SeriesID: id, Name: name, Mode: "manual", GroupID: testGroup, Rows: []LocalRow{{ItemID: id}}}
	}
	a.state.Series = list
	list["b"].Stale = true
	list["c"].NeedsConfirm = true
	list["c"].Written = &writeSummary{Skipped: 130, Images: 130}
	list["y"].Warning = "复核"
	check := func(query string, total int, ids string) {
		t.Helper()
		var page struct {
			Total int
			Items []SeriesState
		}
		request(t, a, "series?filter="+query, nil, 200, &page)
		got := ""
		for _, s := range page.Items {
			if s.Rows != nil {
				t.Fatal("exposed rows")
			}
			got += s.SeriesID
		}
		if page.Total != total || got != ids {
			t.Fatalf("%s: %d %s", query, page.Total, got)
		}
	}
	check("configured&limit=2", 5, "ba")
	check("configured&offset=2&limit=2", 5, "dy")
	check("configured&q=show", 4, "bayc")
	check("all", 5, "badyc")
	if needsReview(list["c"]) || needsReview(list["y"]) || !needsReview(list["b"]) {
		t.Fatal("confirmed mappings must not be pinned")
	}
	var status struct{ Counts map[string]int }
	request(t, a, "status", nil, 200, &status)
	if status.Counts["configured"] != 5 || status.Counts["total"] != 5 || len(list["b"].Rows) != 1 {
		t.Fatal(status)
	}
	for _, s := range list {
		s.Mode = "open"
		s.GroupID = ""
		s.NeedsGroup = true
		s.Suspicious = true
	}
	check("all", 5, "ybcad")
	check("needs&q=Show&limit=1", 4, "y")
	check("suspicious", 5, "adybc")
	for _, s := range list {
		s.Ignored = true
	}
	check("ignored", 5, "adybc")
}

func TestDropLegacyPartialPlatform(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	s := a.state.Series["s"]
	s.Decision.Groups = []mapping.Candidate{{ID: testGroup, Exact: true}, {ID: otherGroup}}
	gm := GroupInfo{PlatformName: "Netflix", PlatformMatch: true, Description: "Netflix 原始分季"}
	s.GroupMeta = map[string]GroupInfo{testGroup: gm, otherGroup: gm}
	a.saveStateLocked()
	stored := loadState(dir).Series["s"]
	if err := stored.loadGroups(dir); err != nil {
		t.Fatal(err)
	}
	group := stored.GroupMeta
	if group[testGroup] != gm || group[otherGroup].PlatformMatch || group[otherGroup].PlatformName != "" || group[otherGroup].Description != gm.Description {
		t.Fatal(group)
	}
}
