package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const modelsDevURL = "https://models.dev/api.json"

// ModelCatalog caches public recommendations, independently of any connection's
// authenticated model list. It never receives a provider credential or client.
type ModelCatalog struct {
	mu        sync.Mutex
	path      string
	client    *http.Client
	url       string
	now       func() time.Time
	loaded    bool
	snapshot  *catalogSnapshot
	refresh   *catalogRefresh
	lastTry   time.Time
	lastError error
}

type catalogRefresh struct {
	done     chan struct{}
	snapshot *catalogSnapshot
	err      error
}

type catalogSnapshot struct {
	FetchedAt    time.Time
	bySlug       map[string][]*catalogEntry
	byFoldedSlug map[string][]*catalogEntry
}

type catalogProvider struct {
	Models map[string]json.RawMessage `json:"models"`
}

type catalogEntry struct {
	Provider string
	ID       string
	Name     string
	Values   catalogValues
}

type catalogCache struct {
	Version   int             `json:"version"`
	FetchedAt time.Time       `json:"fetched_at"`
	Data      json.RawMessage `json:"data"`
}

// NewModelCatalog does no I/O. The first lookup loads the cache and refreshes it
// if needed. A nil client uses a separate, credential-free public HTTP client.
func NewModelCatalog(cachePath string, client *http.Client) *ModelCatalog {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &ModelCatalog{path: cachePath, client: client, url: modelsDevURL, now: time.Now}
}

func (c *ModelCatalog) load(ctx context.Context) (*catalogSnapshot, error) {
	c.mu.Lock()
	if !c.loaded {
		c.loaded = true
		if data, err := os.ReadFile(c.path); err == nil {
			var cache catalogCache
			if json.Unmarshal(data, &cache) == nil && cache.Version == 1 && !cache.FetchedAt.IsZero() {
				c.snapshot, _ = parseModelCatalog(cache.Data, cache.FetchedAt)
			}
		}
	}
	now := c.now().UTC()
	cached := c.snapshot
	if cached != nil && now.Sub(cached.FetchedAt) < 24*time.Hour {
		c.mu.Unlock()
		return cached, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return cached, err
	}
	refresh := c.refresh
	if refresh == nil {
		// A failed public refresh must not turn each model picker into a new retry.
		if !c.lastTry.IsZero() && now.Sub(c.lastTry) < time.Minute {
			err := c.lastError
			c.mu.Unlock()
			return cached, err
		}
		refresh = &catalogRefresh{done: make(chan struct{})}
		c.refresh, c.lastTry = refresh, now
		c.mu.Unlock()
		go c.refreshCatalog(refresh, now)
	} else {
		c.mu.Unlock()
		// The initiating lookup reports the refresh outcome. While it waits,
		// other lookups may keep using the last validated snapshot.
		if cached != nil {
			return cached, nil
		}
	}
	select {
	case <-refresh.done:
		return refresh.snapshot, refresh.err
	case <-ctx.Done():
		return cached, ctx.Err()
	}
}

func (c *ModelCatalog) refreshCatalog(refresh *catalogRefresh, at time.Time) {
	// The public fetch has its own timeout and can finish for other callers
	// after the initiating lookup is cancelled.
	snapshot, err := c.fetch(context.Background(), at)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastError = err
	// A validated response remains useful even if the optional disk cache is
	// temporarily unwritable. Invalid/incomplete responses never get here.
	if snapshot != nil {
		c.snapshot = snapshot
	}
	refresh.snapshot, refresh.err = c.snapshot, err
	c.refresh = nil
	close(refresh.done)
}

func (c *ModelCatalog) fetch(ctx context.Context, at time.Time) (*catalogSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "astral-core")
	response, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("models.dev catalog: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models.dev catalog returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (64<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64<<20 {
		return nil, fmt.Errorf("models.dev catalog exceeds 64 MiB")
	}
	snapshot, err := parseModelCatalog(data, at)
	if err != nil {
		return nil, err
	}
	if c.path != "" {
		if err = writeCatalogCache(c.path, at, data); err != nil {
			return snapshot, fmt.Errorf("write models.dev cache: %w", err)
		}
	}
	return snapshot, nil
}

func writeCatalogCache(path string, at time.Time, data []byte) error {
	stamp, err := at.MarshalJSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".models-dev-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	// The catalog body was already validated. Stream it directly into the
	// cache envelope without allocating another copy of the response.
	for _, part := range [][]byte{[]byte(`{"version":1,"fetched_at":`), stamp, []byte(`,"data":`), data, []byte("}")} {
		if _, err = file.Write(part); err != nil {
			break
		}
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func parseModelCatalog(data []byte, at time.Time) (*catalogSnapshot, error) {
	var providers map[string]catalogProvider
	if err := json.Unmarshal(data, &providers); err != nil || len(providers) == 0 {
		return nil, fmt.Errorf("invalid models.dev catalog")
	}
	var entries []catalogEntry
	for providerID, provider := range providers {
		if provider.Models == nil {
			continue
		}
		for id, data := range provider.Models {
			entry, err := parseCatalogEntry(providerID, id, data)
			if err != nil {
				return nil, fmt.Errorf("models.dev %s/%s: %w", providerID, id, err)
			}
			if modelSlug(entry.ID) != "" {
				entries = append(entries, entry)
			}
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("models.dev catalog contains no models")
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := &entries[i], &entries[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.ID < b.ID
	})
	snapshot := &catalogSnapshot{FetchedAt: at, bySlug: map[string][]*catalogEntry{}, byFoldedSlug: map[string][]*catalogEntry{}}
	for i := range entries {
		entry := &entries[i]
		slug := modelSlug(entry.ID)
		folded := foldCatalogSlug(slug)
		snapshot.bySlug[slug] = append(snapshot.bySlug[slug], entry)
		snapshot.byFoldedSlug[folded] = append(snapshot.byFoldedSlug[folded], entry)
	}
	return snapshot, nil
}

// Use the same Unicode case-folding classes as strings.EqualFold.
func foldCatalogSlug(slug string) string {
	return strings.Map(func(r rune) rune {
		key := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			key = max(key, next)
		}
		return key
	}, slug)
}

// modelSlug preserves the original spelling. Catalog lookup tries this exact
// slug before a case-insensitive fallback; versions, dates and suffixes remain
// distinct, and the model ID sent to the provider is never normalized.
func modelSlug(id string) string {
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		return id[i+1:]
	}
	return id
}

func parseCatalogEntry(provider, id string, data json.RawMessage) (catalogEntry, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return catalogEntry{}, fmt.Errorf("invalid model object")
	}
	entry := catalogEntry{Provider: provider, ID: id, Name: id}
	var declaredID, name string
	_ = json.Unmarshal(fields["id"], &declaredID)
	_ = json.Unmarshal(fields["name"], &name)
	if declaredID != "" {
		entry.ID = declaredID
	}
	if name != "" {
		entry.Name = name
	} else {
		entry.Name = entry.ID
	}
	var limits, modalities, cost map[string]json.RawMessage
	_ = json.Unmarshal(fields["limit"], &limits)
	_ = json.Unmarshal(fields["modalities"], &modalities)
	_ = json.Unmarshal(fields["cost"], &cost)
	entry.Values = catalogValues{
		context:     parseCatalogNumber[int](limits["context"]),
		input:       parseCatalogNumber[int](limits["input"]),
		output:      parseCatalogNumber[int](limits["output"]),
		inputPrice:  parseCatalogNumber[float64](cost["input"]),
		outputPrice: parseCatalogNumber[float64](cost["output"]),
		toolCalling: parseCatalogBool(fields["tool_call"]),
		reasoning:   parseCatalogReasoning(fields["reasoning"], fields["reasoning_options"]),
	}
	if input := modalities["input"]; isNull(input) {
		entry.Values.images = catalogNull
	} else if inputs, ok := stringList(input); ok {
		entry.Values.images = catalogBoolean(containsString(inputs, "image"))
	}
	// Response/replay hints belong to the interface that published them. Do not
	// infer them from a slug match onto an unrelated custom connection.
	return entry, nil
}

func positiveInteger(data json.RawMessage) (int, bool) {
	var value int
	ok := valueFromJSON(data, &value) && value > 0
	return value, ok
}

func explicitBool(data json.RawMessage) (bool, bool) {
	var value bool
	ok := valueFromJSON(data, &value)
	return value, ok
}

func valueFromJSON(data json.RawMessage, value any) bool {
	return len(data) > 0 && !isNull(data) && json.Unmarshal(data, value) == nil
}

func isNull(data json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(data), []byte("null")) }

func stringList(data json.RawMessage) ([]string, bool) {
	var values []string
	if !valueFromJSON(data, &values) || values == nil {
		return nil, false
	}
	return values, true
}

func containsString(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func capabilityStatus(value bool) json.RawMessage {
	if value {
		return raw("supported")
	}
	return raw("unsupported")
}
