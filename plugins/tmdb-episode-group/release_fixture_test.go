package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

// Identical mock endpoints for the tagged 1.0.4 writer and this version's
// reader. The host URL stays fixed because it participates in receipt checks.
func releaseHost(t *testing.T, a *App, upgraded bool) {
	cfg := sdk.Config{"serverUrl": "http://migration.invalid", "apiKey": "mock", "tmdbKey": "mock", "language": "en-US"}
	a.applyConfig(cfg)
	var written atomic.Bool
	written.Store(upgraded)
	old := sharedTransport
	t.Cleanup(func() { sharedTransport = old })
	item := func(id string) string {
		return fmt.Sprintf(`{"Id":"%s","Type":"Series","Name":"Series %s","ProviderIds":{"Tmdb":"%s"}}`, id, id, id)
	}
	mock := transport(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		q := r.URL.Query()
		reply := func(b string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(b))}, nil
		}
		switch {
		case path == "/emby/Library/VirtualFolders":
			return reply(`[{"ItemId":"L","Name":"Test"}]`)
		case path == "/emby/Items" && q.Get("IncludeItemTypes") == "Series":
			var shows []string
			for i := 1001; i <= 1005; i++ {
				shows = append(shows, item(strconv.Itoa(i)))
			}
			return reply(`{"Items":[` + strings.Join(shows, ",") + `],"TotalRecordCount":5}`)
		case path == "/emby/Items" || strings.HasPrefix(path, "/emby/Items/e"):
			id := q.Get("ParentId")
			if path != "/emby/Items" {
				id = strings.TrimPrefix(path, "/emby/Items/e")
			}
			if r.Method == "POST" {
				if upgraded || id != "1001" {
					t.Error("unexpected write", id)
				}
				written.Store(true)
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			}
			extra := `"Name":"old"`
			if written.Load() && id == "1001" {
				extra = `"Name":"new","Overview":"plot","PremiereDate":"2020-01-01","ProviderIds":{"Tmdb":"101"}`
			}
			ep := fmt.Sprintf(`{"Id":"e%s","SeriesId":"%s","ParentIndexNumber":1,"IndexNumber":1,%s}`, id, id, extra)
			if path == "/emby/Items" {
				return reply(`{"Items":[` + ep + `],"TotalRecordCount":1}`)
			}
			return reply(ep)
		case strings.HasPrefix(path, "/emby/Items/"):
			return reply(item(strings.TrimPrefix(path, "/emby/Items/")))
		case strings.HasPrefix(path, "/3/tv/episode_group/"):
			group := strings.TrimPrefix(path, "/3/tv/episode_group/")
			tv, _ := strconv.ParseInt(group, 16, 64)
			ep := 101
			if upgraded && tv == 1005 {
				ep = 202
			}
			return reply(fmt.Sprintf(`{"id":"%s","name":"Parts","groups":[{"order":1,"episodes":[{"order":0,"id":%d,"name":"new","overview":"plot","air_date":"2020-01-01","show_id":%d}]}]}`, group, ep, tv))
		case strings.HasPrefix(path, "/3/tv/"):
			tv, _ := strconv.Atoi(strings.Split(strings.TrimPrefix(path, "/3/tv/"), "/")[0])
			if strings.HasSuffix(path, "/episode_groups") {
				return reply(fmt.Sprintf(`{"results":[{"id":"%024x","type":4}]}`, tv))
			}
			return reply(fmt.Sprintf(`{"id":%d,"seasons":[{"season_number":1,"episode_count":2}]}`, tv))
		}
		t.Error("unexpected route", path)
		return reply("{}")
	})
	sharedTransport = mock
	a.tmdb.hc.Transport = mock
}

// Files were written by tag tmdb-episode-group-v1.0.4 using releaseHost.
func TestRelease104Upgrade(t *testing.T) {
	dir := t.TempDir()
	var legacy []byte
	for _, file := range []string{"state-v1.json", "episode-mappings-v1.json"} {
		b, err := os.ReadFile(filepath.Join("testdata", "release104", file))
		if err != nil {
			t.Fatal(err)
		}
		if file == "state-v1.json" {
			legacy = b
		}
		if err = os.WriteFile(filepath.Join(dir, file), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	open := func() *App {
		a := testApp(t, dir)
		delete(a.state.Series, "s")
		releaseHost(t, a, true)
		a.rebuildEpIndexLocked()
		if len(a.state.Series) != 5 || len(a.epIndex) != 5 {
			t.Fatal("missing migrated series")
		}
		return a
	}
	a := open()
	status := func(p, r, i int) {
		t.Helper()
		var s struct {
			Upgrade struct{ Pending, Review, Ignored int }
		}
		request(t, a, "status", nil, 200, &s)
		if u := s.Upgrade; u.Pending != p || u.Review != r || u.Ignored != i {
			t.Fatalf("upgrade counts %+v", u)
		}
	}
	before := map[string]mapping.Record{}
	for id, s := range a.state.Series {
		rec := a.store.Get(s.scope())
		if rec.GroupID == "" || strings.HasPrefix(rec.Fingerprint, "v2:") || rec.Stale != (id == "1003") || rec.Ignored != (id == "1004") || (rec.Mode == "auto") != (id == "1002") {
			t.Fatal(id, rec)
		}
		if _, ok := a.CachedGroup(t.Context(), rec, "en-US"); ok {
			t.Fatal("unverified legacy mapping")
		}
		before[id] = rec
	}
	status(3, 1, 1)
	scan, _ := a.detect(detectRequest{Mode: "full"})
	if j := waitJob(t, a, *scan); j.State != "done" || j.Failed != 0 || j.Ignored != 1 || j.Checked != 5 {
		t.Fatal(j)
	}
	verify := func() {
		t.Helper()
		status(0, 2, 1)
		for id, old := range before {
			s := a.state.Series[id]
			rec := a.store.Get(old.Scope)
			if s == nil || rec.GroupID != old.GroupID || rec.Mode != old.Mode || rec.Ignored != old.Ignored || rec.Stale != (id == "1003" || id == "1005") {
				t.Fatal(id, rec)
			}
			if id == "1001" || id == "1002" {
				if rec.Rev != old.Rev || !strings.HasPrefix(rec.Fingerprint, "v2:") {
					t.Fatal(rec)
				}
				local, ok := a.Local("L", "e"+id, s.TV, mapping.Pos{Season: 1, Number: 1})
				if !ok || local != rec {
					t.Fatal("local", id)
				}
				if _, ok = a.CachedGroup(t.Context(), local, "en-US"); !ok {
					t.Fatal("cached", id)
				}
			}
			if id == "1004" && rec != old {
				t.Fatal(rec)
			}
		}
		if w := a.state.Series["1001"].Written; w == nil || w.OK != 1 {
			t.Fatal("lost receipt", w)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "state-v1.json")); err != nil || !bytes.Equal(b, legacy) {
			t.Fatal("legacy overwritten")
		}
	}
	verify()
	if _, err := os.Stat(stateFile(dir)); err != nil {
		t.Fatal(err)
	}
	a = open()
	verify()
	request(t, a, "ignore", map[string]any{"seriesId": "1004", "ignored": false}, 200, nil)
	scan, _ = a.detect(detectRequest{Mode: "full", SeriesIDs: []string{"1004"}})
	if j := waitJob(t, a, *scan); j.State != "done" || j.Checked != 1 || j.Failed != 0 {
		t.Fatal(j)
	}
	status(0, 2, 0)
	if rec := a.store.Get(before["1004"].Scope); rec.Stale || !strings.HasPrefix(rec.Fingerprint, "v2:") {
		t.Fatal(rec)
	}
}
