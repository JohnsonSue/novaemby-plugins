package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

// The manifest commits an ordered prefix of immutable parts. Each part has
// a compact ID/revision header followed by just the changed state records.
// Resume reads only headers. A crash before manifest rename replays at most
// the uncommitted batch. No per-batch full-state or growing ID-list rewrite.
type progress struct {
	Incomplete int    `json:"incomplete,omitempty"`
	Mode       string `json:"mode"`
	Checked    int    `json:"checked"`
	Total      int    `json:"total"`
	Failed     int    `json:"failed"`
	Ignored    int    `json:"ignored"`
	Reused     int    `json:"reused"`
	Found      int    `json:"found"`
	Updated    int64  `json:"updatedAt"`
	Message    string `json:"message,omitempty"`
}
type checkpoint struct {
	progress
	Version  int       `json:"version"`
	Source   string    `json:"source"`
	Config   string    `json:"config"`
	Started  int64     `json:"startedAt"`
	ID       string    `json:"id"`
	Parts    int       `json:"parts"`
	Cooldown time.Time `json:"cooldown"`
	Scope    string    `json:"scope"`
}
type mark struct {
	ID      string `json:"id"`
	Rev     uint64 `json:"rev,omitempty"`
	Ignored bool   `json:"ignored,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
	Reused  bool   `json:"reused,omitempty"`
}

func scanFile(dir string) string { return filepath.Join(dir, "scan-job-v1.json") }
func partFile(dir string, n int) string {
	return filepath.Join(dir, fmt.Sprintf("scan-part-%06d.json", n))
}
func configID(cfg Config) string {
	b, _ := json.Marshal(cfg)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func readCheckpoint(dir string) *checkpoint {
	if dir == "" {
		return nil
	}
	b, e := os.ReadFile(scanFile(dir))
	var c checkpoint
	if e != nil || json.Unmarshal(b, &c) != nil || c.Version != 1 || c.ID == "" || c.Parts < 0 || c.Parts > 1000000 {
		return nil
	}
	return &c
}
func (c *checkpoint) valid(cfg Config) bool {
	return c != nil && c.Config == configID(cfg) && c.Source == scanSource(cfg.HostRoot, cfg.Language)
}
func writeJSON(path string, v any) error {
	_, err := mapping.SaveAtomic(path, func(w io.Writer) error { return json.NewEncoder(w).Encode(v) })
	return err
}
func (c *checkpoint) save(dir string) error {
	c.Updated = time.Now().Unix()
	return writeJSON(scanFile(dir), c)
}
func (c *checkpoint) commit(a *App, tm *TMDBClient, j *Job, batch []mark) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tmdb != tm {
		return context.Canceled
	}
	if len(batch) > 0 {
		var dirty []*SeriesState
		for _, m := range batch {
			if s := a.state.Series[m.ID]; !m.Reused && !m.Ignored && needsPack(s) {
				dirty = append(dirty, s)
			}
		}
		if err := packSeries(a.stateDir, dirty); err != nil {
			return err
		}
		_, err := mapping.SaveAtomic(partFile(a.stateDir, c.Parts+1), func(out io.Writer) error {
			w := bufio.NewWriterSize(out, 32<<10)
			enc := json.NewEncoder(w)
			if err := enc.Encode(batch); err != nil {
				return err
			}
			for _, m := range batch {
				if s := a.state.Series[m.ID]; s != nil && !m.Reused && !m.Ignored {
					if err := enc.Encode(s); err != nil {
						return err
					}
				}
			}
			return w.Flush()
		})
		if err != nil {
			return err
		}
		c.Parts++
	}
	c.Incomplete = j.Incomplete
	c.Checked, c.Total, c.Failed, c.Ignored, c.Reused, c.Found = j.Checked, j.Total, j.Failed, j.Ignored, j.Reused, j.Found
	tm.mu.Lock()
	c.Cooldown = tm.cooldown
	tm.mu.Unlock()
	if err := c.save(a.stateDir); err != nil {
		return err
	}
	a.state.ScanID, a.state.Parts = c.ID, c.Parts
	return nil
}
func readPart(path string, st *State, done map[string]mark) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var batch []mark
	if err := dec.Decode(&batch); err != nil {
		return err
	}
	if done != nil {
		for _, m := range batch {
			done[m.ID] = m
		}
		return nil
	}
	for {
		var s SeriesState
		if err := dec.Decode(&s); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		st.Series[s.SeriesID] = &s
	}
}
func (c *checkpoint) replay(dir string, st *State) error {
	if st.ScanID != c.ID {
		st.ScanID = c.ID
		st.Parts = 0
	}
	for st.Parts < c.Parts {
		if err := readPart(partFile(dir, st.Parts+1), st, nil); err != nil {
			return err
		}
		st.Parts++
	}
	return nil
}

// Commit the snapshot before unlinking the journal. The watermark also
// protects newer assignments/receipts saved during an interrupted scan.
func (a *App) discardLocked(c *checkpoint) error {
	if c == nil {
		return nil
	}
	if c.Parts > 0 {
		if err := a.persistLocked(); err != nil {
			return err
		}
	}
	if err := os.Remove(scanFile(a.stateDir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	for i := 0; i <= c.Parts+1; i++ {
		os.Remove(partFile(a.stateDir, i))
	}
	return nil
}

var errCheckpoint = errors.New("识别进度不可用，请重新识别")

func (a *App) beginScan(req *detectRequest, cfg Config, tm *TMDBClient) (*checkpoint, map[string]mark, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tmdb != tm {
		return nil, nil, errCheckpoint
	}
	dir := a.stateDir
	c := readCheckpoint(dir)
	if req.Resume {
		if !c.valid(cfg) || c.Parts > 0 && (a.state.ScanID != c.ID || a.state.Parts < c.Parts) {
			return nil, nil, errCheckpoint
		}
		b, err := os.ReadFile(partFile(dir, 0))
		*req = detectRequest{}
		if err != nil || json.Unmarshal(b, req) != nil {
			return nil, nil, errCheckpoint
		}
		req.Resume = true
		done := make(map[string]mark, min(200000, max(0, c.Checked+c.Reused)))
		for i := 1; i <= c.Parts; i++ {
			if err := readPart(partFile(dir, i), nil, done); err != nil {
				return nil, nil, errCheckpoint
			}
		}
		c.Message = ""
		return c, done, nil
	}
	if err := a.discardLocked(c); err != nil {
		return nil, nil, err
	}
	c = &checkpoint{Version: 1, Config: configID(cfg), Source: scanSource(cfg.HostRoot, cfg.Language), ID: randomHex(8), Started: time.Now().Unix(), Scope: req.Scope}
	c.Mode = req.Mode
	if err := writeJSON(partFile(dir, 0), req); err != nil {
		return nil, nil, err
	}
	if err := c.save(dir); err != nil {
		return nil, nil, err
	}
	return c, nil, nil
}
