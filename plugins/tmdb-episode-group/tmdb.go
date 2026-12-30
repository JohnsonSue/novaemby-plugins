package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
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
	ttl    time.Duration

	mu         sync.Mutex
	cache      map[string]cacheEntry
	cacheBytes int
	cooldown   time.Time
}

func newTMDB(cfg Config) *TMDBClient {
	conc := cfg.TMDBConcurrency
	if conc < 1 {
		conc = 3
	}
	ttl := time.Duration(cfg.CacheHours) * time.Hour
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &TMDBClient{
		key:    cfg.TMDBKey,
		bearer: cfg.TMDBBearer,
		hc:     httpClient(20 * time.Second),
		sem:    make(chan struct{}, conc),
		ttl:    ttl,
		cache:  map[string]cacheEntry{},
	}
}

func (t *TMDBClient) cacheGet(key string) ([]byte, bool) {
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
	e.used = time.Now()
	t.cache[key] = e
	return e.data, true
}

func (t *TMDBClient) cachePut(key string, v []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cacheBytes -= cap(t.cache[key].data)
	delete(t.cache, key)
	if cap(v) > 8<<20 {
		return
	}
	now := time.Now()
	t.cacheBytes += cap(v)
	t.cache[key] = cacheEntry{exp: now.Add(t.ttl), used: now, data: v}
	t.trimLocked(64, 8<<20)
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

func (t *TMDBClient) waitCooldown(ctx context.Context) error {
	for {
		t.mu.Lock()
		until := t.cooldown
		t.mu.Unlock()
		d := time.Until(until)
		if d <= 0 {
			return nil
		}
		if err := waitFor(ctx, d); err != nil {
			return err
		}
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

// getJSON performs a GET on the fixed TMDB API host. It never logs the URL
// (v3 credentials live in the query string).
func (t *TMDBClient) getJSON(ctx context.Context, path string, q url.Values, out any, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := path
	if len(q) > 0 {
		key += "?" + q.Encode()
	}
	if !force {
		if v, ok := t.cacheGet(key); ok {
			return json.Unmarshal(v, out)
		}
	}
	if err := t.waitCooldown(ctx); err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 600 * time.Millisecond
			if err := waitFor(ctx, backoff); err != nil {
				return err
			}
			if err := t.waitCooldown(ctx); err != nil {
				return err
			}
		}
		select {
		case t.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}

		u := tmdbAPIBase + path
		qq := url.Values{}
		for k, vals := range q {
			qq[k] = append([]string(nil), vals...)
		}
		if !t.bearer {
			qq.Set("api_key", t.key)
		}
		if enc := qq.Encode(); enc != "" {
			u += "?" + enc
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			<-t.sem
			return errors.New("TMDB 请求构造失败")
		}
		req.Header.Set("Accept", "application/json")
		if t.bearer {
			req.Header.Set("Authorization", "Bearer "+t.key)
		}
		resp, err := t.hc.Do(req)
		if err != nil {
			<-t.sem
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = errors.New("TMDB 连接失败")
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		<-t.sem
		if readErr != nil {
			lastErr = errors.New("TMDB 响应读取失败")
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			if err := json.Unmarshal(body, out); err != nil {
				return errors.New("TMDB 返回内容无法解析")
			}
			t.cachePut(key, body)
			return nil
		case resp.StatusCode == http.StatusTooManyRequests:
			d := min(120*time.Second, max(2*time.Second, parseRetryAfter(resp.Header.Get("Retry-After"))))
			t.mu.Lock()
			if until := time.Now().Add(d); until.After(t.cooldown) {
				t.cooldown = until
			}
			t.mu.Unlock()
			lastErr = errors.New("TMDB 限流（HTTP 429），请稍后重试")
			continue
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return errors.New("TMDB 凭据无效或无权限")
		case resp.StatusCode == http.StatusNotFound:
			return errors.New("TMDB 未找到该剧集组")
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("TMDB 返回 HTTP %d", resp.StatusCode)
			continue
		default:
			return fmt.Errorf("TMDB 返回 HTTP %d", resp.StatusCode)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("TMDB 请求失败")
	}
	return lastErr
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
	if err := t.getJSON(ctx, "/3/tv/"+strconv.Itoa(tvID), q, &raw, force); err != nil {
		return nil, nil, err
	}
	if raw.ID != tvID {
		return nil, nil, errors.New("TMDB 剧集数据 ID 不符")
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
	if err := t.getJSON(ctx, "/3/tv/"+strconv.Itoa(tvID)+"/episode_groups", q, &raw, force); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	if raw.Results == nil {
		return nil, errors.New("TMDB 候选列表不完整")
	}
	out := make([]groupRef, 0, len(raw.Results))
	for _, g := range raw.Results {
		id := strings.ToLower(strings.TrimSpace(g.ID))
		if !groupIDRe.MatchString(id) {
			return nil, errors.New("TMDB 候选 ID 无效")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		g.ID = id
		out = append(out, g)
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
	Group        mapping.Group
	EpisodeCount int
	GroupCount   int
}

func convertGroup(raw rawGroup) mapping.Group {
	g := mapping.Group{ID: strings.ToLower(strings.TrimSpace(raw.ID)), Name: raw.Name, Type: raw.Type, Network: raw.Network, Description: raw.Description}
	// Only an explicit empty array with zero declared counts is a known empty group.
	if raw.Groups != nil && len(raw.Groups) == 0 && raw.GroupCount == 0 && raw.EpisodeCount == 0 {
		g.Parts = []mapping.Part{}
	}
	for _, p := range raw.Groups {
		part := mapping.Part{Order: -1}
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
		if err := t.getJSON(ctx, "/3/tv/episode_group/"+groupID, q, &raw, f); err != nil {
			return raw, err
		}
		if raw.GroupCount > 0 && len(raw.Groups) != raw.GroupCount {
			return raw, errors.New("TMDB 分组数据不完整")
		}
		if raw.EpisodeCount > 0 {
			n := 0
			for _, p := range raw.Groups {
				n += len(p.Episodes)
			}
			if n < raw.EpisodeCount {
				return raw, errors.New("TMDB 分集数据不完整")
			}
		}
		if strings.ToLower(strings.TrimSpace(raw.ID)) != groupID {
			return raw, errors.New("TMDB 剧集组数据 ID 不符")
		}
		return raw, nil
	}
	raw, err := load(lang, force)
	if err != nil {
		return groupData{}, err
	}
	if lang != "en-US" && raw.needsEnglish() {
		if en, err := load("en-US", false); err == nil {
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

func (g rawGroup) needsEnglish() bool {
	if strings.TrimSpace(g.Name) == "" {
		return true
	}
	for _, p := range g.Groups {
		for _, e := range p.Episodes {
			if strings.TrimSpace(e.Name) == "" || strings.TrimSpace(e.Overview) == "" || strings.TrimSpace(e.AirDate) == "" || strings.TrimSpace(e.StillPath) == "" {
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
