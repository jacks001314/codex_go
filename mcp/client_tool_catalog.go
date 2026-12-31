package mcp

import (
	"strings"
	"sync"
)

// clientToolCatalog stores the tool catalog state owned by one live MCP
// connection, mirroring Rust #43031's per-client ClientToolCatalog. Reusing a
// connection preserves the published catalog; a replacement connection starts a
// new catalog at revision zero. The read lock lets an in-flight call hold
// catalog authority until execution finishes, so a refresh publishes only after
// calls that were prepared against the current revision complete.
type clientToolCatalog struct {
	mu       sync.RWMutex
	revision uint64
	tools    []MCPToolInfo
	// discoveryModel records the initial model-scoped Apps listing for this
	// connection. Model switches use it to decide whether another listing is
	// needed; they never overwrite this startup value (Rust #66744).
	discoveryModel string
	// searchListing holds the last successful model-switched Search subset,
	// keyed by model and this catalog's current revision. It is deliberately
	// separate from tools so switched definitions never enter the shared
	// Apps inventory.
	searchListing *searchListing
	// refresh serializes fetches without blocking calls against the current
	// catalog.
	refreshMu sync.Mutex
	// headerToolSchemas is the SEP-2243 transport cache. It is populated from
	// tools/list and never changes the business catalog or its revision.
	headerToolSchemas map[string]map[string]any
}

type searchListing struct {
	model    string
	revision uint64
	tools    []MCPToolInfo
}

func newClientToolCatalog(tools []MCPToolInfo) *clientToolCatalog {
	return &clientToolCatalog{
		tools:             cloneMCPToolInfos(tools),
		headerToolSchemas: map[string]map[string]any{},
	}
}

// read runs read against a consistent snapshot of the catalog.
func (c *clientToolCatalog) read(read func(revision uint64, tools []MCPToolInfo)) {
	if c == nil || read == nil {
		return
	}
	span := startCatalogSpan("mcp.catalog.read_snapshot")
	defer span.End()
	c.mu.RLock()
	defer c.mu.RUnlock()
	read(c.revision, c.tools)
}

func (c *clientToolCatalog) currentRevision() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.revision
}

// listedTools returns the catalog's current exact inventory.
func (c *clientToolCatalog) listedTools() []MCPToolInfo {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneMCPToolInfos(c.tools)
}

// refresh serializes fetching and publication. The current catalog stays
// readable during the fetch, and a successful fetch advances the revision.
// setDiscoveryModel records the initial model-scoped Apps listing. It is called
// only when a connection's initial discovery succeeds or its own snapshot is
// adopted, never from a model-switch refresh.
func (c *clientToolCatalog) setDiscoveryModel(model string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.discoveryModel = strings.TrimSpace(model)
	c.mu.Unlock()
}

func (c *clientToolCatalog) discoveryModelName() string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.discoveryModel
}

// searchListingFor returns a deep copy of the cached Search subset when both
// the requested model and the current catalog revision match (Rust #66744).
func (c *clientToolCatalog) searchListingFor(model string, revision uint64) ([]MCPToolInfo, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry := c.searchListing
	if entry == nil || entry.model != strings.TrimSpace(model) || entry.revision != revision {
		return nil, false
	}
	return cloneAppsStartupTools(entry.tools), true
}

// storeSearchListing saves only the filtered Search tool definitions returned
// by a successful model-switched listing. The shared Apps catalog and revision
// are unchanged.
func (c *clientToolCatalog) storeSearchListing(model string, revision uint64, tools []MCPToolInfo) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.searchListing = &searchListing{
		model:    strings.TrimSpace(model),
		revision: revision,
		tools:    cloneAppsStartupTools(tools),
	}
	c.mu.Unlock()
}

// refresh serializes fetching and publication. The current catalog stays
// readable during the fetch, and a successful fetch advances the revision.
func (c *clientToolCatalog) refresh(fetch func() ([]MCPToolInfo, error)) error {
	if c == nil {
		return nil
	}
	refreshWait := startCatalogSpan("mcp.catalog.refresh_lock_wait")
	c.refreshMu.Lock()
	refreshWait.End()
	defer c.refreshMu.Unlock()
	fetchSpan := startCatalogSpan("mcp.catalog.fetch")
	tools, err := fetch()
	fetchSpan.End()
	if err != nil {
		return err
	}
	// The single write lock covers both waits Rust instruments separately: an
	// in-flight call holding catalog authority, then publication.
	callsWait := startCatalogSpan("mcp.catalog.active_calls_wait")
	publicationWait := startCatalogSpan("mcp.catalog.publication_lock_wait")
	c.mu.Lock()
	callsWait.End()
	publicationWait.End()
	defer c.mu.Unlock()
	publishSpan := startCatalogSpan("mcp.catalog.publish")
	c.tools = cloneMCPToolInfos(tools)
	c.revision++
	publishSpan.End()
	return nil
}

// runWithRevision rejects a call prepared against another revision before it
// runs, and holds catalog authority until run returns.
func (c *clientToolCatalog) runWithRevision(expected uint64, run func() error) (bool, error) {
	return c.runWithRevisionUnlock(expected, func(func()) error { return run() })
}

// runWithRevisionUnlock lets an accepted task release catalog authority as
// soon as the server returns its task handle. The returned release function
// is idempotent and must be called when the call or its task ends.
func (c *clientToolCatalog) runWithRevisionUnlock(expected uint64, run func(release func()) error) (bool, error) {
	if c == nil {
		release := func() {}
		return true, run(release)
	}
	c.mu.RLock()
	if c.revision != expected {
		c.mu.RUnlock()
		return false, nil
	}
	var once sync.Once
	release := func() {
		once.Do(c.mu.RUnlock)
	}
	err := run(release)
	release()
	return true, err
}

// cacheListedTools records a tools/list response in the SEP-2243 header tool
// cache. Rust keeps this cache on the transport and leaves the business tool
// catalog untouched, so a listing used for discovery cannot mutate a catalog
// revision or expose discovered-only tools as callable inventory.
func (c *clientToolCatalog) cacheListedTools(tools []MCPToolInfo) {
	if c == nil || len(tools) == 0 {
		return
	}
	c.mu.Lock()
	if c.headerToolSchemas == nil {
		c.headerToolSchemas = map[string]map[string]any{}
	}
	for _, tool := range tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" || tool.InputSchema == nil {
			continue
		}
		if err := mcpValidateParamHeaderAnnotations(tool.InputSchema); err != nil {
			continue
		}
		c.headerToolSchemas[name] = cloneAnyMap(tool.InputSchema)
	}
	c.mu.Unlock()
}

func (c *clientToolCatalog) headerToolSchema(name string) (map[string]any, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	schema, ok := c.headerToolSchemas[strings.TrimSpace(name)]
	if !ok || schema == nil {
		return nil, false
	}
	return cloneAnyMap(schema), true
}

func cloneMCPToolInfo(tool MCPToolInfo) MCPToolInfo {
	clone := tool
	if tool.InputSchema != nil {
		clone.InputSchema = cloneAnyMap(tool.InputSchema)
	}
	clone.OutputSchema = cloneJSONValue(tool.OutputSchema)
	clone.Annotations = cloneJSONValue(tool.Annotations)
	if tool.Icons != nil {
		clone.Icons = make([]any, len(tool.Icons))
		for i, icon := range tool.Icons {
			clone.Icons[i] = cloneJSONValue(icon)
		}
	}
	clone.Meta = cloneJSONValue(tool.Meta)
	return clone
}

func cloneMCPToolInfos(tools []MCPToolInfo) []MCPToolInfo {
	if len(tools) == 0 {
		return nil
	}
	return append([]MCPToolInfo(nil), tools...)
}
