package main

import (
	"context"
	_ "embed"
	"os"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/integration"
	"github.com/Mzxya/novaemby-plugins/plugins/tmdb-episode-group/mapping"
	"github.com/Mzxya/novaemby-plugins/sdk"
)

//go:embed web/page.html
var pageHTML []byte

// App is the plugin application shared by all SDK callbacks.
type App struct {
	h *sdk.Host

	mu         sync.RWMutex
	cfg        Config
	tmdb       *TMDBClient
	store      *mapping.Store
	state      *State
	stateDir   string
	epIndex    []uint64
	epSeries   []string
	indexDirty bool

	jobs     *JobManager
	previews map[string]*Preview
	previewM sync.Mutex

	rootCtx    context.Context
	rootCancel context.CancelFunc
	detectMu   sync.Mutex
	scanWG     sync.WaitGroup
	activityMu sync.Mutex
	users      int
	pendingGC  bool
	collecting chan struct{}
	active     sync.Map // one queued or running write per local series
}

func main() {
	a := &App{
		previews: map[string]*Preview{},
	}
	a.jobs = newJobManager()
	meta := integration.Metadata(a)
	sdk.Run(&sdk.Plugin{
		OnInit: a.init,
		OnConfigure: func(h *sdk.Host, cfg sdk.Config) error {
			a.enter()
			defer a.leave(false)
			if err := integration.Configure(a.probe)(h, cfg); err != nil {
				return err
			}
			a.applyConfig(cfg)
			return nil
		},
		Routes: a.routes(),
		OnMetadata: func(h *sdk.Host, r *sdk.MetadataRequest) (*sdk.Metadata, error) {
			a.enter()
			defer a.leave(false)
			return meta(h, r)
		},
		OnShutdown: a.shutdown,
	})
}

func (a *App) init(h *sdk.Host) error {
	debug.SetGCPercent(50)
	// Leave room for stacks, the SDK and native allocations under the 256 MiB
	// service limit. Never raise a lower limit set by the host.
	if debug.SetMemoryLimit(-1) > 192<<20 {
		debug.SetMemoryLimit(192 << 20)
	}
	a.h = h
	a.rootCtx, a.rootCancel = context.WithCancel(context.Background())
	dir := h.DataDir()
	a.stateDir = dir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := mapping.Open(dir)
	if err != nil {
		return err
	}
	a.store = st
	a.state = loadState(dir)
	if a.state.loadErr != nil {
		return a.state.loadErr
	}
	a.applyConfig(h.Config())
	a.restoreRecords()
	a.rebuildEpIndexLocked()
	h.Info("TMDB 剧集组插件已启动", "version", h.Version(), "serverVersion", h.Server().Version, "seriesCached", len(a.state.Series))
	return nil
}

func (a *App) applyConfig(c sdk.Config) {
	cfg := parseConfig(c)
	tm := newTMDB(cfg)
	a.mu.Lock()
	if a.state != nil {
		// A shorter TTL must also invalidate incremental reuse of older snapshots.
		if a.state.BaseHours > cfg.CacheHours || a.state.CacheDays*24 > cfg.CacheHours {
			for _, s := range a.state.Series {
				s.FreshUntil = 0
			}
		}
		a.state.BaseHours, a.state.CacheDays = cfg.CacheHours, 0
	}
	tm.prepareDisk(a.stateDir)
	if c := readCheckpoint(a.stateDir); c != nil {
		if !c.valid(cfg) {
			if err := a.discardLocked(c); err != nil && a.h != nil {
				a.h.Warn("无法清理旧识别进度")
			}
		} else {
			tm.cooldown = c.Cooldown
		}
	}
	a.cfg = cfg
	a.tmdb = tm
	a.mu.Unlock()
}

func (a *App) settings() (Config, *TMDBClient) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg, a.tmdb
}

func (cfg Config) hostClient() (*HostClient, error) {
	if !cfg.HostEnabled || cfg.HostRoot == "" || cfg.HostKey == "" {
		return nil, errNotConfigured
	}
	return newHostClient(cfg.HostRoot, cfg.HostKey), nil
}

func (a *App) shutdown(_ *sdk.Host) {
	if a.rootCancel != nil {
		a.rootCancel()
		a.detectMu.Lock()
		a.scanWG.Wait()
		a.detectMu.Unlock()
	}

	a.mu.Lock()
	if a.state != nil {
		a.saveStateLocked()
	}
	a.mu.Unlock()
}

// Jobs and requests share a short admission gate. Overlapping jobs coalesce
// into one cleanup. No mutex or writer slot is held during forced GC.
func (a *App) enter() {
	a.activityMu.Lock()
	for a.collecting != nil {
		done := a.collecting
		a.activityMu.Unlock()
		<-done
		a.activityMu.Lock()
	}
	a.users++
	a.activityMu.Unlock()
}

func (a *App) leave(job bool) {
	a.activityMu.Lock()
	a.users--
	a.pendingGC = a.pendingGC || job
	if a.users != 0 || !a.pendingGC {
		a.activityMu.Unlock()
		return
	}
	a.pendingGC = false
	a.collecting = make(chan struct{})
	a.activityMu.Unlock()
	go a.reclaim()
}

func (a *App) reclaim() {
	defer func() {
		a.activityMu.Lock()
		close(a.collecting)
		a.collecting = nil
		a.activityMu.Unlock()
	}()
	if _, tm := a.settings(); tm != nil {
		tm.trim(16, 1<<20)
	}
	a.previewM.Lock()
	a.expirePreviewsLocked()
	a.previewM.Unlock()
	runtime.GC()
	debug.FreeOSMemory()
	if a.h != nil {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		a.h.Info("后台任务结束，已回收内存", "HeapAlloc", m.HeapAlloc, "HeapSys", m.HeapSys, "Sys", m.Sys)
	}
}
