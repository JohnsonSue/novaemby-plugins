package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Test-only prototype. Only a successful snapshot swap may retire old files.
// Jobs and metadata callbacks are absent in this isolated fixture.
func repackFixture(t *testing.T, a *App) bool {
	t.Helper()
	if _, err := os.Stat(scanFile(a.stateDir)); !os.IsNotExist(err) {
		return false
	}
	st := *a.state
	st.Series = make(map[string]*SeriesState, len(a.state.Series))
	batch := make([]*SeriesState, 0, 200)
	for id, src := range a.state.Series {
		s := *src
		rows, err := src.positions(a.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.loadGroups(a.stateDir); err != nil {
			t.Fatal(err)
		}
		s.Rows, s.Ref = rows, nil
		st.Series[id] = &s
		batch = append(batch, &s)
		if len(batch) == cap(batch) {
			if err := packSeries(a.stateDir, batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}
	staged := &App{stateDir: a.stateDir, state: &st}
	if err := staged.persistLocked(); err != nil {
		t.Fatal(err)
	}
	a.state = &st
	return true
}

// Exercise the publication and snapshot boundaries directly, without network
// or pacing. Removal is explicit here. A missing scan target is not a delete.
func TestShardChurn(t *testing.T) {
	const n = 2000
	dir := t.TempDir()
	a := testApp(t, dir)
	delete(a.state.Series, "s")
	ids := make([]string, n)
	revisions := make([]int, n)
	publish := func(i int) {
		id := ids[i]
		s := shardExample(id, fmt.Sprintf("item-%s-%d", id, revisions[i]))
		if _, err := a.publishScanLocked(s); err != nil {
			t.Fatal(err)
		}
	}
	save := func() {
		if err := a.persistLocked(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range ids {
		ids[i] = strconv.Itoa(10000 + i)
		publish(i)
	}
	save()
	stats := func(label string) (int, int64, int64) {
		files, err := filepath.Glob(filepath.Join(dir, "series-*.bin"))
		if err != nil {
			t.Fatal(err)
		}
		var total, live int64
		for _, p := range files {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			total += fi.Size()
		}
		for _, s := range a.state.Series {
			live += int64(s.Ref.Rows + s.Ref.Groups)
		}
		fi, err := os.Stat(stateFile(dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s files=%d bytes=%d live=%d waste=%.2f%% snapshot=%d", label, len(files), total, live, 100*float64(total-live)/float64(total), fi.Size())
		return len(files), total, live
	}
	stats("cold")
	// Ten percent per pass. 137 is coprime with n. Stagger the starting
	// point so old packs still contain some unchanged members.
	for round := 1; round <= 12; round++ {
		for j := 0; j < 200; j++ {
			i := ((round-1)*73 + j) * 137 % n
			if j < 40 {
				delete(a.state.Series, ids[i])
				ids[i] = strconv.Itoa(20000 + round*100 + j)
			}
			revisions[i]++
			publish(i)
		}
		save()
		if round%4 == 0 {
			before, b, _ := stats(fmt.Sprintf("change%d", round))
			for i := range ids {
				publish(i)
			}
			save()
			after, c, _ := stats(fmt.Sprintf("full%d", round))
			if before != after || b != c {
				t.Fatal("identical full scan rewrote shards")
			}
		}
	}
	cp := &checkpoint{ID: "fixture", Version: 1}
	if err := cp.save(dir); err != nil {
		t.Fatal(err)
	}
	if repackFixture(t, a) || readCheckpoint(dir) == nil {
		t.Fatal("compacted during checkpoint")
	}
	if err := os.Remove(scanFile(dir)); err != nil {
		t.Fatal(err)
	}
	_, total, live := stats("before")
	start, cpu := time.Now(), processCPU()
	if !repackFixture(t, a) {
		t.Fatal("skipped repack")
	}
	t.Logf("repack wall=%v CPU=%v", time.Since(start), processCPU()-cpu)
	files, packed, newLive := stats("after")
	if total <= live || packed != live || live != newLive || files != n/200 {
		t.Fatal("invalid repack")
	}
	got := loadState(dir)
	if got.loadErr != nil || len(got.Series) != n {
		t.Fatal(got.loadErr)
	}
	for i, id := range ids {
		s := got.Series[id]
		rows, err := s.positions(dir)
		if err != nil || len(rows) != 3 || rows[0].ItemID != fmt.Sprintf("item-%s-%d", id, revisions[i]) || s.loadGroups(dir) != nil || s.GroupMeta[testGroup].Name != "候选 "+id {
			t.Fatal(id, err)
		}
	}
}

// Compare a whole snapshot with independent gzipped shards. Drain each
// stream through EOF for length and gzip checksum validation.
func measureCompression(t *testing.T, paths []string) {
	t.Helper()
	var raw, packed int64
	var enc, dec time.Duration
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		raw += int64(len(b))
		var buf bytes.Buffer
		start := processCPU()
		w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		enc += processCPU() - start
		packed += int64(buf.Len())
		start = processCPU()
		r, err := gzip.NewReader(&buf)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, r)
		if err != nil || n != int64(len(b)) {
			t.Fatal("gzip round trip", err)
		}
		if err = r.Close(); err != nil {
			t.Fatal(err)
		}
		dec += processCPU() - start
	}
	t.Logf("gzip-fast inputs=%d raw=%d packed=%d encodeCPU=%s decodeCPU=%s", len(paths), raw, packed, enc, dec)
}

func logResident(t *testing.T, label string) {
	debug.FreeOSMemory()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	var u syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	t.Logf("%s RSSKiB=%s highWaterRaw=%d heap=%d GoManaged=%d objects=%d goroutines=%d", label, simRSS(), u.Maxrss, m.HeapAlloc, m.Sys-m.HeapReleased, m.HeapObjects, runtime.NumGoroutine())
}

// Measure random-access compression separately from whole-file compression.
// Duplicate text counts payload bytes only. Some Go strings already share data.
func measureCandidateStorage(t *testing.T, a *App) {
	t.Helper()
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var count, raw, compressed, duplicates int
	var encode, decode time.Duration
	for _, s := range a.state.Series {
		for _, value := range []string{s.Source, s.LibraryName, s.GroupName, s.Class, s.Mode, s.Decision.State} {
			if seen[value] {
				duplicates += len(value)
			}
			seen[value] = true
		}
		if s.Ref == nil || s.Ref.Groups == 0 {
			continue
		}
		data, err := s.Ref.read(a.stateDir, true)
		if err != nil {
			t.Fatal(err)
		}
		count++
		raw += len(data)
		start := processCPU()
		buf.Reset()
		w.Reset(&buf)
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		encode += processCPU() - start
		compressed += buf.Len()
		start = processCPU()
		r, err := gzip.NewReader(&buf)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || r.Close() != nil || !bytes.Equal(data, got) {
			t.Fatal("candidate mismatch")
		}
		decode += processCPU() - start
	}
	t.Logf("candidate gzip count=%d raw=%d packed=%d encodeCPU=%s decodeCPU=%s repeatedTextBytes=%d", count, raw, compressed, encode, decode, duplicates)
}
