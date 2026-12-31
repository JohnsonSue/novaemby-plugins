package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

// An immutable file holds a batch of independent series records. The two
// ranges are read separately: metadata needs positions, list cards need groups.
type seriesRef struct {
	bad       atomic.Bool
	File      string `json:"file"`
	Offset    int64  `json:"offset"`
	Rows      int    `json:"rows"`
	Groups    int    `json:"groups,omitempty"`
	RowHash   []byte `json:"rowHash"`
	GroupHash []byte `json:"groupHash,omitempty"`
	Keys      []byte `json:"keys,omitempty"`
}
type candidates struct {
	Groups []mapping.Candidate
	Meta   map[string]GroupInfo
}

var errShard = errors.New("分集或候选数据缺失或损坏，请重新检测该剧")

func shardPath(dir, id string) string { return filepath.Join(dir, "series-"+id+".bin") }
func validShard(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func digest(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// Store only the fields retained after publish. Signed numbers preserve
// invalid positions for diagnostics without indexing them.
func packRows(rows []LocalRow) []byte {
	b := make([]byte, 0, len(rows)*16)
	for _, r := range rows {
		size := uint64(len(r.ItemID)) << 1
		if r.Range {
			size++
		}
		b = binary.AppendUvarint(b, size)
		b = append(b, r.ItemID...)
		b = binary.AppendVarint(b, int64(r.Season))
		b = binary.AppendVarint(b, int64(r.Number))
	}
	return b
}
func unpackRows(b []byte) ([]LocalRow, error) {
	var rows []LocalRow
	for len(b) > 0 {
		v, n := binary.Uvarint(b)
		if n <= 0 || v>>1 > uint64(len(b)-n) {
			return nil, errShard
		}
		b = b[n:]
		id := string(b[:v>>1])
		b = b[v>>1:]
		season, n := binary.Varint(b)
		if n <= 0 {
			return nil, errShard
		}
		b = b[n:]
		number, n := binary.Varint(b)
		if n <= 0 {
			return nil, errShard
		}
		b = b[n:]
		rows = append(rows, LocalRow{ItemID: id, Season: int(season), Number: int(number), Range: v&1 != 0})
	}
	return rows, nil
}
func packCandidates(s *SeriesState) ([]byte, error) {
	if len(s.Decision.Groups) == 0 && len(s.GroupMeta) == 0 {
		return nil, nil
	}
	return json.Marshal(candidates{s.Decision.Groups, s.GroupMeta})
}

// Verify extents once per file at startup without loading any payload.
func (r *seriesRef) check(dir string, sizes map[string]int64) {
	size, seen := sizes[r.File]
	if !seen {
		size = -1
		if validShard(r.File) {
			if info, err := os.Lstat(shardPath(dir, r.File)); err == nil && info.Mode().IsRegular() {
				size = info.Size()
			}
		}
		sizes[r.File] = size
	}
	if r.Offset < 0 || r.Offset > size || r.Rows < 0 || int64(r.Rows) > size-r.Offset ||
		r.Groups < 0 || int64(r.Groups) > size-r.Offset-int64(r.Rows) || len(r.Keys)%4 != 0 ||
		len(r.RowHash) != sha256.Size || r.Groups > 0 && len(r.GroupHash) != sha256.Size {
		r.bad.Store(true)
	}
}

func (s *SeriesState) damaged() bool { return s.Ref != nil && s.Ref.bad.Load() }

func (r *seriesRef) read(dir string, groups bool) (data []byte, err error) {
	defer func() {
		if err != nil {
			r.bad.Store(true)
		}
	}()
	off, n, sum := r.Offset, r.Rows, r.RowHash
	if groups {
		off += int64(n)
		n, sum = r.Groups, r.GroupHash
	}
	if !validShard(r.File) || off < 0 || n < 0 || n > 128<<20 {
		return nil, errShard
	}
	f, err := os.Open(shardPath(dir, r.File))
	if err != nil {
		return nil, errShard
	}
	defer f.Close()
	if n > 1<<20 {
		info, e := f.Stat()
		if e != nil || info.Size()-off < int64(n) {
			return nil, errShard
		}
	}
	b := make([]byte, n)
	if _, err = f.ReadAt(b, off); err != nil || !bytes.Equal(sum, digest(b)) {
		return nil, errShard
	}
	return b, nil
}

func (s *SeriesState) sameRows(rows []LocalRow) bool {
	if s.Ref == nil {
		return slices.Equal(s.Rows, rows)
	}
	return bytes.Equal(s.Ref.RowHash, digest(packRows(rows)))
}
func (s *SeriesState) positions(dir string) ([]LocalRow, error) {
	if s.Ref == nil {
		return s.Rows, nil
	}
	b, err := s.Ref.read(dir, false)
	if err != nil {
		return nil, err
	}
	rows, err := unpackRows(b)
	if err != nil {
		s.Ref.bad.Store(true)
	}
	return rows, err
}
func (s *SeriesState) hasGroups() bool {
	return len(s.Decision.Groups) > 0 || s.Ref != nil && s.Ref.Groups > 0
}

// Called on a page copy only. Never repopulate the resident summary.
func (s *SeriesState) loadGroups(dir string) error {
	if s.Ref != nil && s.Ref.Groups > 0 {
		b, err := s.Ref.read(dir, true)
		var c candidates
		if err != nil || json.Unmarshal(b, &c) != nil {
			s.Ref.bad.Store(true)
			return errShard
		}
		s.Decision.Groups, s.GroupMeta = c.Groups, c.Meta
		s.normalizePlatforms()
	}
	if s.Decision.Groups == nil {
		s.Decision.Groups = []mapping.Candidate{}
	}
	s.Decision.Local = s.LocalCounts
	return nil
}

// One fsync per batch, not one per show. Publish references only after
// the entire pack has been durably renamed. On failure all rows remain live.
func packSeries(dir string, list []*SeriesState) error {
	if len(list) == 0 {
		return nil
	}
	id := randomHex(16)
	refs := make([]*seriesRef, len(list))
	_, err := mapping.SaveAtomic(shardPath(dir, id), func(w io.Writer) error {
		out := bufio.NewWriterSize(w, 32<<10)
		var off int64
		for i, s := range list {
			b := packRows(s.Rows)
			g, err := packCandidates(s)
			if err != nil {
				return err
			}
			r := &seriesRef{File: id, Offset: off, Rows: len(b), Groups: len(g), RowHash: digest(b), Keys: episodeKeys(s.Rows)}
			if len(g) > 0 {
				r.GroupHash = digest(g)
			}
			refs[i] = r
			if _, err = out.Write(b); err != nil {
				return err
			}
			if _, err = out.Write(g); err != nil {
				return err
			}
			off += int64(len(b) + len(g))
		}
		return out.Flush()
	})
	if err != nil {
		return err
	}
	for i, s := range list {
		s.Ref = refs[i]
		s.Rows = nil
		s.GroupMeta = nil
		s.Decision.Groups = nil
		s.Decision.Local = nil
	}
	return nil
}
func needsPack(s *SeriesState) bool {
	return s != nil && s.Ref == nil && (len(s.Rows) > 0 || s.hasGroups() || len(s.GroupMeta) > 0)
}
func (a *App) packPendingLocked() error {
	var batch []*SeriesState
	for _, s := range a.state.Series {
		if needsPack(s) {
			batch = append(batch, s)
			if len(batch) == 200 {
				if err := packSeries(a.stateDir, batch); err != nil {
					return err
				}
				batch = batch[:0]
			}
		}
	}
	return packSeries(a.stateDir, batch)
}

// The durable snapshot's journal watermark supersedes all earlier parts.
// Do not collect orphans after an unsuccessful snapshot or partial replay.
func (a *App) pruneShardsLocked() {
	live := map[string]bool{}
	for _, s := range a.state.Series {
		if s.Ref != nil {
			live[s.Ref.File] = true
		}
	}
	entries, _ := os.ReadDir(a.stateDir)
	for _, e := range entries {
		name := e.Name()
		id := strings.TrimSuffix(strings.TrimPrefix(name, "series-"), ".bin")
		if len(name) == 43 && validShard(id) && !live[id] && !e.IsDir() {
			os.Remove(shardPath(a.stateDir, id))
		}
	}
}

func (r LocalRow) indexable() bool { return !r.Range && r.Season > 0 && r.Number > 0 }

func episodeKey(item string) uint32 { return crc32.ChecksumIEEE([]byte(item)) }
func episodeKeys(rows []LocalRow) []byte {
	b := make([]byte, 0, 4*len(rows))
	for _, r := range rows {
		if !r.indexable() {
			continue
		}
		b = binary.LittleEndian.AppendUint32(b, episodeKey(r.ItemID))
	}
	return b
}
func (s *SeriesState) keys() []byte {
	if s.Ref != nil {
		return s.Ref.Keys
	}
	return episodeKeys(s.Rows)
}

// Each entry is a 32-bit lookup hint and a 32-bit slot. Hash matches
// are always verified against the original item ID and position on disk.
func (a *App) rebuildEpIndexLocked() {
	if a.epIndex != nil && !a.indexDirty {
		return
	}
	n := 0
	for _, s := range a.state.Series {
		if s.Ref != nil {
			n += len(s.Ref.Keys) / 4
		} else {
			for _, row := range s.Rows {
				if row.indexable() {
					n++
				}
			}
		}
	}
	if cap(a.epIndex) < n || n*2 < cap(a.epIndex) {
		a.epIndex = make([]uint64, 0, n)
	}
	a.epIndex = a.epIndex[:0]
	clear(a.epSeries)
	a.epSeries = slices.Grow(a.epSeries[:0], len(a.state.Series))
	for id, s := range a.state.Series {
		slot := uint64(len(a.epSeries))
		a.epSeries = append(a.epSeries, id)
		for b := s.keys(); len(b) >= 4; b = b[4:] {
			a.epIndex = append(a.epIndex, uint64(binary.LittleEndian.Uint32(b))<<32|slot)
		}
	}
	slices.Sort(a.epIndex)
	a.indexDirty = false
}

func (a *App) localSeriesLocked(item string, p mapping.Pos) *SeriesState {
	key := uint64(episodeKey(item)) << 32
	i, _ := slices.BinarySearch(a.epIndex, key)
	// Most metadata callbacks are for unmapped series. Reject those
	// without opening a file, but retain every collision for verification.
	end := i
	mapped := false
	for end < len(a.epIndex) && a.epIndex[end]>>32 == key>>32 {
		s := a.state.Series[a.epSeries[uint32(a.epIndex[end])]]
		if s != nil && s.GroupID != "" && !s.Stale {
			mapped = true
		}
		end++
	}
	if !mapped {
		return nil
	}
	var match *SeriesState
	for ; i < end; i++ {
		s := a.state.Series[a.epSeries[uint32(a.epIndex[i])]]
		if s == nil {
			continue
		}
		rows, err := s.positions(a.stateDir)
		if err != nil {
			return nil
		}
		for _, r := range rows {
			if r.ItemID != item || !r.indexable() {
				continue
			}
			if r.Season != p.Season || r.Number != p.Number || match != nil && match != s {
				return nil
			}
			match = s
		}
	}
	return match
}
