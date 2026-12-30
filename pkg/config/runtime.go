package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gabrielopesantos/reverse-proxy/pkg/balancer"
	"github.com/gabrielopesantos/reverse-proxy/pkg/middleware"
	"gopkg.in/yaml.v3"
)

const (
	// fsnotifyDebounce coalesces rapid bursts of write events from editors that
	// touch the file multiple times during a save.
	fsnotifyDebounce = 100 * time.Millisecond
)

type Config struct {
	Routes map[string]*Route `yaml:"routes"`
	mu     sync.RWMutex

	configPath      string
	watchInterval   time.Duration
	reloadCallbacks []func()
	// loadedHash identifies the file content that Routes was built from.
	loadedHash [32]byte
	// reloadErr holds the failure of the latest reload attempt, or nil.
	reloadErr atomic.Pointer[string]
}

// ReloadError returns why the config file could not be loaded on the latest
// attempt, or "" if Routes matches the file.
func (c *Config) ReloadError() string {
	if msg := c.reloadErr.Load(); msg != nil {
		return *msg
	}
	return ""
}

func (c *Config) setReloadError(err error) {
	msg := err.Error()
	c.reloadErr.Store(&msg)
}

type Route struct {
	Upstreams            []string                      `yaml:"upstreams"`
	LoadBalancerStrategy balancer.LoadBalancerStrategy `yaml:"lb_strategy"`
	// Weights maps upstream URL to its relative weight for weighted_round_robin.
	// Omitted hosts default to weight 1.
	Weights                    map[string]int `yaml:"weights"`
	HealthCheckIntervalSeconds uint           `yaml:"healthcheck_interval_seconds"`
	// HealthCheckPath is the HTTP path used for upstream health probes.
	// Defaults to "/" when empty.
	HealthCheckPath string `yaml:"healthcheck_path"`
	// MiddlewareConfig is an ordered list of single-key entries [{type: config}, …].
	// The proxy reorders entries by phase (see middleware.Phase); within a phase
	// the list order is preserved, and a type may appear more than once.
	MiddlewareConfig []map[middleware.MiddlewareType]interface{} `yaml:"middleware"`

	middlewareList []middleware.Middleware
}

func (r *Route) Middleware() []middleware.Middleware {
	return r.middlewareList
}

// Snapshot returns a stable copy of the routes map under the read lock.
func (c *Config) Snapshot() map[string]*Route {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]*Route, len(c.Routes))
	maps.Copy(out, c.Routes)
	return out
}

// OnReload registers a callback that is called after each successful config reload.
func (c *Config) OnReload(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reloadCallbacks = append(c.reloadCallbacks, fn)
}

func LoadConfig(ctx context.Context, bootstrapCfg *BootstrapConfig, logger *slog.Logger) (*Config, error) {
	cfg := &Config{
		configPath:    bootstrapCfg.ConfigPath,
		watchInterval: bootstrapCfg.ReloadInterval,
	}
	data, err := os.ReadFile(cfg.configPath)
	if err != nil {
		return nil, err
	}
	if err := applyConfigData(ctx, logger, cfg, data); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Watch reloads the config when the file changes. fsnotify is used for
// low-latency change detection; a periodic ticker is run alongside as a
// safety net for filesystems where notifications can be missed (NFS, some
// container overlay setups, atomic-rename editors).
func (c *Config) Watch(ctx context.Context, logger *slog.Logger) error {
	watcher, watcherErr := fsnotify.NewWatcher()
	if watcherErr != nil {
		logger.Warn("fsnotify unavailable, falling back to polling only", "err", watcherErr)
	} else {
		defer watcher.Close()
		// Watch the parent directory: most editors atomically rename a temp
		// file over the target, which delivers as a Create on the directory
		// rather than a Write on the original inode.
		if err := watcher.Add(filepath.Dir(c.configPath)); err != nil {
			logger.Warn("fsnotify add dir failed, polling only", "err", err)
			watcher.Close()
			watcher = nil
		}
	}

	ticker := time.NewTicker(c.watchInterval)
	defer ticker.Stop()

	target := filepath.Clean(c.configPath)
	debounce := time.NewTimer(time.Hour)
	debounce.Stop()
	pending := false

	tryReload := func() {
		data, err := os.ReadFile(c.configPath)
		if err != nil {
			logger.Warn("could not read config file", "err", err)
			c.setReloadError(err)
			return
		}
		c.mu.RLock()
		unchanged := sha256.Sum256(data) == c.loadedHash
		c.mu.RUnlock()
		if unchanged {
			// The file may be back to the loaded content after a bad edit.
			c.reloadErr.Store(nil)
			return
		}
		// An editor that saves in place truncates the file first. Empty YAML is
		// valid and has no routes, so loading it would drop all traffic.
		if len(bytes.TrimSpace(data)) == 0 {
			logger.Warn("config file is empty, keeping the current routes")
			c.setReloadError(errors.New("config file is empty"))
			return
		}
		if err := applyConfigData(ctx, logger, c, data); err != nil {
			logger.Warn("could not parse updated config file", "err", err)
			c.setReloadError(err)
			return
		}
		c.reloadErr.Store(nil)
		c.mu.RLock()
		callbacks := make([]func(), len(c.reloadCallbacks))
		copy(callbacks, c.reloadCallbacks)
		c.mu.RUnlock()
		for _, fn := range callbacks {
			fn()
		}
	}

	var watcherEvents <-chan fsnotify.Event
	var watcherErrors <-chan error
	if watcher != nil {
		watcherEvents = watcher.Events
		watcherErrors = watcher.Errors
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			tryReload()
		case <-debounce.C:
			pending = false
			tryReload()
		case ev, ok := <-watcherEvents:
			if !ok {
				watcherEvents = nil
				continue
			}
			if filepath.Clean(ev.Name) != target {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			if !pending {
				pending = true
				debounce.Reset(fsnotifyDebounce)
			}
		case err, ok := <-watcherErrors:
			if !ok {
				watcherErrors = nil
				continue
			}
			logger.Warn("fsnotify error", "err", err)
		}
	}
}

// applyConfigData parses the config file content, builds middleware (which
// may spawn long-lived goroutines), and only then takes the write lock to
// swap the routes map. Holding the lock across YAML parsing or middleware
// initialisation would block all in-flight Snapshot() calls for the full
// duration of the parse.
func applyConfigData(ctx context.Context, logger *slog.Logger, config *Config, data []byte) error {
	parsed := &Config{}
	if err := yaml.Unmarshal(data, parsed); err != nil {
		return err
	}

	ctx = middleware.ContextWithLogger(ctx, logger)
	if err := parseRoutesMiddleware(ctx, parsed); err != nil {
		// Stop what was already built: a bad file is retried on every tick.
		closeMiddleware(logger, parsed)
		return err
	}

	config.mu.Lock()
	config.Routes = parsed.Routes
	config.loadedHash = sha256.Sum256(data)
	config.mu.Unlock()
	return nil
}

func closeMiddleware(logger *slog.Logger, config *Config) {
	for _, route := range config.Routes {
		if route == nil {
			continue
		}
		for _, mw := range route.middlewareList {
			if err := mw.Close(); err != nil {
				logger.Warn("middleware close error", "err", err)
			}
		}
	}
}

func parseRoutesMiddleware(ctx context.Context, config *Config) error {
	for path, routeConfig := range config.Routes {
		if routeConfig == nil {
			return fmt.Errorf("route %q has no configuration", path)
		}
		// Stable-sort by phase: phase boundaries are fixed, but order within a
		// phase (and repeated entries of the same type) follows the config list.
		slices.SortStableFunc(routeConfig.MiddlewareConfig, func(a, b map[middleware.MiddlewareType]interface{}) int {
			ta, _ := middlewareTypeOf(a)
			tb, _ := middlewareTypeOf(b)
			return middleware.PhaseRank(ta) - middleware.PhaseRank(tb)
		})

		routeConfig.middlewareList = routeConfig.middlewareList[:0]
		for _, entry := range routeConfig.MiddlewareConfig {
			mwType, err := middlewareTypeOf(entry)
			if err != nil {
				return err
			}

			mwCtx := middleware.ContextWithMiddlewareType(ctx, string(mwType))
			enc, err := yaml.Marshal(entry[mwType])
			if err != nil {
				return fmt.Errorf("failed to marshal middleware config for type %s: %w", mwType, err)
			}
			mw, err := middleware.Build(mwType, mwCtx, enc)
			if err != nil {
				return fmt.Errorf("failed to initialize middleware %s: %w", mwType, err)
			}
			routeConfig.middlewareList = append(routeConfig.middlewareList, mw)
		}
	}

	return nil
}

// middlewareTypeOf returns the single middleware type key of a config entry.
// Each YAML "- name: {…}" item must be a single-key map; anything else is a
// malformed config and fails the reload.
func middlewareTypeOf(entry map[middleware.MiddlewareType]interface{}) (middleware.MiddlewareType, error) {
	if len(entry) != 1 {
		return "", fmt.Errorf("middleware entry must have exactly one type, got %d", len(entry))
	}
	for t := range entry {
		return t, nil
	}
	return "", nil // unreachable: len checked above
}
