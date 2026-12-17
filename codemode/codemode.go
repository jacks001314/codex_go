package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"codex_go/jsonschema"
	"codex_go/model"
	"codex_go/tool"
)

const (
	PublicToolName = "exec"
	WaitToolName   = "wait"
)

const FreeformGrammar = `
start: pragma_source | plain_source
pragma_source: PRAGMA_LINE NEWLINE SOURCE
plain_source: SOURCE

PRAGMA_LINE: /[ \t]*\/\/ @exec:[^\r\n]*/
NEWLINE: /\r?\n/
SOURCE: /[\s\S]+/
`

// maxMixedModeDeclarationBytes mirrors Rust's MAX_MIXED_MODE_DECLARATION_BYTES
// (Rust #65223): mixed mode adds exec-only declarations on top of the directly
// exposed tools, so the aggregate matches the agent-plugin MCP budget and a
// default-sized 16 KB schema still fits.
const maxMixedModeDeclarationBytes = 64_000

// omittedExecToolsGuidance mirrors Rust's OMITTED_EXEC_TOOLS_GUIDANCE. It is
// emitted only when the mixed-mode declaration budget drops a declaration.
const omittedExecToolsGuidance = "Check `ALL_TOOLS` for the signatures and instructions of exec-only tools omitted here."

// deferredNestedToolsGuidance mirrors Rust's `DEFERRED_NESTED_TOOLS_GUIDANCE`
// (#50562): it is emitted unconditionally because tool availability can change
// between calls, so conditioning it on the current catalog would change the
// `exec` description mid-session.
const deferredNestedToolsGuidance = "Some deferred nested tools may be omitted from this description. They are still available on the global `tools` object and listed in `ALL_TOOLS`.\n" +
	"To find one, filter `ALL_TOOLS` by `name` and `description`.\n\n" +
	"Tool availability can change between calls."

// legacyNestedToolTypes and legacyAllTools are the flag-off halves of Rust's
// exec description (##64939). The structured catalog replaces them with the
// signature-aware lines below.
const legacyNestedToolTypes = "- Nested tool methods take either a string or an object as their input argument.\n" +
	"- Nested tools return either an object or a string, based on the description."

const signatureNestedToolTypes = "- Nested tools take a string or an object. Each tool’s signature shows its argument and return types."

const legacyAllTools = "- `ALL_TOOLS`: metadata for the enabled nested tools as `{ name, description }` entries."

const signatureAllTools = "- `ALL_TOOLS`: metadata for the enabled nested tools as `{ name, description, signature }` entries."

// ToolCatalogFormat selects how Code Mode presents tool metadata in ALL_TOOLS
// (Rust code-mode-protocol `ToolCatalogFormat`, #64939).
type ToolCatalogFormat = tool.CodeModeToolCatalogFormat

const (
	// ToolCatalogFormatLegacy keeps the historical `{ name, description }` shape.
	ToolCatalogFormatLegacy = tool.CodeModeToolCatalogLegacy
	// ToolCatalogFormatStructured adds each tool's TypeScript signature.
	ToolCatalogFormatStructured = tool.CodeModeToolCatalogStructured
)

// mcpTypescriptPreamble mirrors Rust's `MCP_TYPESCRIPT_PREAMBLE`: the shared MCP
// TypeScript definitions emitted whenever `code_mode_only` is enabled (Rust
// #47118/#50536). Tool declarations reference these types, so the section is
// included regardless of whether any available tool currently has an MCP output
// schema.
const mcpTypescriptPreamble = `type Role = "user" | "assistant";
type MetaObject = Record<string, unknown>;
type Annotations = {
  audience?: Role[];
  priority?: number;
  lastModified?: string;
};
type Icon = {
  src: string;
  mimeType?: string;
  sizes?: string[];
  theme?: "light" | "dark";
};
type TextResourceContents = {
  uri: string;
  mimeType?: string;
  _meta?: MetaObject;
  text: string;
};
type BlobResourceContents = {
  uri: string;
  mimeType?: string;
  _meta?: MetaObject;
  blob: string;
};
type TextContent = {
  type: "text";
  text: string;
  annotations?: Annotations;
  _meta?: MetaObject;
};
type ImageContent = {
  type: "image";
  data: string;
  mimeType: string;
  annotations?: Annotations;
  _meta?: MetaObject;
};
type AudioContent = {
  type: "audio";
  data: string;
  mimeType: string;
  annotations?: Annotations;
  _meta?: MetaObject;
};
type ResourceLink = {
  icons?: Icon[];
  name: string;
  title?: string;
  uri: string;
  description?: string;
  mimeType?: string;
  annotations?: Annotations;
  size?: number;
  _meta?: MetaObject;
  type: "resource_link";
};
type EmbeddedResource = {
  type: "resource";
  resource: TextResourceContents | BlobResourceContents;
  annotations?: Annotations;
  _meta?: MetaObject;
};
type ContentBlock =
  | TextContent
  | ImageContent
  | AudioContent
  | ResourceLink
  | EmbeddedResource;
type CallToolResult<TStructured = { [key: string]: unknown }> = {
  _meta?: MetaObject;
  content: ContentBlock[];
  isError?: boolean;
  structuredContent?: TStructured;
  [key: string]: unknown;
};`

// execDescriptionTemplate is Rust's EXEC_DESCRIPTION_TEMPLATE verbatim; the
// bundled text is model-visible whenever the catalog carries no override.
const execDescriptionTemplate = tool.CodeModeExecDescriptionTemplate

var (
	ErrCellNotFound = errors.New("code mode cell not found")
	ErrCellComplete = errors.New("code mode cell already complete")
)

type ToolKind string

const (
	ToolKindFunction ToolKind = "function"
	ToolKindFreeform ToolKind = "freeform"
)

type ToolDefinition struct {
	Name                string         `json:"name"`
	ToolName            tool.ToolName  `json:"tool_name"`
	Description         string         `json:"description"`
	Kind                ToolKind       `json:"kind"`
	InputSchema         map[string]any `json:"input_schema,omitempty"`
	InputSchemaMaxBytes int            `json:"-"`
	// InputSchemaInferredTypes lists the JSON pointers whose `type` the schema
	// policy inferred for Responses compatibility (Rust #65597). A composed
	// signature omits them, because they would exclude every non-object value.
	InputSchemaInferredTypes []string `json:"-"`
	// CodeModeSchemaHints restores constraints the Responses schema subset
	// removes before the input signature is rendered (Rust #68753).
	CodeModeSchemaHints []jsonschema.CodeModeSchemaHint `json:"-"`
	// Composition selects how composed schemas render in this definition's
	// signature (Rust #65597). The zero value keeps the legacy rendering.
	Composition SchemaComposition `json:"-"`
	// Signature is the rendered TypeScript signature a structured ALL_TOOLS
	// entry exposes separately from the description (Rust #64939).
	Signature    string         `json:"signature,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
}

type NamespaceDescription struct {
	Name        string
	Description string
}

// ExecDefinition is one independently replaceable Code Mode catalog entry.
// Key is the stable identity shown in removal notices; Description is the
// complete replacement text sent in an incremental update (Rust #60157).
type ExecDefinition struct {
	Key         string
	Description string
}

// ExecDefinitions is the granular comparison state for functions.exec.
type ExecDefinitions struct {
	Entries          []ExecDefinition
	HelperSignatures string
	Advertised       bool
}

type FreeformSpec struct {
	Name        string
	Description string
	Syntax      string
	Grammar     string
}

type WaitSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}

type ToolSurface struct {
	Definitions            []ToolDefinition
	Exec                   FreeformSpec
	Wait                   WaitSpec
	DeferredToolsAvailable bool
}

type ExecRequest struct {
	Source string
	Pragma string
}

type WaitParams struct {
	CellID      string `json:"cell_id"`
	YieldTimeMS int    `json:"yield_time_ms,omitempty"`
	MaxTokens   int    `json:"max_tokens,omitempty"`
	Terminate   bool   `json:"terminate,omitempty"`
}

func IsNestedTool(name string) bool {
	return name != "" && name != PublicToolName && name != WaitToolName
}

func IsPublicToolName(name tool.ToolName) bool {
	return name.Namespace == "" && name.Name == PublicToolName
}

func HasExecTool(specs []tool.Spec) bool {
	for _, spec := range specs {
		if IsPublicToolName(spec.Name) && spec.Freeform != nil {
			return true
		}
	}
	return false
}

func NameForToolName(name tool.ToolName) string {
	if name.Namespace == "" {
		return name.Name
	}
	if strings.HasSuffix(name.Namespace, "_") || strings.HasPrefix(name.Name, "_") {
		return name.Namespace + name.Name
	}
	return name.Namespace + "__" + name.Name
}

func BuildExecTool(definitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool) FreeformSpec {
	return FreeformSpec{
		Name:        PublicToolName,
		Description: BuildExecToolDescription(definitions, namespaces, codeModeOnly, deferredToolsAvailable),
		Syntax:      "lark",
		Grammar:     FreeformGrammar,
	}
}

func BuildWaitTool() WaitSpec {
	return BuildWaitToolWithMessages(nil)
}

// BuildWaitToolWithMessages applies the catalog's wait description and
// parameter schema. Invalid or unsupported schemas retain the bundled shape.
func BuildWaitToolWithMessages(messages *model.CodeModeToolMessages) WaitSpec {
	return WaitSpec{
		Name:        WaitToolName,
		Description: WaitToolDescription(messages),
		Parameters:  WaitToolInputSchema(messages),
	}
}

func WaitToolDescription(messages *model.CodeModeToolMessages) string {
	if messages != nil && messages.Wait != nil && messages.Wait.Description != nil {
		return *messages.Wait.Description
	}
	return fmt.Sprintf("Waits on a yielded `%s` cell and returns new output or completion.\n%s", PublicToolName, BuildWaitToolDescription())
}

func BuildToolSurface(registry *tool.Registry, namespaces map[string]NamespaceDescription, codeModeOnly bool) *ToolSurface {
	specs := []tool.Spec{}
	deferred := false
	if registry != nil {
		for _, spec := range registry.NamesAsSpecs() {
			if spec.Exposure == tool.ExposureHidden {
				continue
			}
			if tool.IsDeferred(spec.Exposure) {
				deferred = true
				continue
			}
			specs = append(specs, spec)
		}
	}
	definitions := CollectPromptDefinitions(specs)
	return &ToolSurface{
		Definitions:            definitions,
		Exec:                   BuildExecTool(definitions, namespaces, codeModeOnly, deferred),
		Wait:                   BuildWaitTool(),
		DeferredToolsAvailable: deferred,
	}
}

func BuildExecToolDescription(definitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool) string {
	return BuildExecToolDescriptionWithDeferred(definitions, nil, namespaces, codeModeOnly, deferredToolsAvailable)
}

func BuildExecToolDescriptionWithDeferred(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool) string {
	return BuildExecToolDescriptionWithOptions(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, nil, 10000, "")
}

// BuildExecToolDescriptionWithOptions applies model-catalog Code Mode messages
// to the exec description. Catalog exec text supports the literal
// {{ default_exec_yield_time_ms }} and {{ image_helper }} placeholders; empty
// guidance strings suppress those sections.
func BuildExecToolDescriptionWithOptions(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageHelper string) string {
	return buildExecToolDescription(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageHelper, containsToolSearchDefinition(definitions), ToolCatalogFormatLegacy)
}

// buildExecToolDescription renders the exec description with an already resolved
// deferred-tool discovery mode. Rust resolves that mode from every nested tool
// spec (Rust #65223), so mixed mode still appends the tool-search guidance for a
// search tool whose declaration the description does not carry.
func buildExecToolDescription(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageHelper string, rankedSearch bool, catalogFormat ToolCatalogFormat) string {
	// Rust #50562: the discovery guidance is always present so the `exec`
	// description stays stable as the deferred-tool catalog changes.
	template := execDescriptionTemplate
	catalogOverride := false
	if messages != nil && messages.Exec != nil && messages.Exec.Description != nil {
		template = *messages.Exec.Description
		catalogOverride = true
	}
	if catalogFormat == ToolCatalogFormatStructured && !catalogOverride {
		// Rust #64939: the structured catalog documents the signature field and
		// the shorter nested-tool explanation.
		template = strings.Replace(template, legacyNestedToolTypes, signatureNestedToolTypes, 1)
		template = strings.Replace(template, legacyAllTools, signatureAllTools, 1)
	}
	template = strings.ReplaceAll(template, "{{ default_exec_yield_time_ms }}", strconv.Itoa(defaultExecYieldTimeMS))
	template = strings.ReplaceAll(template, "{{ image_helper }}", imageHelper)
	guidance := deferredNestedToolsGuidance
	if messages != nil && messages.DeferredNestedToolsGuidance != nil {
		guidance = *messages.DeferredNestedToolsGuidance
	}
	// Rust's DeferredToolDiscovery::RankedSearch appends the tool-search guidance
	// outside code_mode_only, where the enabled search tool's own description is
	// not rendered below.
	if !codeModeOnly && rankedSearch {
		guidance += "\n\n" + tool.CodeModeToolSearchGuidance
	}
	sections := make([]string, 0, 5)
	if template != "" {
		sections = append(sections, template)
	}
	if catalogFormat == ToolCatalogFormatStructured && catalogOverride {
		// A catalog exec template replaces the bundled text, so the ALL_TOOLS
		// shape note becomes its own section (Rust #64939).
		sections = append(sections, signatureAllTools)
	}
	if guidance != "" {
		sections = append(sections, guidance)
	}
	// Rust #65223: mixed mode renders the declarations of exec-only tools on top
	// of the direct tools, which carry their own JavaScript declarations.
	if !codeModeOnly && len(definitions) == 0 {
		return strings.Join(sections, "\n\n")
	}

	// Rust #50536: include the shared MCP TypeScript preamble whenever
	// code_mode_only is enabled, regardless of the available tools' output
	// schemas, so the generated declarations always resolve. Rust #65223 keeps
	// it next to the exec-only declarations mixed mode now renders.
	preamble := mcpTypescriptPreamble
	if messages != nil && messages.McpTypescriptPreamble != nil {
		preamble = *messages.McpTypescriptPreamble
	}
	sharedTypes := ""
	if preamble != "" {
		sharedTypes = "Shared MCP Types:\n```ts\n" + preamble + "\n```"
	}
	remainingBytes := maxMixedModeDeclarationBytes - len(omittedExecToolsGuidance) - 2
	if sharedTypes != "" {
		remainingBytes -= len(sharedTypes) + 2
	}
	if remainingBytes < 0 {
		remainingBytes = 0
	}
	omittedTools := false
	nestedSections := make([]string, 0, len(definitions))

	definitions = SortDefinitions(definitions)
	currentNamespace := ""
	namespaceInitialized := false
	for _, definition := range definitions {
		if !IsNestedTool(definition.Name) {
			continue
		}
		namespace := definition.ToolName.Namespace
		header := ""
		if !namespaceInitialized || namespace != currentNamespace {
			if namespaceDescription, ok := namespaces[namespace]; ok {
				description := strings.TrimSpace(namespaceDescription.Description)
				if description != "" {
					name := strings.TrimSpace(namespaceDescription.Name)
					if name == "" {
						name = namespace
					}
					header = "## " + name + "\n" + description
				}
			}
		}
		globalName := NormalizeIdentifier(definition.Name)
		heading := "### `" + globalName + "`"
		if globalName != definition.Name {
			heading += " (`" + definition.Name + "`)"
		}
		section := heading + "\n" + strings.TrimSpace(RenderSample(definition))
		if !codeModeOnly {
			// Cap the declarations mixed mode adds to direct tools, keeping a
			// declaration and its namespace instructions together so an
			// oversized namespace is dropped whole and stays reachable through
			// ALL_TOOLS.
			bytes := len(section) + 2
			if header != "" {
				bytes += len(header) + 2
			}
			if bytes > remainingBytes {
				omittedTools = true
				continue
			}
			remainingBytes -= bytes
		}
		currentNamespace = namespace
		namespaceInitialized = true
		if header != "" {
			nestedSections = append(nestedSections, header)
		}
		nestedSections = append(nestedSections, section)
	}
	if omittedTools {
		sections = append(sections, omittedExecToolsGuidance)
	}
	if codeModeOnly || len(nestedSections) > 0 {
		if sharedTypes != "" {
			sections = append(sections, sharedTypes)
		}
		sections = append(sections, nestedSections...)
	}
	return strings.Join(sections, "\n\n")
}

// CollectExecDefinitions derives the granular functions.exec catalog from the
// same sorted definitions and rendered description used by the full tool
// declaration. It keeps common helper signatures separate so a helper change
// refreshes the full declaration while nested tool changes remain append-only.
func CollectExecDefinitions(definitions []ToolDefinition, namespaces map[string]NamespaceDescription, execDescription string, catalogFormat ToolCatalogFormat) *ExecDefinitions {
	result := &ExecDefinitions{Advertised: true}
	seenNamespaces := map[string]struct{}{}
	for _, definition := range SortDefinitions(definitions) {
		if !IsNestedTool(definition.Name) {
			continue
		}
		namespace := definition.ToolName.Namespace
		if namespaceDescription, ok := namespaces[namespace]; ok {
			name := strings.TrimSpace(namespaceDescription.Name)
			if name == "" {
				name = namespace
			}
			instructions := strings.TrimSpace(namespaceDescription.Description)
			if instructions != "" {
				if _, seen := seenNamespaces[name]; !seen {
					seenNamespaces[name] = struct{}{}
					result.Entries = append(result.Entries, ExecDefinition{
						Key:         "Namespace instructions: " + name,
						Description: "## " + name + "\n" + instructions,
					})
				}
			}
		}
		globalName := NormalizeIdentifier(definition.Name)
		heading := "### `" + globalName + "`"
		if globalName != definition.Name {
			heading += " (`" + definition.Name + "`)"
		}
		result.Entries = append(result.Entries, ExecDefinition{
			Key:         "Tool: tools." + globalName,
			Description: heading + "\n" + strings.TrimSpace(RenderSample(definition)),
		})
	}

	signatures := make([]string, 0, 12)
	for _, line := range strings.Split(execDescription, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Shared MCP Types:") || strings.HasPrefix(trimmed, "## ") {
			break
		}
		trimmed = strings.TrimPrefix(trimmed, "- ")
		if !strings.HasPrefix(trimmed, "`") {
			continue
		}
		if signature, _, ok := strings.Cut(strings.TrimPrefix(trimmed, "`"), "`:"); ok {
			signatures = append(signatures, signature)
		}
	}
	if catalogFormat == ToolCatalogFormatStructured {
		signatures = append(signatures, "ALL_TOOLS:signature")
	}
	result.HelperSignatures = strings.Join(signatures, "\n")
	return result
}

// BuildExecToolDescriptionWithVisibility renders the bundled description with
// Rust's image-helper variant: image detail values stay documented unless the
// unified image budget hides them (codex-rs ImageDetailVisibility).
func BuildExecToolDescriptionWithVisibility(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageDetailHidden bool) string {
	return BuildExecToolDescriptionWithVisibilityAndDiscovery(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageDetailHidden, containsToolSearchDefinition(definitions))
}

// BuildExecToolDescriptionWithCatalogFormat renders the description for the
// Code Mode catalog format Rust #64939 selects: the structured format documents
// the `signature` field of ALL_TOOLS entries.
func BuildExecToolDescriptionWithCatalogFormat(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageDetailHidden bool, rankedSearch bool, catalogFormat ToolCatalogFormat) string {
	imageHelper := tool.CodeModeLegacyImageHelperDescription
	if imageDetailHidden {
		imageHelper = tool.CodeModeUnifiedImageHelperDescription
	}
	return buildExecToolDescription(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageHelper, rankedSearch, catalogFormat)
}

// BuildExecToolDescriptionWithVisibilityAndDiscovery renders the bundled
// description with both the image-helper variant and the caller's deferred-tool
// discovery mode.
func BuildExecToolDescriptionWithVisibilityAndDiscovery(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageDetailHidden bool, rankedSearch bool) string {
	imageHelper := tool.CodeModeLegacyImageHelperDescription
	if imageDetailHidden {
		imageHelper = tool.CodeModeUnifiedImageHelperDescription
	}
	return buildExecToolDescription(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageHelper, rankedSearch, ToolCatalogFormatLegacy)
}

func containsToolSearchDefinition(definitions []ToolDefinition) bool {
	for _, definition := range definitions {
		if definition.Name == tool.ToolSearchName {
			return true
		}
	}
	return false
}

func BuildWaitToolDescription() string {
	return tool.CodeModeWaitDescriptionTemplate
}

// BuildWaitToolDescriptionWithMessages applies the model catalog's wait
// description. A present empty override suppresses the bundled sentence.
func BuildWaitToolDescriptionWithMessages(messages *model.CodeModeToolMessages) string {
	if messages != nil && messages.Wait != nil && messages.Wait.Description != nil {
		return *messages.Wait.Description
	}
	return BuildWaitToolDescription()
}

// WaitToolInputSchema returns the bundled wait schema, or the catalog override
// when it parses as a supported object schema.
func WaitToolInputSchema(messages *model.CodeModeToolMessages) map[string]any {
	bundled := map[string]any{
		"type":     "object",
		"required": []string{"cell_id"},
		"properties": map[string]any{
			"cell_id":       map[string]any{"type": "string", "description": "Identifier of the running exec cell."},
			"yield_time_ms": map[string]any{"type": "number", "description": "Wait before yielding more output. Defaults to 10000 ms."},
			"max_tokens":    map[string]any{"type": "number", "description": "Output token budget for this wait call. Defaults to 10000 tokens."},
			"terminate":     map[string]any{"type": "boolean", "description": "True stops the running exec cell; false or omitted waits for output."},
		},
	}
	if messages != nil && messages.Wait != nil && messages.Wait.Parameters != nil {
		if parsed, err := tool.ParseCatalogParameters(*messages.Wait.Parameters); err == nil {
			return parsed
		}
	}
	return bundled
}

// compositionForFlag maps a tool spec's composed-rendering flag onto the
// renderer mode.
func compositionForFlag(enabled bool) SchemaComposition {
	if enabled {
		return SchemaCompositionIntersectSiblings
	}
	return SchemaCompositionLegacy
}

// codeModeInputSchema restores provider constraints removed by the Responses
// schema subset and drops types inferred for Responses compatibility inside a
// composition. An inferred `type` would incorrectly exclude null and every
// other non-object value (Rust #65597/#68753).
func codeModeInputSchema(definition ToolDefinition) any {
	if len(definition.CodeModeSchemaHints) == 0 &&
		(definition.Composition != SchemaCompositionIntersectSiblings || len(definition.InputSchemaInferredTypes) == 0) {
		return definition.InputSchema
	}
	schema := cloneSchemaValue(definition.InputSchema)
	for _, hint := range definition.CodeModeSchemaHints {
		node, ok := schemaObjectAtPointer(schema, hint.Path)
		if !ok {
			continue
		}
		if hint.InferredType && definition.Composition == SchemaCompositionIntersectSiblings {
			delete(node, "type")
		}
		if hint.Minimum != "" {
			node["minimum"] = json.Number(hint.Minimum)
		}
		if hint.Maximum != "" {
			node["maximum"] = json.Number(hint.Maximum)
		}
	}
	if definition.Composition == SchemaCompositionIntersectSiblings {
		for _, pointer := range definition.InputSchemaInferredTypes {
			removeSchemaTypeAtPointer(schema, pointer)
		}
	}
	return schema
}

func schemaObjectAtPointer(schema any, pointer string) (map[string]any, bool) {
	segments := []string{}
	if pointer != "" {
		segments = strings.Split(pointer[1:], "/")
	}
	current := schema
	for _, rawSegment := range segments {
		segment := strings.ReplaceAll(strings.ReplaceAll(rawSegment, "~1", "/"), "~0", "~")
		switch container := current.(type) {
		case map[string]any:
			next, exists := container[segment]
			if !exists {
				return nil, false
			}
			current = next
		case []any:
			position, err := strconv.Atoi(segment)
			if err != nil || position < 0 || position >= len(container) {
				return nil, false
			}
			current = container[position]
		default:
			return nil, false
		}
	}
	object, ok := current.(map[string]any)
	return object, ok
}

// cloneSchemaValue copies the JSON values the renderer mutates so omitting an
// inferred type cannot change the tool's registered schema.
func cloneSchemaValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, entry := range typed {
			out[key] = cloneSchemaValue(entry)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, entry := range typed {
			out[index] = cloneSchemaValue(entry)
		}
		return out
	default:
		return value
	}
}

// removeSchemaTypeAtPointer deletes the `type` keyword a JSON pointer addresses.
func removeSchemaTypeAtPointer(schema any, pointer string) {
	segments := []string{}
	if pointer != "" {
		segments = strings.Split(pointer[1:], "/")
	}
	current := schema
	for index, rawSegment := range segments {
		segment := strings.ReplaceAll(strings.ReplaceAll(rawSegment, "~1", "/"), "~0", "~")
		last := index == len(segments)-1
		switch container := current.(type) {
		case map[string]any:
			next, exists := container[segment]
			if !exists {
				return
			}
			if last {
				if object, ok := next.(map[string]any); ok {
					delete(object, "type")
				}
				return
			}
			current = next
		case []any:
			position, err := strconv.Atoi(segment)
			if err != nil || position < 0 || position >= len(container) {
				return
			}
			if last {
				if object, ok := container[position].(map[string]any); ok {
					delete(object, "type")
				}
				return
			}
			current = container[position]
		default:
			return
		}
	}
	if object, ok := current.(map[string]any); ok {
		delete(object, "type")
	}
}

func AugmentToolDefinition(definition ToolDefinition) ToolDefinition {
	if definition.Name == PublicToolName {
		return definition
	}
	definition.Description = RenderSample(definition)
	return definition
}

// RenderSignature renders Rust's `render_code_mode_signature`: the TypeScript
// method signature a structured ALL_TOOLS entry exposes separately from the
// description (Rust #64939).
func RenderSignature(definition ToolDefinition) string {
	if definition.Name == "" {
		return ""
	}
	inputName, inputType, outputType := renderSignatureParts(definition)
	return fmt.Sprintf("%s(%s: %s): Promise<%s>;", NormalizeIdentifier(definition.Name), inputName, inputType, outputType)
}

// renderSignatureParts resolves the declaration's parameter name, input type and
// return type from the definition's schemas.
func renderSignatureParts(definition ToolDefinition) (string, string, string) {
	inputName := "args"
	inputType := RenderJSONSchemaToTypeScriptWithOptions(codeModeInputSchema(definition), SchemaRenderOptions{
		MaxBytes:          definition.InputSchemaMaxBytes,
		Composition:       definition.Composition,
		ShowNumericBounds: true,
	})
	if definition.Kind == ToolKindFreeform {
		inputName = "input"
		inputType = "string"
	}
	renderOutputType := func(schema any) string {
		return RenderJSONSchemaToTypeScriptWithOptions(schema, SchemaRenderOptions{Composition: definition.Composition})
	}
	outputType := renderOutputType(definition.OutputSchema)
	if structured, ok := mcpStructuredContentSchema(definition.OutputSchema); ok {
		structuredType := renderOutputType(structured)
		if structuredType == "unknown" {
			outputType = "CallToolResult"
		} else {
			outputType = "CallToolResult<" + structuredType + ">"
		}
	}
	return inputName, inputType, outputType
}

func RenderSample(definition ToolDefinition) string {
	if definition.Name == "" {
		return ""
	}
	inputName, inputType, outputType := renderSignatureParts(definition)
	declaration := fmt.Sprintf(
		"declare const tools: { %s(%s: %s): Promise<%s>; };",
		NormalizeIdentifier(definition.Name), inputName, inputType, outputType,
	)
	description := strings.TrimSpace(definition.Description)
	if description == "" {
		return "exec tool declaration:\n```ts\n" + declaration + "\n```"
	}
	return description + "\n\nexec tool declaration:\n```ts\n" + declaration + "\n```"
}

func AugmentToolSpec(spec tool.Spec) tool.Spec {
	if spec.Exposure == tool.ExposureDirectModelOnly {
		return spec
	}
	if spec.Name.Key() == tool.ToolSearchName {
		return spec
	}
	definition := toolDefinitionForSpec(spec)
	if !IsNestedTool(definition.Name) {
		return spec
	}
	spec.Description = AugmentToolDefinition(definition).Description
	return spec
}

// toolDefinitionForSpec maps a tool spec onto the Code Mode definition Rust
// builds in `code_mode_tool_definition_for_spec`.
func toolDefinitionForSpec(spec tool.Spec) ToolDefinition {
	outputSchema := spec.OutputSchema
	if len(spec.CodeModeOutputSchema) != 0 {
		outputSchema = spec.CodeModeOutputSchema
	}
	definition := ToolDefinition{
		Name:                     NameForToolName(spec.Name),
		ToolName:                 spec.Name,
		Description:              spec.Description,
		Kind:                     ToolKindFunction,
		InputSchema:              spec.CodeModeInput(),
		InputSchemaMaxBytes:      spec.InputSchemaMaxBytes,
		InputSchemaInferredTypes: spec.InputSchemaInferredTypes,
		CodeModeSchemaHints:      spec.CodeModeSchemaHints,
		Composition:              compositionForFlag(spec.CodeModeSchemaComposition),
		OutputSchema:             outputSchema,
	}
	if spec.Freeform != nil {
		definition.Kind = ToolKindFreeform
		definition.InputSchema = nil
	}
	return definition
}

// RenderSignatureForSpec renders the signature a structured ALL_TOOLS entry
// exposes for this tool (Rust #64939; the Code Mode runtime installs this as its
// signature renderer).
func RenderSignatureForSpec(spec tool.Spec) string {
	if spec.Name.Key() == tool.ToolSearchName {
		return ""
	}
	return RenderSignature(toolDefinitionForSpec(spec))
}

// AugmentDescriptionForSpec renders the description a legacy ALL_TOOLS entry
// exposes: the tool's description with its exec-style declaration appended, the
// way Rust's `augment_tool_definition` does (Rust #64939).
func AugmentDescriptionForSpec(spec tool.Spec) string {
	definition := toolDefinitionForSpec(spec)
	if !IsNestedTool(definition.Name) {
		return spec.Description
	}
	return AugmentToolDefinition(definition).Description
}

func AugmentToolSpecs(specs []tool.Spec) []tool.Spec {
	out := append([]tool.Spec(nil), specs...)
	for index := range out {
		out[index] = AugmentToolSpec(out[index])
	}
	return out
}

func RenderJSONSchemaToTypeScript(schema any) string {
	return RenderJSONSchemaToTypeScriptWithOptions(schema, SchemaRenderOptions{})
}

// RenderJSONSchemaToTypeScriptWithBudget renders an input type with an explicit
// UTF-8 byte budget (Rust #47936). A non-positive budget uses 16,000 bytes.
func RenderJSONSchemaToTypeScriptWithBudget(schema any, maxBytes int) string {
	return RenderJSONSchemaToTypeScriptWithOptions(schema, SchemaRenderOptions{MaxBytes: maxBytes})
}

// SchemaComposition selects whether composition keywords also constrain their
// sibling schema (Rust code-mode-protocol `SchemaComposition`).
type SchemaComposition int

const (
	// SchemaCompositionLegacy keeps the pre-#65597 rendering: a composition
	// keyword replaces the sibling constraints instead of intersecting them.
	SchemaCompositionLegacy SchemaComposition = iota
	// SchemaCompositionIntersectSiblings renders anyOf/oneOf as unions, allOf as
	// intersections, and intersects the composition result with the sibling
	// constraints.
	SchemaCompositionIntersectSiblings
)

// SchemaRenderOptions carries the Code Mode signature settings Rust bundles in
// `CodeModeSchemaOptions`.
type SchemaRenderOptions struct {
	// MaxBytes bounds the rendered type; a non-positive value uses 16,000 bytes.
	MaxBytes int
	// Composition selects the composition rendering mode.
	Composition SchemaComposition
	// ShowNumericBounds annotates number and integer input types with the
	// minimum and maximum provider constraints (Rust #68753).
	ShowNumericBounds bool
}

// RenderJSONSchemaToTypeScriptWithOptions renders a JSON Schema as a TypeScript
// type expression with an explicit budget and composition mode (Rust #65597).
func RenderJSONSchemaToTypeScriptWithOptions(schema any, options SchemaRenderOptions) string {
	maxBytes := options.MaxBytes
	if maxBytes <= 0 {
		maxBytes = maxRenderedSchemaBytes
	}
	renderer := newJSONSchemaTypeRendererWithOptions(schema, maxBytes, options.Composition)
	renderer.showNumericBounds = options.ShowNumericBounds
	rendered := renderer.render(schema)
	if rendered.renderedLen() > maxBytes {
		return "unknown"
	}
	return rendered.String()
}

const (
	// Expose one nested recursive shape, then fall back to `unknown` on the
	// next occurrence so generated tool declarations remain finite.
	maxLocalRefExpansionsPerPath = 2
	// Bound repeated refs and DAG fan-out separately from cycle depth so one
	// compact schema cannot expand into an arbitrarily large model-visible item.
	maxTotalLocalRefExpansions = 32
	// Bound individual schema rendering before assembling the final declaration.
	maxRenderedSchemaBytes = 16000
	// Charge intermediate render strings as they are built so repeated local
	// refs cannot allocate unbounded expanded copies before the final cap runs.
	maxRenderWorkBytes = maxRenderedSchemaBytes * 4
)

type jsonSchemaTypeRenderer struct {
	root                        any
	composition                 SchemaComposition
	nestedSchemaResourceDepth   int
	activeLocalRefExpansions    map[string]int
	remainingLocalRefExpansions int
	remainingRenderWorkBytes    int
	renderWorkBudgetExhausted   bool
	showNumericBounds           bool
}

func newJSONSchemaTypeRenderer(root any) *jsonSchemaTypeRenderer {
	return newJSONSchemaTypeRendererWithOptions(root, maxRenderedSchemaBytes, SchemaCompositionLegacy)
}

func newJSONSchemaTypeRendererWithBudget(root any, maxBytes int) *jsonSchemaTypeRenderer {
	return newJSONSchemaTypeRendererWithOptions(root, maxBytes, SchemaCompositionLegacy)
}

func newJSONSchemaTypeRendererWithOptions(root any, maxBytes int, composition SchemaComposition) *jsonSchemaTypeRenderer {
	if maxBytes <= 0 {
		maxBytes = maxRenderedSchemaBytes
	}
	return &jsonSchemaTypeRenderer{
		root:                        root,
		composition:                 composition,
		activeLocalRefExpansions:    map[string]int{},
		remainingLocalRefExpansions: maxTotalLocalRefExpansions,
		remainingRenderWorkBytes:    maxBytes * 4,
	}
}

func (r *jsonSchemaTypeRenderer) render(schema any) typeExpression {
	return r.renderInContext(schema, schemaContext{kind: schemaContextStandalone})
}

// renderInContext mirrors Rust's JsonSchemaTypeRenderer::render_in_context: the
// context decides whether object/array keywords claim the whole value or only
// one branch of a composition.
func (r *jsonSchemaTypeRenderer) renderInContext(schema any, context schemaContext) typeExpression {
	if r.renderWorkBudgetExhausted {
		return typeUnknown()
	}
	// A nested `$id` starts a new schema resource. Fragment-only refs below it
	// are scoped to that resource, not to the outer document root.
	entersNestedSchemaResource := !sameSchemaValue(schema, r.root) && schemaHasID(schema)
	if entersNestedSchemaResource {
		r.nestedSchemaResourceDepth++
	}
	var rendered typeExpression
	switch typed := schema.(type) {
	case bool:
		if typed {
			rendered = typeUnknown()
		} else {
			rendered = typeAtom("never")
		}
	case map[string]any:
		rendered = r.renderMap(typed, context)
	default:
		rendered = typeUnknown()
	}
	if entersNestedSchemaResource {
		r.nestedSchemaResourceDepth--
	}
	return r.finishRender(rendered)
}

func schemaHasID(schema any) bool {
	object, ok := schemaObject(schema)
	if !ok {
		return false
	}
	_, exists := object["$id"]
	return exists
}

func sameSchemaValue(a any, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	valueA := reflect.ValueOf(a)
	valueB := reflect.ValueOf(b)
	if valueA.Type() != valueB.Type() {
		return false
	}
	switch valueA.Kind() {
	case reflect.Map, reflect.Slice, reflect.Ptr, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return valueA.Pointer() == valueB.Pointer()
	default:
		return a == b
	}
}

func (r *jsonSchemaTypeRenderer) renderMap(object map[string]any, context schemaContext) typeExpression {
	if r.renderWorkBudgetExhausted {
		return typeUnknown()
	}
	if _, ok := object["$ref"]; ok {
		return r.renderRef(object, context)
	}
	if value, exists := object["const"]; exists {
		return typeAtom(r.renderLiteral(value))
	}
	if values := schemaArray(object["enum"]); len(values) > 0 {
		rendered := make([]typeExpression, 0, len(values))
		for _, value := range values {
			literal := r.renderLiteral(value)
			if r.renderWorkBudgetExhausted {
				return typeUnknown()
			}
			if !r.consumeRenderWork(len(literal)) {
				return typeUnknown()
			}
			rendered = append(rendered, typeAtom(literal))
		}
		if len(rendered) > 0 {
			return typeUnion(rendered)
		}
	}
	if _, hasType := object["type"]; r.composition == SchemaCompositionIntersectSiblings &&
		!hasType && context.kind != schemaContextTypedComposition {
		// For a union like (null | object), apply every sibling at each type.
		// Object constraints inside a sibling allOf still allow null.
		for _, key := range []string{"anyOf", "oneOf"} {
			variants := schemaArray(object[key])
			if len(variants) == 0 || !schemaVariantsDeclareTypes(variants) {
				continue
			}
			parts := make([]typeExpression, 0, len(variants))
			for _, variant := range variants {
				if r.renderWorkBudgetExhausted {
					return typeUnknown()
				}
				variantObject, _ := schemaObject(variant)
				schemaType, _ := variantObject["type"].(string)
				part := r.renderComposition(
					object,
					schemaContext{kind: schemaContextTypedComposition, typ: schemaType},
					&distributedSchemaUnion{key: key, variant: variant},
				)
				parts = append(parts, r.finishRender(part))
			}
			return typeUnion(parts)
		}
	}
	return r.renderComposition(object, context, nil)
}

// schemaContextKind mirrors Rust's SchemaContext: composition branches constrain
// the same value, while properties and array items start a new one.
type schemaContextKind int

const (
	schemaContextStandalone schemaContextKind = iota
	schemaContextComposition
	schemaContextTypedComposition
)

type schemaContext struct {
	kind schemaContextKind
	typ  string
}

// distributedSchemaUnion names the union alternative whose sibling constraints
// are being distributed onto its own type.
type distributedSchemaUnion struct {
	key     string
	variant any
}

func (r *jsonSchemaTypeRenderer) renderComposition(object map[string]any, context schemaContext, distributed *distributedSchemaUnion) typeExpression {
	branchContext := schemaContext{kind: schemaContextStandalone}
	if r.composition == SchemaCompositionIntersectSiblings {
		if schemaType, ok := object["type"].(string); ok {
			branchContext = schemaContext{kind: schemaContextTypedComposition, typ: schemaType}
		} else if context.kind == schemaContextStandalone {
			branchContext = schemaContext{kind: schemaContextComposition}
		} else {
			branchContext = context
		}
	}
	intersections := make([]typeExpression, 0, 3)
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		var variants []any
		if distributed != nil && distributed.key == key {
			// The type is already in branchContext. Keep any constraints on this
			// alternative, and leave the other alternatives out.
			if isPlainSchemaType(distributed.variant) {
				continue
			}
			variants = []any{distributed.variant}
		} else {
			variants = schemaArray(object[key])
		}
		if len(variants) == 0 {
			continue
		}
		parts := make([]typeExpression, 0, len(variants))
		for _, variant := range variants {
			if r.renderWorkBudgetExhausted {
				return typeUnknown()
			}
			parts = append(parts, r.renderInContext(variant, branchContext))
		}
		if branchContext.kind == schemaContextStandalone {
			if key == "allOf" {
				return legacyAllOf(parts)
			}
			return typeUnion(parts)
		}
		if key == "allOf" {
			intersections = append(intersections, parts...)
		} else {
			intersections = append(intersections, typeUnion(parts))
		}
	}
	if len(intersections) == 0 {
		return r.renderBaseType(object, context)
	}
	intersections = dedupeTypeExpressions(intersections)
	base := r.renderBaseType(object, branchContext)
	if !base.isUnknown() && !containsTypeExpression(intersections, base) {
		intersections = append([]typeExpression{base}, intersections...)
	}
	return typeIntersection(intersections)
}

func (r *jsonSchemaTypeRenderer) renderBaseType(object map[string]any, context schemaContext) typeExpression {
	if schemaType, exists := object["type"]; exists {
		if types := schemaArray(schemaType); len(types) > 0 {
			rendered := make([]typeExpression, 0, len(types))
			for _, value := range types {
				schemaType, ok := value.(string)
				if !ok {
					continue
				}
				if r.renderWorkBudgetExhausted {
					return typeUnknown()
				}
				rendered = append(rendered, r.renderTypeKeyword(object, schemaType, context))
			}
			if len(rendered) > 0 {
				return typeUnion(rendered)
			}
		}
		if schemaType, ok := schemaType.(string); ok {
			return r.renderTypeKeyword(object, schemaType, context)
		}
	}
	if context.kind == schemaContextTypedComposition {
		return r.renderTypeKeyword(object, context.typ, context)
	}

	objectSchema := schemaHasAnyKey(object, "properties", "additionalProperties", "required")
	arraySchema := schemaHasAnyKey(object, "items", "prefixItems")
	if (objectSchema || arraySchema) && context.kind == schemaContextComposition {
		// Object and array keywords do not exclude other JSON types. This matters
		// when a union branch's type isn't explicit (e.g. a $ref).
		types := []typeExpression{
			typeAtom("null"),
			typeAtom("boolean"),
			typeAtom("number"),
			typeAtom("string"),
			r.renderArray(object),
			r.renderObject(object, context),
		}
		return typeUnion(types)
	}
	if objectSchema {
		return r.renderObject(object, context)
	}
	if arraySchema {
		return r.renderArray(object)
	}
	return typeUnknown()
}

func (r *jsonSchemaTypeRenderer) renderRef(object map[string]any, context schemaContext) typeExpression {
	referencedType := typeUnknown()
	if r.nestedSchemaResourceDepth == 0 {
		if ref, ok := object["$ref"].(string); ok {
			if pointer, ok := localJSONPointer(ref); ok {
				active := r.activeLocalRefExpansions[pointer]
				resolved := typeUnknown()
				if active < maxLocalRefExpansionsPerPath && r.remainingLocalRefExpansions > 0 {
					var target any
					found := false
					if pointer == "" {
						target = r.root
						found = true
					} else {
						target, found = jsonPointerGet(r.root, pointer)
					}
					if found {
						r.remainingLocalRefExpansions--
						r.activeLocalRefExpansions[pointer] = active + 1
						resolved = r.renderInContext(target, context)
						if active == 0 {
							delete(r.activeLocalRefExpansions, pointer)
						} else {
							r.activeLocalRefExpansions[pointer] = active
						}
					}
				}
				referencedType = resolved
			}
		}
	}
	if r.renderWorkBudgetExhausted {
		return typeUnknown()
	}
	siblings := map[string]any{}
	for key, value := range object {
		if key != "$ref" && key != "$defs" && key != "definitions" {
			siblings[key] = value
		}
	}
	if !hasRenderableSchemaKeywords(siblings) {
		return referencedType
	}
	siblingType := r.renderMap(siblings, context)
	if referencedType.isUnknown() {
		return siblingType
	}
	if siblingType.isUnknown() {
		return referencedType
	}
	if r.composition == SchemaCompositionLegacy {
		return typeAtom("(" + referencedType.String() + ") & (" + siblingType.String() + ")")
	}
	return typeIntersection([]typeExpression{referencedType, siblingType})
}

func (r *jsonSchemaTypeRenderer) renderTypeKeyword(object map[string]any, schemaType string, context schemaContext) typeExpression {
	switch schemaType {
	case "string":
		return typeAtom("string")
	case "number", "integer":
		if r.showNumericBounds {
			minimum, hasMinimum := jsonschema.NumericBoundText(object["minimum"])
			maximum, hasMaximum := jsonschema.NumericBoundText(object["maximum"])
			switch {
			case hasMinimum && hasMaximum:
				return typeAnnotatedAtom("number", "minimum: "+minimum+", maximum: "+maximum)
			case hasMinimum:
				return typeAnnotatedAtom("number", "minimum: "+minimum)
			case hasMaximum:
				return typeAnnotatedAtom("number", "maximum: "+maximum)
			}
		}
		return typeAtom("number")
	case "boolean":
		return typeAtom("boolean")
	case "null":
		return typeAtom("null")
	case "array":
		return r.renderArray(object)
	case "object":
		return r.renderObject(object, context)
	default:
		return typeUnknown()
	}
}

func (r *jsonSchemaTypeRenderer) renderArray(object map[string]any) typeExpression {
	if items, ok := object["items"]; ok {
		itemType := r.render(items)
		if r.renderWorkBudgetExhausted {
			return typeUnknown()
		}
		return typeAtom("Array<" + itemType.String() + ">")
	}
	if items := schemaArray(object["prefixItems"]); len(items) > 0 {
		itemTypes := make([]string, 0, len(items))
		for _, item := range items {
			if r.renderWorkBudgetExhausted {
				return typeUnknown()
			}
			itemTypes = append(itemTypes, r.render(item).String())
		}
		if len(itemTypes) > 0 {
			return typeAtom("[" + strings.Join(itemTypes, ", ") + "]")
		}
	}
	return typeAtom("unknown[]")
}

func (r *jsonSchemaTypeRenderer) appendAdditionalPropertiesLine(lines *[]string, object map[string]any, properties map[string]any, prefix string) bool {
	if additional, exists := object["additionalProperties"]; exists {
		switch value := additional.(type) {
		case bool:
			if value {
				return r.pushRenderLine(lines, prefix+"[key: string]: unknown;")
			}
		default:
			propertyType := r.render(value).String()
			if r.renderWorkBudgetExhausted {
				return false
			}
			return r.pushRenderLine(lines, prefix+"[key: string]: "+propertyType+";")
		}
	} else if len(properties) == 0 {
		return r.pushRenderLine(lines, prefix+"[key: string]: unknown;")
	}
	return true
}

func (r *jsonSchemaTypeRenderer) renderObjectProperty(name string, schema any, required []string) string {
	if len(name) > r.remainingRenderWorkBytes {
		r.renderWorkBudgetExhausted = true
		return "unknown"
	}
	optional := "?"
	for _, requiredName := range required {
		if requiredName == name {
			optional = ""
			break
		}
	}
	propertyName := renderJSONSchemaPropertyName(name)
	propertyType := r.render(schema).String()
	if r.renderWorkBudgetExhausted {
		return "unknown"
	}
	return propertyName + optional + ": " + propertyType + ";"
}

func (r *jsonSchemaTypeRenderer) renderObject(object map[string]any, context schemaContext) typeExpression {
	var required []string
	for _, value := range schemaArray(object["required"]) {
		if name, ok := value.(string); ok {
			required = append(required, name)
		}
	}
	properties, _ := schemaObject(object["properties"])
	renderedProperties := make(map[string]any, len(properties)+len(required))
	for name, value := range properties {
		renderedProperties[name] = value
	}
	if r.composition == SchemaCompositionIntersectSiblings {
		// A required name absent from `properties` can be constrained by
		// `additionalProperties` here or by a property schema in another branch.
		additionalProperty := object["additionalProperties"]
		if _, ok := schemaObject(additionalProperty); !ok {
			additionalProperty = true
		}
		for _, name := range required {
			if _, exists := renderedProperties[name]; !exists {
				renderedProperties[name] = additionalProperty
			}
		}
	}
	names := make([]string, 0, len(renderedProperties))
	for name := range renderedProperties {
		names = append(names, name)
	}
	sort.Strings(names)
	anyDescription := false
	for _, name := range names {
		if hasPropertyDescription(renderedProperties[name]) {
			anyDescription = true
			break
		}
	}
	if anyDescription {
		lines := []string{}
		if !r.pushRenderLine(&lines, "{") {
			return typeUnknown()
		}
		for _, name := range names {
			value := renderedProperties[name]
			if description := propertyDescription(value); description != "" {
				for _, line := range strings.Split(description, "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					if len(line)+5 > r.remainingRenderWorkBytes || !r.pushRenderLine(&lines, "  // "+line) {
						return typeUnknown()
					}
				}
			}
			property := r.renderObjectProperty(name, value, required)
			if r.renderWorkBudgetExhausted || !r.pushRenderLine(&lines, "  "+property) {
				return typeUnknown()
			}
		}
		if !r.appendAdditionalPropertiesLine(&lines, object, properties, "  ") || !r.pushRenderLine(&lines, "}") {
			return typeUnknown()
		}
		return typeAtom(strings.Join(lines, "\n"))
	}
	lines := make([]string, 0, len(names)+1)
	for _, name := range names {
		property := r.renderObjectProperty(name, renderedProperties[name], required)
		if r.renderWorkBudgetExhausted || !r.pushRenderLine(&lines, property) {
			return typeUnknown()
		}
	}
	if context.kind != schemaContextStandalone && len(properties) == 0 {
		if additional, exists := object["additionalProperties"]; !exists || additional == true {
			// Keep extra keys on object literals and also accept named interfaces,
			// which need not have an index signature. JSON objects exclude arrays;
			// checking Symbol.iterator avoids reserving any JSON property name.
			openObject := typeUnion([]typeExpression{
				typeAtom("{ [key: string]: unknown }"),
				typeIntersection([]typeExpression{
					typeAtom("object"),
					typeAtom("{ [Symbol.iterator]?: never }"),
				}),
			})
			if len(lines) == 0 {
				return openObject
			}
			// A required property can be declared in another branch.
			propertiesType := typeAtom("{ " + strings.Join(lines, " ") + " }")
			return typeIntersection([]typeExpression{propertiesType, openObject})
		}
	}
	if !r.appendAdditionalPropertiesLine(&lines, object, properties, "") {
		return typeUnknown()
	}
	if len(lines) == 0 {
		if context.kind != schemaContextStandalone && object["additionalProperties"] == false {
			if _, hasPattern := object["patternProperties"]; !hasPattern {
				return typeAtom("Record<string, never>")
			}
		}
		return typeAtom("{}")
	}
	return typeAtom("{ " + strings.Join(lines, " ") + " }")
}

func (r *jsonSchemaTypeRenderer) finishRender(rendered typeExpression) typeExpression {
	if r.consumeRenderWork(rendered.renderedLen()) {
		return rendered
	}
	return typeUnknown()
}

func (r *jsonSchemaTypeRenderer) renderLiteral(value any) string {
	if jsonLiteralSerializationUpperBound(value) > r.remainingRenderWorkBytes {
		r.renderWorkBudgetExhausted = true
		return "unknown"
	}
	return renderJSONSchemaLiteral(value)
}

func (r *jsonSchemaTypeRenderer) consumeRenderWork(renderedBytes int) bool {
	if renderedBytes > r.remainingRenderWorkBytes {
		r.renderWorkBudgetExhausted = true
		return false
	}
	r.remainingRenderWorkBytes -= renderedBytes
	return true
}

func (r *jsonSchemaTypeRenderer) pushRenderLine(lines *[]string, line string) bool {
	if !r.consumeRenderWork(len(line)) {
		return false
	}
	*lines = append(*lines, line)
	return true
}

// schemaVariantsDeclareTypes reports whether every union alternative declares
// a string type, which lets the renderer distribute sibling constraints onto
// each alternative (Rust #65597).
func schemaVariantsDeclareTypes(variants []any) bool {
	if len(variants) == 0 {
		return false
	}
	for _, variant := range variants {
		object, ok := schemaObject(variant)
		if !ok {
			return false
		}
		if _, ok := object["type"].(string); !ok {
			return false
		}
	}
	return true
}

// isPlainSchemaType reports whether a schema only declares a type, optionally
// with the empty `properties` map MCP normalization adds to a bare object.
func isPlainSchemaType(schema any) bool {
	object, ok := schemaObject(schema)
	if !ok {
		return false
	}
	for key, value := range object {
		if key == "type" {
			continue
		}
		if key == "properties" {
			if properties, ok := schemaObject(value); ok && len(properties) == 0 {
				continue
			}
		}
		return false
	}
	return true
}

// legacyAllOf preserves the flag-off spelling, including redundant parentheses
// around an object or a string literal containing " | ". New composition never
// inspects rendered text.
func legacyAllOf(parts []typeExpression) typeExpression {
	rendered := make([]string, 0, len(parts))
	for _, part := range parts {
		source := part.String()
		if strings.Contains(source, " | ") {
			source = "(" + source + ")"
		}
		rendered = append(rendered, source)
	}
	return typeAtom(strings.Join(rendered, " & "))
}

// dedupeTypeExpressions drops adjacent duplicates, like Rust's Vec::dedup.
func dedupeTypeExpressions(terms []typeExpression) []typeExpression {
	deduped := make([]typeExpression, 0, len(terms))
	for _, term := range terms {
		if len(deduped) > 0 && deduped[len(deduped)-1].equal(term) {
			continue
		}
		deduped = append(deduped, term)
	}
	return deduped
}

func containsTypeExpression(terms []typeExpression, want typeExpression) bool {
	for _, term := range terms {
		if term.includes(want) {
			return true
		}
	}
	return false
}

func schemaHasAnyKey(object map[string]any, keys ...string) bool {
	for _, key := range keys {
		if _, ok := object[key]; ok {
			return true
		}
	}
	return false
}

func localJSONPointer(reference string) (string, bool) {
	fragment, ok := strings.CutPrefix(reference, "#")
	if !ok {
		return "", false
	}
	pointer, ok := percentDecodeURIFragment(fragment)
	if !ok {
		return "", false
	}
	if pointer == "" || strings.HasPrefix(pointer, "/") {
		return pointer, true
	}
	return "", false
}

func percentDecodeURIFragment(fragment string) (string, bool) {
	bytes := []byte(fragment)
	decoded := make([]byte, 0, len(bytes))
	for index := 0; index < len(bytes); {
		if bytes[index] == '%' {
			if index+2 >= len(bytes) {
				return "", false
			}
			high, okHigh := decodeHexDigit(bytes[index+1])
			low, okLow := decodeHexDigit(bytes[index+2])
			if !okHigh || !okLow {
				return "", false
			}
			decoded = append(decoded, (high<<4)|low)
			index += 3
		} else {
			decoded = append(decoded, bytes[index])
			index++
		}
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

func decodeHexDigit(digit byte) (byte, bool) {
	switch {
	case digit >= '0' && digit <= '9':
		return digit - '0', true
	case digit >= 'a' && digit <= 'f':
		return digit - 'a' + 10, true
	case digit >= 'A' && digit <= 'F':
		return digit - 'A' + 10, true
	default:
		return 0, false
	}
}

func jsonPointerGet(root any, pointer string) (any, bool) {
	if pointer == "" {
		return root, true
	}
	current := root
	for _, rawSegment := range strings.Split(pointer[1:], "/") {
		segment := strings.ReplaceAll(strings.ReplaceAll(rawSegment, "~1", "/"), "~0", "~")
		object, ok := schemaObject(current)
		if !ok {
			return nil, false
		}
		next, exists := object[segment]
		if !exists {
			return nil, false
		}
		current = next
	}
	return current, true
}

func hasRenderableSchemaKeywords(object map[string]any) bool {
	for _, key := range []string{
		"const", "enum", "anyOf", "oneOf", "allOf", "type",
		"properties", "additionalProperties", "required", "items", "prefixItems",
	} {
		if _, ok := object[key]; ok {
			return true
		}
	}
	return false
}

func hasPropertyDescription(schema any) bool {
	return propertyDescription(schema) != ""
}

func propertyDescription(schema any) string {
	property, ok := schemaObject(schema)
	if !ok {
		return ""
	}
	description, _ := property["description"].(string)
	return description
}

func jsonLiteralSerializationUpperBound(value any) int {
	switch typed := value.(type) {
	case nil:
		return 4
	case bool:
		if typed {
			return 4
		}
		return 5
	case float64:
		return len(strconv.FormatFloat(typed, 'f', -1, 64))
	case int:
		return len(strconv.Itoa(typed))
	case int64:
		return len(strconv.FormatInt(typed, 10))
	case json.Number:
		return len(typed.String())
	case string:
		return len(typed)*6 + 2
	case []any:
		size := 2
		for _, value := range typed {
			size += 1 + jsonLiteralSerializationUpperBound(value)
		}
		return size
	case map[string]any:
		size := 2
		for key, value := range typed {
			size += 4 + len(key)*6 + jsonLiteralSerializationUpperBound(value)
		}
		return size
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return len(fmt.Sprint(value))
		}
		return len(encoded)
	}
}

func renderJSONSchemaPropertyName(name string) string {
	if NormalizeIdentifier(name) == name {
		return name
	}
	encoded, err := json.Marshal(name)
	if err != nil {
		return fmt.Sprintf("%q", name)
	}
	return string(encoded)
}

func renderJSONSchemaLiteral(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "unknown"
	}
	return string(encoded)
}

func schemaObject(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok
}

func schemaArray(value any) []any {
	switch values := value.(type) {
	case []any:
		return values
	case []string:
		out := make([]any, len(values))
		for index := range values {
			out[index] = values[index]
		}
		return out
	default:
		return nil
	}
}

func mcpStructuredContentSchema(outputSchema map[string]any) (any, bool) {
	properties, ok := schemaObject(outputSchema["properties"])
	if !ok {
		return nil, false
	}
	content, ok := schemaObject(properties["content"])
	if !ok || content["type"] != "array" {
		return nil, false
	}
	items, ok := schemaObject(content["items"])
	if !ok || items["type"] != "object" {
		return nil, false
	}
	isError, ok := schemaObject(properties["isError"])
	if !ok || isError["type"] != "boolean" {
		return nil, false
	}
	metadata, ok := schemaObject(properties["_meta"])
	if !ok || metadata["type"] != "object" {
		return nil, false
	}
	structured, exists := properties["structuredContent"]
	if !exists {
		return true, true
	}
	return structured, true
}

func CollectDefinitions(specs []tool.Spec) []ToolDefinition {
	return CollectDefinitionsWithFormat(specs, ToolCatalogFormatLegacy)
}

// CollectDefinitionsWithFormat collects prompt definitions and augments them for
// the selected catalog format: the legacy format embeds each tool's declaration
// in its description, while the structured format keeps the description intact
// and exposes the signature separately (Rust #64939).
func CollectDefinitionsWithFormat(specs []tool.Spec, format ToolCatalogFormat) []ToolDefinition {
	definitions := CollectPromptDefinitionsWithFormat(specs, format)
	if format == ToolCatalogFormatStructured {
		return definitions
	}
	for index := range definitions {
		definitions[index] = AugmentToolDefinition(definitions[index])
	}
	return definitions
}

func CollectPromptDefinitions(specs []tool.Spec) []ToolDefinition {
	return CollectPromptDefinitionsWithFormat(specs, ToolCatalogFormatLegacy)
}

// CollectPromptDefinitionsWithFormat collects the Code Mode definitions for the
// exec prompt, filling each structured definition's signature instead of
// rewriting its description.
func CollectPromptDefinitionsWithFormat(specs []tool.Spec, format ToolCatalogFormat) []ToolDefinition {
	definitions := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		name := spec.Name
		definition := ToolDefinition{
			Name:                     NameForToolName(name),
			ToolName:                 name,
			Description:              spec.Description,
			Kind:                     ToolKindFunction,
			InputSchema:              spec.CodeModeInput(),
			InputSchemaInferredTypes: spec.InputSchemaInferredTypes,
			CodeModeSchemaHints:      spec.CodeModeSchemaHints,
			Composition:              compositionForFlag(spec.CodeModeSchemaComposition),
			OutputSchema:             spec.OutputSchema,
		}
		if spec.Freeform != nil {
			definition.Kind = ToolKindFreeform
			definition.InputSchema = map[string]any{
				"type":       "grammar",
				"syntax":     spec.Freeform.Syntax,
				"definition": spec.Freeform.Definition,
			}
		}
		if !IsNestedTool(definition.Name) {
			continue
		}
		if format == ToolCatalogFormatStructured {
			definition.Signature = RenderSignature(definition)
		}
		definitions = append(definitions, definition)
	}
	return SortDefinitions(definitions)
}

func SortDefinitions(definitions []ToolDefinition) []ToolDefinition {
	out := append([]ToolDefinition(nil), definitions...)
	sort.SliceStable(out, func(i int, j int) bool {
		return out[i].Name < out[j].Name
	})
	deduped := out[:0]
	for _, definition := range out {
		if len(deduped) > 0 && deduped[len(deduped)-1].Name == definition.Name {
			continue
		}
		deduped = append(deduped, definition)
	}
	return deduped
}

func ParseExecRequest(source string) ExecRequest {
	source = strings.TrimPrefix(source, "\ufeff")
	lines := strings.SplitN(source, "\n", 2)
	if len(lines) == 2 && strings.HasPrefix(strings.TrimSpace(lines[0]), "// @exec:") {
		return ExecRequest{Pragma: strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[0]), "// @exec:")), Source: lines[1]}
	}
	return ExecRequest{Source: source}
}

func ParseWaitParams(arguments string) (WaitParams, error) {
	if strings.TrimSpace(arguments) == "" {
		arguments = "{}"
	}
	var params WaitParams
	if err := json.Unmarshal([]byte(arguments), &params); err != nil {
		return WaitParams{}, err
	}
	return params, params.Validate()
}

func (p *WaitParams) Validate() error {
	if p == nil {
		return fmt.Errorf("wait params are nil")
	}
	if strings.TrimSpace(p.CellID) == "" {
		return fmt.Errorf("cell_id is required")
	}
	if p.YieldTimeMS < 0 {
		return fmt.Errorf("yield_time_ms must be non-negative")
	}
	if p.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be non-negative")
	}
	return nil
}

type CellStatus string

const (
	CellRunning    CellStatus = "running"
	CellCompleted  CellStatus = "completed"
	CellTerminated CellStatus = "terminated"
	CellFailed     CellStatus = "failed"
)

type Cell struct {
	ID     string
	Source string
	Output string
	// OutputItems retains the typed content items the cell produced. A
	// server-truncated observation renders them through the bounded collector
	// instead of flattening media into text (Rust #57848).
	OutputItems []ContentItem
	Status      CellStatus
	Error       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// CompletedAt records when the cell produced its terminal Result, so waits
	// and terminations can report how long that result stayed buffered
	// (Rust #55653).
	CompletedAt time.Time
}

type CellStore struct {
	mu    sync.Mutex
	cells map[string]*Cell
	now   func() time.Time
}

func NewCellStore() *CellStore {
	return &CellStore{cells: map[string]*Cell{}, now: time.Now}
}

func (s *CellStore) SetClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clock == nil {
		s.now = time.Now
		return
	}
	s.now = clock
}

// Now reports the store's clock so callers stamping elapsed buffering use the
// same time source as the cells (Rust #55653's paused-clock tests).
func (s *CellStore) Now() time.Time {
	if s == nil {
		return time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}

// ResultBufferedFor reports how long this cell's terminal result waited for
// retrieval (Rust #55653). ok is false unless the cell produced a Result.
func (c *Cell) ResultBufferedFor(now time.Time) (time.Duration, bool) {
	if c == nil || c.CompletedAt.IsZero() {
		return 0, false
	}
	if c.Status != CellCompleted && c.Status != CellFailed {
		return 0, false
	}
	if now.Before(c.CompletedAt) {
		return 0, true
	}
	return now.Sub(c.CompletedAt), true
}

func (s *CellStore) Start(id string, source string) (*Cell, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("cell id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	cell := &Cell{ID: id, Source: source, Status: CellRunning, CreatedAt: now, UpdatedAt: now}
	s.cells[id] = cell
	return cloneCell(cell), nil
}

func (s *CellStore) AppendOutput(id string, output string) (*Cell, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell := s.cells[id]
	if cell == nil {
		return nil, fmt.Errorf("%w: %s", ErrCellNotFound, id)
	}
	if cell.Status != CellRunning {
		return nil, fmt.Errorf("%w: %s", ErrCellComplete, id)
	}
	cell.Output += output
	cell.UpdatedAt = s.now().UTC()
	return cloneCell(cell), nil
}

func (s *CellStore) Complete(id string, output string, err error) (*Cell, error) {
	cell, _, err := s.completeIfRunning(id, output, err)
	return cell, err
}

// CompleteIfRunning records a finished script only while the cell is still
// running. A cell that was terminated or already completed keeps its status,
// which is the Go equivalent of Rust #55653 completion commit rejecting a cell
// whose phase is no longer Running.
func (s *CellStore) CompleteIfRunning(id string, output string, err error) (*Cell, bool, error) {
	return s.completeIfRunning(id, output, err)
}

func (s *CellStore) completeIfRunning(id string, output string, err error) (*Cell, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell := s.cells[id]
	if cell == nil {
		return nil, false, fmt.Errorf("%w: %s", ErrCellNotFound, id)
	}
	now := s.now().UTC()
	if cell.Status == CellTerminated {
		// A termination that already claimed the cell keeps its status; output
		// the script had produced still belongs to the terminated event.
		if output != "" {
			cell.Output += output
			cell.UpdatedAt = now
		}
		return cloneCell(cell), false, nil
	}
	if cell.Status != CellRunning {
		return cloneCell(cell), false, nil
	}
	if output != "" {
		cell.Output += output
	}
	cell.UpdatedAt = now
	cell.CompletedAt = now
	if err != nil {
		cell.Status = CellFailed
		cell.Error = err.Error()
	} else {
		cell.Status = CellCompleted
	}
	return cloneCell(cell), true, nil
}

func (s *CellStore) Terminate(id string) (*Cell, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell := s.cells[id]
	if cell == nil {
		return nil, fmt.Errorf("%w: %s", ErrCellNotFound, id)
	}
	// A termination that claims an already-completed result keeps it as a
	// Result so its buffering measurement survives (Rust #55653).
	if cell.Status == CellCompleted || cell.Status == CellFailed {
		return cloneCell(cell), nil
	}
	cell.Status = CellTerminated
	cell.UpdatedAt = s.now().UTC()
	return cloneCell(cell), nil
}

// AppendTerminatedOutput adds output the runtime had already produced when a
// cell was terminated, so observers receive it in the terminated event instead
// of losing it with the detached observation (Rust #48207). It never changes the
// cell's status.
// AppendOutputItems records typed output on the cell and keeps the flattened
// text view in sync for callers that still read Output.
func (s *CellStore) AppendOutputItems(id string, items []ContentItem) (*Cell, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell, ok := s.cells[id]
	if !ok {
		return nil, ErrCellNotFound
	}
	cell.OutputItems = append(cell.OutputItems, cloneContentItems(items)...)
	cell.Output += contentItemsOutput(items)
	cell.UpdatedAt = s.now()
	return cell, nil
}

// AppendTerminatedOutputItems records typed output that arrived after the cell
// was terminated.
func (s *CellStore) AppendTerminatedOutputItems(id string, items []ContentItem) (*Cell, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell, ok := s.cells[id]
	if !ok {
		return nil, ErrCellNotFound
	}
	cell.OutputItems = append(cell.OutputItems, cloneContentItems(items)...)
	cell.Output += contentItemsOutput(items)
	cell.UpdatedAt = s.now()
	return cell, nil
}

func (s *CellStore) AppendTerminatedOutput(id string, output string) (*Cell, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell := s.cells[id]
	if cell == nil {
		return nil, fmt.Errorf("%w: %s", ErrCellNotFound, id)
	}
	if output != "" {
		cell.Output += output
	}
	cell.UpdatedAt = s.now().UTC()
	return cloneCell(cell), nil
}

func (s *CellStore) Get(id string) (*Cell, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cell := s.cells[id]
	if cell == nil {
		return nil, false
	}
	return cloneCell(cell), true
}

func (s *CellStore) List() []Cell {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Cell, 0, len(s.cells))
	for _, cell := range s.cells {
		out = append(out, *cloneCell(cell))
	}
	sort.SliceStable(out, func(i int, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func cloneCell(cell *Cell) *Cell {
	if cell == nil {
		return nil
	}
	cloned := *cell
	return &cloned
}
