package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

func shardExample(id, item string) *SeriesState {
	s := &SeriesState{
		SeriesID: id, Name: "示例 " + id, LibraryID: "L", TV: 71446, LocalComplete: true, ListComplete: true,
		Rows:        []LocalRow{{ItemID: item, Season: 1, Number: 1}, {ItemID: "special", Season: 0, Number: 1}, {ItemID: "range", Season: 2, Number: 2, Range: true}},
		LocalCounts: mapping.Vector{1: 1}, MainCounts: mapping.Vector{1: 2},
		Decision:  mapping.Decision{State: "unique", ExactCount: 1, Groups: []mapping.Candidate{{ID: testGroup, Exact: true, Counts: mapping.Vector{1: 1}}}},
		GroupMeta: map[string]GroupInfo{testGroup: {ID: testGroup, Name: "候选 " + id, PlatformMatch: true}},
	}
	applyRecord(s, mapping.Record{Mode: "open"})
	return s
}

func TestShardsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	s := shardExample("s", "episode")
	g := mapping.Group{ID: testGroup, Parts: []mapping.Part{{Order: 1, Episodes: []mapping.Episode{{Order: 0, ID: 1, Show: s.TV}}}}}
	snap := mapping.Snapshot{TV: s.TV, LocalComplete: true, ListComplete: true, IDs: []string{g.ID}, Rows: []mapping.Local{{Pos: mapping.Pos{Season: 1, Number: 1}}}, Details: map[string]mapping.Group{g.ID: g}}
	s.Fingerprint = boundFingerprint(s.TV, s.Rows, g)
	if err := a.store.Assign(s.scope(), 0, snap, g.ID, s.Fingerprint); err != nil {
		t.Fatal(err)
	}
	rec := a.store.Get(s.scope())
	applyRecord(s, rec)
	s.Written = &writeSummary{Skipped: 1, UpToDate: 1}
	a.state.Series["s"] = s
	a.state.Series["t"] = shardExample("t", "second")
	a.state.Version = 1
	var legacy bytes.Buffer
	if err := a.state.encode(&legacy); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "state-v1.json")
	if err := os.WriteFile(old, legacy.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	a = testApp(t, dir)
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(old); err != nil || !bytes.Equal(b, legacy.Bytes()) {
		t.Fatal("v1 changed")
	}
	b, err := os.ReadFile(stateFile(dir))
	if err != nil || bytes.Contains(b, []byte("episode")) || bytes.Contains(b, []byte("候选 t")) {
		t.Fatal("snapshot retained detail")
	}
	a = testApp(t, dir)
	a.rebuildEpIndexLocked()
	x, y := a.state.Series["s"], a.state.Series["t"]
	if x.Ref == nil || y.Ref == nil || x.Ref.File != y.Ref.File || x.Ref.Offset == y.Ref.Offset || x.Written == nil || x.GroupName != "候选 s" || !y.NeedsGroup {
		t.Fatal(x, y)
	}
	if len(a.epIndex) != 2 {
		t.Fatal("specials or ranges indexed")
	}
	p := mapping.Pos{Season: 1, Number: 1}
	if r, ok := a.Local("L", "episode", 71446, p); !ok || r != rec {
		t.Fatal(r)
	}
	for _, item := range []string{"second", "special", "range", "unknown"} {
		if _, ok := a.Local("L", item, 71446, p); ok {
			t.Fatal(item)
		}
	}
	if _, ok := a.Local("L", "episode", 71446, mapping.Pos{Season: 2, Number: 1}); ok {
		t.Fatal("wrong season")
	}
	if _, ok := a.Local("other", "episode", 71446, p); ok {
		t.Fatal("wrong library")
	}
	if _, ok := a.Local("L", "episode", 99, p); ok {
		t.Fatal("wrong TV")
	}
	rows, err := x.positions(dir)
	if err != nil || !slices.Equal(rows, s.Rows) {
		t.Fatal(rows, err)
	}
	var page struct{ Items []SeriesState }
	request(t, a, "series?filter=all&seriesId=t", nil, 200, &page)
	if len(page.Items) != 1 || page.Items[0].Ref != nil || page.Items[0].Rows != nil || page.Items[0].GroupMeta[testGroup].Name != "候选 t" || len(page.Items[0].Decision.Groups) != 1 {
		t.Fatal(page)
	}
	for _, v := range []*SeriesState{x, y} {
		if v.Rows != nil || v.GroupMeta != nil || v.Decision.Groups != nil {
			t.Fatal("eager detail retention")
		}
	}
	oldIndex := &a.epIndex[0]
	updated := shardExample("s", "episode")
	updated.Fingerprint = s.Fingerprint
	if _, err := a.publishScanLocked(updated); err != nil {
		t.Fatal(err)
	}
	a.rebuildEpIndexLocked()
	if a.indexDirty || oldIndex != &a.epIndex[0] || a.state.Series["s"].Ref != x.Ref || a.state.Series["s"].Written == nil {
		t.Fatal("unchanged positions rewritten")
	}
	// Two different IDs can share an index hint. Verify the full IDs.
	binary.LittleEndian.PutUint32(y.Ref.Keys, episodeKey("episode"))
	a.indexDirty = true
	a.rebuildEpIndexLocked()
	if _, ok := a.Local("L", "episode", 71446, p); !ok {
		t.Fatal("hash match treated as exact match")
	}
	if a.localSeriesLocked("second", p) != nil {
		t.Fatal("unexpected hint")
	}
	// An actual duplicate in a second series must suppress metadata.
	a.state.Series["t"] = shardExample("t", "episode")
	a.indexDirty = true
	a.rebuildEpIndexLocked()
	if _, ok := a.Local("L", "episode", 71446, p); ok {
		t.Fatal("ambiguous item accepted")
	}
	if oldIndex != &a.epIndex[0] {
		t.Fatal("index backing storage replaced")
	}
}

func TestShardIsolationAndCollection(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	x, y := shardExample("s", "e1"), shardExample("t", "e2")
	a.state.Series["s"], a.state.Series["t"] = x, y
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	file := shardPath(dir, x.Ref.File)
	corrupt := func(off int64) {
		f, err := os.OpenFile(file, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteAt([]byte{0xff}, off); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	corrupt(x.Ref.Offset)
	if _, err := x.positions(dir); err == nil {
		t.Fatal("damaged position loaded")
	}
	view := *x
	if err := view.loadGroups(dir); err != nil {
		t.Fatal("row damage affected candidates", err)
	}
	corrupt(y.Ref.Offset + int64(y.Ref.Rows))
	view = *y
	if err := view.loadGroups(dir); err == nil {
		t.Fatal("damaged candidate loaded")
	}
	if _, err := y.positions(dir); err != nil {
		t.Fatal("group damage affected positions", err)
	}
	var page struct{ Items []SeriesState }
	request(t, a, "series?filter=all&seriesId=t", nil, 200, &page)
	if page.Items[0].ListComplete || page.Items[0].Note == "" || page.Items[0].Ref != nil {
		t.Fatal(page)
	}
	if x.complete() || y.complete() {
		t.Fatal("damaged payload marked reusable")
	}
	if _, err := a.publishScanLocked(shardExample("s", "e1")); err != nil {
		t.Fatal(err)
	}
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("deleted live shard")
	}
	if _, err := a.publishScanLocked(shardExample("t", "e2")); err != nil {
		t.Fatal(err)
	}
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("orphan retained")
	}
	a = testApp(t, dir)
	for _, s := range a.state.Series {
		view := *s
		if _, err := s.positions(dir); err != nil || !s.complete() || view.loadGroups(dir) != nil {
			t.Fatal("repair failed", err)
		}
	}
	if err := os.Truncate(shardPath(dir, a.state.Series["t"].Ref.File), 0); err != nil {
		t.Fatal(err)
	}
	a = testApp(t, dir)
	if !a.state.Series["s"].complete() || a.state.Series["t"].complete() {
		t.Fatal("invalid extent not isolated on restart")
	}
}

func TestPackRows(t *testing.T) {
	rows := []LocalRow{{ItemID: "中文 / episode", Season: -1, Number: -1}, {ItemID: "x", Season: 123456, Number: 987654, Range: true}}
	b := packRows(rows)
	got, err := unpackRows(b)
	if err != nil || !slices.Equal(rows, got) {
		t.Fatal(got, err)
	}
	for _, bad := range [][]byte{{0x80}, {0x7e, 1}, {0}, {0, 0}, b[:len(b)-1]} {
		if _, err := unpackRows(bad); err == nil {
			t.Fatal("accepted truncated position")
		}
	}
}

// Isolate the end-of-scan index build from host and disk I/O.
func BenchmarkEpisodeIndex(b *testing.B) {
	a := &App{state: newState()}
	for i := 1; i <= 20000; i++ {
		rows := make([]LocalRow, 18)
		for j := range rows {
			rows[j] = LocalRow{ItemID: fmt.Sprintf("e%d-%d", i, j+1), Season: 1, Number: j + 1}
		}
		id := strconv.Itoa(i)
		a.state.Series[id] = &SeriesState{SeriesID: id, Ref: &seriesRef{Keys: episodeKeys(rows)}}
	}
	for _, mode := range []string{"cold", "reuse"} {
		b.Run(mode, func(b *testing.B) {
			a.rebuildEpIndexLocked()
			b.ReportAllocs()
			for b.Loop() {
				if mode == "cold" {
					a.epIndex = nil
					a.epSeries = nil
				}
				a.indexDirty = true
				a.rebuildEpIndexLocked()
				if len(a.epIndex) != 360000 {
					b.Fatal("lost index entries")
				}
			}
		})
	}
}

func TestShardWatermark(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	a.tmdb = newTMDB(a.cfg)
	cp, _, err := a.beginScan(&detectRequest{Mode: "full"}, a.cfg, a.tmdb)
	if err != nil {
		t.Fatal(err)
	}
	a.state.Series["s"] = shardExample("s", "earlier")
	if err := cp.commit(a, a.tmdb, &Job{Checked: 1, Total: 2}, []mark{{ID: "s"}}); err != nil {
		t.Fatal(err)
	}
	earlier := a.state.Series["s"].Ref.File
	if got := loadState(dir); got.loadErr != nil || got.Series["s"].Ref.File != earlier {
		t.Fatal("replay", got)
	}
	// A successful single job can replace a result committed in an earlier
	// batch. Even after cleanup, a restart must not replay that batch again.
	a.state.Series["s"] = shardExample("s", "newer")
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shardPath(dir, earlier)); !os.IsNotExist(err) {
		t.Fatal("old shard still present")
	}
	a.state.Series["other"] = shardExample("other", "second")
	if err := cp.commit(a, a.tmdb, &Job{Checked: 2, Total: 2}, []mark{{ID: "other"}}); err != nil {
		t.Fatal(err)
	}
	restored := loadState(dir)
	if restored.loadErr != nil || restored.Parts != 2 {
		t.Fatal(restored.loadErr)
	}
	for id, want := range map[string]string{"s": "newer", "other": "second"} {
		rows, err := restored.Series[id].positions(dir)
		if err != nil || len(rows) != 3 || rows[0].ItemID != want {
			t.Fatal(id, rows, err)
		}
	}
	if err := a.discardLocked(cp); err != nil {
		t.Fatal(err)
	}
	if loadState(dir).loadErr != nil || readCheckpoint(dir) != nil {
		t.Fatal("discard")
	}
}

func TestShardWriteFailure(t *testing.T) {
	dir := t.TempDir()
	a := testApp(t, dir)
	s := shardExample("s", "e1")
	a.state.Series["s"] = s
	// A non-directory forces the atomic write to fail before rename.
	bad := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(bad, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := packSeries(bad, []*SeriesState{s}); err == nil || s.Ref != nil || len(s.Rows) == 0 || len(s.GroupMeta) == 0 {
		t.Fatal("lost live data")
	}
	if err := a.persistLocked(); err != nil {
		t.Fatal(err)
	}
	file := shardPath(dir, s.Ref.File)
	if err := os.WriteFile(stateFile(dir), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	a.state = loadState(dir)
	if a.state.loadErr == nil || a.persistLocked() == nil {
		t.Fatal("invalid summary overwritten")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("premature cleanup")
	}
}

// Write the old monolithic format as a stream so the test driver itself
// does not keep an extra library in memory during migration.
func TestLegacyBatchMigration(t *testing.T) {
	n := 401
	if *simSize == 20000 || *simSize == 50000 {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
		defer debug.SetGCPercent(debug.SetGCPercent(50))
		defer debug.SetMemoryLimit(debug.SetMemoryLimit(192 << 20))
		n = *simSize
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state-v1.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	out := bufio.NewWriter(f)
	enc := json.NewEncoder(out)
	fmt.Fprint(out, `{"version":1,"series":{`)
	for i := 1; i <= n; i++ {
		if i > 1 {
			out.WriteByte(',')
		}
		id := strconv.Itoa(i)
		s := shardExample(id, "")
		s.Rows = make([]LocalRow, 18)
		for j := range s.Rows {
			s.Rows[j] = LocalRow{ItemID: fmt.Sprintf("e%d-%d", i, j+1), Season: 1, Number: j + 1}
		}
		s.LocalCounts = mapping.Vector{1: 18}
		s.MainCounts = mapping.Vector{1: 19}
		if i%4 != 0 {
			s.MainCounts = s.LocalCounts
			s.GroupMeta = nil
			s.Decision = mapping.Decision{State: "aligned"}
		}
		applyRecord(s, mapping.Record{Mode: "open"})
		fmt.Fprintf(out, "%q:", id)
		if err := enc.Encode(s); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Fprint(out, "}}")
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		if n >= 20000 {
			logResident(t, "before load")
		}
		start := time.Now()
		a := testApp(t, dir)
		delete(a.state.Series, "s")
		a.rebuildEpIndexLocked()
		t.Logf("round=%d shows=%d index=%d load+index=%v", round, len(a.state.Series), len(a.epIndex), time.Since(start))
		if a.state.loadErr != nil || len(a.state.Series) != n || len(a.epIndex) != 18*n {
			t.Fatal(a.state.loadErr)
		}
		for _, i := range []int{1, 199, 200, 201, 400, n} {
			s := *a.state.Series[strconv.Itoa(i)]
			if s.Ref == nil || s.Rows != nil || s.GroupMeta != nil || s.Decision.Groups != nil || s.NeedsGroup != (i%4 == 0) {
				t.Fatal("bad summary", i)
			}
			rows, err := s.positions(dir)
			if err != nil || len(rows) != 18 || rows[17].ItemID != fmt.Sprintf("e%d-18", i) || s.loadGroups(dir) != nil || (len(s.Decision.Groups) > 0) != (i%4 == 0) {
				t.Fatal("bad payload", i)
			}
		}
		if err := a.persistLocked(); err != nil {
			t.Fatal(err)
		}
		files, err := filepath.Glob(filepath.Join(dir, "series-*.bin"))
		if err != nil || len(files) != (n+199)/200 {
			t.Fatal("unexpected number of shards", len(files))
		}
		if n >= 20000 {
			logResident(t, "with state")
			runtime.KeepAlive(a)
			if round == 2 {
				measureCompression(t, []string{stateFile(dir)})
				measureCompression(t, files)
			}
		}
	}
}
