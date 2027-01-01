package mapping

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const a = "5eb730dfca7ec6001f7beb51"
const b = "69bd6362156643fd018c216c"
const c = "5ae0275b0e0a26156c00de9f"
const tv = 71446

var all = []int{13, 9, 8, 8, 10}

func sample(id string, counts []int) Group {
	g := Group{ID: id, Name: id, Network: Network{ID: 213, Name: "Netflix"}}
	for i, n := range counts {
		s := Part{Order: i + 1}
		for j := 0; j < n; j++ {
			s.Episodes = append(s.Episodes, Episode{Order: j, ID: 1000*(i+1) + j, Show: tv, Title: "示例标题"})
		}
		g.Parts = append(g.Parts, s)
	}
	return g
}
func snap(counts []int, groups ...Group) Snapshot {
	s := Snapshot{TV: tv, Main: Vector{1: 99}, Networks: []Network{{ID: 213, Name: "Netflix"}}, LocalComplete: true, ListComplete: true, Details: map[string]Group{}}
	for i, n := range counts {
		for j := 1; j <= n; j++ {
			s.Rows = append(s.Rows, Local{Pos{i + 1, j}, "示例标题", false})
		}
	}
	for _, g := range groups {
		s.IDs = append(s.IDs, g.ID)
		s.Details[g.ID] = g
	}
	return s
}
func TestDecision(t *testing.T) {
	x, y, z := sample(a, all), sample(b, all), sample(c, []int{9, 6, 8, 8, 10})
	for _, p := range y.Parts {
		for i := range p.Episodes {
			p.Episodes[i].Title = "另一个标题"
		}
	}
	for _, v := range []struct {
		label     string
		s         Snapshot
		state, id string
	}{
		{"equal-with-100-vs-0", snap(all, y, x, z), "ambiguous", ""},
		{"prefix-only", snap([]int{13}, x, y, z), "no_exact", ""},
		{"one-longer", snap([]int{13, 9}, x), "no_exact", ""},
		{"later-difference", snap(all, sample(b, []int{13, 9, 8, 7, 11}), x), "unique", a},
		{"all-titles-wrong", snap(all, y, z), "unique", b},
		{"same-total", snap(all, sample(b, []int{13, 8, 9, 8, 10})), "no_exact", ""},
		{"specials-only", snap(nil, x), "incomplete", ""},
		{"empty-list", snap(all), "no_exact", ""},
		{"repeated-id", snap(all, x, x), "unique", a},
	} {
		t.Run(v.label, func(t *testing.T) {
			d := Evaluate(v.s)
			if d.State != v.state || d.AutoID != v.id {
				t.Fatal(d)
			}
		})
	}
	d := Evaluate(snap(all, y, x, z))
	if d.Groups[0].ID != a || len(d.Groups) != 3 || d.ExactCount != 2 {
		t.Fatal(d)
	}
}
func TestNoFalseUnique(t *testing.T) {
	for _, kind := range []string{"missing", "partialList", "partialPage", "unknown", "gap", "wrongShow", "badOrder", "duplicateSeason"} {
		t.Run(kind, func(t *testing.T) {
			s := snap(all, sample(a, all), sample(b, all))
			g := s.Details[b]
			switch kind {
			case "missing":
				delete(s.Details, b)
			case "partialList":
				s.ListComplete = false
			case "partialPage":
				s.LocalComplete = false
			case "unknown":
				s.Rows[0].Season = -1
			case "gap":
				s.Rows[1].Number = 14
			case "wrongShow":
				g.Parts[0].Episodes[0].Show = 123
			case "badOrder":
				g.Parts[0].Episodes[0].Order = 13
			case "duplicateSeason":
				g.Parts[0].Order = 2
			}
			d := Evaluate(s)
			if d.State != "incomplete" || d.AutoID != "" || len(d.Groups) != 2 {
				t.Fatal(d)
			}
		})
	}
}
func TestPositions(t *testing.T) {
	x := sample(a, all)
	x.Parts = append(x.Parts, Part{0, []Episode{{Order: 0, ID: 8, Show: tv}}})
	first := x.Parts[0].Episodes[0]
	x.Parts[0].Episodes = append(x.Parts[0].Episodes, first)
	x.Parts[0], x.Parts[1] = x.Parts[1], x.Parts[0]
	s := snap(all, x)
	s.Rows = append(s.Rows, s.Rows[0], Local{Pos{0, 1}, "", false})
	s.Rows[1].Range = true
	s.Rows[2].Range = true
	if d := Evaluate(s); d.AutoID != a || d.Groups[0].Total != 46 {
		t.Fatal(d)
	}
	if e, ok := Resolve(tv, x, Pos{1, 1}); !ok || e.ID != 1000 {
		t.Fatal(e)
	}
	if _, ok := Resolve(tv, x, Pos{0, 1}); ok {
		t.Fatal("special")
	}
	first.ID = 22222
	x.Parts[1].Episodes = append(x.Parts[1].Episodes, first, x.Parts[1].Episodes[0], first)
	if d := Evaluate(snap(all, x)); d.AutoID != a || d.Groups[0].Counts[1] != 13 {
		t.Fatal(d)
	}
	if _, ok := Resolve(tv, x, Pos{1, 1}); ok {
		t.Fatal("conflicting IDs")
	}
}
func TestParse(t *testing.T) {
	path := "/tv/71446-la-casa-de-papel/episode_group/" + a
	for _, v := range []string{a, strings.ToUpper(a), "https://www.themoviedb.org" + path, "http://m.themoviedb.org/zh-CN" + path + "/?language=zh-CN#x", "themoviedb.org" + path} {
		if id, e := ParseRef(v, tv, []string{a}); e != nil || id != a {
			t.Fatal(v)
		}
	}
	for _, v := range []string{b, a[:23], a + "0", "bad.example" + path, "https://themoviedb.org/tv/1/episode_group/" + a, "https://www.themoviedb.org" + path + "/extra"} {
		if _, e := ParseRef(v, tv, []string{a}); e == nil {
			t.Fatal(v)
		}
	}
}
func TestStore(t *testing.T) {
	dir := t.TempDir()
	st, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	k := Scope{"lib", "s", tv}
	x := sample(a, all)
	y := sample(b, all)
	both := snap(all, x, y)
	one := snap(all, x)
	require := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	if !errors.Is(st.Auto(k, 0, both, "f"), ErrReview) {
		t.Fatal("ambiguous")
	}
	require(st.Auto(k, 0, one, "f"))
	require(st.Assign(k, 1, both, b, "f"))
	require(st.Invalidate(k, 2))
	if !errors.Is(st.Auto(k, 3, one, "f"), ErrConflict) || !st.Get(k).Stale {
		t.Fatal("manual")
	}
	require(st.Unassign(k, 3))
	st, e = Open(dir)
	require(e)
	if st.Get(k).Mode != "disabled" || st.Auto(k, 4, one, "f") == nil {
		t.Fatal("unassign")
	}
	require(st.Resume(k, 4))
	if st.Auto(k, 3, one, "f") == nil {
		t.Fatal("stale snapshot")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = st.Auto(k, 5, one, "f") }()
	}
	wg.Wait()
	if st.Get(k).Rev != 6 || st.Get(Scope{"other", "s", tv}).GroupID != "" {
		t.Fatal("isolation")
	}
	require(st.Assign(k, 6, snap([]int{13}, x), a, "partial"))
	require(os.WriteFile(filepath.Join(dir, "episode-mappings-v1.json"), []byte("{"), 0600))
	if _, e := Open(dir); e == nil {
		t.Fatal("corrupt")
	}
}

func TestPlatformAndSeasonPolicy(t *testing.T) {
	group := func(id, name string, kind int, counts ...int) Group {
		g := sample(id, counts)
		g.Name, g.Type, g.Network = name, kind, Network{}
		return g
	}
	netflix := group(b, "Netflix Parts", 2, all...)
	italian := group(a, "Italian Parts", 4, all...)
	paper := snap(all, italian, netflix)
	original := group(c, "Original Parts", 1, 9, 6, 8, 8, 10)
	original.Description = "Original release before Netflix"
	paper.IDs = append(paper.IDs, c)
	paper.Details[c] = original
	paper.Main = Vector{1: 9, 2: 6, 3: 8, 4: 8, 5: 10}
	paper.Networks = append(paper.Networks, Network{400, "Antena 3"})
	for _, signal := range []struct {
		name, description string
		network           Network
	}{
		{"Netflix Parts", "", Network{}},
		{"Parts", "available via NETFLIX", Network{}},
		{"Parts", "", Network{213, ""}},
		{"Parts", "", Network{0, "netFLIX"}},
	} {
		netflix.Name, netflix.Description, netflix.Network = signal.name, signal.description, signal.network
		paper.Details[b] = netflix
		d := Evaluate(paper)
		if d.ExactCount != 2 || d.AutoID != b || d.NeedsConfirm || d.Groups[0].ID != b || d.Groups[0].PlatformName != "Netflix" {
			t.Fatal(d)
		}
		if d.Groups[1].PlatformName != "" || d.Groups[2].ID != c || d.Groups[2].PlatformName != "" {
			t.Fatal("partial or unrelated group got a platform label", d)
		}
	}
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	k := Scope{"L", "S", tv}
	if err = st.Auto(k, 0, paper, "paper"); err != nil || st.Get(k).GroupID != b {
		t.Fatal(err)
	}
	italian.Network = Network{400, "Antena 3"}
	paper.Details[a] = italian
	if d := Evaluate(paper); d.AutoID != "" || d.State != "ambiguous" || d.NeedsConfirm {
		t.Fatal(d)
	}
	paper.Details[a] = sample(a, []int{13})
	paper.Details[b] = group(b, "Italian", 2, all...)
	if d := Evaluate(paper); d.AutoID != b {
		t.Fatal("partial platform match interfered", d)
	}

	anime := []int{11, 13, 11}
	cr := group(b, "Crunchyroll", 4, anime...)
	seasons := group(a, "Seasons", 6, anime...)
	seasons.Parts = append(seasons.Parts, Part{0, []Episode{{Order: 0, ID: 1, Show: tv}, {Order: 1, ID: 2, Show: tv}}})
	oshi := snap(anime, seasons, cr, Group{ID: c, Name: "Temporadas", Parts: []Part{}})
	oshi.Main, oshi.Networks = Vector{1: 35}, []Network{{614, "TOKYO MX"}}
	d := Evaluate(oshi)
	if d.State != "ambiguous" || d.NeedsConfirm || d.AutoID != "" || d.ExactCount != 2 || d.Groups[0].ID != b ||
		d.Groups[0].PlatformName != "" || d.Groups[1].PlatformName != "" || !d.Groups[2].Unavailable {
		t.Fatal(d)
	}
	if st.Assign(k, 1, oshi, c, "empty") == nil || st.Assign(k, 1, oshi, b, "manual") != nil {
		t.Fatal("empty group must not block other choices")
	}

	for _, tt := range []struct {
		name        string
		local, main []int
		warn        bool
	}{
		{"CN", []int{25, 26, 24, 26, 13}, []int{52, 78, 78, 78, 39}, false},
		{"Seasons", []int{12}, []int{17}, false},
		{"租借女友", []int{12, 12, 12, 12, 12}, []int{60}, false},
		{"华山论剑", []int{30}, []int{8, 8, 8, 6}, true},
		{"憨豆先生动画版", []int{10, 10, 10}, []int{4, 5, 6, 4, 5, 3, 3}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := group(a, tt.name, 2, tt.local...)
			g.Description = "B站版本 在emby中显示"
			s := snap(tt.local, g)
			s.Networks = []Network{{1, "Cartoon Network"}, {2, "Boomerang"}, {3, "TV"}, {4, "CN"}}
			for i, n := range tt.main {
				s.Main[i+1] = n
			}
			got := Evaluate(s)
			if got.NeedsConfirm != tt.warn || got.Groups[0].PlatformName != "" || (got.AutoID == a) == tt.warn {
				t.Fatal(got)
			}
			scope := Scope{"l", tt.name, tv}
			err := st.Auto(scope, 0, s, "fp")
			if tt.warn {
				if !errors.Is(err, ErrReview) || st.Get(scope).Rev != 0 {
					t.Fatal(err)
				}
				g.Network = Network{1, "Cartoon Network"}
				s.Details[a] = g
				if d := Evaluate(s); d.NeedsConfirm || d.AutoID != a {
					t.Fatal(d)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			s.Main = got.Local
			if d := Evaluate(s); d.NeedsConfirm || d.AutoID != "" || d.State != "aligned" {
				t.Fatal(d)
			}
		})
	}
}

// A TMDB group may contain an empty sub-group (e.g. an Extras part with zero
// episodes). It must not invalidate the group or block manual selection of
// another candidate.
func TestEmptyPartDoesNotInvalidate(t *testing.T) {
	vod := sample(a, []int{7, 10, 9, 9, 9, 9})
	vod.Parts = append([]Part{{Order: 0}}, vod.Parts...) // empty Extras part
	if !ValidGroup(tv, vod) {
		t.Fatal("empty part must not invalidate group")
	}
	chrono := sample(b, []int{7, 10, 9, 10, 12, 11})
	chrono.Network = Network{}
	local := []int{7, 9, 9, 9, 9, 9}
	s := snap(local, vod, chrono)
	d := Evaluate(s)
	if d.State != "no_exact" || d.Groups[0].Unavailable || d.Groups[1].Unavailable {
		t.Fatalf("unexpected decision: %+v", d)
	}
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	k := Scope{"lib", "downton", tv}
	if err := st.Assign(k, 0, s, b, "fp"); err != nil {
		t.Fatal("manual selection must work while another candidate differs:", err)
	}
	// An exact group with an empty part is still auto-eligible.
	exact := sample(c, local)
	exact.Network = Network{}
	exact.Parts = append([]Part{{Order: 0}}, exact.Parts...)
	es := snap(local, exact)
	if d := Evaluate(es); d.State != "unique" || d.AutoID != c {
		t.Fatalf("exact group with empty part should be unique: %+v", d)
	}
	if err := st.Auto(Scope{"lib", "downton2", tv}, 0, es, "fp"); err != nil {
		t.Fatal(err)
	}
}
