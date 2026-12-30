package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

const tmdbAPIBase = "https://api.themoviedb.org"

// Config is the validated runtime configuration of the plugin.
type Config struct {
	TMDBKey         string
	TMDBBearer      bool
	Language        string
	TMDBConcurrency int
	CacheHours      int
	BatchLimit      int
	WriteMode       string
	WriteStills     bool
	HostRoot        string
	HostKey         string
	HostEnabled     bool
}

func parseConfig(c sdk.Config) Config {
	cfg := Config{
		TMDBKey:         strings.TrimSpace(c.String("tmdbKey")),
		TMDBBearer:      c.String("tmdbAuth") == "bearer",
		Language:        c.String("language"),
		TMDBConcurrency: int(c.Int("tmdbConcurrency")),
		CacheHours:      int(c.Int("cacheHours")),
		BatchLimit:      int(c.Int("batchLimit")),
		WriteMode:       c.String("writeMode"),
		WriteStills:     c.Bool("writeStills"),
		HostKey:         strings.TrimSpace(c.String("apiKey")),
	}
	if cfg.Language == "" {
		cfg.Language = "zh-CN"
	}

	cfg.TMDBConcurrency = bounded(cfg.TMDBConcurrency, 3, 6)
	cfg.CacheHours = bounded(cfg.CacheHours, 12, 72)
	cfg.BatchLimit = bounded(cfg.BatchLimit, 20, 100)
	if cfg.WriteMode != "replace" {
		cfg.WriteMode = "fill"
	}
	if raw := strings.TrimSpace(c.String("serverUrl")); raw != "" && cfg.HostKey != "" {
		if root, err := integration.HostRoot(raw); err == nil {
			cfg.HostRoot = root
			cfg.HostEnabled = true
		}
	}
	return cfg
}

// Reuse both clients so credential redaction, redirects and cancellation
// follow the same policy during configuration and normal operation.
func (a *App) probe(ctx context.Context, root string, c sdk.Config) error {
	cfg := parseConfig(c)
	var info struct{ Images map[string]any }
	if err := newTMDB(cfg).getJSON(ctx, "/3/configuration", nil, &info, true); err != nil {
		return err
	}
	if info.Images == nil {
		return errors.New("TMDB 配置响应缺少图片信息")
	}
	if root != "" {
		return newHostClient(root, cfg.HostKey).Counts(ctx)
	}
	return nil
}

func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func bounded(n, fallback, limit int) int {
	if n < 1 {
		return fallback
	}
	return min(n, limit)
}
