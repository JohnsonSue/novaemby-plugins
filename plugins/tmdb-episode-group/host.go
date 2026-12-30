package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
)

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
		return errors.New("NovaEmby API 密钥无效或无管理员权限")
	case http.StatusNotFound:
		return errors.New("宿主接口不存在或条目已删除")
	}
	if resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return transientHostError{fmt.Errorf("宿主返回 HTTP %d", resp.StatusCode), parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("宿主返回 HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
			return errors.New("宿主返回了非 JSON 响应，请检查地址")
		}

		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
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
	const limit = 500
	q := url.Values{"ParentId": {parent}, "Recursive": {"true"}, "IncludeItemTypes": {kind}, "Fields": {fields}, "Limit": {strconv.Itoa(limit)}}
	var all []hostItem
	seen := map[string]bool{}
	total := -1
	incomplete := errors.New("宿主分页结果不完整或已变化，请重试")
	for len(all) < 200000 {
		q.Set("StartIndex", strconv.Itoa(len(all)))
		var page struct {
			Items            []hostItem
			TotalRecordCount *int
		}
		if err := c.do(ctx, http.MethodGet, "/emby/Items", q, nil, &page); err != nil {
			return nil, err
		}
		if n := page.TotalRecordCount; n != nil {
			if *n < 0 || total >= 0 && total != *n {
				return nil, incomplete
			}
			total = *n
		}
		for _, it := range page.Items {
			if it.ID == "" || seen[it.ID] || kind == "Episode" && it.SeriesID != "" && it.SeriesID != parent {
				return nil, incomplete
			}
			seen[it.ID] = true
		}
		all = append(all, page.Items...)
		if total == len(all) || total < 0 && len(page.Items) < limit {
			return all, nil
		}
		if len(page.Items) == 0 || total >= 0 && len(all) > total {
			return nil, incomplete
		}
	}
	return nil, incomplete
}

func (c *HostClient) ListEpisodes(ctx context.Context, seriesID string, plan bool) ([]LocalRow, bool, error) {
	fields := "ProviderIds,ParentIndexNumber,IndexNumber,IndexNumberEnd"
	if plan {
		fields += ",Overview,PremiereDate,LockedFields,LockData"
	}
	items, err := c.items(ctx, seriesID, "Episode", fields)
	if err != nil {
		return nil, false, err
	}
	rows := make([]LocalRow, 0, len(items))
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
	return rows, complete, nil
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
