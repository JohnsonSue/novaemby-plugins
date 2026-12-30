// Package integration adapts configuration and metadata to the NovaEmby SDK.
package integration

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

func HostRoot(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, e := url.Parse(raw)
	bad := errors.New("请填写宿主根地址和有效端口，不能带路径、账号、参数或片段")
	if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		strings.ContainsAny(raw, "?#") || strings.Trim(u.EscapedPath(), "/") != "" || strings.HasSuffix(u.Host, ":") {
		return "", bad
	}
	if u.Port() != "" {
		n, e := strconv.Atoi(u.Port())
		if e != nil || n < 1 || n > 65535 {
			return "", bad
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

// Probe is implemented by the plugin. Return sanitized errors, never a raw request URL.
type Probe func(ctx context.Context, root string, c sdk.Config) error

func Configure(probe Probe) func(*sdk.Host, sdk.Config) error {
	return func(_ *sdk.Host, c sdk.Config) error {
		key, api, raw := c.String("tmdbKey"), c.String("apiKey"), strings.TrimSpace(c.String("serverUrl"))
		if key == "" || strings.ContainsAny(key+api, " \r\n\t") {
			return errors.New("请检查凭据，不能包含空白或 Bearer 前缀")
		}
		switch c.String("tmdbAuth") {
		case "", "v3", "bearer":
		default:
			return errors.New("未知 TMDB 认证方式")
		}
		switch c.String("language") {
		case "zh-CN", "zh-TW", "en-US":
		default:
			return errors.New("不支持的语言")
		}
		if v := strings.TrimRight(c.String("imageBase"), "/"); v != "https://image.tmdb.org" {
			return errors.New("请改用 https://image.tmdb.org")
		}
		if (api == "") != (raw == "") {
			return errors.New("宿主地址与密钥需同时提供或同时留空")
		}
		root := ""
		if raw != "" {
			var err error
			root, err = HostRoot(raw)
			if err != nil {
				return err
			}
		}
		if probe != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			return probe(ctx, root, c)
		}
		return nil
	}
}

// Local MUST do local lookups only and return false for stale, ambiguous, missing,
// disabled or multi-file/episode conflicts. It verifies that ID belongs to p and scope.
// CachedGroup MUST use TMDB only and check membership, expiry and layout fingerprint.
type Sources interface {
	Local(library, item string, tv int, p mapping.Pos) (mapping.Record, bool)
	CachedGroup(context.Context, mapping.Record, string) (mapping.Group, bool)
}

func TMDBID(ids map[string]string) string {
	for k, v := range ids {
		if strings.EqualFold(k, "Tmdb") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

var still = regexp.MustCompile("^/[A-Za-z0-9_-]+[.](jpg|jpeg|png|webp)$")

func StillURL(path string) string {
	if !still.MatchString(path) {
		return ""
	}
	return "https://image.tmdb.org/t/p/w780" + path
}

func Metadata(src Sources) sdk.MetadataFunc {
	return func(h *sdk.Host, r *sdk.MetadataRequest) (*sdk.Metadata, error) {
		if r.Type != "Episode" || r.ID == "" || r.LibraryID == "" || r.SeasonNumber == nil || r.EpisodeNumber == nil {
			return nil, nil
		}
		p := mapping.Pos{Season: *r.SeasonNumber, Number: *r.EpisodeNumber}
		if p.Season <= 0 || p.Number <= 0 || (r.EpisodeNumberEnd != nil && *r.EpisodeNumberEnd != p.Number) {
			return nil, nil
		}
		tv, err := strconv.Atoi(TMDBID(r.SeriesProviderID))
		if err != nil || tv <= 0 {
			return nil, nil
		}
		rec, ok := src.Local(r.LibraryID, r.ID, tv, p)
		if !ok || rec.Stale || rec.Scope.TV != tv || rec.Scope.Library != r.LibraryID || rec.Scope.Series == "" || rec.Fingerprint == "" || rec.GroupID == "" || (rec.Mode != "manual" && rec.Mode != "auto") {
			return nil, nil
		}
		ctx, done := context.WithTimeout(r.Context, 6*time.Second)
		defer done()
		lang := r.Language
		if h != nil {
			if v := h.Config().String("language"); v != "" {
				lang = v
			}
		}
		if lang == "" {
			lang = "zh-CN"
		}
		group, ok := src.CachedGroup(ctx, rec, lang)
		if !ok || group.ID != rec.GroupID || ctx.Err() != nil {
			return nil, nil
		}
		ep, ok := mapping.Resolve(tv, group, p)
		if !ok {
			return nil, nil
		}
		id := strconv.Itoa(ep.ID)
		if have := TMDBID(r.ProviderIDs); have != "" && have != id {
			return nil, nil
		}
		current, ok := src.Local(r.LibraryID, r.ID, tv, p)
		if !ok || current != rec || ctx.Err() != nil {
			return nil, nil
		}
		out := &sdk.Metadata{Name: ep.Title}
		if !r.HasOverview {
			out.Overview = ep.Overview
		}
		if r.PremiereDate == "" {
			if d, e := time.Parse("2006-01-02", ep.AirDate); e == nil {
				out.PremiereDate = d
			}
		}
		if TMDBID(r.ProviderIDs) == "" {
			out.ProviderIDs = map[string]string{"Tmdb": id}
		}
		for _, kind := range r.MissingImages {
			if img := StillURL(ep.Still); kind == "Primary" && img != "" {
				out.Images = []sdk.Image{{Type: "Primary", URL: img}}
				break
			}
		}
		return out, nil
	}
}
