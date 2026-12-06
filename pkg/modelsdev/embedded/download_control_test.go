package embedded

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/modelsdev"
)

// countingFetcher stands in for models.dev and counts requests.
func countingFetcher(calls *int) func(context.Context, string) (*modelsdev.Database, string, error) {
	return func(context.Context, string) (*modelsdev.Database, string, error) {
		*calls++
		return &modelsdev.Database{Providers: map[string]modelsdev.Provider{
			"network": {Models: map[string]modelsdev.Model{"m": {Name: "from network"}}},
		}}, "etag", nil
	}
}

func writeCacheAt(t *testing.T, path string, db modelsdev.Database, refreshed time.Time) {
	t.Helper()
	data, err := json.Marshal(modelsdev.CachedData{Database: db, LastRefresh: refreshed})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// Issue #4714: DOCKER_AGENT_MODELS_DEV=off must keep every lookup off the
// network, serving the cache when present and the embedded snapshot otherwise.
func TestCatalogDownloadDisabledByEnv(t *testing.T) {
	cachedDB := modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"openai": {Models: map[string]modelsdev.Model{"cached-only": {Name: "Cached Only"}}},
	}}
	for _, tc := range []struct {
		name      string
		value     string
		cache     time.Duration // age of the on-disk cache; 0 means no cache
		wantModel modelsdev.ID
	}{
		{name: "cold cache uses embedded snapshot", value: "off", wantModel: modelsdev.NewID("openai", "gpt-4o")},
		{name: "fresh cache is used", value: "off", cache: time.Minute, wantModel: modelsdev.NewID("openai", "cached-only")},
		{name: "stale cache is used, not refetched", value: "off", cache: 72 * time.Hour, wantModel: modelsdev.NewID("openai", "cached-only")},
		{name: "case and whitespace insensitive", value: " OFF ", wantModel: modelsdev.NewID("openai", "gpt-4o")},
		{name: "false", value: "false", wantModel: modelsdev.NewID("openai", "gpt-4o")},
		{name: "0", value: "0", wantModel: modelsdev.NewID("openai", "gpt-4o")},
		{name: "no", value: "no", wantModel: modelsdev.NewID("openai", "gpt-4o")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOCKER_AGENT_MODELS_DEV", tc.value)
			cacheFile := filepath.Join(t.TempDir(), modelsdev.CacheFileName)
			if tc.cache > 0 {
				writeCacheAt(t, cacheFile, cachedDB, time.Now().Add(-tc.cache))
			}
			calls := 0
			store, err := modelsdev.NewStore(
				modelsdev.WithCache(cacheFile),
				modelsdev.WithFallback(Snapshot),
				modelsdev.WithFetcher(countingFetcher(&calls)),
			)
			require.NoError(t, err)

			m, err := store.GetModel(t.Context(), tc.wantModel)
			require.NoError(t, err)
			assert.NotEmpty(t, m.Name)
			_, err = store.GetDatabase(t.Context())
			require.NoError(t, err)
			assert.Zero(t, calls, "no catalog request may be made with downloads disabled")
		})
	}
}

func TestWithDownloadDisabledOverridesEnv(t *testing.T) {
	for _, tc := range []struct {
		env       string
		disabled  bool
		wantCalls int
	}{
		{env: "", disabled: true, wantCalls: 0},
		{env: "off", disabled: false, wantCalls: 1},
	} {
		t.Run("env="+tc.env, func(t *testing.T) {
			t.Setenv(modelsdev.EnvModelsDev, tc.env)
			calls := 0
			store, err := modelsdev.NewStore(
				modelsdev.WithCache(filepath.Join(t.TempDir(), modelsdev.CacheFileName)),
				modelsdev.WithFallback(Snapshot),
				modelsdev.WithFetcher(countingFetcher(&calls)),
				modelsdev.WithDownloadDisabled(tc.disabled),
			)
			require.NoError(t, err)

			_, err = store.GetDatabase(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

// A forced refresh (model picker) must not reach the network either, and must
// leave the cache untouched.
func TestRefreshWithDownloadDisabled(t *testing.T) {
	t.Setenv(modelsdev.EnvModelsDev, "off")
	cacheFile := filepath.Join(t.TempDir(), modelsdev.CacheFileName)
	refreshed := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	writeCacheAt(t, cacheFile, modelsdev.Database{Providers: map[string]modelsdev.Provider{
		"openai": {Models: map[string]modelsdev.Model{"cached-only": {Name: "Cached Only"}}},
	}}, refreshed)
	before, err := os.ReadFile(cacheFile)
	require.NoError(t, err)

	calls := 0
	store, err := modelsdev.NewStore(
		modelsdev.WithCache(cacheFile),
		modelsdev.WithFallback(Snapshot),
		modelsdev.WithFetcher(countingFetcher(&calls)),
	)
	require.NoError(t, err)

	err = store.Refresh(t.Context())
	require.ErrorContains(t, err, modelsdev.EnvModelsDev)
	assert.Zero(t, calls)
	after, err := os.ReadFile(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	m, err := store.GetModel(t.Context(), modelsdev.NewID("openai", "cached-only"))
	require.NoError(t, err)
	assert.Equal(t, "Cached Only", m.Name)
	assert.Zero(t, calls)
}

// Normal refresh is unaffected when downloads are enabled.
func TestRefreshWithDownloadEnabled(t *testing.T) {
	t.Setenv(modelsdev.EnvModelsDev, "on")
	cacheFile := filepath.Join(t.TempDir(), modelsdev.CacheFileName)
	writeCacheAt(t, cacheFile, modelsdev.Database{Providers: map[string]modelsdev.Provider{"old": {}}}, time.Now())

	calls := 0
	store, err := modelsdev.NewStore(
		modelsdev.WithCache(cacheFile),
		modelsdev.WithFallback(Snapshot),
		modelsdev.WithFetcher(countingFetcher(&calls)),
	)
	require.NoError(t, err)

	require.NoError(t, store.Refresh(t.Context()))
	assert.Equal(t, 1, calls)
	m, err := store.GetModel(t.Context(), modelsdev.NewID("network", "m"))
	require.NoError(t, err)
	assert.Equal(t, "from network", m.Name)
}

// Unset or any other value keeps the default: a cold cache is fetched once.
func TestCatalogDownloadEnabledByDefault(t *testing.T) {
	for _, value := range []string{"", "on", "1", "true"} {
		t.Run("value="+value, func(t *testing.T) {
			t.Setenv("DOCKER_AGENT_MODELS_DEV", value)
			calls := 0
			store, err := modelsdev.NewStore(
				modelsdev.WithCache(filepath.Join(t.TempDir(), modelsdev.CacheFileName)),
				modelsdev.WithFallback(Snapshot),
				modelsdev.WithFetcher(countingFetcher(&calls)),
			)
			require.NoError(t, err)

			m, err := store.GetModel(t.Context(), modelsdev.NewID("network", "m"))
			require.NoError(t, err)
			assert.Equal(t, "from network", m.Name)
			assert.Equal(t, 1, calls)
		})
	}
}
