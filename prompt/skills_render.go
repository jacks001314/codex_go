package prompt

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	DefaultSkillMetadataCharBudget       = 8000
	SkillMetadataContextWindowPercent    = 2
	MaxDefaultContextSkillDescriptionLen = 1024
	SkillDescriptionTruncatedSuffix      = "..."

	SkillsInstructionsOpenTag    = "<skills_instructions>"
	SkillsInstructionsCloseTag   = "</skills_instructions>"
	SkillsIntroWithAbsolutePaths = "A skill is a set of instructions provided through a `SKILL.md` source. Below is the list of skills that can be used. Each entry includes a name, description, and source locator. `file` locators are on the host filesystem, `executor package` locators are owned by their execution environment, `orchestrator package` locators are opaque package identifiers, and `custom resource` locators use their provider's access mechanism."
	SkillsIntroWithAliases       = "A skill is a set of local instructions to follow that is stored in a `SKILL.md` file. Below is the list of skills that can be used. Each entry includes a name, description, and a short path that can be expanded into an absolute path using the skill roots table."
	SkillsIntroWithCompactPaths  = "For `name [r0]` or `plugin:name [r0]`, read `r0/name/SKILL.md`. For `file` entries, use the listed path. Expand each root alias using the skill roots table."
)

var SkillsHowToUseWithAbsolutePaths = strings.Join([]string{
	"- Discovery: The list above is the skills available in this session (name + description + source locator). `file` entries live on the host filesystem, `executor package` and `orchestrator package` entries are accessed directly through `skills.read`, and `custom resource` entries use their provider's access mechanism.",
	"- Trigger rules: If the user names a skill (with `$SkillName` or plain text) OR the task clearly matches a skill's description shown above, you must use that skill for that turn. Multiple mentions mean use them all. Do not carry skills across turns unless re-mentioned.",
	"- Missing/blocked: If a named skill isn't in the list or its source can't be read, say so briefly and continue with the best fallback.",
	"- How to use a skill (progressive disclosure):",
	"  1) After deciding to use a skill, the main agent must read its `SKILL.md` completely before taking task actions. For a `file` entry, open the listed path. For an `executor package` or `orchestrator package`, pass the listed locator directly to `skills.read` as `package`; root aliases are resolved automatically. Omit `resource` to read `SKILL.md` directly without calling `skills.list`. If a read is paginated, follow `next_cursor` until EOF.",
	"  2) When `SKILL.md` references another resource, use the same access mechanism. For executor and orchestrator skills, pass the complete package-contained resource identifier with the same package to `skills.read`; do not treat `skill://` identifiers as filesystem paths.",
	"  3) If `SKILL.md` points to extra folders such as `references/`, use its routing instructions to identify the resources required for the task. The main agent must read each required instruction or reference file itself before acting on it. Do not delegate reading, summarizing, or interpreting skill instructions to a subagent. Subagents may still perform task work when the selected skill allows it.",
	"  4) For filesystem-backed skills, prefer running or patching provided scripts instead of retyping large code blocks. For executor and orchestrator skills, use `skills.read` and the available tools; do not invent a local path.",
	"  5) Reuse provided assets or templates through the same source access mechanism instead of recreating them.",
	"- Coordination and sequencing:",
	"  - If multiple skills apply, choose the minimal set that covers the request and state the order you'll use them.",
	"  - Announce which skill(s) you're using and why (one short line). If you skip an obvious skill, say why.",
	"- Context hygiene:",
	"  - Progressive disclosure applies to selecting relevant files, not partially reading a selected instruction file. Do not load unrelated references, scripts, or assets.",
	"  - Avoid deep reference-chasing: prefer opening only files directly linked from `SKILL.md` unless you're blocked.",
	"  - When variants exist (frameworks, providers, domains), pick only the relevant reference file(s) and note that choice.",
	"- Safety and fallback: If a skill can't be applied cleanly (missing files, unclear instructions), state the issue, pick the next-best approach, and continue.",
}, "\n")

var SkillsHowToUseWithAliases = strings.Join([]string{
	"- Discovery: The list above is the skills available in this session (name + description + short path). Skill bodies live on disk at the listed paths after expanding the matching alias from `### Skill roots`.",
	"- Trigger rules: If the user names a skill (with `$SkillName` or plain text) OR the task clearly matches a skill's description shown above, you must use that skill for that turn. Multiple mentions mean use them all. Do not carry skills across turns unless re-mentioned.",
	"- Missing/blocked: If a named skill isn't in the list or the path can't be read, say so briefly and continue with the best fallback.",
	"- How to use a skill (progressive disclosure):",
	"  1) After deciding to use a skill, the main agent must expand the listed short `path` with the matching alias from `### Skill roots`, then open and read its `SKILL.md` completely before taking task actions. If a read is truncated or paginated, continue until EOF.",
	"  2) When `SKILL.md` references relative paths (e.g., `scripts/foo.py`), resolve them relative to the directory containing that expanded `SKILL.md` first, and only consider other paths if needed.",
	"  3) If `SKILL.md` points to extra folders such as `references/`, use its routing instructions to identify the files required for the task. The main agent must read each required instruction or reference file itself before acting on it. Do not delegate reading, summarizing, or interpreting skill instructions to a subagent. Subagents may still perform task work when the selected skill allows it.",
	"  4) If `scripts/` exist, prefer running or patching them instead of retyping large code blocks.",
	"  5) If `assets/` or templates exist, reuse them instead of recreating from scratch.",
	"- Coordination and sequencing:",
	"  - If multiple skills apply, choose the minimal set that covers the request and state the order you'll use them.",
	"  - Announce which skill(s) you're using and why (one short line). If you skip an obvious skill, say why.",
	"- Context hygiene:",
	"  - Progressive disclosure applies to selecting relevant files, not partially reading a selected instruction file. Do not load unrelated references, scripts, or assets.",
	"  - Avoid deep reference-chasing: prefer opening only files directly linked from `SKILL.md` unless you're blocked.",
	"  - When variants exist (frameworks, providers, domains), pick only the relevant reference file(s) and note that choice.",
	"- Safety and fallback: If a skill can't be applied cleanly (missing files, unclear instructions), state the issue, pick the next-best approach, and continue.",
}, "\n")

type SkillMetadataBudgetKind string

const (
	SkillMetadataBudgetCharacters SkillMetadataBudgetKind = "characters"
	SkillMetadataBudgetTokens     SkillMetadataBudgetKind = "tokens"
)

type SkillMetadataBudget struct {
	Kind  SkillMetadataBudgetKind
	Limit int
	// Configured marks a budget sourced from [skills].max_context_tokens
	// (Rust #38978). Configured budgets render the plain Rust warnings instead
	// of the context-window-percent variant.
	Configured bool
}

type AvailableSkillsRenderOptions struct {
	Budget                   SkillMetadataBudget
	IncludeUsageInstructions bool
	// AliasScope identifies the live thread whose append-only alias assignments
	// are shared by consecutive catalogs (Rust #55330). An empty scope is a
	// one-shot catalog and receives a fresh alias numbering.
	AliasScope string
	// CloudSkillsComplete reports that the cloud catalog loaded without
	// warnings. Only then may unmatched remote executor skills be disabled
	// (Rust #55322 merge_catalogs).
	CloudSkillsComplete bool
	// OmitDescriptions renders names and locators only (Rust #57500
	// `omit_skill_descriptions`). Descriptions still participate in discovery;
	// they are removed from the model-visible catalog and from its budget and
	// fingerprint accounting.
	OmitDescriptions bool
	// CompressSkillPaths renders a host skill whose aliased locator is exactly
	// rN/<canonical-name>/SKILL.md as name [rN] (Rust #65791).
	CompressSkillPaths bool
	// PathlessHostSkills renders host rows with public read handles instead of native paths.
	PathlessHostSkills bool
	// PrimaryEnvironment is the turn's primary environment id. Rust
	// PreparedSkillCatalog::entries_for_render uses it to decide whether a
	// repository-scoped host skill depends on the primary filesystem grant.
	PrimaryEnvironment string
	// GrantedEnvironmentIDs holds the environments whose turn-scoped grants
	// include a non-empty filesystem profile (Rust
	// TurnSkillFilesystemGrants::environment_ids). Executor skills inherit a
	// grant from their own main-prompt environment; repository host skills
	// inherit one from PrimaryEnvironment.
	GrantedEnvironmentIDs map[string]struct{}
}

// grantContext adapts the render options to the per-entry grant decision.
func (o AvailableSkillsRenderOptions) grantContext() skillGrantContext {
	return skillGrantContext{
		primaryEnvironment: o.PrimaryEnvironment,
		environmentIDs:     o.GrantedEnvironmentIDs,
	}
}

type AvailableSkills struct {
	Body string
	// SnapshotBody is the catalog contribution without the surrounding
	// <skills_instructions> markers. Rust stores this structured body in the
	// host_skills world-state snapshot and applies the markers only when it
	// renders the contribution into model context.
	SnapshotBody   string
	SkillRootLines []string
	SkillLines     []string
	Report         *SkillRenderReport
	WarningMessage *string
	// Entries carries one comparison record per catalog entry in render order
	// (Rust #57262 PreparedSkillCatalog::entries_for_render). It lets the
	// incremental catalog publish additions and edits without repeating
	// unchanged rows.
	Entries []SkillCatalogEntryRender
	// OmitDescriptions records the description policy this catalog was
	// rendered with, so a snapshot can detect a policy change.
	OmitDescriptions bool
	// CompactPaths reports that at least one rendered host row uses the
	// reconstructible root-only form.
	CompactPaths bool
}

// SkillCatalogEntryRender is the per-entry comparison metadata retained by an
// incremental skills catalog snapshot (Rust #57262 CatalogSkill).
type SkillCatalogEntryRender struct {
	// ID identifies the skill across turns: the authority kind, authority id,
	// and the package or resource id Rust calls `entry.id`.
	ID string
	// Fingerprint covers the fields the model can see. Description is empty
	// when descriptions are omitted, which is what makes description-only
	// edits invisible to a delta (Rust #57500).
	Fingerprint string
	// Line is the full row the catalog would render for this entry.
	Line string
	// RootName and RootValue are set when the row uses a skill root alias.
	RootName  string
	RootValue string
	// Shown reports whether the row made it into the rendered catalog.
	Shown bool
	// Grant records that the row depends on a filesystem grant that this turn
	// holds (Rust GrantStatus::Active). An empty value means the row is either
	// ungated or lost its grant.
	Grant string
	// CompactPath marks a host row rendered as name [rN].
	CompactPath bool
}

// SkillGrantActive is the persisted grant marker for a shown row that depends
// on an active filesystem grant (Rust GrantStatus::Active, renamed camelCase).
const SkillGrantActive = "active"

type SkillRenderReport struct {
	TotalCount                     int
	IncludedCount                  int
	OmittedCount                   int
	TruncatedDescriptionChars      int
	TruncatedDescriptionSkillCount int
}

// skillCatalogPolicy is the description policy shared by rendering and budget
// accounting (Rust #57500 SkillPrompt).
type skillCatalogPolicy struct {
	omitDescriptions   bool
	compressHostPaths  bool
	pathlessHostSkills bool
	compactPaths       bool
}

func (p skillCatalogPolicy) description(description string) string {
	if p.omitDescriptions {
		return ""
	}
	return description
}

type skillRenderLine struct {
	name          string
	canonicalName string
	description   string
	path          string
	locatorKind   string
	root          string
	scope         string
	rootOrder     int
	hasRootOrder  bool
	id            string
	mainPrompt    string
	// authorityKind and environmentID carry the grant inputs Rust keeps on
	// SkillCatalogEntry (authority.kind and main_prompt.environment_id()).
	authorityKind string
	environmentID string
	compactPath   bool
	pathlessHost  bool
}

type skillAliasPlan struct {
	rootLines       []string
	rootAliases     map[string]string
	aliasRootByPath map[string]string
	tableCost       int
}

const (
	skillAliasMaxRoots     = 2048
	skillAliasMaxTableSize = 16 * 1024
)

// skillAliasRegistry keeps alias assignments append-only for the lifetime of
// the process. Rust #55330 retains the same property in each thread's skills
// state; a process-wide assignment has identical stability semantics for a
// client because aliases are never reused for a different root.
var skillAliasRegistry = struct {
	sync.Mutex
	scopes map[string]*skillAliasScopeState
}{
	scopes: map[string]*skillAliasScopeState{},
}

type skillAliasScopeState struct {
	next  map[string]int
	byKey map[string]string
	count int
}

func skillAliasScope(scope string, reset bool) *skillAliasScopeState {
	scope = strings.TrimSpace(scope)
	state := skillAliasRegistry.scopes[scope]
	if state == nil || reset {
		state = &skillAliasScopeState{next: map[string]int{}, byKey: map[string]string{}}
		skillAliasRegistry.scopes[scope] = state
	}
	return state
}

func assignSkillAlias(scope string, kind string, root string) (string, bool) {
	kind = strings.TrimSpace(kind)
	root = strings.TrimSpace(root)
	if kind == "" || root == "" {
		return "", false
	}
	key := kind + "\x00" + root
	skillAliasRegistry.Lock()
	defer skillAliasRegistry.Unlock()
	state := skillAliasScope(scope, false)
	if alias := state.byKey[key]; alias != "" {
		return alias, true
	}
	if state.count >= skillAliasMaxRoots {
		return "", false
	}
	index := state.next[kind]
	state.next[kind] = index + 1
	alias := fmt.Sprintf("%s%d", kind, index)
	state.byKey[key] = alias
	state.count++
	return alias, true
}

func resetSkillAliasScope(scope string) {
	skillAliasRegistry.Lock()
	defer skillAliasRegistry.Unlock()
	skillAliasScope(scope, true)
}

func skillAliasTableBytes(lines []string) int {
	total := 0
	for _, line := range lines {
		total += len(line) + 1
	}
	return total
}

type skillLineAllocation struct {
	omitted          bool
	descriptionChars int
}

type combinedAvailableSkillsRender struct {
	hostSkillLines     []string
	hostSkillRootLines []string
	hostCompactPaths   bool
	hostReport         *SkillRenderReport
	executorSkillLines []string
	executorReport     *SkillRenderReport
	hostEntries        []SkillCatalogEntryRender
	executorEntries    []SkillCatalogEntryRender
}

func DefaultSkillMetadataBudget(contextWindow int64) SkillMetadataBudget {
	if contextWindow > 0 {
		limit := int(contextWindow) * SkillMetadataContextWindowPercent / 100
		if limit < 1 {
			limit = 1
		}
		return SkillMetadataBudget{Kind: SkillMetadataBudgetTokens, Limit: limit}
	}
	return SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: DefaultSkillMetadataCharBudget}
}

// MaxConfiguredSkillMetadataTokenBudget caps [skills].max_context_tokens at
// 10,000 tokens (Rust MAX_CONFIGURED_SKILL_METADATA_TOKEN_BUDGET, #38978).
const MaxConfiguredSkillMetadataTokenBudget = 10_000

// ConfiguredSkillMetadataBudget returns the token budget for the available-
// skills catalog from an explicit [skills].max_context_tokens value, capped at
// MaxConfiguredSkillMetadataTokenBudget. A non-positive value yields the zero
// budget so callers fall back to the context-window default (mirrors Rust
// NonZeroUsize).
func ConfiguredSkillMetadataBudget(maxTokens int) SkillMetadataBudget {
	if maxTokens <= 0 {
		return SkillMetadataBudget{}
	}
	limit := maxTokens
	if limit > MaxConfiguredSkillMetadataTokenBudget {
		limit = MaxConfiguredSkillMetadataTokenBudget
	}
	return SkillMetadataBudget{Kind: SkillMetadataBudgetTokens, Limit: limit, Configured: true}
}

func RenderAvailableSkills(skills []InstructionsSkillMetadata, budget SkillMetadataBudget) *AvailableSkills {
	return RenderAvailableSkillsWithOptions(skills, AvailableSkillsRenderOptions{Budget: budget, IncludeUsageInstructions: true})
}

func RenderAvailableSkillsWithOptions(skills []InstructionsSkillMetadata, options AvailableSkillsRenderOptions) *AvailableSkills {
	if strings.TrimSpace(options.AliasScope) == "" {
		resetSkillAliasScope("")
	}
	policy := skillCatalogPolicy{omitDescriptions: options.OmitDescriptions, compressHostPaths: options.CompressSkillPaths, pathlessHostSkills: options.PathlessHostSkills}
	lines := orderedSkillRenderLinesWithPolicy(skills, policy)
	if len(lines) == 0 {
		return nil
	}
	budget := options.Budget
	if budget.Limit <= 0 {
		budget = SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: DefaultSkillMetadataCharBudget}
	}
	selected := renderBestSkillCatalogForScope(lines, budget, options.AliasScope, policy, options.grantContext())
	warning := skillRenderWarningWithPolicy(selected.report, budget, false)
	renderPolicy := policy
	renderPolicy.compactPaths = selected.compactPaths
	return &AvailableSkills{
		Body:             renderAvailableSkillsBodyWithPolicy(selected.rootLines, selected.skillLines, options.IncludeUsageInstructions, renderPolicy),
		SnapshotBody:     renderAvailableSkillsSnapshotBodyWithPolicy(selected.rootLines, selected.skillLines, options.IncludeUsageInstructions, renderPolicy),
		SkillRootLines:   selected.rootLines,
		SkillLines:       selected.skillLines,
		Report:           selected.report,
		WarningMessage:   warning,
		Entries:          selected.entries,
		OmitDescriptions: policy.omitDescriptions,
		CompactPaths:     selected.compactPaths,
	}
}

func RenderExtensionAvailableSkills(skills []InstructionsSkillMetadata, includeUsageInstructions bool) *AvailableSkills {
	return RenderExtensionAvailableSkillsWithOptions(skills, AvailableSkillsRenderOptions{
		Budget:                   SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: DefaultSkillMetadataCharBudget},
		IncludeUsageInstructions: includeUsageInstructions,
	})
}

func RenderExtensionAvailableSkillsWithOptions(skills []InstructionsSkillMetadata, options AvailableSkillsRenderOptions) *AvailableSkills {
	policy := skillCatalogPolicy{omitDescriptions: options.OmitDescriptions}
	lines := extensionSkillRenderLinesWithPolicy(skills, policy)
	if len(lines) == 0 {
		return nil
	}
	budget := normalizedSkillMetadataBudget(options.Budget)
	allocations := allocateSkillLines(lines, budget)
	skillLines, report := renderAllocatedSkillLines(lines, allocations)
	skillLines = appendExtensionOmissionMarker(skillLines, report, budget)
	warning := skillRenderWarningWithPolicy(report, budget, false)
	return &AvailableSkills{
		Body:             renderAvailableSkillsBodyWithPolicy(nil, skillLines, options.IncludeUsageInstructions, policy),
		SnapshotBody:     renderAvailableSkillsSnapshotBodyWithPolicy(nil, skillLines, options.IncludeUsageInstructions, policy),
		SkillLines:       skillLines,
		Report:           report,
		WarningMessage:   warning,
		Entries:          skillCatalogEntriesForRender(lines, lines, allocations, nil, policy, options.grantContext()),
		OmitDescriptions: policy.omitDescriptions,
	}
}

// RenderCombinedAvailableSkills shares one metadata budget between host and
// executor catalogs. Executor entries are allocated first to match the runtime
// extension surface, while host entries can still use path aliases under pressure.
func RenderCombinedAvailableSkills(hostSkills []InstructionsSkillMetadata, executorSkills []InstructionsSkillMetadata, options AvailableSkillsRenderOptions) (*AvailableSkills, *AvailableSkills) {
	if strings.TrimSpace(options.AliasScope) == "" {
		resetSkillAliasScope("")
	}
	policy := skillCatalogPolicy{omitDescriptions: options.OmitDescriptions, compressHostPaths: options.CompressSkillPaths, pathlessHostSkills: options.PathlessHostSkills}
	hostLines := orderedSkillRenderLinesWithPolicy(hostSkills, policy)
	// Rust #49127 (ext/skills/src/render_dedup.rs): the executor alias plan is
	// built from the full visible executor inventory before duplicates are
	// removed, so deduplication never renumbers the aliases of the packages
	// that remain (PreparedSkillCatalog::new builds alias_plan first, and
	// prefer_cloud_skills filters entries afterwards).
	fullExecutorLines := extensionSkillRenderLinesWithPolicy(executorSkills, policy)
	executorSkills = deduplicateCloudAndExecutorSkills(executorSkills, options.CloudSkillsComplete)
	executorLines := extensionSkillRenderLinesWithPolicy(executorSkills, policy)
	budget := normalizedSkillMetadataBudget(options.Budget)
	if len(hostLines) == 0 || len(executorLines) == 0 {
		return RenderAvailableSkillsWithOptions(hostSkills, options), RenderExtensionAvailableSkillsWithOptions(executorSkills, options)
	}

	grants := options.grantContext()
	absolute := renderCombinedSkillCatalog(hostLines, executorLines, budget, nil, nil, policy, grants)
	selected := absolute
	// Rust #41011: evaluate aliased catalogs regardless of budget pressure and
	// select them when they preserve inclusion/description while reducing size.
	if plan, ok := buildSkillAliasPlanForScope(hostLines, budget, options.AliasScope); ok && !policy.pathlessHostSkills {
		tableCost := skillAliasPlanCostForPolicy(hostLines, plan, budget, policy)
		if tableCost < budget.Limit {
			adjustedBudget := budget
			adjustedBudget.Limit -= tableCost
			aliased := renderCombinedSkillCatalog(hostLines, executorLines, adjustedBudget, plan, nil, policy, grants)
			if combinedSkillsRenderIsBetterWithPolicy(aliased, absolute, budget, policy) {
				selected = aliased
			}
		}
	}
	// Rust ce22ea9712: executor locators are compacted with provider-specific
	// `e` aliases alongside host `r` aliases under metadata pressure.
	if plan, ok := buildExtensionAliasPlanForScope(fullExecutorLines, budget, options.AliasScope); ok && plan.tableCost < budget.Limit {
		adjustedBudget := budget
		adjustedBudget.Limit -= plan.tableCost
		aliased := renderCombinedSkillCatalog(hostLines, executorLines, adjustedBudget, nil, plan, policy, grants)
		if combinedSkillsRenderIsBetterWithPolicy(aliased, selected, budget, policy) {
			selected = aliased
		}
	}

	hostWarning := skillRenderWarningWithPolicy(selected.hostReport, budget, false)
	executorWarning := skillRenderWarningWithPolicy(selected.executorReport, budget, false)
	hostPolicy := policy
	hostPolicy.compactPaths = selected.hostCompactPaths
	return &AvailableSkills{
			Body:             renderAvailableSkillsBodyWithPolicy(selected.hostSkillRootLines, selected.hostSkillLines, options.IncludeUsageInstructions, hostPolicy),
			SnapshotBody:     renderAvailableSkillsSnapshotBodyWithPolicy(selected.hostSkillRootLines, selected.hostSkillLines, options.IncludeUsageInstructions, hostPolicy),
			SkillRootLines:   selected.hostSkillRootLines,
			SkillLines:       selected.hostSkillLines,
			Report:           selected.hostReport,
			WarningMessage:   hostWarning,
			Entries:          selected.hostEntries,
			OmitDescriptions: policy.omitDescriptions,
			CompactPaths:     selected.hostCompactPaths,
		}, &AvailableSkills{
			Body:             renderAvailableSkillsBodyWithPolicy(nil, selected.executorSkillLines, options.IncludeUsageInstructions, policy),
			SnapshotBody:     renderAvailableSkillsSnapshotBodyWithPolicy(nil, selected.executorSkillLines, options.IncludeUsageInstructions, policy),
			SkillLines:       selected.executorSkillLines,
			Report:           selected.executorReport,
			WarningMessage:   executorWarning,
			Entries:          selected.executorEntries,
			OmitDescriptions: policy.omitDescriptions,
		}
}

// deduplicateCloudAndExecutorSkillsLikeRust implements Rust #49127
// (ext/skills/src/render_dedup.rs, PreparedSkillCatalog::prefer_cloud_skills):
// a model-visible cloud skill wins over an executor listing that shares the
// same `plugin:skill` name, and the executor duplicate is dropped before the
// metadata budget is allocated so it stops consuming catalog space. Executor
// packages stay reachable through `skills.list`/`skills.read`, and every
// executor listing is retained when the cloud catalog is disabled (no cloud
// entries).
//
// Go renders the host-supplied cloud catalog inside the same executor list the
// callers hand to RenderCombinedAvailableSkills (the catalog still carries the
// retired Rust "orchestrator" labels, Rust f3037cafd3/#47074), so the cloud and
// executor halves are separated by locator kind here.
func deduplicateCloudAndExecutorSkillsLikeRust(skills []InstructionsSkillMetadata) []InstructionsSkillMetadata {
	return deduplicateCloudAndExecutorSkills(skills, false)
}

func deduplicateCloudAndExecutorSkills(skills []InstructionsSkillMetadata, cloudComplete bool) []InstructionsSkillMetadata {
	cloudNames := cloudSkillNamesLikeRust(skills)
	cloudRemoteKeys := cloudRemoteSkillKeysLikeRust(skills)
	if len(cloudNames) == 0 && len(cloudRemoteKeys) == 0 {
		return skills
	}
	out := make([]InstructionsSkillMetadata, 0, len(skills))
	for _, skill := range skills {
		if isExecutorSkillMetadata(skill) {
			if key := remoteSkillKey(skill); key != "" {
				if _, shadowed := cloudRemoteKeys[key]; shadowed {
					continue
				}
				if cloudComplete {
					// A complete cloud catalog is authoritative for remote
					// plugins: an executor-only remote skill is not enabled.
					continue
				}
			}
			if _, shadowed := cloudNames[skill.Name]; shadowed {
				continue
			}
		}
		out = append(out, skill)
	}
	return out
}

func remoteSkillKey(skill InstructionsSkillMetadata) string {
	remote := strings.TrimSpace(skill.RemotePluginID)
	name := strings.TrimSpace(skill.Name)
	if remote == "" || name == "" {
		return ""
	}
	return remote + "\x00" + name
}

func cloudRemoteSkillKeysLikeRust(skills []InstructionsSkillMetadata) map[string]struct{} {
	keys := map[string]struct{}{}
	for _, skill := range skills {
		if !isCloudSkillMetadata(skill) || !skill.AllowsImplicitInvocation() {
			continue
		}
		if key := remoteSkillKey(skill); key != "" {
			keys[key] = struct{}{}
		}
	}
	return keys
}

// cloudSkillNamesLikeRust collects the names the cloud catalog contributes to
// the dedup, mirroring Rust render_dedup.rs: only model-visible cloud entries
// whose name is scoped `plugin:skill` (split at the first ':' into two
// non-empty parts) count as duplicates.
func cloudSkillNamesLikeRust(skills []InstructionsSkillMetadata) map[string]struct{} {
	names := make(map[string]struct{})
	for _, skill := range skills {
		if !isCloudSkillMetadata(skill) || !skill.AllowsImplicitInvocation() {
			continue
		}
		if !isPluginScopedSkillName(skill.Name) {
			continue
		}
		names[skill.Name] = struct{}{}
	}
	return names
}

// isPluginScopedSkillName mirrors Rust render_dedup.rs: a name is plugin-scoped
// when `split_once(':')` yields two non-empty parts.
func isPluginScopedSkillName(name string) bool {
	plugin, skill, ok := strings.Cut(name, ":")
	return ok && plugin != "" && skill != ""
}

// isCloudSkillMetadata reports whether skill belongs to the host-supplied cloud
// catalog. Go still carries the retired Rust "orchestrator" labels for that
// provider (Rust #47074 replaced the built-in orchestrator provider with the
// cloud provider), so both spellings are accepted.
func isCloudSkillMetadata(skill InstructionsSkillMetadata) bool {
	switch strings.ToLower(strings.TrimSpace(skill.LocatorKind)) {
	case "orchestrator package", "cloud package":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(skill.AuthorityKind)) {
	case "orchestrator", "cloud":
		return true
	}
	return false
}

// isExecutorSkillMetadata reports whether skill is an executor package listing,
// the catalog Rust deduplicates against the cloud catalog.
func isExecutorSkillMetadata(skill InstructionsSkillMetadata) bool {
	if strings.EqualFold(strings.TrimSpace(skill.LocatorKind), "executor package") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), "executor")
}

func extensionSkillRenderLines(skills []InstructionsSkillMetadata) []skillRenderLine {
	return extensionSkillRenderLinesWithPolicy(skills, skillCatalogPolicy{})
}

func extensionSkillRenderLinesWithPolicy(skills []InstructionsSkillMetadata, policy skillCatalogPolicy) []skillRenderLine {
	lines := make([]skillRenderLine, 0, len(skills))
	for _, skill := range skills {
		if !skill.AllowsImplicitInvocation() {
			continue
		}
		locatorKind := strings.TrimSpace(skill.LocatorKind)
		if locatorKind == "" {
			locatorKind = "file"
		}
		lines = append(lines, skillRenderLine{
			name:          firstNonEmptyString(skill.PromptName, skill.Name),
			canonicalName: skill.Name,
			description:   policy.description(truncateSkillDescription(skill.Description)),
			path:          skillRenderLocator(skill),
			locatorKind:   locatorKind,
			pathlessHost:  policy.pathlessHostSkills && skill.AuthorityKind == "host",
			id:            skillCatalogEntryID(skill),
			mainPrompt:    firstNonEmptyString(skill.LocatorPath, skill.Path),
			authorityKind: skill.AuthorityKind,
			environmentID: skill.EnvironmentID,
		})
	}
	return lines
}

func isSkillPackageLocatorKind(locatorKind string) bool {
	switch strings.TrimSpace(locatorKind) {
	case "executor package", "orchestrator package":
		return true
	}
	return false
}

// skillRenderLocator resolves the model-visible locator for one catalog entry.
// Rust 69ae78291d (#38167): executor and orchestrator entries render their
// package id as the locator, and package ids may contain a literal backslash
// that must be preserved (no backslash normalization). Host and custom entries
// keep rendering their full path with forward-slash normalization.
func skillRenderLocator(skill InstructionsSkillMetadata) string {
	locatorKind := strings.TrimSpace(skill.LocatorKind)
	path := firstNonEmptyString(skill.LocatorPath, skill.Path)
	if isSkillPackageLocatorKind(locatorKind) {
		if pkg := strings.TrimSpace(skill.PackageID); pkg != "" {
			return pkg
		}
		return path
	}
	return strings.ReplaceAll(path, "\\", "/")
}

func appendExtensionOmissionMarker(skillLines []string, report *SkillRenderReport, budget SkillMetadataBudget) []string {
	if report.OmittedCount > 0 {
		marker := extensionOmissionMarker(report.OmittedCount)
		for len(skillLines) > 0 && linesCost(budget, append(skillLines, marker)) > budget.Limit {
			skillLines = skillLines[:len(skillLines)-1]
			report.IncludedCount--
			report.OmittedCount++
			marker = extensionOmissionMarker(report.OmittedCount)
		}
		skillLines = append(skillLines, marker)
	}
	return skillLines
}

func orderedSkillRenderLines(skills []InstructionsSkillMetadata) []skillRenderLine {
	return orderedSkillRenderLinesWithPolicy(skills, skillCatalogPolicy{})
}

func orderedSkillRenderLinesWithPolicy(skills []InstructionsSkillMetadata, policy skillCatalogPolicy) []skillRenderLine {
	lines := make([]skillRenderLine, 0, len(skills))
	for _, skill := range skills {
		if !skill.AllowsImplicitInvocation() {
			continue
		}
		locatorKind := strings.TrimSpace(skill.LocatorKind)
		if locatorKind == "" {
			locatorKind = "file"
		}
		lines = append(lines, skillRenderLine{
			name:          firstNonEmptyString(skill.PromptName, skill.Name),
			canonicalName: skill.Name,
			description:   policy.description(truncateSkillDescription(skill.Description)),
			path:          skillRenderLocator(skill),
			locatorKind:   locatorKind,
			root:          cleanSkillAliasRoot(skill.Root),
			scope:         skill.Scope,
			rootOrder:     skill.RootOrder,
			hasRootOrder:  skill.HasRootOrder,
			id:            skillCatalogEntryID(skill),
			mainPrompt:    firstNonEmptyString(skill.LocatorPath, skill.Path),
			authorityKind: skill.AuthorityKind,
			environmentID: skill.EnvironmentID,
			pathlessHost:  policy.pathlessHostSkills && strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), "host"),
		})
	}
	sort.SliceStable(lines, func(i int, j int) bool {
		if rank := skillScopeRank(lines[i].scope) - skillScopeRank(lines[j].scope); rank != 0 {
			return rank < 0
		}
		if lines[i].name == lines[j].name {
			return lines[i].path < lines[j].path
		}
		return lines[i].name < lines[j].name
	})
	return lines
}

func renderBestSkillLines(lines []skillRenderLine, budget SkillMetadataBudget) ([]string, *SkillRenderReport, []string) {
	return renderBestSkillLinesForScope(lines, budget, "")
}

func renderBestSkillLinesForScope(lines []skillRenderLine, budget SkillMetadataBudget, scope string) ([]string, *SkillRenderReport, []string) {
	selected := renderBestSkillCatalogForScope(lines, budget, scope, skillCatalogPolicy{}, skillGrantContext{})
	return selected.skillLines, selected.report, selected.rootLines
}

func renderSkillLines(lines []skillRenderLine, budget SkillMetadataBudget) ([]string, *SkillRenderReport) {
	return renderAllocatedSkillLines(lines, allocateSkillLines(lines, budget))
}

func allocateSkillLines(lines []skillRenderLine, budget SkillMetadataBudget) []skillLineAllocation {
	fullCost := 0
	for _, line := range lines {
		fullCost += budget.cost(line.renderFull() + "\n")
	}
	if fullCost <= budget.Limit {
		allocations := make([]skillLineAllocation, len(lines))
		for index, line := range lines {
			allocations[index].descriptionChars = len([]rune(line.description))
		}
		return allocations
	}

	minimumCost := 0
	for _, line := range lines {
		minimumCost += budget.cost(line.renderMinimum() + "\n")
	}
	if minimumCost <= budget.Limit {
		descriptionChars := allocateDescriptionBudget(lines, budget, budget.Limit-minimumCost)
		allocations := make([]skillLineAllocation, len(lines))
		for index := range allocations {
			allocations[index].descriptionChars = descriptionChars[index]
		}
		return allocations
	}

	allocations := make([]skillLineAllocation, len(lines))
	used := 0
	for index, line := range lines {
		cost := budget.cost(line.renderMinimum() + "\n")
		if used+cost <= budget.Limit {
			used += cost
		} else {
			allocations[index].omitted = true
		}
	}
	return allocations
}

func renderAllocatedSkillLines(lines []skillRenderLine, allocations []skillLineAllocation) ([]string, *SkillRenderReport) {
	out := make([]string, 0, len(lines))
	report := &SkillRenderReport{TotalCount: len(lines)}
	for index, line := range lines {
		allocation := allocations[index]
		descriptionChars := len([]rune(line.description))
		if allocation.omitted {
			report.OmittedCount++
			report.TruncatedDescriptionChars += descriptionChars
			if descriptionChars > 0 {
				report.TruncatedDescriptionSkillCount++
			}
			continue
		}
		report.IncludedCount++
		out = append(out, line.renderWithDescriptionChars(allocation.descriptionChars))
		if allocation.descriptionChars < descriptionChars {
			report.TruncatedDescriptionChars += descriptionChars - allocation.descriptionChars
			if descriptionChars > 0 {
				report.TruncatedDescriptionSkillCount++
			}
		}
	}
	return out, report
}

func renderCombinedSkillLines(hostLines []skillRenderLine, executorLines []skillRenderLine, budget SkillMetadataBudget, hostRootLines []string) *combinedAvailableSkillsRender {
	return renderCombinedSkillCatalogWithRootLines(hostLines, executorLines, budget, hostRootLines, nil)
}

// renderCombinedSkillCatalogWithRootLines preserves the pre-#57262 helper shape
// used by tests: already-aliased lines plus the root table they were rendered
// with.
func renderCombinedSkillCatalogWithRootLines(hostLines []skillRenderLine, executorLines []skillRenderLine, budget SkillMetadataBudget, hostRootLines []string, executorRootLines []string) *combinedAvailableSkillsRender {
	allLines := append(append([]skillRenderLine(nil), executorLines...), hostLines...)
	allocations := allocateSkillLines(allLines, budget)
	marker := reserveExecutorOmissionMarker(allLines, len(executorLines), budget, allocations)
	executorRendered, executorReport := renderAllocatedSkillLines(executorLines, allocations[:len(executorLines)])
	if marker != "" {
		executorRendered = append(executorRendered, marker)
	}
	hostRendered, hostReport := renderAllocatedSkillLines(hostLines, allocations[len(executorLines):])
	return &combinedAvailableSkillsRender{
		hostSkillLines:     hostRendered,
		hostSkillRootLines: hostRootLines,
		hostReport:         hostReport,
		executorSkillLines: executorRendered,
		executorReport:     executorReport,
		hostEntries:        skillCatalogEntriesForRender(hostLines, hostLines, allocations[len(executorLines):], nil, skillCatalogPolicy{}, skillGrantContext{}),
		executorEntries:    skillCatalogEntriesForRender(executorLines, executorLines, allocations[:len(executorLines)], nil, skillCatalogPolicy{}, skillGrantContext{}),
	}
}

// renderCombinedSkillCatalog renders both catalogs under one budget, applying
// the alias plans inside so per-entry comparison metadata sees the original
// locator for each row (Rust #57262 PreparedSkillCatalog::entries_for_render).
func renderCombinedSkillCatalog(hostLines []skillRenderLine, executorLines []skillRenderLine, budget SkillMetadataBudget, hostPlan *skillAliasPlan, executorPlan *skillAliasPlan, policy skillCatalogPolicy, grants skillGrantContext) *combinedAvailableSkillsRender {
	hostApplied := applySkillAliasesWithPolicy(hostLines, hostPlan, policy)
	executorApplied := applySkillAliases(executorLines, executorPlan)
	allLines := append(append([]skillRenderLine(nil), executorApplied...), hostApplied...)
	allocations := allocateSkillLines(allLines, budget)
	marker := reserveExecutorOmissionMarker(allLines, len(executorApplied), budget, allocations)
	executorRendered, executorReport := renderAllocatedSkillLines(executorApplied, allocations[:len(executorApplied)])
	if marker != "" {
		executorRendered = append(executorRendered, marker)
	}
	hostRendered, hostReport := renderAllocatedSkillLines(hostApplied, allocations[len(executorApplied):])
	var hostRootLines []string
	if hostPlan != nil {
		hostRootLines = hostPlan.rootLines
	}
	return &combinedAvailableSkillsRender{
		hostSkillLines:     hostRendered,
		hostSkillRootLines: hostRootLines,
		hostCompactPaths:   skillRenderLinesHaveCompactPaths(hostApplied),
		hostReport:         hostReport,
		executorSkillLines: executorRendered,
		executorReport:     executorReport,
		hostEntries:        skillCatalogEntriesForRender(hostLines, hostApplied, allocations[len(executorApplied):], hostPlan, policy, grants),
		executorEntries:    skillCatalogEntriesForRender(executorLines, executorApplied, allocations[:len(executorApplied)], executorPlan, policy, grants),
	}
}

func reserveExecutorOmissionMarker(lines []skillRenderLine, executorCount int, budget SkillMetadataBudget, allocations []skillLineAllocation) string {
	for {
		omitted := 0
		for _, allocation := range allocations[:executorCount] {
			if allocation.omitted {
				omitted++
			}
		}
		if omitted == 0 {
			return ""
		}
		marker := extensionOmissionMarker(omitted)
		if allocatedSkillLinesCost(lines, allocations, budget)+budget.cost(marker+"\n") <= budget.Limit {
			return marker
		}
		removeIndex := -1
		for index := len(allocations) - 1; index >= executorCount; index-- {
			if !allocations[index].omitted {
				removeIndex = index
				break
			}
		}
		if removeIndex < 0 {
			for index := executorCount - 1; index >= 0; index-- {
				if !allocations[index].omitted {
					removeIndex = index
					break
				}
			}
		}
		if removeIndex < 0 {
			return ""
		}
		allocations[removeIndex].omitted = true
	}
}

func allocatedSkillLinesCost(lines []skillRenderLine, allocations []skillLineAllocation, budget SkillMetadataBudget) int {
	cost := 0
	for index, line := range lines {
		if allocations[index].omitted {
			continue
		}
		cost += budget.cost(line.renderWithDescriptionChars(allocations[index].descriptionChars) + "\n")
	}
	return cost
}

func combinedSkillsRenderIsBetter(candidate *combinedAvailableSkillsRender, current *combinedAvailableSkillsRender, budget SkillMetadataBudget) bool {
	return combinedSkillsRenderIsBetterWithPolicy(candidate, current, budget, skillCatalogPolicy{})
}

func combinedSkillsRenderIsBetterWithPolicy(candidate *combinedAvailableSkillsRender, current *combinedAvailableSkillsRender, budget SkillMetadataBudget, policy skillCatalogPolicy) bool {
	if candidate.executorReport.IncludedCount != current.executorReport.IncludedCount {
		return candidate.executorReport.IncludedCount > current.executorReport.IncludedCount
	}
	candidateIncluded := candidate.hostReport.IncludedCount + candidate.executorReport.IncludedCount
	currentIncluded := current.hostReport.IncludedCount + current.executorReport.IncludedCount
	if candidateIncluded != currentIncluded {
		return candidateIncluded > currentIncluded
	}
	candidateTruncated := candidate.hostReport.TruncatedDescriptionChars + candidate.executorReport.TruncatedDescriptionChars
	currentTruncated := current.hostReport.TruncatedDescriptionChars + current.executorReport.TruncatedDescriptionChars
	if candidateTruncated != currentTruncated {
		return candidateTruncated < currentTruncated
	}
	return combinedSkillsCostWithPolicy(candidate, budget, policy) < combinedSkillsCostWithPolicy(current, budget, policy)
}

func combinedSkillsCost(rendered *combinedAvailableSkillsRender, budget SkillMetadataBudget) int {
	return combinedSkillsCostWithPolicy(rendered, budget, skillCatalogPolicy{})
}

func combinedSkillsCostWithPolicy(rendered *combinedAvailableSkillsRender, budget SkillMetadataBudget, policy skillCatalogPolicy) int {
	policy.compactPaths = rendered.hostCompactPaths
	return availableSkillsCostWithPolicy(budget, rendered.hostSkillRootLines, rendered.hostSkillLines, policy) + linesCost(budget, rendered.executorSkillLines)
}

func extensionOmissionMarker(omitted int) string {
	word := "skills"
	if omitted == 1 {
		word = "skill"
	}
	return fmt.Sprintf("- %d additional %s omitted from this bounded skills list.", omitted, word)
}

func normalizedSkillMetadataBudget(budget SkillMetadataBudget) SkillMetadataBudget {
	if budget.Limit <= 0 {
		return SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: DefaultSkillMetadataCharBudget}
	}
	return budget
}

func buildSkillAliasPlan(lines []skillRenderLine, budget SkillMetadataBudget) (*skillAliasPlan, bool) {
	resetSkillAliasScope("")
	return buildSkillAliasPlanForScope(lines, budget, "")
}

func buildSkillAliasPlanForScope(lines []skillRenderLine, budget SkillMetadataBudget, scope string) (*skillAliasPlan, bool) {
	aliasLines := append([]skillRenderLine(nil), lines...)
	sort.SliceStable(aliasLines, func(i int, j int) bool {
		if aliasLines[i].hasRootOrder != aliasLines[j].hasRootOrder {
			return aliasLines[i].hasRootOrder
		}
		if aliasLines[i].hasRootOrder && aliasLines[i].rootOrder != aliasLines[j].rootOrder {
			return aliasLines[i].rootOrder < aliasLines[j].rootOrder
		}
		return false
	})
	usedRoots := make([]string, 0, len(lines))
	for _, line := range aliasLines {
		root := cleanSkillAliasRoot(line.root)
		if root == "" || !skillPathHasRoot(line.path, root) {
			continue
		}
		usedRoots = append(usedRoots, root)
	}
	if len(usedRoots) == 0 {
		return nil, false
	}

	pluginVersionCounts := pluginVersionSkillCountsForSkillRoots(usedRoots)
	aliasRootBySkillRoot := make(map[string]string, len(usedRoots))
	aliasRoots := make([]string, 0, len(usedRoots))
	seenAliasRoots := map[string]bool{}
	for _, root := range usedRoots {
		aliasRoot, ok := aliasRootForSkillRoot(root, pluginVersionCounts)
		if !ok {
			aliasRoot = root
		}
		aliasRootBySkillRoot[root] = aliasRoot
		if !seenAliasRoots[aliasRoot] {
			seenAliasRoots[aliasRoot] = true
			aliasRoots = append(aliasRoots, aliasRoot)
		}
	}
	if len(aliasRoots) == 0 {
		return nil, false
	}

	rootAliases := make(map[string]string, len(aliasRoots))
	rootLines := make([]string, 0, len(aliasRoots))
	for _, root := range aliasRoots {
		alias, ok := assignSkillAlias(scope, "r", root)
		if !ok {
			return nil, false
		}
		rootAliases[root] = alias
		rootLines = append(rootLines, fmt.Sprintf("- `%s` = `%s`", alias, root))
		if skillAliasTableBytes(rootLines) > skillAliasMaxTableSize {
			return nil, false
		}
	}

	aliasRootByPath := make(map[string]string, len(lines))
	for _, line := range lines {
		root := cleanSkillAliasRoot(line.root)
		aliasRoot := aliasRootBySkillRoot[root]
		if aliasRoot == "" || !skillPathHasRoot(line.path, aliasRoot) {
			continue
		}
		aliasRootByPath[line.path] = aliasRoot
	}
	if len(aliasRootByPath) == 0 {
		return nil, false
	}

	return &skillAliasPlan{
		rootLines:       rootLines,
		rootAliases:     rootAliases,
		aliasRootByPath: aliasRootByPath,
		tableCost:       aliasedMetadataOverheadCost(budget, rootLines),
	}, true
}

// buildExtensionAliasPlan builds an alias plan for executor/orchestrator skill
// locators using provider-specific `e`/`o` prefixes (Rust ce22ea9712 aliases.rs).
// Locator roots are derived from the locator path's leading URI segments.
func buildExtensionAliasPlan(lines []skillRenderLine, budget SkillMetadataBudget) (*skillAliasPlan, bool) {
	resetSkillAliasScope("")
	return buildExtensionAliasPlanForScope(lines, budget, "")
}

func buildExtensionAliasPlanForScope(lines []skillRenderLine, budget SkillMetadataBudget, scope string) (*skillAliasPlan, bool) {
	usedRoots := make([]string, 0, len(lines))
	seen := map[string]bool{}
	for _, line := range lines {
		root := extensionSkillAliasRoot(line.path)
		if root == "" || seen[root] {
			continue
		}
		if _, ok := extensionSkillPathRelativeToRoot(line.path, root); !ok {
			continue
		}
		seen[root] = true
		usedRoots = append(usedRoots, root)
	}
	if len(usedRoots) == 0 {
		return nil, false
	}
	rootAliases := make(map[string]string, len(usedRoots))
	rootLines := make([]string, 0, len(usedRoots))
	for _, root := range usedRoots {
		alias, ok := assignSkillAlias(scope, "e", root)
		if !ok {
			return nil, false
		}
		rootAliases[root] = alias
		rootLines = append(rootLines, fmt.Sprintf("- `%s` = `%s`", alias, root))
		if skillAliasTableBytes(rootLines) > skillAliasMaxTableSize {
			return nil, false
		}
	}
	aliasRootByPath := make(map[string]string, len(lines))
	for _, line := range lines {
		root := extensionSkillAliasRoot(line.path)
		if root == "" {
			continue
		}
		if _, ok := extensionSkillPathRelativeToRoot(line.path, root); !ok {
			continue
		}
		aliasRootByPath[line.path] = root
	}
	if len(aliasRootByPath) == 0 {
		return nil, false
	}
	return &skillAliasPlan{
		rootLines:       rootLines,
		rootAliases:     rootAliases,
		aliasRootByPath: aliasRootByPath,
		tableCost:       aliasedMetadataOverheadCost(budget, rootLines),
	}, true
}

// extensionSkillAliasRoot derives the alias root for an extension locator from
// its leading URI segments (Rust executor alias_root from discovery paths).
func extensionSkillAliasRoot(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	scheme := ""
	trimmed := path
	if schemeIndex := strings.Index(trimmed, "://"); schemeIndex >= 0 {
		scheme = trimmed[:schemeIndex+3]
		trimmed = trimmed[schemeIndex+3:]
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

func applySkillAliases(lines []skillRenderLine, plan *skillAliasPlan) []skillRenderLine {
	return applySkillAliasesWithPolicy(lines, plan, skillCatalogPolicy{})
}

func applySkillAliasesWithPolicy(lines []skillRenderLine, plan *skillAliasPlan, policy skillCatalogPolicy) []skillRenderLine {
	if plan == nil {
		return lines
	}
	out := make([]skillRenderLine, 0, len(lines))
	for _, line := range lines {
		originalPath := line.path
		if aliasRoot := plan.aliasRootByPath[line.path]; aliasRoot != "" {
			if alias := plan.rootAliases[aliasRoot]; alias != "" {
				if relative, ok := extensionSkillPathRelativeToRoot(line.path, aliasRoot); ok {
					line.path = alias + "/" + relative
				}
			}
		}
		if policy.compressHostPaths && line.path != originalPath {
			if root, ok := compactSkillRoot(line.canonicalName, line.path); ok {
				line.path = root
				line.compactPath = true
			}
		}
		out = append(out, line)
	}
	return out
}

// compactSkillRoot returns the root alias only when the aliased locator can be
// reconstructed exactly from the canonical skill name (Rust #65791
// host_aliases::compact_root).
func compactSkillRoot(name string, alias string) (string, bool) {
	root, relative, ok := strings.Cut(alias, "/")
	if !ok {
		return "", false
	}
	folder, ok := strings.CutSuffix(relative, "/SKILL.md")
	if !ok {
		return "", false
	}
	leaf := name
	if strings.Contains(name, ":") {
		plugin, suffix, found := strings.Cut(name, ":")
		if !found || plugin == "" || strings.Contains(suffix, ":") {
			return "", false
		}
		leaf = suffix
	}
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\\") || folder != leaf {
		return "", false
	}
	return root, true
}

func skillRenderLinesHaveCompactPaths(lines []skillRenderLine) bool {
	for _, line := range lines {
		if line.compactPath {
			return true
		}
	}
	return false
}

func skillAliasPlanCostForPolicy(lines []skillRenderLine, plan *skillAliasPlan, budget SkillMetadataBudget, policy skillCatalogPolicy) int {
	applied := applySkillAliasesWithPolicy(lines, plan, policy)
	policy.compactPaths = skillRenderLinesHaveCompactPaths(applied)
	return aliasedMetadataOverheadCostWithPolicy(budget, plan.rootLines, policy)
}

// extensionSkillPathRelativeToRoot computes the path relative to an extension
// alias root, tolerating a URI scheme prefix (Rust aliases.rs shorten).
func extensionSkillPathRelativeToRoot(path string, root string) (string, bool) {
	root = strings.TrimSpace(root)
	path = strings.TrimSpace(path)
	if root == "" || path == "" {
		return "", false
	}
	scheme := ""
	if index := strings.Index(path, "://"); index >= 0 {
		scheme = path[:index+3]
		path = path[index+3:]
	}
	if scheme != "" && strings.HasPrefix(root, scheme) {
		root = strings.TrimPrefix(root, scheme)
	}
	path = strings.Trim(path, "/")
	root = strings.Trim(root, "/")
	if path == root {
		return "", true
	}
	prefix := root
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	relative, ok := strings.CutPrefix(path, prefix)
	if !ok || relative == "" || strings.HasPrefix(relative, "../") {
		return "", false
	}
	return relative, true
}

func aliasedRenderIsBetter(aliasedLines []string, aliasedReport *SkillRenderReport, aliasedRootLines []string, absoluteLines []string, absoluteReport *SkillRenderReport, absoluteRootLines []string, budget SkillMetadataBudget) bool {
	return aliasedRenderIsBetterWithPolicy(aliasedLines, aliasedReport, aliasedRootLines, absoluteLines, absoluteReport, absoluteRootLines, budget, skillCatalogPolicy{})
}

func aliasedRenderIsBetterWithPolicy(aliasedLines []string, aliasedReport *SkillRenderReport, aliasedRootLines []string, absoluteLines []string, absoluteReport *SkillRenderReport, absoluteRootLines []string, budget SkillMetadataBudget, policy skillCatalogPolicy) bool {
	if aliasedReport.IncludedCount != absoluteReport.IncludedCount {
		return aliasedReport.IncludedCount > absoluteReport.IncludedCount
	}
	if aliasedReport.TruncatedDescriptionChars != absoluteReport.TruncatedDescriptionChars {
		return aliasedReport.TruncatedDescriptionChars < absoluteReport.TruncatedDescriptionChars
	}
	return availableSkillsCostWithPolicy(budget, aliasedRootLines, aliasedLines, policy) < availableSkillsCostWithPolicy(budget, absoluteRootLines, absoluteLines, policy)
}

func availableSkillsCost(budget SkillMetadataBudget, rootLines []string, skillLines []string) int {
	return availableSkillsCostWithPolicy(budget, rootLines, skillLines, skillCatalogPolicy{})
}

func availableSkillsCostWithPolicy(budget SkillMetadataBudget, rootLines []string, skillLines []string, policy skillCatalogPolicy) int {
	cost := linesCost(budget, skillLines)
	if len(rootLines) > 0 {
		cost += aliasedMetadataOverheadCostWithPolicy(budget, rootLines, policy)
	}
	return cost
}

func linesCost(budget SkillMetadataBudget, lines []string) int {
	cost := 0
	for _, line := range lines {
		cost += budget.cost(line + "\n")
	}
	return cost
}

func aliasedMetadataOverheadCost(budget SkillMetadataBudget, skillRootLines []string) int {
	return aliasedMetadataOverheadCostWithPolicy(budget, skillRootLines, skillCatalogPolicy{})
}

func aliasedMetadataOverheadCostWithPolicy(budget SkillMetadataBudget, skillRootLines []string, policy skillCatalogPolicy) int {
	absoluteCost := budget.cost(renderAvailableSkillsBudgetBodyWithPolicy(nil, nil, policy))
	aliasedCost := budget.cost(renderAvailableSkillsBudgetBodyWithPolicy(skillRootLines, nil, policy))
	if aliasedCost < absoluteCost {
		return 0
	}
	return aliasedCost - absoluteCost
}

func renderAvailableSkillsBudgetBody(skillRootLines []string, skillLines []string) string {
	return renderAvailableSkillsBudgetBodyWithPolicy(skillRootLines, skillLines, skillCatalogPolicy{})
}

func renderAvailableSkillsBudgetBodyWithPolicy(skillRootLines []string, skillLines []string, policy skillCatalogPolicy) string {
	var lines []string
	lines = append(lines, "## Skills")
	if policy.pathlessHostSkills {
		lines = append(lines, skillCatalogIntro("A skill is a set of instructions provided through a `SKILL.md` source. Below is the list of skills that can be used. Each host skill is identified by its name or a public read handle.", policy))
	} else if len(skillRootLines) == 0 {
		lines = append(lines, skillCatalogIntro(SkillsIntroWithAbsolutePaths, policy))
	} else {
		intro := SkillsIntroWithAliases
		if policy.compactPaths {
			intro = SkillsIntroWithCompactPaths
		}
		lines = append(lines, skillCatalogIntro(intro, policy))
		if !policy.pathlessHostSkills {
			lines = append(lines, "### Skill roots")
			lines = append(lines, skillRootLines...)
		}
	}
	lines = append(lines, "### Available skills")
	lines = append(lines, skillLines...)
	return "\n" + strings.Join(lines, "\n") + "\n"
}

func allocateDescriptionBudget(lines []skillRenderLine, budget SkillMetadataBudget, remaining int) []int {
	allocations := make([]int, len(lines))
	for remaining > 0 {
		progressed := false
		for i, line := range lines {
			descriptionChars := len([]rune(line.description))
			if allocations[i] >= descriptionChars {
				continue
			}
			current := line.renderWithDescriptionChars(allocations[i])
			next := line.renderWithDescriptionChars(allocations[i] + 1)
			addedCost := budget.cost(next+"\n") - budget.cost(current+"\n")
			if addedCost <= 0 {
				addedCost = 1
			}
			if addedCost > remaining {
				continue
			}
			allocations[i]++
			remaining -= addedCost
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return allocations
}

func renderAvailableSkillsBody(skillRootLines []string, skillLines []string, includeUsageInstructions bool) string {
	return renderAvailableSkillsBodyWithPolicy(skillRootLines, skillLines, includeUsageInstructions, skillCatalogPolicy{})
}

func renderAvailableSkillsBodyWithPolicy(skillRootLines []string, skillLines []string, includeUsageInstructions bool, policy skillCatalogPolicy) string {
	body := renderAvailableSkillsSnapshotBodyWithPolicy(skillRootLines, skillLines, includeUsageInstructions, policy)
	return "\n" + SkillsInstructionsOpenTag + body + SkillsInstructionsCloseTag + "\n"
}

func renderAvailableSkillsSnapshotBodyWithPolicy(skillRootLines []string, skillLines []string, includeUsageInstructions bool, policy skillCatalogPolicy) string {
	intro := SkillsIntroWithAbsolutePaths
	howToUse := SkillsHowToUseWithAbsolutePaths
	if policy.pathlessHostSkills {
		intro = "A skill is a set of instructions provided through a `SKILL.md` source. Below is the list of skills that can be used. Each host skill is identified by its name or a public read handle."
		howToUse = strings.ReplaceAll(howToUse, "`file` entries live on the host filesystem", "Host skills are identified by their public read handles")
		howToUse = strings.ReplaceAll(howToUse, "For a `file` entry, open the listed path.", "For a host skill, pass the listed name or handle to `skills.read` as `package`.")
		howToUse = strings.ReplaceAll(howToUse, "source locator", "name or public read handle")
		howToUse = strings.ReplaceAll(howToUse, "do not treat `skill://` identifiers as filesystem paths", "use the package returned by `skills.list`")
	}
	if len(skillRootLines) > 0 && !policy.pathlessHostSkills {
		intro = SkillsIntroWithAliases
		if policy.compactPaths {
			intro = SkillsIntroWithCompactPaths
		}
		howToUse = SkillsHowToUseWithAliases
	}
	intro = skillCatalogIntro(intro, policy)
	if policy.omitDescriptions {
		howToUse = skillCatalogUsageInstructionsWithoutDescriptions(howToUse)
	}

	var builder strings.Builder
	builder.WriteString("\n")
	builder.WriteString("## Skills\n")
	builder.WriteString(intro)
	builder.WriteString("\n")
	if len(skillRootLines) > 0 && !policy.pathlessHostSkills {
		builder.WriteString("### Skill roots\n")
		builder.WriteString(strings.Join(skillRootLines, "\n"))
		builder.WriteString("\n")
	}
	if containsSkillPackageLocator(skillLines) {
		builder.WriteString("Read a skill package directly with `skills.read({\"package\":\"<package>\"})` to read its `SKILL.md`; root aliases are resolved automatically. To read another file from that skill, use the same `package` and pass the file's complete `skill://` identifier as `resource`. If the package is not provided, use `skills.list` to find it.\n")
	}
	builder.WriteString("### Available skills\n")
	builder.WriteString(strings.Join(skillLines, "\n"))
	if includeUsageInstructions {
		builder.WriteString("\n### How to use skills\n")
		builder.WriteString(howToUse)
	}
	builder.WriteString("\n")
	return builder.String()
}

func containsSkillPackageLocator(skillLines []string) bool {
	for _, line := range skillLines {
		if strings.Contains(line, "(executor package: ") || strings.Contains(line, "(orchestrator package: ") {
			return true
		}
	}
	return false
}

func cleanSkillAliasRoot(root string) string {
	root = strings.TrimSpace(strings.ReplaceAll(root, "\\", "/"))
	if root == "" || strings.Contains(root, "://") {
		return ""
	}
	root = strings.ReplaceAll(filepath.Clean(root), "\\", "/")
	for strings.HasSuffix(root, "/") && root != "/" && !strings.HasSuffix(root, ":/") {
		root = strings.TrimSuffix(root, "/")
	}
	return root
}

func cleanSkillAliasPath(path string) string {
	path = strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	if path == "" || strings.Contains(path, "://") {
		return path
	}
	return strings.ReplaceAll(filepath.Clean(path), "\\", "/")
}

func skillPathHasRoot(path string, root string) bool {
	_, ok := skillPathRelativeToRoot(path, root)
	return ok
}

func skillPathRelativeToRoot(path string, root string) (string, bool) {
	root = cleanSkillAliasRoot(root)
	path = cleanSkillAliasPath(path)
	if root == "" || path == "" || strings.Contains(path, "://") {
		return "", false
	}
	if path == root {
		return "", true
	}
	prefix := root
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	relative, ok := strings.CutPrefix(path, prefix)
	if !ok || relative == "" || strings.HasPrefix(relative, "../") {
		return "", false
	}
	return relative, true
}

func pluginVersionSkillCountsForSkillRoots(roots []string) map[string]int {
	counts := map[string]int{}
	for _, root := range roots {
		if versionBase, ok := pluginVersionBase(root); ok {
			counts[versionBase]++
		}
	}
	return counts
}

func aliasRootForSkillRoot(root string, pluginVersionCounts map[string]int) (string, bool) {
	versionBase, ok := pluginVersionBase(root)
	if !ok {
		return root, true
	}
	if pluginVersionCounts[versionBase] > 1 {
		return root, true
	}
	if marketplaceBase, ok := pluginMarketplaceBase(root); ok {
		return marketplaceBase, true
	}
	return root, true
}

func pluginMarketplaceBase(path string) (string, bool) {
	path = cleanSkillAliasRoot(path)
	if path == "" {
		return "", false
	}
	parts := strings.Split(path, "/")
	for i := len(parts) - 1; i >= 2; i-- {
		if parts[i-1] == "cache" && parts[i-2] == "plugins" {
			return strings.Join(parts[:i+1], "/"), true
		}
	}
	return "", false
}

func pluginVersionBase(path string) (string, bool) {
	marketplaceBase, ok := pluginMarketplaceBase(path)
	if !ok {
		return "", false
	}
	relative, ok := skillPathRelativeToRoot(path, marketplaceBase)
	if !ok {
		return "", false
	}
	parts := strings.Split(relative, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return marketplaceBase + "/" + parts[0] + "/" + parts[1], true
}

func skillRenderWarning(report *SkillRenderReport, budget SkillMetadataBudget) *string {
	return skillRenderWarningWithPolicy(report, budget, false)
}

func skillRenderWarningWithPolicy(report *SkillRenderReport, budget SkillMetadataBudget, catalogDeltas bool) *string {
	if report == nil {
		return nil
	}
	if report.OmittedCount > 0 {
		if catalogDeltas {
			message := "Exceeded skills context budget. Some skills were not included in the model-visible skills list."
			return &message
		}
		word := "skills"
		verb := "were"
		if report.OmittedCount == 1 {
			word = "skill"
			verb = "was"
		}
		prefix := "Exceeded skills context budget."
		if budget.Kind == SkillMetadataBudgetTokens && !budget.Configured {
			prefix = fmt.Sprintf("Exceeded skills context budget of %d%%.", SkillMetadataContextWindowPercent)
		}
		message := fmt.Sprintf("%s All skill descriptions were removed and %d additional %s %s not included in the model-visible skills list.", prefix, report.OmittedCount, word, verb)
		return &message
	}
	// Rust #46070: shortening descriptions to fit the budget is expected and no
	// longer warns; only omitted skills do.
	return nil
}

func (b SkillMetadataBudget) cost(value string) int {
	if b.Kind == SkillMetadataBudgetTokens {
		bytes := len(value)
		return (bytes + 3) / 4
	}
	return len([]rune(value))
}

func (l skillRenderLine) renderFull() string {
	return l.renderWithDescription(l.description)
}

func (l skillRenderLine) renderMinimum() string {
	return l.renderWithDescription("")
}

func (l skillRenderLine) renderWithDescriptionChars(chars int) string {
	if chars <= 0 {
		return l.renderMinimum()
	}
	descriptionRunes := []rune(l.description)
	if chars > len(descriptionRunes) {
		chars = len(descriptionRunes)
	}
	return l.renderWithDescription(string(descriptionRunes[:chars]))
}

func (l skillRenderLine) renderWithDescription(description string) string {
	if l.pathlessHost {
		if description == "" {
			return fmt.Sprintf("- %s", l.name)
		}
		return fmt.Sprintf("- %s: %s", l.name, description)
	}
	path := l.path
	if path == "" {
		path = filepath.ToSlash(filepath.Join("skills", l.name, SkillDescriptionTruncatedSuffix))
	}
	if l.compactPath {
		if description == "" {
			return fmt.Sprintf("- %s [%s]", l.name, path)
		}
		return fmt.Sprintf("- %s [%s]: %s", l.name, path, description)
	}
	locatorKind := strings.TrimSpace(l.locatorKind)
	if locatorKind == "" {
		locatorKind = "file"
	}
	if description == "" {
		return fmt.Sprintf("- %s: (%s: %s)", l.name, locatorKind, path)
	}
	return fmt.Sprintf("- %s: %s (%s: %s)", l.name, description, locatorKind, path)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func truncateSkillDescription(description string) string {
	runes := []rune(description)
	if len(runes) <= MaxDefaultContextSkillDescriptionLen {
		return description
	}
	suffixLen := len([]rune(SkillDescriptionTruncatedSuffix))
	prefixLen := MaxDefaultContextSkillDescriptionLen - suffixLen
	if prefixLen < 0 {
		prefixLen = 0
	}
	return string(runes[:prefixLen]) + SkillDescriptionTruncatedSuffix
}

func skillScopeRank(scope string) int {
	switch strings.ToLower(scope) {
	case "system":
		return 0
	case "admin":
		return 1
	case "repo":
		return 2
	case "user":
		return 3
	default:
		return 4
	}
}
