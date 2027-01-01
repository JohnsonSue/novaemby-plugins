package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
)

var (
	groupIDRe = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

type cacheEntry struct {
	exp, used time.Time
	data      []byte
}

// TMDBClient is the only outbound client used for metadata. It talks to the
// fixed official API host, enforces a concurrency limit, honours 429
// Retry-After and caches validated responses by path + query.
type TMDBClient struct {
	key    string
	bearer bool
	hc     *http.Client
	sem    chan struct{}
	budget cpuBudget
	ttl    time.Duration

	mu              sync.Mutex
	cache           map[string]cacheEntry
	cacheBytes      int
	cooldown        time.Time
	rate, tokens    float64
	refill          time.Time
	active, success int
	released        chan struct{}

	diskMu    sync.Mutex
	dir       string
	diskBytes int64
	earliest  time.Time
	full      bool
}

func newTMDB(cfg Config) *TMDBClient {
	budget := currentBudget()
	ttl := time.Duration(cfg.CacheHours) * time.Hour
	if ttl <= 0 {
		ttl = 72 * time.Hour
	}
	return &TMDBClient{
		rate: 12, tokens: float64(budget.limit),
		key:    cfg.TMDBKey,
		bearer: cfg.TMDBBearer,
		hc:     httpClient(20 * time.Second),
		sem:    make(chan struct{}, budget.limit),
		budget: budget,
		ttl:    ttl,
		cache:  map[string]cacheEntry{},
	}
}

const (
	tmdbBodyLimit = 16 << 20
	diskLimit     = 128 << 20
)

// Only detection startup/completion and plugin initialization walk the directory.
// Nothing on disk is required for correctness: IO errors are cache misses.
func (t *TMDBClient) prepareDisk(root string) {
	if root == "" {
		return
	}
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	if t.dir != "" {
		return
	}
	dir := filepath.Join(root, "tmdb-cache")
	if os.MkdirAll(dir, 0700) != nil {
		return
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() || os.Chmod(dir, 0700) != nil {
		return
	}
	t.dir = dir
	t.pruneLocked()
}

func (t *TMDBClient) pruneDisk() {
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	t.pruneLocked()
}

// If even the oldest cache entry is fresh, a directory walk cannot
// expire anything. Writes still enforce the hard byte limit.
func (t *TMDBClient) finishScan() {
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	if t.full || !t.earliest.IsZero() && time.Since(t.earliest) >= t.ttl {
		t.pruneLocked()
	}
}

// Linux uses Atim, macOS Atimespec. On noatime volumes fall back to
// modification time. Reading never extends the TTL.
func lastAccess(info os.FileInfo) time.Time {
	mod := info.ModTime()
	st := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if st.Kind() == reflect.Struct {
		for _, name := range []string{"Atim", "Atimespec"} {
			if f := st.FieldByName(name); f.IsValid() && f.CanInterface() {
				if ts, ok := f.Interface().(syscall.Timespec); ok {
					if at := time.Unix(ts.Unix()); at.After(mod) {
						return at
					}
				}
			}
		}
	}
	return mod
}

func (t *TMDBClient) pruneLocked() {
	if t.dir == "" {
		return
	}
	d, err := os.Open(t.dir)
	if err != nil {
		t.dir = ""
		return
	}
	defer d.Close()
	type file struct {
		name string
		size int64
		used time.Time
	}
	var files []file
	var total int64
	cutoff := time.Now().Add(-t.ttl)
	t.earliest = time.Time{}
	for {
		batch, err := d.Readdir(128)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.dir = ""
			return
		}
		for _, f := range batch {
			name := f.Name()
			if strings.HasPrefix(name, ".response-") && f.Mode().IsRegular() && f.ModTime().Before(cutoff) {
				os.Remove(filepath.Join(t.dir, name))
				continue
			}
			if !f.Mode().IsRegular() || len(name) != 64+len(".json") || !strings.HasSuffix(name, ".json") {
				continue
			}
			var hash [32]byte
			if _, err := hex.Decode(hash[:], []byte(name[:64])); err != nil {
				continue
			}
			if f.ModTime().Before(cutoff) || f.Size() > tmdbBodyLimit {
				if os.Remove(filepath.Join(t.dir, name)) == nil {
					continue
				}
			}
			if t.earliest.IsZero() || f.ModTime().Before(t.earliest) {
				t.earliest = f.ModTime()
			}
			total += f.Size()
			files = append(files, file{name, f.Size(), lastAccess(f)})
		}
	}
	if total > diskLimit || t.full {
		// Leave a small reserve for new entries in the next job.
		sort.Slice(files, func(i, j int) bool { return files[i].used.Before(files[j].used) })
		for _, f := range files {
			if total <= diskLimit-tmdbBodyLimit {
				break
			}
			if os.Remove(filepath.Join(t.dir, f.name)) == nil {
				total -= f.size
			}
		}
	}
	t.diskBytes, t.full = total, false
}

func (t *TMDBClient) diskPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	var name [sha256.Size*2 + 5]byte
	hex.Encode(name[:], sum[:])
	copy(name[sha256.Size*2:], ".json")
	return filepath.Join(t.dir, string(name[:]))
}

func (t *TMDBClient) readDisk(key string) ([]byte, time.Time) {
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	if t.dir == "" {
		return nil, time.Time{}
	}
	path := t.diskPath(key)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > tmdbBodyLimit || info.Size() == 0 {
		return nil, time.Time{}
	}
	exp := info.ModTime().Add(t.ttl)
	if !time.Now().Before(exp) {
		return nil, time.Time{}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}
	}
	defer f.Close()
	b := make([]byte, info.Size())
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, time.Time{}
	}
	return b, exp
}

func (t *TMDBClient) writeDisk(key string, body []byte) {
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	if t.dir == "" || len(body) > tmdbBodyLimit {
		return
	}
	path := t.diskPath(key)
	size := t.diskBytes + int64(len(body))
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
		size -= st.Size()
	}
	if size > diskLimit {
		t.full = true
		return
	}
	f, err := os.CreateTemp(t.dir, ".response-*")
	if err != nil {
		return
	}
	_, err = f.Write(body)
	if closeErr := f.Close(); err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		os.Remove(f.Name())
		return
	}
	t.diskBytes = size
	if t.earliest.IsZero() {
		t.earliest = time.Now()
	}
}

type expiryKey struct{}

// Concurrent group reads have private deadlines. Merge the earliest after joining.
func observeExpiry(ctx context.Context, exp time.Time) {
	if until, ok := ctx.Value(expiryKey{}).(*int64); ok && exp.Unix() < *until {
		*until = exp.Unix()
	}
}
func (t *TMDBClient) cached(ctx context.Context, key string) ([]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.cache[key]
	if !ok || time.Now().After(e.exp) {
		if ok {
			t.cacheBytes -= cap(e.data)
			delete(t.cache, key)
		}
		return nil, false
	}
	observeExpiry(ctx, e.exp)
	e.used = time.Now()
	t.cache[key] = e
	return e.data, true
}

func (t *TMDBClient) cachePut(key string, v []byte) {
	t.cacheUntil(key, v, time.Time{}, false)
}

func (t *TMDBClient) cacheUntil(key string, v []byte, exp time.Time, scanning bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cacheBytes -= cap(t.cache[key].data)
	delete(t.cache, key)
	if cap(v) > 8<<20 {
		return
	}
	now := time.Now()
	if exp.IsZero() {
		exp = now.Add(t.ttl)
	}
	t.cacheBytes += cap(v)
	t.cache[key] = cacheEntry{exp: exp, used: now, data: v}
	if scanning {
		t.trimLocked(16, 1<<20)
	} else {
		t.trimLocked(64, 8<<20)
	}
}

func (t *TMDBClient) trim(entries, bytes int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.trimLocked(entries, bytes)
}

// At most 65 entries are examined. No second list retains evicted buffers.
func (t *TMDBClient) trimLocked(entries, bytes int) {
	for len(t.cache) > entries || t.cacheBytes > bytes {
		var key string
		var oldest time.Time
		for k, e := range t.cache {
			if oldest.IsZero() || e.used.Before(oldest) {
				oldest, key = e.used, k
			}
		}
		t.cacheBytes -= cap(t.cache[key].data)
		delete(t.cache, key)
	}
}

type transientTMDBError struct{ error }

var errTMDBAuth = errors.New("TMDB 凭据无效或无权限")
var errRatePause = errors.New("TMDB 限流，已暂停，可继续")
var errServerPause = errors.New("TMDB 服务暂不可用，已暂停，可继续")

// Refill only on demand. Even with a full eight-token burst the budget is
// at most 8 + 12 starts in a second. Cache hits consume no tokens.
func (t *TMDBClient) admit(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		t.mu.Lock()
		now := time.Now()
		limit := cap(t.sem)
		if t.rate < 12 {
			limit = max(1, limit/2)
		}
		if t.active >= limit {
			if t.released == nil {
				t.released = make(chan struct{})
			}
			ready := t.released
			t.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ready:
				continue
			}
		}
		if now.After(t.refill) {
			t.tokens = min(float64(limit), t.tokens+now.Sub(t.refill).Seconds()*t.rate)
			t.refill = now
		}
		d := t.cooldown.Sub(now)
		if d <= 0 && t.tokens >= 1 {
			t.tokens--
			t.active++
			t.mu.Unlock()
			return nil
		}
		if d <= 0 {
			d = time.Duration((1-t.tokens)*float64(time.Second)/t.rate) + time.Microsecond
		}
		t.mu.Unlock()
		if err := waitFor(ctx, d); err != nil {
			return err
		}
	}
}

func (t *TMDBClient) finishHTTP(stats *scanCounters, code int, after string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active--
	if t.released != nil {
		close(t.released)
		t.released = nil
	}
	if code == 429 {
		d := parseRetryAfter(after)
		if d <= 0 && strings.TrimSpace(after) != "0" {
			d = 2 * time.Second
		}
		if until := time.Now().Add(d); until.After(t.cooldown) {
			t.cooldown = until
		}
		t.tokens = min(t.tokens, 1)
		t.refill = time.Now()
		t.rate = max(1, t.rate/2)
		t.success = 0
		if stats != nil {
			stats.limited.Add(1)
		}
	} else if code == 200 && t.rate < 12 && time.Now().After(t.cooldown) {
		t.success++
		if t.success >= 12 {
			t.success = 0
			t.rate = min(12, t.rate+1)
		}
	}
	if stats == nil {
		return
	}
	if code == 429 || code >= 500 {
		if stats.failures.Add(1) >= 3 && stats.pause != nil {
			if code == 429 {
				stats.pause(errRatePause)
			} else {
				stats.pause(errServerPause)
			}
		}
	} else if code > 0 {
		stats.failures.Store(0)
	}
}

type fallbackKey struct{}

func (s *scanCounters) record(ctx context.Context, path string) {
	switch {
	case ctx.Value(fallbackKey{}) != nil:
		s.english.Add(1)
	case strings.HasSuffix(path, "/episode_groups"):
		s.lists.Add(1)
	case strings.Contains(path, "/episode_group/"):
		s.details.Add(1)
	default:
		s.tv.Add(1)
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if n, err := strconv.ParseUint(v, 10, 32); err == nil {
		return time.Duration(n) * time.Second
	}
	if when, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(when))
	}
	return 0
}

// Waits used by both upstream clients must end with the job context.
func waitFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

// Scratch belongs to one scan. The response cache owns the returned
// slice, so it must never alias a buffer handed back to the pool.
func readTMDBBody(resp *http.Response, stats *scanCounters) ([]byte, error) {
	n := resp.ContentLength
	reuse := stats != nil && n <= 4096
	var buf *bytes.Buffer
	if reuse {
		buf, _ = stats.responseBuffers.Get().(*bytes.Buffer)
	}
	if buf == nil {
		buf = new(bytes.Buffer)
	}
	if n > 0 && n <= tmdbBodyLimit {
		buf.Grow(int(n) + bytes.MinRead)
	}
	_, err := buf.ReadFrom(io.LimitReader(resp.Body, tmdbBodyLimit+1))
	body := buf.Bytes()
	if reuse && buf.Cap() <= 128<<10 {
		body = bytes.Clone(body)
		buf.Reset()
		stats.responseBuffers.Put(buf)
	}
	return body, err
}

// getJSON performs a GET on the fixed TMDB API host. It never logs the URL
// (v3 credentials live in the query string).
func getJSON[T any](t *TMDBClient, ctx context.Context, path string, q url.Values, out *T, force bool, validate func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Credentials are added to the outbound request only.
	query := url.Values{}
	for k, v := range q {
		switch strings.ToLower(k) {
		case "api_key", "token", "access_token", "api_token":
			continue
		}
		query[k] = v
	}
	key := path + "?" + query.Encode()
	decode := func(b []byte) error {
		var zero T
		*out = zero
		if json.Unmarshal(b, out) != nil {
			return errors.New("TMDB 返回内容无法解析")
		}
		if validate != nil {
			return validate()
		}
		return nil
	}
	stats := scanStats(ctx)
	if !force {
		if b, ok := t.cached(ctx, key); ok {
			if stats != nil {
				stats.ram.Add(1)
			}
			return decode(b)
		}
		if b, exp := t.readDisk(key); b != nil && decode(b) == nil {
			observeExpiry(ctx, exp)
			if stats != nil {
				stats.disk.Add(1)
			}
			t.cacheUntil(key, b, exp, stats != nil)
			return ctx.Err()
		}
	}
	if !t.bearer {
		query.Set("api_key", t.key)
	}
	u := tmdbAPIBase + path
	if enc := query.Encode(); enc != "" {
		u += "?" + enc
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 600 * time.Millisecond
			if err := waitFor(ctx, backoff); err != nil {
				return err
			}
		}
		select {
		case t.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		// A previous request may have received a 429 while we were queued.
		if err := t.admit(ctx); err != nil {
			<-t.sem
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			t.finishHTTP(stats, 0, "")
			<-t.sem
			return errors.New("TMDB 请求构造失败")
		}
		req.Header.Set("Accept", "application/json")
		if t.bearer {
			req.Header.Set("Authorization", "Bearer "+t.key)
		}
		start := time.Now()
		if stats != nil && attempt > 0 {
			stats.retries.Add(1)
		}
		if stats != nil {
			stats.record(ctx, path)
		}
		resp, err := t.hc.Do(req)
		if err != nil {
			t.finishHTTP(stats, 0, "")
			if stats != nil {
				stats.remote.add(start)
			}
			<-t.sem
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = errors.New("TMDB 连接失败")
			continue
		}
		body, readErr := readTMDBBody(resp, stats)
		resp.Body.Close()
		if stats != nil {
			stats.remote.add(start)
		}
		t.finishHTTP(stats, resp.StatusCode, resp.Header.Get("Retry-After"))
		<-t.sem
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(body) > tmdbBodyLimit {
			return errors.New("TMDB 响应过大")
		}
		if readErr != nil {
			lastErr = errors.New("TMDB 响应读取失败")
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			if err := decode(body); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			t.writeDisk(key, body)
			t.cacheUntil(key, body, time.Time{}, stats != nil)
			return nil
		case resp.StatusCode == http.StatusTooManyRequests:
			lastErr = errors.New("TMDB 限流（HTTP 429），请稍后重试")
			continue
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return errTMDBAuth
		case resp.StatusCode == http.StatusNotFound:
			if strings.Contains(path, "/episode_group/") {
				return errors.New("TMDB 未找到该剧集组（HTTP 404）")
			}
			return errors.New("TMDB 未找到该剧或候选列表（HTTP 404）")
		case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("TMDB 返回 HTTP %d", resp.StatusCode)
			continue
		default:
			return fmt.Errorf("TMDB 返回 HTTP %d", resp.StatusCode)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("TMDB 请求失败")
	}
	return transientTMDBError{lastErr}
}

func (t *TMDBClient) TV(ctx context.Context, tvID int, lang string, force bool) (mapping.Vector, []mapping.Network, error) {
	var raw struct {
		ID       int `json:"id"`
		Networks []mapping.Network
		Seasons  []struct {
			SeasonNumber int `json:"season_number"`
			EpisodeCount int `json:"episode_count"`
		} `json:"seasons"`
	}
	q := url.Values{}
	q.Set("language", lang)
	if err := getJSON(t, ctx, "/3/tv/"+strconv.Itoa(tvID), q, &raw, force, func() error {
		if raw.ID != tvID {
			return errors.New("TMDB 剧集数据 ID 不符")
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	out := mapping.Vector{}
	for _, s := range raw.Seasons {
		if s.SeasonNumber > 0 && s.EpisodeCount > 0 {
			out[s.SeasonNumber] = s.EpisodeCount
		}
	}
	return out, raw.Networks, nil
}

type groupRef struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        int
	Description string
	Network     mapping.Network
}

func (t *TMDBClient) GroupList(ctx context.Context, tvID int, lang string, force bool) ([]groupRef, error) {
	var raw struct {
		Results []groupRef `json:"results"`
	}
	q := url.Values{}
	q.Set("language", lang)
	err := getJSON(t, ctx, "/3/tv/"+strconv.Itoa(tvID)+"/episode_groups", q, &raw, force, func() error {
		if raw.Results == nil {
			return errors.New("TMDB 候选列表不完整")
		}
		for i := range raw.Results {
			id := strings.ToLower(strings.TrimSpace(raw.Results[i].ID))
			if !groupIDRe.MatchString(id) {
				return errors.New("TMDB 候选 ID 无效")
			}
			raw.Results[i].ID = id
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := raw.Results[:0]
	for _, g := range raw.Results {
		if !seen[g.ID] {
			seen[g.ID] = true
			out = append(out, g)
		}
	}
	return out, nil
}

type rawGroup struct {
	groupRef
	EpisodeCount int       `json:"episode_count"`
	GroupCount   int       `json:"group_count"`
	Groups       []rawPart `json:"groups"`
}

type rawPart struct {
	Order    *int    `json:"order"`
	Episodes []rawEp `json:"episodes"`
}

type rawEp struct {
	AirDate string `json:"air_date"`

	ID       int    `json:"id"`
	Name     string `json:"name"`
	Overview string `json:"overview"`

	ShowID    *int   `json:"show_id"`
	StillPath string `json:"still_path"`
	Order     *int   `json:"order"`
}

type groupData struct {
	err          error
	Group        mapping.Group
	EpisodeCount int
	GroupCount   int
}

func convertGroup(raw rawGroup) mapping.Group {
	g := mapping.Group{ID: strings.ToLower(strings.TrimSpace(raw.ID)), Name: raw.Name, Type: raw.Type, Network: raw.Network, Description: raw.Description}
	// Only an explicit empty array with zero declared counts is a known empty group.
	if raw.Groups != nil && len(raw.Groups) == 0 && raw.GroupCount == 0 && raw.EpisodeCount == 0 {
		g.Parts = []mapping.Part{}
	} else if len(raw.Groups) > 0 {
		g.Parts = make([]mapping.Part, 0, len(raw.Groups))
	}
	for _, p := range raw.Groups {
		part := mapping.Part{Order: -1}
		if len(p.Episodes) > 0 {
			part.Episodes = make([]mapping.Episode, 0, len(p.Episodes))
		}
		if p.Order != nil {
			part.Order = *p.Order
		}
		for _, e := range p.Episodes {
			ep := mapping.Episode{Order: -1, ID: e.ID, Show: -1, Title: e.Name, Overview: e.Overview, AirDate: e.AirDate, Still: e.StillPath}
			if e.Order != nil {
				ep.Order = *e.Order
			}
			if e.ShowID != nil {
				ep.Show = *e.ShowID
			}
			part.Episodes = append(part.Episodes, ep)
		}
		g.Parts = append(g.Parts, part)
	}
	return g
}

func (t *TMDBClient) Group(ctx context.Context, groupID, lang string, force bool) (groupData, error) {
	groupID = strings.ToLower(strings.TrimSpace(groupID))
	if !groupIDRe.MatchString(groupID) {
		return groupData{}, errors.New("剧集组 ID 格式不正确")
	}
	load := func(l string, f bool) (rawGroup, error) {
		var raw rawGroup
		q := url.Values{}
		q.Set("language", l)
		err := getJSON(t, ctx, "/3/tv/episode_group/"+groupID, q, &raw, f, func() error {
			if raw.Groups == nil || raw.GroupCount > 0 && len(raw.Groups) != raw.GroupCount {
				return errors.New("TMDB 分组数据不完整")
			}
			if raw.EpisodeCount > 0 {
				n := 0
				for _, p := range raw.Groups {
					n += len(p.Episodes)
				}
				if n < raw.EpisodeCount {
					return errors.New("TMDB 分集数据不完整")
				}
			}
			if strings.ToLower(strings.TrimSpace(raw.ID)) != groupID {
				return errors.New("TMDB 剧集组数据 ID 不符")
			}
			return nil
		})
		return raw, err
	}
	raw, err := load(lang, force)
	if err != nil {
		return groupData{}, err
	}
	if lang != "en-US" && raw.needsEnglish(scanStats(ctx) == nil) {
		ctx = context.WithValue(ctx, fallbackKey{}, true)
		if en, err := load("en-US", force); err == nil {
			raw.fillEnglish(en)
		}
	}
	return groupData{
		Group:        convertGroup(raw),
		EpisodeCount: raw.EpisodeCount,
		GroupCount:   raw.GroupCount,
	}, nil
}

// groupTypeName maps TMDB episode group type numbers to readable labels.
func groupTypeName(t int) string {
	names := [...]string{"其他", "Original air date", "Absolute", "DVD", "Digital", "Story arc", "Production", "TV"}
	if t <= 0 || t >= len(names) {
		return names[0]
	}
	return names[t]
}

func (g rawGroup) needsEnglish(stills bool) bool {
	if strings.TrimSpace(g.Name) == "" {
		return true
	}
	for _, p := range g.Groups {
		for _, e := range p.Episodes {
			if strings.TrimSpace(e.Name) == "" || strings.TrimSpace(e.Overview) == "" || strings.TrimSpace(e.AirDate) == "" || stills && strings.TrimSpace(e.StillPath) == "" {
				return true
			}
		}
	}
	return false
}

func (g *rawGroup) fillEnglish(en rawGroup) {
	fill := func(dst *string, src string) {
		if strings.TrimSpace(*dst) == "" {
			*dst = src
		}
	}
	fill(&g.Name, en.Name)
	byID := map[int]rawEp{}
	for _, p := range en.Groups {
		for _, ep := range p.Episodes {
			byID[ep.ID] = ep
		}
	}
	for _, p := range g.Groups {
		for i := range p.Episodes {
			ep := &p.Episodes[i]
			ref, ok := byID[ep.ID]
			if !ok || ep.ShowID == nil || ref.ShowID == nil || *ep.ShowID != *ref.ShowID {
				continue
			}
			fill(&ep.Name, ref.Name)
			fill(&ep.Overview, ref.Overview)
			fill(&ep.AirDate, ref.AirDate)
			fill(&ep.StillPath, ref.StillPath)
		}
	}
}
