package turn

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"codex_go/mcp"
	"codex_go/model"
	"codex_go/skillprovider"
	"codex_go/tool"
)

const (
	skillsToolNamespace                  = "skills"
	skillsToolListName                   = "list"
	skillsToolReadName                   = "read"
	skillsToolInstallationsName          = "installations"
	orchestratorSkillMimeType            = "mcp/skill"
	maxSkillToolHandleBytes              = 2048
	maxSkillToolWarnings                 = 4
	maxSkillToolWarningBytes             = 256
	maxOrchestratorSkillNameChars        = 64
	maxOrchestratorQualifiedNameChars    = 128
	maxOrchestratorSkillPackageURIChars  = 1024
	maxOrchestratorSkillResourceURIChars = 2048
	maxOrchestratorSkillResourceBytes    = 1024 * 1024
	maxSkillToolListPageEntries          = 20
	maxSkillToolResponseBytes            = 512 * 1024
	maxSkillInstallationsResponseBytes   = 8 * 1024
	maxCatalogSkillDescriptionChars      = 1024
	skillDescriptionTruncatedSuffix      = "..."
	skillOversizedEntryWarning           = "Some skills were omitted because their metadata is too large."
	// Concise skill tool descriptions (Rust #68032
	// short_skill_tool_descriptions).
	skillsListShortDescription          = "List skills by owner (authority). Pass the returned package to skills.read."
	skillsReadShortDescription          = "Read SKILL.md by package or alias. For other files, pass the full skill:// resource. If the package is not provided, use skills.list to find it."
	skillsReadShortDiscoveryDescription = "Read SKILL.md by package or alias. For other files, pass the full skill:// resource. Use source to choose a location. If the package is not provided, use skills.list to find it."
	skillsInstallationsShortDescription = "List enabled locations for a package or alias, optionally by source. Cloud returns package and resource for skills.read. Executors return environment_id and skill_root."
)

type skillsToolAuthority struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

type skillsListArgs struct {
	Authority skillsToolAuthority `json:"authority"`
	Plugin    *string             `json:"plugin,omitempty"`
	Cursor    *string             `json:"cursor,omitempty"`
}

type listedSkill struct {
	Authority      skillsToolAuthority `json:"authority"`
	Package        string              `json:"package"`
	Name           string              `json:"name"`
	Description    string              `json:"description"`
	MainResource   string              `json:"main_resource"`
	PluginID       string              `json:"-"`
	RemotePluginID string              `json:"-"`
	HostNativePath string              `json:"-"`
	HostScope      string              `json:"-"`
	PromptVisible  bool                `json:"-"`
}

// filterPluginID returns the catalog identity Rust's skills.list plugin filter
// matches. RemotePluginID wins when present; PluginID stays the analytics
// attribution for invocation events.
func (s listedSkill) filterPluginID() string {
	return firstNonEmptySkill(s.RemotePluginID, s.PluginID)
}

type skillsListResponse struct {
	Skills     []listedSkill `json:"skills"`
	Warnings   []string      `json:"warnings"`
	NextCursor *string       `json:"next_cursor"`
}

type skillsReadArgs struct {
	Authority skillsToolAuthority `json:"authority"`
	Package   string              `json:"package"`
	Resource  string              `json:"resource"`
	Cursor    *string             `json:"cursor,omitempty"`
	// Source is the discovery-V2 selector (`cloud` or one executor
	// environment) that may replace the legacy authority selector.
	Source *skillsInstallationSource `json:"source,omitempty"`
}

type skillsReadResponse struct {
	Resource   string  `json:"resource"`
	Contents   string  `json:"contents"`
	SkillRoot  *string `json:"skill_root,omitempty"`
	NextCursor *string `json:"next_cursor"`
}

type skillsInstallationSource struct {
	Kind          string `json:"kind"`
	EnvironmentID string `json:"environment_id,omitempty"`
}

type skillsInstallationsArgs struct {
	Package string                    `json:"package"`
	Source  *skillsInstallationSource `json:"source,omitempty"`
	Cursor  *string                   `json:"cursor,omitempty"`
}

type skillsInstallationLocation struct {
	Package       string `json:"package,omitempty"`
	Resource      string `json:"resource,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillRoot     string `json:"skill_root,omitempty"`
}

type skillsInstallationsResponse struct {
	Installations []skillsInstallationLocation `json:"installations"`
	NextCursor    *string                      `json:"next_cursor"`
}

// SkillToolMetrics receives the skill tool outcome counters (Rust
// SkillsExtension's ExtensionMetrics, #59295). Session telemetry satisfies it.
type SkillToolMetrics interface {
	Counter(name string, inc int, tags map[string]string)
}

const (
	skillReadResultMetric          = "codex.skills.read.result"
	skillInstallationsResultMetric = "codex.skills.installations.result"
)

type skillsToolExecutor struct {
	spec           tool.Spec
	mcpService     *mcp.MCPService
	cloudProvider  skillprovider.Provider
	threadID       string
	name           string
	catalog        *orchestratorSkillCatalogCache
	providers      *skillprovider.Registry
	executor       *executorSkillCatalogCache
	readMu         sync.Mutex
	read           *executorReadSnapshot
	metrics        SkillToolMetrics
	invocations    SkillInvocationSink
	discoveryV2    bool
	hostSkillsRead bool
	pathlessHost   bool
}

type executorReadSnapshot struct {
	authority skillsToolAuthority
	pkg       string
	result    skillprovider.ReadResult
}

type OrchestratorSkillMetadata struct {
	Package        string
	Name           string
	Description    string
	MainResource   string
	PluginID       string
	RemotePluginID string
	// AliasRoot is the provider-declared root for rendered aliases; empty
	// derives it from the package URI.
	AliasRoot string
	// PromptVisible is false for cloud skills a snapshot hides from the model
	// catalog while keeping them readable (Rust #55631).
	PromptVisible bool
}

type OrchestratorSkillCatalog struct {
	Skills   []OrchestratorSkillMetadata
	Warnings []string
}

type orchestratorSkillCatalogCache struct {
	once    sync.Once
	catalog OrchestratorSkillCatalog
}

type executorSkillCatalogCache struct {
	mu      sync.Mutex
	catalog skillprovider.Catalog
}

func registerSkillsTools(registry *tool.Registry, options *ToolRegistryOptions) error {
	if registry == nil || options == nil {
		return nil
	}
	orchestratorAvailable := options.CloudSkillProvider != nil ||
		(options.MCPService != nil && (options.OrchestratorSkillsEnabled == nil || *options.OrchestratorSkillsEnabled))
	if !orchestratorAvailable && options.SkillProviders == nil && !options.HostSkillsRead {
		return nil
	}
	catalog := &orchestratorSkillCatalogCache{}
	executor := &executorSkillCatalogCache{}
	shortDescriptions := options.ShortSkillToolDescriptions != nil && *options.ShortSkillToolDescriptions
	listDescription := "List skills owned by the requested authority. Returns the exact authority, package, and main_resource values required by skills.read. Pass next_cursor back as cursor to continue."
	if shortDescriptions {
		listDescription = skillsListShortDescription
	}
	list := newSkillsToolExecutor(options, skillsToolListName, listDescription, catalog, executor)
	if err := registry.Register(list); err != nil {
		return err
	}
	readDescription := "Read one page from a skill. Pass its provided package directly; root aliases are resolved automatically. Omit resource to read SKILL.md; to read another file, use the same package and pass the file's complete skill:// identifier as resource. For executor-backed skills, skill_root is the skill's absolute directory in the executor filesystem and can be used to locate bundled scripts. If the package is not provided, use skills.list to find it. Pass next_cursor back as cursor to continue."
	if shortDescriptions {
		readDescription = skillsReadShortDescription
		if options.DiscoveryV2Skills {
			readDescription = skillsReadShortDiscoveryDescription
		}
	}
	read := newSkillsToolExecutor(options, skillsToolReadName, readDescription, catalog, executor)
	if err := registry.Register(read); err != nil {
		return err
	}
	if options.DiscoveryV2Skills {
		installationsDescription := "Find a skill's enabled Cloud and executor locations, including those omitted by skills.read. Pass its provided package directly; root aliases are resolved automatically. Use source {kind: cloud} for Cloud or {kind: executor, environment_id: ...} for one environment. Omit source for all locations. Cloud locations return package and resource: pass both directly to skills.read to read the main instruction file, usually SKILL.md. Executor locations return environment_id and skill_root, the absolute directory containing instructions and supporting files such as scripts. Pass next_cursor back as cursor with the same package and source to continue listing locations."
		if shortDescriptions {
			installationsDescription = skillsInstallationsShortDescription
		}
		installations := newSkillsToolExecutor(options, skillsToolInstallationsName, installationsDescription, catalog, executor)
		return registry.Register(installations)
	}
	return nil
}

func newSkillsToolExecutor(options *ToolRegistryOptions, name string, description string, catalog *orchestratorSkillCatalogCache, executor *executorSkillCatalogCache) *skillsToolExecutor {
	exposure := tool.Exposure("")
	if options.DeferSkillTools != nil && *options.DeferSkillTools &&
		(options.canDeferTools() || options.ToolMode == model.ToolModeCodeMode || options.ToolMode == model.ToolModeCodeModeOnly) {
		// Rust ToolExposure::Deferred hides the tool from the direct surface
		// while keeping it discoverable through tool search / ALL_TOOLS.
		exposure = tool.ExposureDiscoverable
	}
	return &skillsToolExecutor{
		spec: tool.Spec{
			Name:        tool.NamespacedName(skillsToolNamespace, name),
			Description: description,
			InputSchema: skillsToolInputSchema(name),
			Exposure:    exposure,
			// Rust #52245: skills list/read are read-only and parallel-safe.
			Parallel:             true,
			NamespaceDescription: fmt.Sprintf("Tools in the %s namespace.", skillsToolNamespace),
		},
		mcpService:     options.MCPService,
		cloudProvider:  options.CloudSkillProvider,
		threadID:       strings.TrimSpace(options.ThreadID),
		name:           name,
		catalog:        catalog,
		providers:      options.SkillProviders,
		executor:       executor,
		metrics:        options.SkillMetrics,
		invocations:    options.SkillInvocationSink,
		discoveryV2:    options.DiscoveryV2Skills,
		hostSkillsRead: options.HostSkillsRead || options.PathlessHostSkills,
		pathlessHost:   options.PathlessHostSkills,
	}
}

func (e *skillsToolExecutor) Spec() tool.Spec {
	if e == nil {
		return tool.Spec{}
	}
	return e.spec
}

func (e *skillsToolExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	if e == nil || invocation == nil {
		return nil, fmt.Errorf("%w: skills tool invocation is nil", tool.ErrToolInvalidCall)
	}
	if invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.Fatal("skills." + e.name + " handler received unsupported payload")
	}
	switch e.name {
	case skillsToolListName:
		return e.executeList(ctx, invocation)
	case skillsToolReadName:
		return e.executeRead(ctx, invocation)
	case skillsToolInstallationsName:
		return e.executeInstallations(ctx, invocation)
	default:
		return nil, tool.Fatal("unknown skills tool")
	}
}

func (e *skillsToolExecutor) executeList(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	var args skillsListArgs
	if err := decodeStrictToolArgs(invocation, &args); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	kind := args.Authority.Kind
	if kind == "cloud" {
		kind = "orchestrator"
	}
	if args.Authority.ID != "" {
		return nil, tool.RespondToModel("unknown field `id`")
	}
	if kind == "host" {
		if !e.hostSkillsRead {
			return nil, tool.RespondToModel("skill authority is not available")
		}
	} else if kind != "orchestrator" && kind != "executor" {
		return nil, tool.RespondToModel("unknown variant `" + args.Authority.Kind + "`, expected `orchestrator` or `executor`")
	}
	listed, warnings := e.listedSkills(ctx, kind)
	pluginFilter := ""
	if args.Plugin != nil {
		pluginFilter = strings.TrimSpace(*args.Plugin)
		if pluginFilter == "" {
			return nil, tool.RespondToModel("plugin must be non-empty")
		}
		if skillPluginFilterAmbiguous(listed, pluginFilter) {
			return nil, tool.RespondToModel("skills.list plugin name is ambiguous")
		}
		listed = filterListedSkillsByPlugin(listed, pluginFilter)
	}
	scope := struct {
		Kind   string        `json:"kind"`
		Plugin string        `json:"plugin"`
		Skills []listedSkill `json:"skills"`
	}{Kind: kind, Plugin: pluginFilter, Skills: listed}
	responseByteBudget := invocation.ResponseByteBudget(maxSkillToolResponseBytes)
	start, previousBudget, err := parseSkillListCursor(args.Cursor, scope, "skills.list")
	if err != nil {
		return nil, err
	}
	if start > len(listed) {
		return nil, tool.RespondToModel("skills.list cursor is invalid")
	}
	omittedOversized := false
	retained := make([]indexedListedSkill, 0, len(listed)-start)
	for index := len(listed) - 1; index >= start; index-- {
		var nextCursor *string
		if len(retained) > 0 {
			cursor := skillListCursorWithBudget(scope, index+1, responseByteBudget)
			nextCursor = &cursor
		}
		if skillEntryResponseBounded(listed[index], responseByteBudget, nextCursor) {
			retained = append(retained, indexedListedSkill{index: index, skill: listed[index]})
		} else {
			omittedOversized = true
		}
	}
	for left, right := 0, len(retained)-1; left < right; left, right = left+1, right-1 {
		retained[left], retained[right] = retained[right], retained[left]
	}
	providerWarnings := []string{}
	if args.Cursor == nil && kind != "host" {
		providerWarnings = boundedSkillToolWarnings(warnings)
	}
	omissionWarning := ""
	if omittedOversized && (previousBudget == nil || *previousBudget != responseByteBudget) {
		omissionWarning = skillOversizedEntryWarning
	}
	end := maxSkillToolListPageEntries
	if end > len(retained) {
		end = len(retained)
	}
	for {
		response := skillsListResponse{Warnings: append([]string(nil), providerWarnings...)}
		for _, item := range retained[:end] {
			response.Skills = append(response.Skills, item.skill)
		}
		if omissionWarning != "" {
			response.Warnings = append(response.Warnings, omissionWarning)
		}
		if end < len(retained) {
			cursor := skillListCursorWithBudget(scope, retained[end-1].index+1, responseByteBudget)
			response.NextCursor = &cursor
		}
		if skillToolSerializedLen(response) <= responseByteBudget {
			return skillsToolJSONOutput(invocation, response)
		}
		if end > 1 {
			end--
		} else if len(providerWarnings) > 1 {
			providerWarnings = providerWarnings[:len(providerWarnings)-1]
		} else if len(response.Warnings) > 0 {
			response.Skills = nil
			cursor := skillListCursorWithBudget(scope, start, responseByteBudget)
			response.NextCursor = &cursor
			if skillToolSerializedLen(response) <= responseByteBudget {
				return skillsToolJSONOutput(invocation, response)
			}
			if omissionWarning != "" && len(providerWarnings) > 0 {
				response.Warnings = append([]string(nil), providerWarnings...)
				legacyCursor := skillListLegacyCursor(scope, start)
				response.NextCursor = &legacyCursor
				if skillToolSerializedLen(response) <= responseByteBudget {
					return skillsToolJSONOutput(invocation, response)
				}
			}
			return nil, tool.RespondToModel("skills.list response budget leaves no room for discovery warnings")
		} else {
			return nil, tool.RespondToModel("skill metadata is too large to list")
		}
	}
}

func (e *skillsToolExecutor) executeInstallations(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	outcome, sourceFilter, output, err := e.installationsResult(ctx, invocation)
	e.recordSkillToolResult(ctx, invocation, skillInstallationsResultMetric, outcome, map[string]string{
		"source_filter":     sourceFilter,
		"discovery_version": e.skillDiscoveryVersion(),
	})
	return output, err
}

// installationsResult reports the bounded outcome and source filter Rust
// records for every skills.installations invocation (#59295).
func (e *skillsToolExecutor) installationsResult(ctx context.Context, invocation *tool.Invocation) (string, string, *tool.Output, error) {
	sourceFilter := "unparsed"
	var args skillsInstallationsArgs
	if err := decodeStrictToolArgs(invocation, &args); err != nil {
		return "invalid_arguments", sourceFilter, nil, tool.RespondToModel(err.Error())
	}
	sourceFilter = "all"
	if args.Source != nil {
		sourceFilter = strings.TrimSpace(args.Source.Kind)
	}
	packageArg := strings.TrimSpace(args.Package)
	if packageArg == "" || len(packageArg) > maxSkillToolHandleBytes || strings.ContainsFunc(packageArg, unicode.IsControl) {
		return "invalid_package", sourceFilter, nil, tool.RespondToModel("package must be non-empty, contain no control characters, and be at most 2048 bytes")
	}
	if args.Source != nil {
		switch strings.TrimSpace(args.Source.Kind) {
		case "cloud":
		case "executor":
			environmentID := strings.TrimSpace(args.Source.EnvironmentID)
			if environmentID == "" || len(environmentID) > maxSkillToolHandleBytes || strings.ContainsFunc(environmentID, unicode.IsControl) {
				return "invalid_source", sourceFilter, nil, tool.RespondToModel("environment_id must be non-empty, contain no control characters, and be at most 2048 bytes")
			}
		default:
			return "invalid_source", sourceFilter, nil, tool.RespondToModel("source.kind must be `cloud` or `executor`")
		}
	}
	locations := e.skillInstallations(ctx, packageArg)
	if args.Source != nil {
		filtered := locations[:0]
		for _, location := range locations {
			switch strings.TrimSpace(args.Source.Kind) {
			case "cloud":
				if location.Package != "" {
					filtered = append(filtered, location)
				}
			case "executor":
				if location.EnvironmentID == strings.TrimSpace(args.Source.EnvironmentID) {
					filtered = append(filtered, location)
				}
			}
		}
		locations = filtered
	}
	if len(locations) == 0 {
		output, err := skillsToolJSONOutput(invocation, skillsInstallationsResponse{Installations: []skillsInstallationLocation{}})
		if err != nil {
			return "internal_error", sourceFilter, nil, err
		}
		return "empty", sourceFilter, output, nil
	}
	fingerprint := skillInstallationsFingerprint(packageArg, args.Source, locations)
	start, err := parseSkillInstallationsCursor(args.Cursor, fingerprint)
	if err != nil {
		return "invalid_cursor", sourceFilter, nil, err
	}
	if start > len(locations) {
		return "invalid_cursor", sourceFilter, nil, tool.RespondToModel("skills.installations cursor is invalid")
	}
	responseByteBudget := invocation.ResponseByteBudget(maxSkillInstallationsResponseBytes)
	response := skillsInstallationsResponse{Installations: []skillsInstallationLocation{}}
	for index := start; index < len(locations); index++ {
		response.Installations = append(response.Installations, locations[index])
		if index+1 < len(locations) {
			cursor := fmt.Sprintf("%s:%d", fingerprint, index+1)
			response.NextCursor = &cursor
		} else {
			response.NextCursor = nil
		}
		if skillToolSerializedLen(response) > responseByteBudget {
			response.Installations = response.Installations[:len(response.Installations)-1]
			if len(response.Installations) == 0 {
				return "response_budget", sourceFilter, nil, tool.RespondToModel("skills.installations response budget leaves no room for an installation")
			}
			cursor := fmt.Sprintf("%s:%d", fingerprint, index)
			response.NextCursor = &cursor
			break
		}
	}
	output, err := skillsToolJSONOutput(invocation, response)
	if err != nil {
		return "internal_error", sourceFilter, nil, err
	}
	return "success", sourceFilter, output, nil
}

func (e *skillsToolExecutor) skillInstallations(ctx context.Context, packageArg string) []skillsInstallationLocation {
	locations := make([]skillsInstallationLocation, 0)
	seen := map[skillsInstallationLocation]struct{}{}
	appendLocation := func(location skillsInstallationLocation) {
		if _, duplicate := seen[location]; duplicate {
			return
		}
		seen[location] = struct{}{}
		locations = append(locations, location)
	}
	cloud := e.orchestratorSkillCatalog()
	cloudEntries := orchestratorCatalogAsSkillProviderEntries(cloud)
	targetNames := map[string]struct{}{}
	for _, entry := range cloud.Skills {
		if skillPackageMatchesAlias(cloudEntries, entry.Package, packageArg) {
			targetNames[strings.TrimSpace(entry.Name)] = struct{}{}
		}
	}
	executor := e.executorSkillCatalog(ctx)
	for _, entry := range executor.Entries {
		if skillPackageMatchesAlias(executor.Entries, entry.PackageID, packageArg) {
			targetNames[strings.TrimSpace(entry.Name)] = struct{}{}
		}
	}
	for _, entry := range cloud.Skills {
		_, byName := targetNames[strings.TrimSpace(entry.Name)]
		if !byName && !skillPackageMatchesAlias(cloudEntries, entry.Package, packageArg) {
			continue
		}
		appendLocation(skillsInstallationLocation{Package: entry.Package, Resource: entry.MainResource})
	}
	for _, entry := range executor.Entries {
		_, byName := targetNames[strings.TrimSpace(entry.Name)]
		if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceExecutor || (!byName && !skillPackageMatchesAlias(executor.Entries, entry.PackageID, packageArg)) {
			continue
		}
		environmentID := strings.TrimSpace(entry.EnvironmentID)
		if environmentID == "" {
			environmentID = strings.TrimPrefix(strings.TrimSpace(entry.Authority.ID), "discovery:")
		}
		skillRoot := strings.TrimSpace(entry.SkillRoot)
		if skillRoot == "" {
			skillRoot = pathDirectory(entry.MainResource)
		}
		if environmentID == "" || skillRoot == "" {
			continue
		}
		appendLocation(skillsInstallationLocation{EnvironmentID: environmentID, SkillRoot: skillRoot})
	}
	return locations
}

func pathDirectory(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if index := strings.LastIndex(value, "/"); index > 0 {
		return value[:index]
	}
	return ""
}

func skillInstallationsFingerprint(packageArg string, source *skillsInstallationSource, locations []skillsInstallationLocation) string {
	payload, _ := json.Marshal(struct {
		Package       string                       `json:"package"`
		Source        *skillsInstallationSource    `json:"source,omitempty"`
		Installations []skillsInstallationLocation `json:"installations"`
	}{Package: packageArg, Source: source, Installations: locations})
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum[:8])
}

func parseSkillInstallationsCursor(cursor *string, fingerprint string) (int, error) {
	if cursor == nil || strings.TrimSpace(*cursor) == "" {
		return 0, nil
	}
	value := strings.TrimSpace(*cursor)
	separator := strings.LastIndex(value, ":")
	if separator < 0 || value[:separator] != fingerprint {
		return 0, tool.RespondToModel("skills.installations cursor is stale; restart from the first page")
	}
	offset, err := strconv.Atoi(value[separator+1:])
	if err != nil || offset < 0 {
		return 0, tool.RespondToModel("skills.installations cursor is invalid")
	}
	return offset, nil
}

type indexedListedSkill struct {
	index int
	skill listedSkill
}

func skillEntryResponseBounded(skill listedSkill, budget int, nextCursor *string) bool {
	response := skillsListResponse{Skills: []listedSkill{skill}}
	response.NextCursor = nextCursor
	return skillToolSerializedLen(response) <= budget
}

func skillListCursorWithBudget(value any, offset int, budget int) string {
	encoded, _ := json.Marshal(value)
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%x:%d:%d", fingerprint[:8], offset, budget)
}

func skillListLegacyCursor(value any, offset int) string {
	encoded, _ := json.Marshal(value)
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%x:%d", fingerprint[:8], offset)
}

// parseSkillListCursor accepts legacy fingerprint:offset cursors without a
// budget and new fingerprint:offset:budget cursors (Rust #40413).
func parseSkillListCursor(cursor *string, value any, toolName string) (int, *int, error) {
	if cursor == nil {
		return 0, nil, nil
	}
	raw := strings.TrimSpace(*cursor)
	canonical := raw
	var previousBudget *int
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 3:
		canonical = parts[0] + ":" + parts[1]
		budget, err := strconv.Atoi(parts[2])
		if err != nil || budget < 0 {
			return 0, nil, tool.RespondToModel(toolName + " cursor is invalid")
		}
		previousBudget = &budget
	case 2:
	default:
		return 0, nil, tool.RespondToModel(toolName + " cursor is invalid")
	}
	fingerprint, offsetText, ok := strings.Cut(canonical, ":")
	if !ok {
		return 0, nil, tool.RespondToModel(toolName + " cursor is invalid")
	}
	want := skillListLegacyCursor(value, 0)
	wantFingerprint, _, _ := strings.Cut(want, ":")
	if fingerprint != wantFingerprint {
		return 0, nil, tool.RespondToModel(toolName + " cursor is stale; restart from the first page")
	}
	offset, err := strconv.Atoi(offsetText)
	if err != nil || offset < 0 {
		return 0, nil, tool.RespondToModel(toolName + " cursor is invalid")
	}
	return offset, previousBudget, nil
}

func (e *skillsToolExecutor) executeRead(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	outcome, output, err := e.readSkillResult(ctx, invocation)
	e.recordSkillToolResult(ctx, invocation, skillReadResultMetric, outcome, map[string]string{
		"discovery_version": e.skillDiscoveryVersion(),
	})
	return output, err
}

// readSkillResult reports the bounded outcome label Rust records for every
// skills.read invocation (#59295) alongside the tool result.
func (e *skillsToolExecutor) readSkillResult(ctx context.Context, invocation *tool.Invocation) (string, *tool.Output, error) {
	outcome := "internal_error"
	var args skillsReadArgs
	if err := decodeStrictToolArgs(invocation, &args); err != nil {
		return "invalid_arguments", nil, tool.RespondToModel(err.Error())
	}
	responseByteBudget := invocation.ResponseByteBudget(maxSkillToolResponseBytes)
	authority := args.Authority
	if args.Source != nil {
		resolved, resolveErr := e.skillReadAuthorityForSource(ctx, args.Package, args.Source)
		if resolveErr != nil {
			return "invalid_arguments", nil, resolveErr
		}
		authority = resolved
	}
	if authority.Kind == "" {
		// Rust's read handler has no authority argument: it derives the source
		// from the matched catalog entry (`matching_packages`). Go accepts the
		// legacy selector but must behave the same when it is omitted.
		resolved, ok, resolveErr := e.skillReadAuthorityForPackage(ctx, args.Package)
		if resolveErr != nil {
			return "invalid_arguments", nil, tool.RespondToModel(resolveErr.Error())
		}
		resolved, ok, resolveErr = e.resolveHostSkillAuthority(ctx, args.Package, resolved, ok)
		if resolveErr != nil {
			return "invalid_arguments", nil, tool.RespondToModel(resolveErr.Error())
		}
		if !ok {
			return "source_unavailable", nil, tool.RespondToModel("skill package is not available")
		}
		authority = resolved
	}
	if err := validateSkillsToolReadAuthority(authority); err != nil {
		return "invalid_arguments", nil, err
	}
	if err := validateSkillToolHandle("package", args.Package, maxSkillToolHandleBytes); err != nil {
		return "invalid_arguments", nil, err
	}
	entry, ok, resolveErr := e.availableSkillPackage(ctx, authority, args.Package)
	if resolveErr != nil {
		return "invalid_arguments", nil, tool.RespondToModel(resolveErr.Error())
	}
	if !ok {
		return "source_unavailable", nil, tool.RespondToModel("skill package is not available from the requested authority")
	}
	resource := args.Resource
	if resource == "" {
		// Rust 69ae78291d (#38167): omitting resource reads the package's
		// SKILL.md directly without requiring a skills.list lookup.
		resource = entry.MainResource
	}
	if err := validateSkillToolHandle("resource", resource, maxSkillToolHandleBytes); err != nil {
		return "invalid_arguments", nil, err
	}
	// The requested package may be a rendered alias; validate the resource
	// against the canonical package the catalog selected (Rust #55631).
	if !skillResourceBelongsToPackage(authority, entry.Package, resource) {
		return "invalid_arguments", nil, tool.RespondToModel("skill package is not available from the requested authority")
	}
	var result skillprovider.ReadResult
	var err error
	cached := false
	if authority.Kind == "executor" && args.Cursor != nil {
		e.readMu.Lock()
		if e.read != nil && e.read.authority == authority && e.read.pkg == args.Package && e.read.result.Resource == resource {
			result = e.read.result
			cached = true
		}
		e.readMu.Unlock()
	}
	if !cached {
		// A cached continuation reuses the retained executor snapshot instead
		// of rereading the whole resource for every page.
		switch {
		case authority.Kind == "orchestrator":
			if e.cloudProvider != nil {
				result, err = e.cloudProvider.Read(ctx, skillprovider.ReadRequest{
					Authority: skillprovider.Authority{Kind: skillprovider.SourceCloud, ID: skillprovider.FrozenCloudServerName},
					PackageID: entry.Package,
					Resource:  resource,
				})
				break
			}
			var contents string
			contents, err = ReadOrchestratorSkillResource(e.mcpService, e.threadID, entry.Package, resource)
			result = skillprovider.ReadResult{Resource: resource, Contents: contents}
		case authority.Kind == "host":
			if !e.hostSkillsRead || e.providers == nil {
				err = errors.New("host skill provider is not configured")
				break
			}
			result, err = e.providers.Read(ctx, skillprovider.ReadRequest{
				Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
				PackageID: entry.HostNativePath,
				Resource:  resource,
			})
		case e.providers != nil:
			result, err = e.providers.Read(ctx, skillprovider.ReadRequest{
				Authority: skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: authority.ID},
				PackageID: entry.Package,
				Resource:  resource,
			})
		default:
			err = errors.New("executor skill provider is not configured")
		}
	}
	if err != nil {
		return "read_failed", nil, tool.RespondToModel("failed to read skill resource")
	}
	if result.Resource != resource {
		return outcome, nil, tool.Fatal("skill provider returned a different resource")
	}
	start, cursorErr := parseSkillToolCursor(args.Cursor, result.Contents, "skills.read")
	if cursorErr != nil {
		return "invalid_cursor", nil, cursorErr
	}
	if start > len(result.Contents) || !utf8.ValidString(result.Contents) || !isUTF8Boundary(result.Contents, start) {
		return "invalid_cursor", nil, tool.RespondToModel("skills.read cursor is invalid")
	}
	var skillRoot *string
	if authority.Kind == "executor" {
		if root := executorSkillRoot(entry.MainResource); root != "" {
			skillRoot = stringPtrIfNotEmpty(root)
		}
	} else if authority.Kind == "host" && entry.HostNativePath != "" {
		skillRoot = stringPtrIfNotEmpty(filepath.Dir(entry.HostNativePath))
	}
	response, pageErr := skillReadPage(result.Resource, result.Contents, skillRoot, start, responseByteBudget)
	if pageErr != nil {
		return "response_budget", nil, pageErr
	}
	if authority.Kind == "executor" && response.NextCursor != nil {
		e.readMu.Lock()
		e.read = &executorReadSnapshot{
			authority: authority,
			pkg:       args.Package,
			result:    result,
		}
		e.readMu.Unlock()
	}
	output, outputErr := skillsToolJSONOutput(invocation, response)
	if outputErr != nil {
		return outcome, nil, outputErr
	}
	// Rust #38066/#70558: a successful first-page read of a skill's main
	// resource is an implicit invocation. The step's tools report it through
	// the turn-bound sink so the originating turn keeps the attribution even
	// when Code Mode retains the tool past a later turn start.
	if args.Cursor == nil && resource == entry.MainResource {
		e.reportSkillInvocation(invocation, authority, entry)
	}
	return "success", output, nil
}

// reportSkillInvocation hands one detected implicit invocation to the
// turn-bound sink (Rust SkillAnalytics::track_skill_invocation).
func (e *skillsToolExecutor) reportSkillInvocation(invocation *tool.Invocation, authority skillsToolAuthority, entry listedSkill) {
	if e == nil || e.invocations == nil {
		return
	}
	report := SkillInvocation{
		AuthorityKind:  authority.Kind,
		AuthorityID:    authority.ID,
		PackageID:      entry.Package,
		MainResource:   entry.MainResource,
		Name:           entry.Name,
		PluginID:       entry.PluginID,
		RemotePluginID: entry.RemotePluginID,
		HostNativePath: entry.HostNativePath,
		HostScope:      entry.HostScope,
		InvokeType:     "implicit",
	}
	if invocation != nil {
		report.ModelID = stepAttributionModel(invocation)
	}
	e.invocations.RecordSkillInvocation(context.Background(), report)
}

func stepAttributionModel(invocation *tool.Invocation) string {
	if invocation == nil || invocation.StepAttribution == nil {
		return ""
	}
	return strings.TrimSpace(invocation.StepAttribution.Model)
}

func (e *skillsToolExecutor) skillDiscoveryVersion() string {
	if e != nil && e.discoveryV2 {
		return "v2"
	}
	return "v1"
}

func (e *skillsToolExecutor) recordSkillToolResult(ctx context.Context, invocation *tool.Invocation, name string, outcome string, tags map[string]string) {
	if outcome == "" {
		return
	}
	tags["outcome"] = outcome
	// Rust #70565: extensions get the metrics surface from the step context only
	// while the session's exporter is active; fall back to an explicitly supplied
	// SkillMetrics sink for hosts and tests that inject it directly.
	var invocationContext map[string]any
	if invocation != nil {
		invocationContext = invocation.Context
	}
	if metrics := ExtensionMetricsForInvocation(ctx, invocationContext); metrics != nil {
		metrics.Counter(name, 1, tags)
		return
	}
	if e == nil || e.metrics == nil {
		return
	}
	e.metrics.Counter(name, 1, tags)
}

func (e *skillsToolExecutor) skillReadAuthorityForSource(ctx context.Context, packageArg string, source *skillsInstallationSource) (skillsToolAuthority, error) {
	if source == nil {
		return skillsToolAuthority{}, nil
	}
	switch strings.TrimSpace(source.Kind) {
	case "cloud":
		return skillsToolAuthority{Kind: "orchestrator"}, nil
	case "executor":
		environmentID := strings.TrimSpace(source.EnvironmentID)
		if environmentID == "" {
			return skillsToolAuthority{}, tool.RespondToModel("environment_id is required for an executor source")
		}
		catalog := e.executorSkillCatalog(ctx)
		for _, entry := range catalog.Entries {
			if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceExecutor || !skillPackageMatchesAlias(catalog.Entries, entry.PackageID, packageArg) {
				continue
			}
			entryEnvironment := strings.TrimSpace(entry.EnvironmentID)
			if entryEnvironment == "" {
				entryEnvironment = strings.TrimPrefix(strings.TrimSpace(entry.Authority.ID), "discovery:")
			}
			if entryEnvironment == environmentID {
				return skillsToolAuthority{Kind: "executor", ID: entry.Authority.ID}, nil
			}
		}
		return skillsToolAuthority{}, tool.RespondToModel("skill package is not available from the requested environment")
	default:
		return skillsToolAuthority{}, tool.RespondToModel("source.kind must be `cloud` or `executor`")
	}
}

// skillReadAuthorityForPackage resolves the authority Rust derives from the
// matched catalog entry when skills.read omits an authority selector. Cloud
// entries win over executor entries, and a generated `cN/`/`eN/` alias keeps
// the search scoped to its own source.
func (e *skillsToolExecutor) skillReadAuthorityForPackage(ctx context.Context, packageArg string) (skillsToolAuthority, bool, error) {
	aliasSource := skillAliasSource(packageArg)
	cloud := e.orchestratorSkillCatalog()
	cloudEntries := orchestratorCatalogAsSkillProviderEntries(cloud)
	if aliasSource != "executor" {
		for _, skill := range cloud.Skills {
			if skill.Package == packageArg || skillPackageMatchesLocator(cloudEntries, skill.Package, packageArg) {
				return skillsToolAuthority{Kind: "orchestrator"}, true, nil
			}
		}
	}
	executorAllowed := aliasSource != "cloud" && aliasSource != "host"
	executor := e.executorSkillCatalog(ctx)
	if executorAllowed {
		for _, entry := range executor.Entries {
			if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceExecutor || entry.Authority.ID == "" {
				continue
			}
			if entry.PackageID == packageArg || skillPackageMatchesLocator(executor.Entries, entry.PackageID, packageArg) {
				return skillsToolAuthority{Kind: "executor", ID: entry.Authority.ID}, true, nil
			}
		}
	}
	// Rust reaches the display-name tier only for locators without a generated
	// `cN/`/`eN/` alias, and a name shared by several installations is an error:
	// taking the first would read a different environment's copy of the skill.
	if aliasSource != "" {
		return skillsToolAuthority{}, false, nil
	}
	type namedInstallation struct {
		authority skillsToolAuthority
		pkg       string
		visible   bool
	}
	named := make([]namedInstallation, 0, 1)
	seen := map[struct {
		authority skillsToolAuthority
		pkg       string
	}]bool{}
	addNamed := func(authority skillsToolAuthority, pkg string, visible bool) {
		key := struct {
			authority skillsToolAuthority
			pkg       string
		}{authority: authority, pkg: pkg}
		if seen[key] {
			if visible {
				for i := range named {
					if named[i].authority == authority && named[i].pkg == pkg {
						named[i].visible = true
					}
				}
			}
			return
		}
		seen[key] = true
		named = append(named, namedInstallation{authority: authority, pkg: pkg, visible: visible})
	}
	for _, skill := range cloud.Skills {
		// Rust #68274: reads may address an unlisted skill by its exact name.
		if skillPackageMatchesLookupName(cloudEntries, skill.Package, packageArg /*allowUnlisted*/, true) {
			addNamed(skillsToolAuthority{Kind: "orchestrator"}, skill.Package, skill.PromptVisible)
		}
	}
	for _, entry := range executor.Entries {
		if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceExecutor || entry.Authority.ID == "" {
			continue
		}
		if skillPackageMatchesLookupName(executor.Entries, entry.PackageID, packageArg /*allowUnlisted*/, true) {
			addNamed(skillsToolAuthority{Kind: "executor", ID: entry.Authority.ID}, entry.PackageID, entry.PromptVisible)
		}
	}
	if len(named) > 1 {
		// A hidden skill must not make an advertised name ambiguous.
		visible := make([]namedInstallation, 0, len(named))
		for _, installation := range named {
			if installation.visible {
				visible = append(visible, installation)
			}
		}
		if len(visible) > 0 {
			named = visible
		}
	}
	switch len(named) {
	case 0:
		return skillsToolAuthority{}, false, nil
	case 1:
		return named[0].authority, true, nil
	default:
		return skillsToolAuthority{}, false, errors.New(skillNameAmbiguousMessage)
	}
}

func (e *skillsToolExecutor) orchestratorSkillCatalog() OrchestratorSkillCatalog {
	if e == nil {
		return OrchestratorSkillCatalog{Skills: []OrchestratorSkillMetadata{}, Warnings: []string{}}
	}
	if e.catalog == nil {
		e.catalog = &orchestratorSkillCatalogCache{}
	}
	e.catalog.once.Do(func() {
		if e.cloudProvider != nil {
			catalog, err := e.cloudProvider.List(context.Background(), skillprovider.ListQuery{})
			if err != nil {
				e.catalog.catalog = OrchestratorSkillCatalog{
					Skills:   []OrchestratorSkillMetadata{},
					Warnings: []string{"orchestrator skills unavailable: " + err.Error()},
				}
				return
			}
			e.catalog.catalog = OrchestratorSkillCatalogFromProviderCatalog(catalog)
			return
		}
		catalog, err := LoadOrchestratorSkillCatalog(e.mcpService, e.threadID)
		if err != nil {
			catalog.Warnings = append(catalog.Warnings, "orchestrator skills unavailable: "+err.Error())
		}
		e.catalog.catalog = catalog
	})
	return cloneOrchestratorSkillCatalog(e.catalog.catalog)
}

// OrchestratorSkillCatalogFromProviderCatalog adapts a native cloud provider
// catalog to the orchestrator shape the skills tool and prompt renderer use.
// Disabled entries are omitted; hidden entries stay listed for skills.read.
func OrchestratorSkillCatalogFromProviderCatalog(catalog skillprovider.Catalog) OrchestratorSkillCatalog {
	out := OrchestratorSkillCatalog{
		Skills:   make([]OrchestratorSkillMetadata, 0, len(catalog.Entries)),
		Warnings: append([]string(nil), catalog.Warnings...),
	}
	for _, entry := range catalog.Entries {
		if !entry.Enabled {
			continue
		}
		out.Skills = append(out.Skills, OrchestratorSkillMetadata{
			Package:        entry.PackageID,
			Name:           entry.Name,
			Description:    entry.Description,
			MainResource:   entry.MainResource,
			PluginID:       entry.PluginID,
			RemotePluginID: entry.RemotePluginID,
			AliasRoot:      entry.AliasRoot,
			PromptVisible:  entry.PromptVisible,
		})
	}
	return out
}

func LoadOrchestratorSkillCatalog(service *mcp.MCPService, threadID string) (OrchestratorSkillCatalog, error) {
	out := OrchestratorSkillCatalog{Skills: []OrchestratorSkillMetadata{}, Warnings: []string{}}
	if service == nil {
		return out, nil
	}
	status := service.ListStatus(&mcp.MCPListServerStatusParams{
		ThreadID: stringPtrIfNotEmpty(threadID),
		Detail:   &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailFull},
	})
	for _, server := range status.Data {
		if server.Name != mcp.RuntimeCodexAppsMCPServerName && server.Server.Name != mcp.RuntimeCodexAppsMCPServerName {
			continue
		}
		if server.State == mcp.MCPServerFailed && server.Error != nil {
			return out, fmt.Errorf("failed to list orchestrator skill resources: %s", strings.TrimSpace(*server.Error))
		}
		skipped := 0
		seen := 0
		truncated := false
		for _, resource := range server.Resources {
			if resource.MimeType != orchestratorSkillMimeType {
				continue
			}
			if seen >= 100 {
				truncated = true
				break
			}
			seen++
			entry, ok := orchestratorSkillMetadataFromResource(resource)
			if !ok {
				skipped++
				continue
			}
			out.Skills = append(out.Skills, entry)
		}
		if truncated {
			out.Warnings = append(out.Warnings, "Orchestrator skill discovery was truncated at 100 skills or 10 resource pages.")
		}
		if skipped > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("Skipped %d malformed orchestrator skill resources.", skipped))
		}
	}
	return out, nil
}

func (e *skillsToolExecutor) orchestratorSkillPackageAvailable(pkg string) bool {
	catalog := e.orchestratorSkillCatalog()
	for _, skill := range catalog.Skills {
		if skill.Package == pkg {
			return true
		}
	}
	return false
}

func (e *skillsToolExecutor) executorSkillCatalog(ctx context.Context) skillprovider.Catalog {
	if e == nil || e.providers == nil {
		return skillprovider.Catalog{}
	}
	if e.executor == nil {
		e.executor = &executorSkillCatalogCache{}
	}
	catalog := e.providers.ListKind(ctx, skillprovider.SourceExecutor, skillprovider.ListQuery{})
	e.executor.mu.Lock()
	e.executor.catalog = catalog
	e.executor.mu.Unlock()
	// The provider owns per-root caching. Returning this request's catalog keeps
	// overlapping steps from reading a different step's selected roots (Rust
	// #50050).
	return cloneSkillProviderCatalog(catalog)
}

func cloneSkillProviderCatalog(catalog skillprovider.Catalog) skillprovider.Catalog {
	out := skillprovider.Catalog{Warnings: append([]string(nil), catalog.Warnings...)}
	out.Entries = make([]skillprovider.CatalogEntry, len(catalog.Entries))
	for i := range catalog.Entries {
		out.Entries[i] = catalog.Entries[i]
		out.Entries[i].Dependencies = append([]skillprovider.ToolDependency(nil), catalog.Entries[i].Dependencies...)
	}
	return out
}

func (e *skillsToolExecutor) listedSkills(ctx context.Context, kind string) ([]listedSkill, []string) {
	if kind == "orchestrator" {
		catalog := e.orchestratorSkillCatalog()
		listed := make([]listedSkill, 0, len(catalog.Skills))
		for _, skill := range catalog.Skills {
			if !skill.PromptVisible {
				continue
			}
			listed = append(listed, listedSkill{
				Authority: skillsToolAuthority{Kind: "orchestrator"}, Package: skill.Package,
				Name: skill.Name, Description: skill.Description, MainResource: skill.MainResource,
				PluginID: skill.PluginID, RemotePluginID: skill.RemotePluginID,
			})
		}
		return listed, catalog.Warnings
	}
	if kind == "host" {
		catalog := e.hostSkillCatalog(ctx)
		qualified := e.hostQualifiedNames(ctx, catalog.Entries)
		listed := make([]listedSkill, 0, len(catalog.Entries))
		for _, entry := range catalog.Entries {
			if !entry.Enabled || !entry.PromptVisible || entry.Authority.Kind != skillprovider.SourceHost {
				continue
			}
			handle := hostSkillReadLocator(entry)
			if qualified[entry.Name] {
				handle = hostSkillQualifiedReadLocator(entry)
			}
			listed = append(listed, listedSkill{
				Authority: skillsToolAuthority{Kind: "host"}, Package: handle,
				Name:         truncateUTF8Bytes(entry.Name, maxHostSkillNameBytes),
				Description:  truncateCatalogSkillDescription(entry.Description),
				MainResource: "SKILL.md", PluginID: entry.PluginID, RemotePluginID: entry.RemotePluginID,
				HostNativePath: entry.PackageID, HostScope: entry.HostScope, PromptVisible: entry.PromptVisible,
			})
		}
		return listed, nil
	}
	catalog := e.executorSkillCatalog(ctx)
	listed := make([]listedSkill, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		if !entry.Enabled || !entry.PromptVisible || entry.Authority.Kind != skillprovider.SourceExecutor {
			continue
		}
		if !isBoundedSkillToolHandle(entry.Authority.ID, maxSkillToolHandleBytes) || !isBoundedSkillToolHandle(entry.PackageID, maxSkillToolHandleBytes) || !isBoundedSkillToolHandle(entry.MainResource, maxSkillToolHandleBytes) {
			continue
		}
		listed = append(listed, listedSkill{
			Authority: skillsToolAuthority{Kind: "executor", ID: entry.Authority.ID}, Package: entry.PackageID,
			Name:        truncateUTF8Bytes(entry.Name, maxOrchestratorQualifiedNameChars),
			Description: truncateCatalogSkillDescription(entry.Description), MainResource: entry.MainResource,
			PluginID: entry.PluginID, RemotePluginID: entry.RemotePluginID,
		})
	}
	return listed, catalog.Warnings
}

// skillNameAmbiguousMessage is Rust's ambiguity error: a display name that
// resolves to more than one catalog entry must name the package instead of
// silently picking the first match.
const skillNameAmbiguousMessage = "skill name is ambiguous; use skills.list and pass the package for the intended skill"

// availableSkillPackage resolves the package (or alias, or model-visible display
// name) a `skills.read` call asked for, mirroring Rust #59954's
// `matching_packages` order: the exact package locator wins, a `skill://`
// locator never falls through to looser matching, and a display name that
// matches several entries is reported as ambiguous.
func (e *skillsToolExecutor) availableSkillPackage(ctx context.Context, authority skillsToolAuthority, pkg string) (listedSkill, bool, error) {
	aliasSource := skillAliasSource(pkg)
	if aliasSource == "cloud" && authority.Kind != "orchestrator" {
		return listedSkill{}, false, nil
	}
	if authority.Kind == "host" {
		return e.availableHostSkillPackage(ctx, pkg)
	}
	if aliasSource == "executor" && authority.Kind != "executor" {
		return listedSkill{}, false, nil
	}
	candidates := make([]listedSkill, 0, 8)
	var entries []skillprovider.CatalogEntry
	if authority.Kind == "executor" {
		catalog := e.executorSkillCatalog(ctx)
		entries = catalog.Entries
		for _, entry := range catalog.Entries {
			if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceExecutor || entry.Authority.ID != authority.ID {
				continue
			}
			candidates = append(candidates, listedSkill{
				Authority:      authority,
				Package:        entry.PackageID,
				Name:           truncateUTF8Bytes(entry.Name, maxOrchestratorQualifiedNameChars),
				Description:    entry.Description,
				MainResource:   entry.MainResource,
				PluginID:       entry.PluginID,
				RemotePluginID: entry.RemotePluginID,
			})
		}
	} else {
		catalog := e.orchestratorSkillCatalog()
		entries = orchestratorCatalogAsSkillProviderEntries(catalog)
		for _, skill := range catalog.Skills {
			candidates = append(candidates, listedSkill{
				Authority:      skillsToolAuthority{Kind: "orchestrator"},
				Package:        skill.Package,
				Name:           truncateUTF8Bytes(skill.Name, maxOrchestratorQualifiedNameChars),
				Description:    truncateCatalogSkillDescription(skill.Description),
				MainResource:   skill.MainResource,
				PluginID:       skill.PluginID,
				RemotePluginID: skill.RemotePluginID,
			})
		}
	}
	return resolveListedSkill(candidates, entries, pkg /*allowUnlisted*/, true)
}

// resolveListedSkill applies Rust #59954's three-level resolution to the
// candidates one authority exposes: the exact package locator, then a
// `skill://` short-circuit, then the short alias or model-visible display name.
// Several distinct entries matching one name are reported as ambiguous instead
// of silently resolving to the first.
//
// Rust #68274: a read may also address an enabled but unlisted skill by its
// exact name, and a hidden match never makes a name the prompt or skills.list
// advertised ambiguous.
func resolveListedSkill(candidates []listedSkill, entries []skillprovider.CatalogEntry, pkg string, allowUnlisted bool) (listedSkill, bool, error) {
	for _, candidate := range candidates {
		if candidate.Package != "" && candidate.Package == pkg {
			return candidate, true, nil
		}
	}
	if strings.HasPrefix(pkg, "skill://") {
		return listedSkill{}, false, nil
	}
	// Locator aliases keep the catalog order: Rust only treats the display-name
	// tier as ambiguous, and a generated `cN/`/`eN/` locator never reaches it.
	for _, candidate := range candidates {
		if skillPackageMatchesLocator(entries, candidate.Package, pkg) {
			return candidate, true, nil
		}
	}
	if skillAliasSource(pkg) != "" {
		return listedSkill{}, false, nil
	}
	matches := make([]listedSkill, 0, 1)
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if !skillPackageMatchesLookupName(entries, candidate.Package, pkg, allowUnlisted) {
			continue
		}
		key := candidate.Authority.Kind + "\x00" + candidate.Authority.ID + "\x00" + candidate.Package
		if seen[key] {
			continue
		}
		seen[key] = true
		matches = append(matches, candidate)
	}
	if len(matches) > 1 {
		visible := make([]listedSkill, 0, len(matches))
		for _, match := range matches {
			if skillEntryPromptVisible(entries, match) {
				visible = append(visible, match)
			}
		}
		if len(visible) > 0 {
			matches = visible
		}
	}
	switch len(matches) {
	case 0:
		return listedSkill{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return listedSkill{}, false, errors.New(skillNameAmbiguousMessage)
	}
}

// skillPackageMatchesAlias accepts the complete package locator or the short
// alias rendered in the skills catalog under metadata pressure
// (Rust #38261). Aliases are derived from the leading URI segments and are
// stable for a single authority/kind list.
func skillPackageMatchesAlias(entries []skillprovider.CatalogEntry, packageID string, candidate string) bool {
	return skillPackageMatchesLocator(entries, packageID, candidate) ||
		skillPackageMatchesListedName(entries, packageID, candidate)
}

// skillPackageMatchesLocator accepts the complete package locator or the short
// alias rendered in the skills catalog under metadata pressure (Rust #38261).
// It intentionally excludes the display name: Rust orders that as its own tier,
// which is the only one where several installations are an error.
func skillPackageMatchesLocator(entries []skillprovider.CatalogEntry, packageID string, candidate string) bool {
	if packageID == "" || candidate == "" {
		return false
	}
	if packageID == candidate {
		return true
	}
	visible := make([]skillprovider.CatalogEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Enabled && entry.PromptVisible {
			visible = append(visible, entry)
		}
	}
	roots := skillAliasRoots(visible)
	prefix := skillAliasPrefixExecutor
	for _, entry := range visible {
		if entry.Authority.Kind == skillprovider.SourceOrchestrator {
			prefix = skillAliasPrefixCloud
			break
		}
	}
	return skillShortPackageLocator(packageID, roots, prefix) == candidate
}

// skillPackageMatchesListedName resolves the model-visible display name, which
// is the exact name `skills.list` returned — possibly truncated to
// MAX_SKILL_NAME_BYTES on a character boundary. Reusing the listing truncation
// keeps "the name list showed" and "the name read accepts" the same string.
func skillPackageMatchesListedName(entries []skillprovider.CatalogEntry, packageID string, candidate string) bool {
	if packageID == "" || candidate == "" {
		return false
	}
	for _, entry := range entries {
		if entry.Enabled && entry.PromptVisible && entry.PackageID == packageID &&
			skillListedNameMatches(entry.Name, candidate) {
			return true
		}
	}
	return false
}

// skillPackageMatchesLookupName resolves a name for one tool surface: reads
// accept the exact name of an enabled-but-unlisted skill, while every lookup
// only accepts the listed (possibly truncated) form of a prompt-visible skill
// (Rust #68274).
func skillPackageMatchesLookupName(entries []skillprovider.CatalogEntry, packageID string, candidate string, allowUnlisted bool) bool {
	if !allowUnlisted {
		return skillPackageMatchesListedName(entries, packageID, candidate)
	}
	candidate = strings.TrimSpace(candidate)
	if packageID == "" || candidate == "" {
		return false
	}
	for _, entry := range entries {
		if !entry.Enabled || entry.PackageID != packageID {
			continue
		}
		if entry.Name == candidate {
			return true
		}
		if entry.PromptVisible && skillListedNameMatches(entry.Name, candidate) {
			return true
		}
	}
	return false
}

// skillEntryPromptVisible reports whether the catalog still advertises the
// entry a candidate resolved to.
func skillEntryPromptVisible(entries []skillprovider.CatalogEntry, candidate listedSkill) bool {
	for _, entry := range entries {
		if !entry.Enabled || entry.PackageID != candidate.Package {
			continue
		}
		if string(entry.Authority.Kind) != candidate.Authority.Kind || entry.Authority.ID != candidate.Authority.ID {
			continue
		}
		if entry.PromptVisible {
			return true
		}
	}
	return false
}

// skillListedNameMatches accepts the complete display name or its listed form.
func skillListedNameMatches(name string, candidate string) bool {
	name = strings.TrimSpace(name)
	if name == "" || candidate == "" {
		return false
	}
	if name == candidate {
		return true
	}
	return truncateUTF8Bytes(name, maxOrchestratorQualifiedNameChars) == candidate
}

const (
	// Alias source prefixes are shared by generated locators and parser
	// selection (Rust #55303).
	skillAliasPrefixCloud    = "c"
	skillAliasPrefixExecutor = "e"
	skillAliasPrefixHost     = "r"
)

// skillAliasSource recognizes a generated package locator's source from its
// `cN/`, `eN/`, or `rN/` root. Malformed roots (missing suffix, leading zeros,
// overflow, non-ASCII digits) are not aliases and keep the legacy search order.
func skillAliasSource(locator string) string {
	root, suffix, ok := strings.Cut(strings.TrimSpace(locator), "/")
	if !ok || suffix == "" || len(root) < 2 {
		return ""
	}
	prefix := root[:1]
	digits := root[1:]
	if len(digits) > 1 && digits[0] == '0' {
		return ""
	}
	for index := 0; index < len(digits); index++ {
		if digits[index] < '0' || digits[index] > '9' {
			return ""
		}
	}
	if _, err := strconv.ParseUint(digits, 10, 64); err != nil {
		return ""
	}
	switch prefix {
	case skillAliasPrefixCloud:
		return "cloud"
	case skillAliasPrefixExecutor:
		return "executor"
	case skillAliasPrefixHost:
		return "host"
	default:
		return ""
	}
}

func skillAliasRoots(entries []skillprovider.CatalogEntry) []string {
	seen := map[string]bool{}
	roots := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.PackageID == "" {
			continue
		}
		root := strings.TrimSpace(entry.AliasRoot)
		if root == "" {
			root = extensionSkillAliasRoot(entry.PackageID)
		}
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		roots = append(roots, root)
	}
	return roots
}

func skillShortPackageLocator(packageID string, roots []string, prefix string) string {
	for index, root := range roots {
		rootPrefix := strings.TrimSuffix(root, "/")
		relative, ok := strings.CutPrefix(packageID, rootPrefix)
		if !ok || relative == "" || !strings.HasPrefix(relative, "/") {
			continue
		}
		relative = strings.TrimPrefix(relative, "/")
		return fmt.Sprintf("%s%d/%s", prefix, index, relative)
	}
	return ""
}

func extensionSkillAliasRoot(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	scheme := ""
	trimmed := path
	if index := strings.Index(trimmed, "://"); index >= 0 {
		scheme = trimmed[:index+3]
		trimmed = trimmed[index+3:]
		if strings.HasPrefix(trimmed, "/") {
			scheme += "/"
			trimmed = strings.TrimLeft(trimmed, "/")
		}
	}
	segments := strings.Split(trimmed, "/")
	if len(segments) < 3 {
		return ""
	}
	return scheme + segments[0] + "/" + segments[1]
}

func orchestratorCatalogAsSkillProviderEntries(catalog OrchestratorSkillCatalog) []skillprovider.CatalogEntry {
	entries := make([]skillprovider.CatalogEntry, 0, len(catalog.Skills))
	for _, skill := range catalog.Skills {
		entries = append(entries, skillprovider.CatalogEntry{
			PackageID:      skill.Package,
			Authority:      skillprovider.Authority{Kind: skillprovider.SourceOrchestrator},
			Name:           skill.Name,
			AliasRoot:      skill.AliasRoot,
			PluginID:       skill.PluginID,
			RemotePluginID: skill.RemotePluginID,
			Enabled:        true,
			// Rust #68274: a cloud snapshot may keep an enabled skill unlisted.
			PromptVisible: skill.PromptVisible,
			MainResource:  skill.MainResource,
		})
	}
	return entries
}

func executorSkillRoot(mainResource string) string {
	mainResource = strings.TrimSpace(mainResource)
	if mainResource == "" {
		return ""
	}
	if index := strings.LastIndex(mainResource, "/"); index >= 0 {
		return strings.TrimRight(mainResource[:index], "/")
	}
	return mainResource
}

func ReadOrchestratorSkillResource(service *mcp.MCPService, threadID string, pkg string, resource string) (string, error) {
	if service == nil {
		return "", errors.New("session MCP resource client is not configured")
	}
	if !orchestratorResourceBelongsToPackage(pkg, resource) {
		return "", errors.New("orchestrator skill resource does not match its package")
	}
	response, err := service.ReadResource(&mcp.MCPResourceReadParams{
		ThreadID: stringPtrIfNotEmpty(threadID),
		Server:   mcp.RuntimeCodexAppsMCPServerName,
		URI:      resource,
	})
	if err != nil {
		return "", fmt.Errorf("failed to read orchestrator skill resource %s: %w", resource, err)
	}
	contents, ok := matchingOrchestratorSkillText(response, resource)
	if !ok {
		return "", fmt.Errorf("orchestrator skill resource %s did not return matching text contents", resource)
	}
	if len(contents) > maxOrchestratorSkillResourceBytes {
		return "", fmt.Errorf("orchestrator skill resource %s exceeds the %d-byte read limit", resource, maxOrchestratorSkillResourceBytes)
	}
	return contents, nil
}

func orchestratorSkillMetadataFromResource(resource mcp.MCPResource) (OrchestratorSkillMetadata, bool) {
	entry, ok := listedSkillFromOrchestratorResource(resource)
	if !ok {
		return OrchestratorSkillMetadata{}, false
	}
	return OrchestratorSkillMetadata{
		Package:        entry.Package,
		Name:           entry.Name,
		Description:    entry.Description,
		MainResource:   entry.MainResource,
		PluginID:       entry.PluginID,
		RemotePluginID: entry.RemotePluginID,
		PromptVisible:  true,
	}, true
}

func cloneOrchestratorSkillCatalog(catalog OrchestratorSkillCatalog) OrchestratorSkillCatalog {
	return OrchestratorSkillCatalog{
		Skills:   append([]OrchestratorSkillMetadata(nil), catalog.Skills...),
		Warnings: append([]string(nil), catalog.Warnings...),
	}
}

func listedSkillFromOrchestratorResource(resource mcp.MCPResource) (listedSkill, bool) {
	uri, ok := validatedOrchestratorSkillURI(resource.URI, maxOrchestratorSkillPackageURIChars)
	if !ok {
		return listedSkill{}, false
	}
	meta := skillResourceMetaMap(resource.Meta)
	skillName, ok := normalizedOrchestratorSkillLabel(metaString(meta, "skill_name"), maxOrchestratorSkillNameChars)
	if !ok {
		return listedSkill{}, false
	}
	name := skillName
	if metaString(meta, "source") != "user" {
		pluginName, ok := normalizedOrchestratorSkillLabel(metaString(meta, "plugin_name"), maxOrchestratorSkillNameChars)
		if !ok {
			return listedSkill{}, false
		}
		name = pluginName + ":" + skillName
		if utf8.RuneCountInString(name) > maxOrchestratorQualifiedNameChars {
			return listedSkill{}, false
		}
	}
	description, ok := normalizedOrchestratorSkillDescription(resource.Description)
	if !ok {
		return listedSkill{}, false
	}
	mainResource := strings.TrimRight(uri, "/") + "/SKILL.md"
	if !isBoundedSkillToolHandle(uri, maxSkillToolHandleBytes) || !isBoundedSkillToolHandle(mainResource, maxSkillToolHandleBytes) {
		return listedSkill{}, false
	}
	return listedSkill{
		Authority:    skillsToolAuthority{Kind: "orchestrator"},
		Package:      uri,
		Name:         name,
		Description:  truncateCatalogSkillDescription(description),
		MainResource: mainResource,
		PluginID:     strings.TrimSpace(metaString(meta, "plugin_id")),
	}, true
}

func matchingOrchestratorSkillText(response *mcp.MCPResourceReadResponse, resource string) (string, bool) {
	if response == nil {
		return "", false
	}
	for _, content := range response.Contents {
		if content.URI == resource && content.Blob == "" {
			return content.Text, true
		}
	}
	return "", false
}

func validateSkillsToolReadAuthority(authority skillsToolAuthority) error {
	switch authority.Kind {
	case "orchestrator":
		if authority.ID != "" {
			return tool.RespondToModel("unknown field `id`")
		}
	case "executor":
		if err := validateSkillToolHandle("authority.id", authority.ID, maxSkillToolHandleBytes); err != nil {
			return err
		}
	case "host":
		if authority.ID != "" {
			return tool.RespondToModel("unknown field `id`")
		}
	default:
		return tool.RespondToModel("unknown variant `" + authority.Kind + "`, expected `orchestrator` or `executor`")
	}
	return nil
}

func skillResourceBelongsToPackage(authority skillsToolAuthority, pkg string, resource string) bool {
	if authority.Kind == "host" {
		return validHostSkillRelativePath(resource)
	}
	if authority.Kind == "orchestrator" {
		return orchestratorResourceBelongsToPackage(pkg, resource)
	}
	packageURI, ok := validatedExecutorSkillURI(pkg, authority.ID)
	if !ok {
		return false
	}
	resourceURI, ok := validatedExecutorSkillURI(resource, authority.ID)
	if !ok {
		return false
	}
	prefix := strings.TrimRight(packageURI, "/") + "/"
	relative := strings.TrimPrefix(resourceURI, prefix)
	if relative == resourceURI || relative == "" {
		return false
	}
	for _, segment := range strings.Split(relative, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func validatedExecutorSkillURI(raw string, authorityID string) (string, bool) {
	if !isBoundedSkillToolHandle(raw, maxSkillToolHandleBytes) || strings.TrimSpace(authorityID) == "" {
		return "", false
	}
	prefix := "skill://" + authorityID + "/"
	if !strings.HasPrefix(raw, prefix) || strings.ContainsAny(raw, "?#") {
		return "", false
	}
	segments := strings.Split(strings.TrimPrefix(raw, prefix), "/")
	if len(segments) == 0 {
		return "", false
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	return raw, true
}

func skillToolFingerprint(value any) string {
	encoded, _ := json.Marshal(value)
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", fingerprint[:8])
}

func skillToolCursor(value any, offset int) string {
	return fmt.Sprintf("%s:%d", skillToolFingerprint(value), offset)
}

func parseSkillToolCursor(cursor *string, value any, toolName string) (int, error) {
	if cursor == nil {
		return 0, nil
	}
	raw := strings.TrimSpace(*cursor)
	fingerprint, offsetText, ok := strings.Cut(raw, ":")
	if !ok {
		return 0, tool.RespondToModel(toolName + " cursor is invalid")
	}
	want := skillToolCursor(value, 0)
	wantFingerprint, _, _ := strings.Cut(want, ":")
	if fingerprint != wantFingerprint {
		return 0, tool.RespondToModel(toolName + " cursor is stale; restart from the first page")
	}
	var offset int
	if _, err := fmt.Sscanf(offsetText, "%d", &offset); err != nil || offset < 0 {
		return 0, tool.RespondToModel(toolName + " cursor is invalid")
	}
	return offset, nil
}

func skillToolSerializedLen(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return maxSkillToolResponseBytes + 1
	}
	return len(encoded)
}

func skillReadPage(resource string, contents string, skillRoot *string, start int, maxResponseBytes int) (skillsReadResponse, error) {
	complete := skillsReadResponse{Resource: resource, Contents: contents[start:], SkillRoot: cloneStringPtr(skillRoot)}
	if skillToolSerializedLen(complete) <= maxResponseBytes {
		return complete, nil
	}
	// Rust #70550: only the cursor offset changes between candidate pages, so
	// fingerprint the resource once instead of for every binary-search step.
	fingerprint := skillToolFingerprint(contents)
	lower := start
	upper := len(contents)
	var best *skillsReadResponse
	for lower < upper {
		end := lower + (upper-lower+1)/2
		for end > lower && !isUTF8Boundary(contents, end) {
			end--
		}
		if end == lower {
			break
		}
		cursor := fmt.Sprintf("%s:%d", fingerprint, end)
		candidate := skillsReadResponse{Resource: resource, Contents: contents[start:end], SkillRoot: cloneStringPtr(skillRoot), NextCursor: &cursor}
		if skillToolSerializedLen(candidate) <= maxResponseBytes {
			lower = end
			best = &candidate
		} else {
			upper = end - 1
			for upper > lower && !isUTF8Boundary(contents, upper) {
				upper--
			}
		}
	}
	if best != nil {
		return *best, nil
	}
	return skillsReadResponse{}, tool.RespondToModel("skills.read response budget leaves no room for contents")
}

func isUTF8Boundary(value string, offset int) bool {
	return offset == 0 || offset == len(value) || offset > 0 && offset < len(value) && utf8.RuneStart(value[offset])
}

func validateSkillToolHandle(name string, value string, maxBytes int) error {
	if isBoundedSkillToolHandle(value, maxBytes) {
		return nil
	}
	return tool.RespondToModel(fmt.Sprintf("%s must be non-empty, contain no control characters, and be at most %d bytes", name, maxBytes))
}

func isBoundedSkillToolHandle(value string, maxBytes int) bool {
	if value == "" || len(value) > maxBytes {
		return false
	}
	for _, ch := range value {
		if unicode.IsControl(ch) {
			return false
		}
	}
	return true
}

func boundedSkillToolWarnings(warnings []string) []string {
	out := make([]string, 0, maxSkillToolWarnings)
	for _, warning := range warnings {
		if len(out) >= maxSkillToolWarnings {
			break
		}
		out = append(out, truncateUTF8Bytes(warning, maxSkillToolWarningBytes))
	}
	return out
}

func truncateCatalogSkillDescription(description string) string {
	runes := []rune(description)
	if len(runes) <= maxCatalogSkillDescriptionChars {
		return description
	}
	prefixChars := maxCatalogSkillDescriptionChars - len([]rune(skillDescriptionTruncatedSuffix))
	if prefixChars < 0 {
		prefixChars = 0
	}
	return string(runes[:prefixChars]) + skillDescriptionTruncatedSuffix
}

func truncateUTF8Bytes(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	for maxBytes > 0 && !utf8.RuneStart(value[maxBytes]) {
		maxBytes--
	}
	return value[:maxBytes]
}

func skillResourceMetaMap(value any) map[string]any {
	if value == nil {
		return nil
	}
	if meta, ok := value.(map[string]any); ok {
		return meta
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	value, _ := meta[key].(string)
	return value
}

func normalizedOrchestratorSkillLabel(value string, maxChars int) (string, bool) {
	value, ok := normalizedOrchestratorSingleLine(value, maxChars)
	if !ok || value == "" {
		return "", false
	}
	if strings.ContainsAny(value, "&<>") {
		return "", false
	}
	return value, true
}

func normalizedOrchestratorSkillDescription(value string) (string, bool) {
	value = strings.Join(strings.Fields(value), " ")
	for _, ch := range value {
		if unicode.IsControl(ch) {
			return "", false
		}
	}
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(value), true
}

func normalizedOrchestratorSingleLine(value string, maxChars int) (string, bool) {
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) > maxChars {
		return "", false
	}
	for _, ch := range value {
		if unicode.IsControl(ch) {
			return "", false
		}
	}
	return value, true
}

func validatedOrchestratorSkillURI(raw string, maxChars int) (string, bool) {
	if utf8.RuneCountInString(raw) > maxChars {
		return "", false
	}
	for _, ch := range raw {
		if unicode.IsControl(ch) || unicode.IsSpace(ch) || ch == '<' || ch == '>' {
			return "", false
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil {
		return "", false
	}
	if parsed.Scheme != "skill" || parsed.String() != raw || parsed.Host == "" || parsed.User != nil || parsed.Port() != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	segments := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	if len(segments) == 0 {
		return "", false
	}
	for _, segment := range segments {
		if segment == "" {
			return "", false
		}
	}
	return raw, true
}

func orchestratorResourceBelongsToPackage(pkg string, resource string) bool {
	packageURI, ok := validatedOrchestratorSkillURI(pkg, maxOrchestratorSkillPackageURIChars)
	if !ok {
		return false
	}
	resourceURI, ok := validatedOrchestratorSkillURI(resource, maxOrchestratorSkillResourceURIChars)
	if !ok {
		return false
	}
	packageURL, _ := url.Parse(packageURI)
	resourceURL, _ := url.Parse(resourceURI)
	if packageURL.Scheme != resourceURL.Scheme || packageURL.Host != resourceURL.Host {
		return false
	}
	packageSegments := strings.Split(strings.TrimPrefix(packageURL.Path, "/"), "/")
	resourceSegments := strings.Split(strings.TrimPrefix(resourceURL.Path, "/"), "/")
	if len(resourceSegments) <= len(packageSegments) {
		return false
	}
	for i := range packageSegments {
		if packageSegments[i] != resourceSegments[i] {
			return false
		}
	}
	return true
}

// decodeStrictToolArgs delegates to the shared deny-unknown-fields decoder so
// every Rust `deny_unknown_fields` argument struct decodes identically across
// tool families.
func decodeStrictToolArgs(invocation *tool.Invocation, target any) error {
	return invocation.DecodeStrictArguments(target)
}

func skillsToolJSONOutput(invocation *tool.Invocation, value any) (*tool.Output, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, tool.Fatal("failed to serialize skills." + invocation.ToolName.Name + " output")
	}
	return &tool.Output{
		CallID:   invocation.CallID,
		ToolName: invocation.ToolName,
		Success:  true,
		Body:     string(body),
		Data: map[string]any{
			"content_items": []any{map[string]any{"type": "input_text", "text": string(body)}},
		},
	}, nil
}

func skillsToolInputSchema(name string) map[string]any {
	authoritySelector := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []string{"orchestrator", "executor", "host"}},
		},
		"required": []string{"kind"},
	}
	properties := map[string]any{"authority": authoritySelector, "plugin": map[string]any{"type": "string"}, "cursor": map[string]any{"type": "string"}}
	required := []string{"authority"}
	if name == skillsToolInstallationsName {
		properties = map[string]any{
			"package": map[string]any{"type": "string"},
			"source": map[string]any{
				"oneOf": []any{
					map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "cloud"}}, "required": []string{"kind"}},
					map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "executor"}, "environment_id": map[string]any{"type": "string"}}, "required": []string{"kind", "environment_id"}},
				},
			},
			"cursor": map[string]any{"type": "string"},
		}
		return map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           properties,
			"required":             []string{"package"},
		}
	}
	if name == skillsToolReadName {
		properties["authority"] = map[string]any{
			"oneOf": []any{
				map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "orchestrator"}}, "required": []string{"kind"}},
				map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "executor"}, "id": map[string]any{"type": "string"}}, "required": []string{"kind", "id"}},
				map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "host"}}, "required": []string{"kind"}},
			},
		}
		properties["package"] = map[string]any{"type": "string"}
		properties["resource"] = map[string]any{"type": "string"}
		properties["source"] = map[string]any{
			"oneOf": []any{
				map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "cloud"}}, "required": []string{"kind"}},
				map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"const": "executor"}, "environment_id": map[string]any{"type": "string"}}, "required": []string{"kind", "environment_id"}},
			},
		}
		required = []string{"package"}
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             required,
	}
}

func stringPtrIfNotEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
