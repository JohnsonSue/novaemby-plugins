package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg := parseConfig(sdk.Config{
		"tmdbKey":   " key ",
		"tmdbAuth":  "bearer",
		"language":  "zh-CN",
		"serverUrl": "http://127.0.0.1:8096/",
		"apiKey":    "hostkey",
	})
	if cfg.TMDBKey != "key" || cfg.TMDBBearer {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if !cfg.HostEnabled || cfg.HostRoot != "http://127.0.0.1:8096" {
		t.Fatalf("host not enabled: %+v", cfg)
	}
	if cfg.CacheHours != 72 || cfg.WriteMode != "fill" || cfg.WriteStills {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	onlyKey := parseConfig(sdk.Config{"tmdbKey": "k", "serverUrl": "http://127.0.0.1:8096"})
	if onlyKey.HostEnabled {
		t.Fatal("host must require both url and key")
	}
}

func TestTMDBCredentialDetection(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		bearer bool
	}{
		{"  api-key\n", false}, {"\t eyJfirst.middle.last  ", true},
		{"eyJfirst", false}, {"eyJfirst.middle", false}, {"eyJfirst.middle.last.extra", false},
		{"other.middle.last", false}, {"EyJfirst.middle.last", false}, {"eyJ..", true},
	} {
		key := strings.TrimSpace(tc.raw)
		cfg := parseConfig(sdk.Config{"tmdbKey": tc.raw, "tmdbAuth": "v3"})
		if cfg.TMDBKey != key || cfg.TMDBBearer != tc.bearer {
			t.Fatal("wrong credential type or whitespace handling")
		}
		tm := newTMDB(cfg)
		tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			auth, q := r.Header.Get("Authorization"), r.URL.Query()
			if tc.bearer {
				if auth != "Bearer "+key || q.Has("api_key") {
					t.Error("token not confined to the authorization header")
				}
			} else if auth != "" || q.Get("api_key") != key {
				t.Error("wrong API key transport")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":7}`))}, nil
		})
		if _, _, err := tm.TV(t.Context(), 7, "zh-CN", true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSettingsStatus(t *testing.T) {
	a := testApp(t, t.TempDir())
	cfg := sdk.Config{"tmdbKey": " eyJtest.payload.sig ", "apiKey": "host", "serverUrl": "http://127.0.0.1:8096/", "language": "zh-TW",
		"tmdbAuth": "v3", "imageBase": "https://example.org", "writeMode": "replace", "writeStills": true}
	for _, tc := range []struct {
		days  string
		hours int
	}{{"", 72}, {"1", 24}, {"3", 72}, {"7", 168}} {
		if tc.days != "" {
			cfg["cacheDays"] = tc.days
		}
		a.applyConfig(cfg)
		if !a.cfg.TMDBBearer || a.cfg.HostKey != "host" || a.cfg.HostRoot != "http://127.0.0.1:8096" {
			t.Fatal("credential or host setting lost")
		}
		var st struct {
			WriteMode, Language string
			WriteStills         *bool
			CacheHours          int
			Configured          map[string]bool
			Counts              map[string]int
		}
		request(t, a, "status", nil, 200, &st)
		if st.WriteMode != "fill" || st.WriteStills == nil || *st.WriteStills || st.CacheHours != tc.hours || st.Language != "zh-TW" || !st.Configured["tmdb"] || !st.Configured["server"] || !st.Configured["host"] || st.Counts["total"] != 1 {
			t.Fatalf("unexpected status: %+v", st)
		}
	}
	a.applyConfig(sdk.Config{"tmdbKey": "key"})
	var st struct {
		Configured  map[string]bool
		HostEnabled bool
	}
	request(t, a, "status", nil, 200, &st)
	if !st.Configured["tmdb"] || st.Configured["host"] || st.Configured["server"] || st.HostEnabled {
		t.Fatal("optional host misreported")
	}
}

func TestLayoutFingerprintStableAndSensitive(t *testing.T) {
	rows := []LocalRow{
		{ItemID: "1", Season: 1, Number: 1, Title: "A"},
		{ItemID: "2", Season: 1, Number: 2, Title: "B"},
	}
	g := mapping.Group{ID: "5eb730dfca7ec6001f7beb51", Parts: []mapping.Part{{
		Order: 1,
		Episodes: []mapping.Episode{
			{Order: 1, ID: 12, Show: 71446},
			{Order: 0, ID: 11, Show: 71446},
		},
	}}}
	ids := []string{g.ID}
	details := map[string]mapping.Group{g.ID: g}
	fp1 := layoutFingerprint(71446, rows, ids, details)
	// Reordering the episodes inside a part and changing titles must not change the structure hash.
	g2 := g
	g2.Parts = []mapping.Part{{Order: 1, Episodes: []mapping.Episode{
		{Order: 0, ID: 11, Show: 71446},
		{Order: 1, ID: 12, Show: 71446},
	}}}
	rows2 := []LocalRow{
		{ItemID: "1", Season: 1, Number: 1, Title: "changed"},
		{ItemID: "2", Season: 1, Number: 2, Title: "changed"},
	}
	if fp2 := layoutFingerprint(71446, rows2, ids, map[string]mapping.Group{g.ID: g2}); fp2 != fp1 {
		t.Fatal("fingerprint should be order and title insensitive")
	}
	// Adding a local episode changes the fingerprint.
	rows3 := append(append([]LocalRow(nil), rows...), LocalRow{ItemID: "3", Season: 1, Number: 3})
	if fp3 := layoutFingerprint(71446, rows3, ids, details); fp3 == fp1 {
		t.Fatal("fingerprint should change when local rows change")
	}
	// Changing an episode ID inside a group changes the fingerprint.
	g3 := mapping.Group{ID: g.ID, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{
		{Order: 0, ID: 99, Show: 71446},
		{Order: 1, ID: 12, Show: 71446},
	}}}}
	if fp4 := layoutFingerprint(71446, rows, ids, map[string]mapping.Group{g.ID: g3}); fp4 == fp1 {
		t.Fatal("fingerprint should change when group layout changes")
	}
}

func TestLocalVectorAndDate(t *testing.T) {
	rows := []LocalRow{
		{ItemID: "a", Season: 1, Number: 1},
		{ItemID: "b", Season: 1, Number: 2},
		{ItemID: "c", Season: 2, Number: 1},
		{ItemID: "d", Season: 0, Number: 1},
	}
	snap := mapping.Snapshot{TV: 71446, Rows: toMappingRows(rows), LocalComplete: true, ListComplete: true}
	if d := mapping.Evaluate(snap); d.State != "no_exact" || d.Local[1] != 2 || d.Local[2] != 1 || len(d.Local) != 2 {
		t.Fatal(d)
	}
	// A gap in the episode numbers makes the local structure incomplete.
	gap := []LocalRow{{ItemID: "a", Season: 1, Number: 1}, {ItemID: "b", Season: 1, Number: 3}}
	snap.Rows = toMappingRows(gap)
	if mapping.Evaluate(snap).State != "incomplete" {
		t.Fatal("gap must not be treated as a complete structure")
	}
	if !validDate("2017-12-20") || validDate("2017-13-40") || validDate("") {
		t.Fatal("date validation wrong")
	}
	if groupTypeName(4) != "Digital" || groupTypeName(99) == "" {
		t.Fatal("group type label wrong")
	}
}

func TestConvertGroupRejectsMissingOrder(t *testing.T) {
	raw := rawGroup{groupRef: groupRef{ID: "5eb730dfca7ec6001f7beb51", Name: "g"}, Groups: []rawPart{{}}}
	g := convertGroup(raw)
	if g.Parts[0].Order != -1 {
		t.Fatal("missing part order must become -1 so mapping marks the group invalid")
	}
	d := mapping.Evaluate(mapping.Snapshot{
		TV:            71446,
		Rows:          []mapping.Local{{Pos: mapping.Pos{Season: 1, Number: 1}}},
		IDs:           []string{g.ID},
		Details:       map[string]mapping.Group{g.ID: g},
		LocalComplete: true,
		ListComplete:  true,
	})
	if d.State != "incomplete" || d.AutoID != "" {
		t.Fatalf("invalid group must not produce a decision: %+v", d)
	}
}

func TestTMDBDiskCache(t *testing.T) {
	dir := t.TempDir()
	var calls int
	code := 200
	body := `{"id":7,"seasons":[{"season_number":1,"episode_count":2}]}`
	client := func(key string) *TMDBClient {
		tm := newTMDB(Config{TMDBKey: key, CacheHours: 1})
		tm.prepareDisk(dir)
		tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		return tm
	}
	tm := client("first-secret")
	read := func(lang string, force bool, n int) {
		t.Helper()
		v, _, err := tm.TV(t.Context(), 7, lang, force)
		if err != nil || v[1] != 2 || calls != n {
			t.Fatalf("tv %v, calls %d want %d: %v", v, calls, n, err)
		}
	}
	read("zh-CN", false, 1)
	key := "/3/tv/7?language=zh-CN"
	path := filepath.Join(dir, "tmdb-cache", fmt.Sprintf("%x.json", sha256.Sum256([]byte(key))))
	for name, mode := range map[string]os.FileMode{filepath.Dir(path): 0700, path: 0600} {
		if st, err := os.Stat(name); err != nil || st.Mode().Perm() != mode {
			t.Fatal(name, err)
		}
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != body {
		t.Fatal("expected only raw JSON")
	}
	tm = client("second-secret")
	read("zh-CN", false, 1)
	read("zh-CN", true, 2)
	read("en-US", false, 3)
	for i, bad := range []string{"{", `{"id":8}`} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		tm.trim(0, 0)
		read("zh-CN", false, 4+i)
	}
	age := func(d time.Duration) {
		when := time.Now().Add(-d)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		tm.trim(0, 0)
	}
	age(55 * time.Minute)
	read("zh-CN", false, 5)
	if time.Until(tm.cache[key].exp) > 6*time.Minute {
		t.Fatal("disk promotion extended TTL")
	}
	age(61 * time.Minute)
	read("zh-CN", false, 6)
	age(2 * time.Hour)
	tm.pruneDisk()
	code = 401
	if _, _, err := tm.TV(t.Context(), 7, "zh-CN", false); err == nil {
		t.Fatal("cached error")
	}
	code, body = 200, `{"id":8}`
	if _, _, err := tm.TV(t.Context(), 7, "zh-CN", false); err == nil {
		t.Fatal("wrong id")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("bad response persisted")
	}
}

func TestDiskLimit(t *testing.T) {
	tm := newTMDB(Config{})
	tm.prepareDisk(t.TempDir())
	for i := 0; i < 9; i++ {
		path := tm.diskPath(fmt.Sprint(i))
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Truncate(tmdbBodyLimit)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(time.Duration(i-10) * time.Minute)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	tm.pruneDisk()
	if tm.diskBytes > diskLimit || tm.diskBytes == 0 {
		t.Fatal(tm.diskBytes)
	}
	if _, err := os.Stat(tm.diskPath("0")); !os.IsNotExist(err) {
		t.Fatal("old file retained")
	}
	if _, err := os.Stat(tm.diskPath("8")); err != nil {
		t.Fatal("newest evicted")
	}
	tm.diskBytes = diskLimit
	tm.writeDisk("extra", []byte("{}"))
	if !tm.full || tm.diskBytes > diskLimit {
		t.Fatal("disk admission")
	}
}

func TestDetectWorkersAndIgnored(t *testing.T) {
	a := testApp(t, t.TempDir())
	s := a.state.Series["s"]
	if err := a.store.SetIgnored(s.scope(), 0, true); err != nil {
		t.Fatal(err)
	}
	a.restoreRecords()
	var ignoredCalls, active atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/emby/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
		case q.Get("IncludeItemTypes") == "Series":
			fmt.Fprint(w, `{"Items":[{"Id":"s","ProviderIds":{"Tmdb":"71446"}}`)
			for i := 1; i <= 8; i++ {
				fmt.Fprintf(w, `,{"Id":"%d","ProviderIds":{"Tmdb":"%d"}}`, i, i)
			}
			fmt.Fprint(w, "]}")
		default:
			if q.Get("ParentId") == "s" {
				ignoredCalls.Add(1)
			}
			fmt.Fprint(w, `{"Items":[{"Id":"e","ParentIndexNumber":1,"IndexNumber":1}]}`)
		}
	}))
	defer host.Close()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
	for _, procs := range []int{4, 8, 14} {
		runtime.GOMAXPROCS(procs)
		a.enter()
		a.cfg = parseConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "key", "tmdbConcurrency": float64(3)})
		a.tmdb = newTMDB(a.cfg)
		a.stateDir = t.TempDir()
		n := currentBudget().limit
		if cap(a.tmdb.sem) != n {
			t.Fatal("limit", n)
		}
		gate := make(chan struct{})
		var once sync.Once
		a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
			now := active.Add(1)
			defer active.Add(-1)
			if now == int32(n) {
				once.Do(func() { close(gate) })
			}
			if now > int32(n) {
				t.Errorf("excess workers %d", now)
			}
			select {
			case <-gate:
			case <-time.After(time.Second):
				t.Error("workers did not reach limit")
			}

			id := strings.TrimPrefix(r.URL.Path, "/3/tv/")
			if id == "71446" {
				ignoredCalls.Add(1)
			}
			data := fmt.Sprintf(`{"id":%s,"seasons":[{"season_number":1,"episode_count":1}]}`, id)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})
		j, _ := a.detect(detectRequest{Mode: "full"})
		done := waitJob(t, a, *j)
		if done.Checked != 9 || done.Skipped != 1 || done.Failed != 0 || ignoredCalls.Load() != 0 || a.state.Series["s"] != s || !s.Ignored {
			t.Fatal(done)
		}
		a.leave(false)
	}
	if err := a.store.SetIgnored(s.scope(), a.store.Get(s.scope()).Rev, false); err != nil {
		t.Fatal(err)
	}
	j, _ := a.detect(detectRequest{Mode: "full", SeriesIDs: []string{"s"}})
	if done := waitJob(t, a, *j); done.Checked != 1 || done.Skipped != 0 || ignoredCalls.Load() != 2 {
		t.Fatal(done)
	}
}

func TestTMDBRetryCancellation(t *testing.T) {
	tm := newTMDB(Config{})
	tm.sem = make(chan struct{}, 1)
	tm.prepareDisk(t.TempDir())
	calls := 0
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"30"}}, Body: http.NoBody}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, _, err := tm.TV(ctx, 7, "zh-CN", true); err != context.DeadlineExceeded || calls != 1 || time.Until(tm.cooldown) < 25*time.Second || len(tm.sem) != 0 {
		t.Fatal(err, calls, tm.cooldown)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, _, err := tm.TV(ctx, 7, "zh-CN", false); err != context.Canceled || calls != 1 {
		t.Fatal(err, calls)
	}
	tm.cooldown = time.Time{}
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":7}`))}, nil
	})
	if _, _, err := tm.TV(t.Context(), 7, "zh-CN", false); err != nil || calls != 3 {
		t.Fatal(err, calls)
	}
}

func TestForceEnglishFallback(t *testing.T) {
	tm := newTMDB(Config{})
	tm.prepareDisk(t.TempDir())
	calls := map[string]int{}
	tm.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls[r.URL.Query().Get("language")]++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"` + testGroup + `","groups":[]}`))}, nil
	})
	for _, force := range []bool{false, false, true} {
		if _, err := tm.Group(t.Context(), testGroup, "zh-CN", force); err != nil {
			t.Fatal(err)
		}
		tm.trim(0, 0)
	}
	if calls["en-US"] != 2 || calls["zh-CN"] != 2 {
		t.Fatal(calls)
	}
}

func TestDetectCancelInflight(t *testing.T) {
	a := testApp(t, t.TempDir())
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/Library/VirtualFolders":
			fmt.Fprint(w, `[{"ItemId":"L"}]`)
		case r.URL.Query().Get("IncludeItemTypes") == "Series":
			fmt.Fprint(w, `{"Items":[{"Id":"s","ProviderIds":{"Tmdb":"71446"}}]}`)
		default:
			<-r.Context().Done()
		}
	}))
	defer host.Close()
	a.cfg = parseConfig(sdk.Config{"serverUrl": host.URL, "apiKey": "host", "tmdbKey": "key"})
	a.tmdb = newTMDB(a.cfg)
	started := make(chan struct{})
	a.tmdb.hc.Transport = transport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	j, _ := a.detect(detectRequest{Mode: "full"})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		a.jobs.cancel(j.ID)
		t.Fatal("no TMDB request")
	}
	a.jobs.cancel(j.ID)
	if got := waitJob(t, a, *j); got.State != "cancelled" || len(a.tmdb.sem) != 0 || a.state.Series["s"].ScannedAt != 0 {
		t.Fatal(got)
	}
}

func TestCPUQuota(t *testing.T) {
	for _, tc := range []struct {
		v2, quota, period string
		want              float64
	}{
		{"250000 100000\n", "100000", "100000", 2.5},
		{"max 100000", "", "", 0},
		{"", "125000", "100000", 1.25},
		{"broken", "600000", "100000", 6},
		{"1 0", "10", "0", 0},
		{"-1 100000", "-1", "100000", 0},
		{"abc 100", "bad", "10", 0},
		{"", "", "", 0},
	} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "cpu"), 0700); err != nil {
			t.Fatal(err)
		}
		for path, data := range map[string]string{"cpu.max": tc.v2, "cpu/cpu.cfs_quota_us": tc.quota, "cpu/cpu.cfs_period_us": tc.period} {
			if data != "" {
				if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := cpuQuota(dir); got != tc.want {
			t.Fatalf("quota %+v got %g", tc, got)
		}
	}
}

func TestConcurrencyBudget(t *testing.T) {
	for _, tc := range []struct {
		procs        int
		quota, cores float64
		limit        int
	}{
		{4, 0, 4, 4}, {5, 0, 5, 6}, {8, 0, 8, 6}, {14, 0, 8, 8},
		{20, 0, 8, 8}, {1, 0, 1, 4}, {14, 2.5, 2.5, 4},
		{20, 8, 8, 6}, {4, 14, 4, 4}, {20, 4.5, 4.5, 4},
	} {
		b := concurrency(tc.procs, tc.quota)
		if b.effective != tc.cores || b.limit != tc.limit {
			t.Fatalf("budget %+v got %+v", tc, b)
		}
	}
}

func TestScanSharedSlotsAndScratch(t *testing.T) {
	tm := newTMDB(Config{})
	tm.sem = make(chan struct{}, 1)
	stats := &scanCounters{httpSlots: tm.sem}
	ctx := context.WithValue(t.Context(), scanKey{}, stats)
	hc := newHostClient("http://localhost", "")
	hc.scratch = new(bytes.Buffer)
	var size int
	hc.hc.Transport = transport(func(*http.Request) (*http.Response, error) {
		if len(tm.sem) != 1 {
			t.Error("host bypassed shared slot")
		}
		data := strings.Repeat(" ", size) + `{"SeriesCount":1}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data)), ContentLength: int64(len(data))}, nil
	})
	tm.sem <- struct{}{}
	blocked, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := hc.Counts(blocked); err != context.DeadlineExceeded || stats.host.count.Load() != 0 {
		t.Fatal("slot wait", err)
	}
	<-tm.sem
	for _, size = range []int{4096, 4096, 1 << 20, 4096} {
		if err := hc.Counts(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.sem) != 0 || hc.scratch.Cap() > 1<<20 || (size >= 1<<20) != (hc.scratch.Cap() == 0) {
			t.Fatal("slot or scratch retention", hc.scratch.Cap())
		}
	}
}

func TestSimplifiedSettings(t *testing.T) {
	a := testApp(t, t.TempDir())
	cfg := sdk.Config{"serverUrl": "http://127.0.0.1:8096", "apiKey": "host", "cacheHours": float64(12), "batchLimit": float64(100), "tmdbConcurrency": float64(3)}
	s := a.state.Series["s"]
	s.FreshUntil = time.Now().Add(7 * 24 * time.Hour).Unix()
	a.state.CacheDays = 7
	a.applyConfig(cfg)
	if a.cfg.CacheHours != 72 || a.tmdb.ttl != 72*time.Hour || s.FreshUntil != 0 || cap(a.tmdb.sem) != currentBudget().limit {
		t.Fatal("legacy overrides survived")
	}
	for _, v := range []struct {
		day   string
		hours int
	}{{"1", 24}, {"3", 72}, {"7", 168}, {"2", 72}, {"", 72}} {
		cfg["cacheDays"] = v.day
		a.applyConfig(cfg)
		if a.cfg.CacheHours != v.hours || a.tmdb.ttl != time.Duration(v.hours)*time.Hour {
			t.Fatal(v.day, a.tmdb.ttl)
		}
	}
	ids := make([]string, 21)
	for i := range ids {
		ids[i] = fmt.Sprintf("missing-%d", i)
	}
	if _, err := a.startAutoapply(ids); err == nil || !strings.Contains(err.Error(), "20 部") {
		t.Fatal(err)
	}
	job, err := a.startAutoapply(append(ids[:20], ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if done := waitJob(t, a, *job); done.Total != 20 || done.Checked != 20 {
		t.Fatal(done)
	}
}
