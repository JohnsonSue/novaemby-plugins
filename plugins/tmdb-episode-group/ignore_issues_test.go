package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

func checkIssueFilters(t *testing.T, a *App, incomplete, ignored, configured []string) {
	t.Helper()
	var st struct{ Counts map[string]int }
	request(t, a, "status", nil, 200, &st)
	if st.Counts["total"] != len(a.state.Series) {
		t.Fatal(st)
	}
	for filter, want := range map[string][]string{"incomplete": incomplete, "ignored": ignored, "configured": configured} {
		var page struct {
			Total int
			Items []SeriesState
		}
		request(t, a, "series?filter="+filter, nil, 200, &page)
		var ids []string
		for _, v := range page.Items {
			if filter == "incomplete" && (v.Note == "" || v.Note != a.state.Series[v.SeriesID].Note || v.Name == "") {
				t.Fatal("lost issue detail", v)
			}
			ids = append(ids, v.SeriesID)
		}
		slices.Sort(ids)
		n, ok := st.Counts[filter]
		if !ok || n != len(want) || page.Total != n || !slices.Equal(ids, want) {
			t.Fatalf("%s: count %d total %d IDs %v, want %v", filter, n, page.Total, ids, want)
		}
	}
}

func issueIgnore(id string) map[string]any {
	return map[string]any{"seriesId": id, "ignored": true, "incompleteOnly": true}
}

func TestIgnoreIncompleteAndRestore(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	s := shardExample("s", "episode")
	a.state.Series["s"] = s
	g := mapping.Group{ID: testGroup, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{{Order: 0, ID: 1, Show: s.TV}}}}}
	pos := mapping.Pos{Season: 1, Number: 1}
	snap := mapping.Snapshot{TV: s.TV, LocalComplete: true, ListComplete: true, IDs: []string{g.ID}, Rows: []mapping.Local{{Pos: pos}}, Details: map[string]mapping.Group{g.ID: g}}
	s.Fingerprint = boundFingerprint(s.TV, s.Rows, g)
	if err := a.store.Assign(s.scope(), 0, snap, g.ID, s.Fingerprint); err != nil {
		t.Fatal(err)
	}
	before := a.store.Get(s.scope())
	applyRecord(s, before)
	receipt := writeSummary{Skipped: 130, Images: 130}
	s.Written = &receipt
	s.ListComplete = false
	s.Note = "候选组详情获取失败：TMDB 分集数据不完整"
	u := &SeriesState{SeriesID: "u", Name: "双峰", TV: 123, LibraryID: "L", Note: "本地分集异常：第 0 集（S1E0）集号无效"}
	a.state.Series["u"] = u
	a.state.Series["t"] = &SeriesState{SeriesID: "t", LibraryID: "L", TV: 124, Temporary: true, Note: "HTTP 503"}
	checkIssueFilters(t, a, []string{"s", "u"}, nil, []string{"s"})
	request(t, a, "ignore", issueIgnore("t"), 409, nil)
	request(t, a, "ignore", issueIgnore("u"), 200, nil)
	if r := a.store.Get(u.scope()); !r.Ignored || r.Mode != "open" || r.Rev != 1 || r.GroupID != "" {
		t.Fatal(r)
	}
	checkIssueFilters(t, a, []string{"s"}, []string{"u"}, []string{"s"})
	request(t, a, "ignore", issueIgnore("s"), 200, nil)
	checkMapping := func(ignored bool, rev uint64) {
		t.Helper()
		a = testApp(t, dir)
		a.rebuildEpIndexLocked()
		want := before
		want.Ignored, want.Rev = ignored, rev
		if r, ok := a.Local("L", "episode", s.TV, pos); !ok || r != want {
			t.Fatal("metadata lookup lost the selected mapping", r, want)
		}
		if v := a.state.Series["s"]; v.Written == nil || *v.Written != receipt || v.Note != s.Note || v.Ignored != ignored || v.GroupID != g.ID {
			t.Fatal(v)
		}
	}
	checkMapping(true, before.Rev+1)
	checkIssueFilters(t, a, nil, []string{"s", "u"}, nil)
	request(t, a, "ignore", map[string]any{"seriesId": "s", "ignored": false}, 200, nil)
	checkMapping(false, before.Rev+2)
	checkIssueFilters(t, a, []string{"s"}, []string{"u"}, []string{"s"})
	request(t, a, "ignore", map[string]any{"seriesId": "u", "ignored": false}, 200, nil)
	checkIssueFilters(t, a, []string{"s", "u"}, nil, []string{"s"})
	// An issue resolved since the confirmation opened must not be ignored.
	a.state.Series["u"].Note = ""
	request(t, a, "ignore", issueIgnore("u"), 409, nil)
	request(t, a, "ignore", map[string]any{"seriesId": "u"}, 200, nil)
	request(t, a, "ignore", map[string]any{"seriesId": "u", "ignored": false}, 200, nil)
	checkIssueFilters(t, a, []string{"s"}, nil, []string{"s"})
}

func TestIgnoreIncompletePartialFailure(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	for _, id := range []string{"s", "b", "c"} {
		a.state.Series[id] = &SeriesState{SeriesID: id, Name: "剧 " + id, TV: 123, LibraryID: "L", Note: "缺少集号"}
	}
	request(t, a, "ignore", issueIgnore("s"), 200, nil)
	// Make just the second atomic save fail, even when running as root.
	file := filepath.Join(dir, "episode-mappings-v1.json")
	if err := os.Rename(file, file+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	request(t, a, "ignore", issueIgnore("b"), 500, nil)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".saved", file); err != nil {
		t.Fatal(err)
	}
	request(t, a, "ignore", issueIgnore("c"), 200, nil)
	for _, app := range []*App{a, testApp(t, dir)} {
		checkIssueFilters(t, app, []string{"b"}, []string{"c", "s"}, nil)
		if r := app.store.Get(app.state.Series["b"].scope()); r.Ignored || r.Rev != 0 {
			t.Fatal("failed row was modified", r)
		}
	}
}
