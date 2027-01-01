package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

const tmdbAPIBase = "https://api.themoviedb.org"

// Config is the validated runtime configuration of the plugin.
type Config struct {
	TMDBKey     string
	TMDBBearer  bool
	Language    string
	CacheHours  int
	WriteMode   string
	WriteStills bool
	HostRoot    string
	HostKey     string
	HostEnabled bool
}

func parseConfig(c sdk.Config) Config {
	days := int(c.Int("cacheDays"))
	if !validDays(days) {
		days = 3
	}
	key := strings.TrimSpace(c.String("tmdbKey"))
	cfg := Config{
		TMDBKey:     key,
		TMDBBearer:  strings.HasPrefix(key, "eyJ") && strings.Count(key, ".") == 2,
		Language:    c.String("language"),
		CacheHours:  24 * days,
		WriteMode:   "fill",
		WriteStills: false,
		HostKey:     strings.TrimSpace(c.String("apiKey")),
	}
	if cfg.Language == "" {
		cfg.Language = "zh-CN"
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
	if err := getJSON(newTMDB(cfg), ctx, "/3/configuration", nil, &info, true, nil); err != nil {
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

// Reuse a single pool across short-lived host clients and TMDB. Cloning
// preserves the Go transport's proxy, compression and HTTP/2 defaults.
var sharedTransport http.RoundTripper = newPluginTransport()

func newPluginTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 8
	t.MaxIdleConns = 32
	t.IdleConnTimeout = 30 * time.Second
	return t
}

func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: sharedTransport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func bounded(n, fallback, limit int) int {
	if n < 1 {
		return fallback
	}
	return min(n, limit)
}

// Zero means unlimited or unavailable. Preserve fractional CPU quotas.
func cpuQuota(root string) float64 {
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(root, name))
		return strings.TrimSpace(string(b))
	}
	ratio := func(q, p string) float64 {
		quota, e1 := strconv.ParseInt(q, 10, 64)
		period, e2 := strconv.ParseInt(p, 10, 64)
		if e1 != nil || e2 != nil || quota <= 0 || period <= 0 {
			return 0
		}
		return float64(quota) / float64(period)
	}
	if v := strings.Fields(read("cpu.max")); len(v) == 2 {
		if v[0] == "max" {
			return 0
		}
		if q := ratio(v[0], v[1]); q > 0 {
			return q
		}
	}
	for _, dir := range []string{"cpu/", "cpu,cpuacct/", ""} {
		if q := ratio(read(dir+"cpu.cfs_quota_us"), read(dir+"cpu.cfs_period_us")); q > 0 {
			return q
		}
	}
	return 0
}

type cpuBudget struct {
	available, effective float64
	limit                int
}

func concurrency(procs int, quota float64) cpuBudget {
	available := float64(procs)
	if quota > 0 {
		available = min(available, quota)
	}
	// Keep the >8 signal before saturating the diagnostic core count.
	effective := min(available, 8)
	limit := 4
	if available > 8 {
		limit = 8
	} else if effective >= 5 {
		limit = 6
	}
	return cpuBudget{available, effective, limit}
}

func currentBudget() cpuBudget {
	return concurrency(runtime.GOMAXPROCS(0), cpuQuota("/sys/fs/cgroup"))
}
