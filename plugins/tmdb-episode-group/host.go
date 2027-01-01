package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
)

var errHostAuth = errors.New("NovaEmby API 密钥无效或无管理员权限")
var errWriteForbidden = errors.New("宿主拒绝写入，请检查只读库设置及管理员权限")

// Only image downloads retry transient errors. Never retain request URLs in errors.
type transientHostError struct {
	error
	after time.Duration
}

type HostClient struct {
	base string
	key  string
	hc   *http.Client
	// Only set on a private copy used by one detection worker.
	scratch        *bytes.Buffer
	episodeScratch []hostItem
}

func newHostClient(root, key string) *HostClient {
	return &HostClient{
		base: strings.TrimRight(root, "/"),
		key:  key,
		hc:   httpClient(25 * time.Second),
	}
}

func (c *HostClient) do(ctx context.Context, method, path string, q url.Values, body any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return errors.New("宿主请求构造失败")
	}
	req.Header.Set("X-Emby-Token", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if stats := scanStats(ctx); stats != nil {
		select {
		case stats.httpSlots <- struct{}{}:
			defer func() { <-stats.httpSlots }()
		case <-ctx.Done():
			return ctx.Err()
		}
		start := time.Now()
		defer func() { stats.host.add(start) }()
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return transientHostError{error: errors.New("无法连接 NovaEmby 宿主")}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusForbidden:
		if method == http.MethodPost {
			return errWriteForbidden
		}
		fallthrough
	case http.StatusUnauthorized:
		return errHostAuth
	case http.StatusNotFound:
		return errors.New("宿主接口不存在或条目已删除")
	}
	if method == http.MethodGet && resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return transientHostError{fmt.Errorf("宿主返回 HTTP %d", resp.StatusCode), parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("宿主返回 HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
			return errors.New("宿主返回了非 JSON 响应，请检查地址")
		}

		const limit = 32 << 20
		if resp.ContentLength > limit {
			return errors.New("宿主响应超过大小限制")
		}
		buf := c.scratch
		if buf == nil {
			buf = new(bytes.Buffer)
		}
		buf.Reset()
		if resp.ContentLength > 0 {
			buf.Grow(int(resp.ContentLength) + bytes.MinRead)
		}
		n, err := buf.ReadFrom(io.LimitReader(resp.Body, limit+1))
		data := buf.Bytes()
		if buf.Cap() > 1<<20 {
			*buf = bytes.Buffer{}
		}
		if n > limit {
			return errors.New("宿主响应超过大小限制")
		}
		if err != nil {
			return transientHostError{error: errors.New("读取宿主响应失败")}
		}
		if err := json.Unmarshal(data, out); err != nil {
			return errors.New("宿主返回内容无法解析")
		}
	}
	return nil
}

type virtualFolder struct {
	Name   string `json:"Name"`
	ItemID string `json:"ItemId"`
	ID     string `json:"Id"`
}

func (c *HostClient) Counts(ctx context.Context) error {
	var out map[string]any
	err := c.do(ctx, http.MethodGet, "/emby/Items/Counts", nil, nil, &out)
	if err != nil {
		return err
	}
	if out["SeriesCount"] == nil && out["MovieCount"] == nil {
		return errors.New("NovaEmby 返回内容缺少预期字段")
	}
	return nil
}

func (c *HostClient) VirtualFolders(ctx context.Context) ([]virtualFolder, error) {
	var out []virtualFolder
	err := c.do(ctx, http.MethodGet, "/emby/Library/VirtualFolders", nil, nil, &out)
	return out, err
}

// Both lists use the same pagination checks. Never turn a short or
// repeated page into evidence that only one episode group matches.
func (c *HostClient) items(ctx context.Context, parent, kind, fields string) ([]hostItem, error) {
	var all []hostItem
	err := c.pages(ctx, parent, kind, fields, false, func(items []hostItem) error {
		if all == nil {
			all = items
		} else {
			all = append(all, items...)
		}
		return nil
	})
	return all, err
}

func (c *HostClient) pages(ctx context.Context, parent, kind, fields string, bulk bool, visit func([]hostItem) error) error {
	const maxOffset = 200000
	limit := 500
	if bulk {
		limit = 320
	}
	q := url.Values{"ParentId": {parent}, "Recursive": {"true"}, "IncludeItemTypes": {kind}, "Fields": {fields}, "Limit": {strconv.Itoa(limit)}}
	offset := 0
	var seen map[string]bool
	// Only bulk reads use compact keys. A collision safely forces per-show reads.
	var hashes map[uint64]struct{}
	var seed maphash.Seed
	var reuse []hostItem
	if !bulk && kind == "Episode" {
		reuse = c.episodeScratch
		c.episodeScratch = nil
	}
	if bulk {
		seed = maphash.MakeSeed()
		tmp := *c
		tmp.scratch = new(bytes.Buffer)
		c = &tmp
		reuse = make([]hostItem, 0, limit)
	}
	total := -1
	incomplete := errors.New("宿主分页结果不完整或已变化，请重试")
	for offset < maxOffset {
		q.Set("StartIndex", strconv.Itoa(offset))
		var page struct {
			Items            []hostItem
			TotalRecordCount *int
		}
		page.Items = reuse
		if err := c.do(ctx, http.MethodGet, "/emby/Items", q, nil, &page); err != nil {
			return err
		}
		if n := page.TotalRecordCount; n != nil {
			if *n < 0 || total >= 0 && total != *n {
				return incomplete
			}
			total = *n
		}
		if bulk && page.TotalRecordCount == nil {
			return incomplete
		}
		if offset == 0 {
			// An oversized inventory cannot finish within the paging guard.
			// Fall back before building the deduplication table or visiting rows.
			if bulk && total > maxOffset {
				return incomplete
			}
			n := min(max(total, len(page.Items)), 40000)
			if bulk {
				hashes = make(map[uint64]struct{}, n)
			} else {
				seen = make(map[string]bool, n)
			}
		}
		for _, it := range page.Items {
			if it.ID == "" || seen[it.ID] || !bulk && kind == "Episode" && it.SeriesID != "" && it.SeriesID != parent {
				return incomplete
			}
			if bulk {
				key := maphash.String(seed, it.ID)
				if _, dup := hashes[key]; dup {
					return incomplete
				}
				hashes[key] = struct{}{}
			} else {
				seen[it.ID] = true
			}
		}
		if err := visit(page.Items); err != nil {
			return err
		}
		if bulk {
			// Bulk visitors retain only a digest. Reuse the per-item maps but
			// reset all values, including fields absent on the next page.
			for i := range page.Items {
				ids := page.Items[i].ProviderIDs
				clear(ids)
				page.Items[i] = hostItem{ProviderIDs: ids}
			}
			reuse = page.Items[:0]
		}
		offset += len(page.Items)
		if total == offset || total < 0 && len(page.Items) < limit {
			return nil
		}
		if len(page.Items) == 0 || total >= 0 && offset > total {
			return incomplete
		}
	}
	return incomplete
}

const episodeFields = "ProviderIds,ParentIndexNumber,IndexNumber,IndexNumberEnd"

func (c *HostClient) ListEpisodes(ctx context.Context, seriesID string, plan bool) ([]LocalRow, string, error) {
	fields := episodeFields
	if plan {
		fields += ",Overview,PremiereDate,LockedFields,LockData"
	}
	items, err := c.items(ctx, seriesID, "Episode", fields)
	if err != nil {
		return nil, "", err
	}
	rows, complete := episodeRows(make([]LocalRow, 0, len(items)), items, plan)
	var note string
	if !complete {
		note = localIssue(items)
	}
	// A write preview keeps pointers to the original items. Only private
	// scan workers may reuse the cleared backing array across shows.
	if !plan && c.scratch != nil && cap(items) <= 512 {
		clear(items)
		c.episodeScratch = items[:0]
	}
	return rows, note, nil
}

func localIssue(items []hostItem) string {
	for _, ep := range items {
		number := func(n *int) string {
			if n == nil {
				return "?"
			}
			return strconv.Itoa(*n)
		}
		var reason string
		switch {
		case ep.SeasonNumber == nil:
			reason = "缺少季号"
		case ep.EpisodeNum == nil:
			reason = "缺少集号"
		case *ep.SeasonNumber < 0:
			reason = "季号无效"
		case *ep.EpisodeNum <= 0:
			reason = "集号无效，无法确认是否为正片"
		case ep.IndexEnd != nil && (*ep.IndexEnd < *ep.EpisodeNum || *ep.IndexEnd-*ep.EpisodeNum > 50):
			reason = "连集范围无效，结束集号 " + number(ep.IndexEnd)
		default:
			continue
		}
		name := ep.Name
		if name == "" {
			name = ep.ID
		}
		return fmt.Sprintf("本地分集异常：%.100s（S%sE%s）%s", name, number(ep.SeasonNumber), number(ep.EpisodeNum), reason)
	}
	return "本地分集数据不完整"
}

func episodeRows(rows []LocalRow, items []hostItem, plan bool) ([]LocalRow, bool) {
	complete := true
	for i := range items {
		ep := &items[i]
		row := LocalRow{ItemID: ep.ID, Title: ep.Name, TmdbID: integration.TMDBID(ep.ProviderIDs), Season: -1, Number: -1}
		if ep.SeasonNumber == nil || ep.EpisodeNum == nil || *ep.SeasonNumber < 0 || *ep.EpisodeNum <= 0 {
			complete = false
			rows = append(rows, row)
			continue
		}
		row.Season, row.Number = *ep.SeasonNumber, *ep.EpisodeNum
		if last := ep.IndexEnd; last != nil && *last != row.Number {
			if *last < row.Number || *last-row.Number > 50 {
				complete = false
				row.Season, row.Number = -1, -1
				rows = append(rows, row)
				continue
			}
			row.Range = true
			for n := 0; n <= *last-*ep.EpisodeNum; n++ {
				row.Number = *ep.EpisodeNum + n
				rows = append(rows, row)
			}
			continue
		}
		if plan {
			row.current = ep
		}
		rows = append(rows, row)
	}
	return rows, complete
}

type hostItem struct {
	ProductionYear int
	IndexEnd       *int              `json:"IndexNumberEnd"`
	ID             string            `json:"Id"`
	Name           string            `json:"Name"`
	Overview       string            `json:"Overview"`
	PremiereDate   string            `json:"PremiereDate"`
	ProviderIDs    map[string]string `json:"ProviderIds"`
	LockedFields   []string          `json:"LockedFields"`
	LockData       bool              `json:"LockData"`
	SeriesID       string            `json:"SeriesId"`

	SeasonNumber *int `json:"ParentIndexNumber"`
	EpisodeNum   *int `json:"IndexNumber"`
}

func (it *hostItem) identity() seriesIdentity {
	return seriesIdentity{ID: it.ID, Name: it.Name, ProductionYear: it.ProductionYear}
}

func (c *HostClient) GetItem(ctx context.Context, itemID string) (*hostItem, error) {
	var it hostItem
	if err := c.do(ctx, http.MethodGet, "/emby/Items/"+url.PathEscape(itemID), nil, nil, &it); err != nil {
		return nil, err
	}
	if it.ID != itemID {
		return nil, errors.New("宿主返回条目 ID 不一致")
	}
	return &it, nil
}

func (c *HostClient) UpdateItem(ctx context.Context, itemID string, patch map[string]any) error {
	body := maps.Clone(patch)
	body["Id"] = itemID
	return c.do(ctx, http.MethodPost, "/emby/Items/"+url.PathEscape(itemID), nil, body, nil)
}

// Three attempts total. Recheck mapping and locks after every cancellable backoff.
func (c *HostClient) DownloadRemoteImage(ctx context.Context, itemID, stillPath string, check func() error) error {
	imageURL := integration.StillURL(stillPath)
	if imageURL == "" {
		return errors.New("剧照路径无效")
	}
	q := url.Values{"Type": {"Primary"}, "ImageUrl": {imageURL}}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := check()
		if err == nil {
			err = c.do(ctx, http.MethodPost, "/emby/Items/"+url.PathEscape(itemID)+"/RemoteImages/Download", q, nil, nil)
		}
		var temporary transientHostError
		if attempt == 3 || !errors.As(err, &temporary) {
			return err
		}
		if err = waitFor(ctx, max(time.Duration(attempt)*time.Second, temporary.after)); err != nil {
			return err
		}
	}
}
