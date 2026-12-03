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
	OutputSchema        map[string]any `json:"output_schema,omitempty"`
}

type NamespaceDescription struct {
	Name        string
	Description string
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
	return buildExecToolDescription(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageHelper, containsToolSearchDefinition(definitions))
}

// buildExecToolDescription renders the exec description with an already resolved
// deferred-tool discovery mode. Rust resolves that mode from every nested tool
// spec (Rust #65223), so mixed mode still appends the tool-search guidance for a
// search tool whose declaration the description does not carry.
func buildExecToolDescription(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageHelper string, rankedSearch bool) string {
	// Rust #50562: the discovery guidance is always present so the `exec`
	// description stays stable as the deferred-tool catalog changes.
	template := execDescriptionTemplate
	if messages != nil && messages.Exec != nil && messages.Exec.Description != nil {
		template = *messages.Exec.Description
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
	sections := make([]string, 0, 4)
	if template != "" {
		sections = append(sections, template)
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

// BuildExecToolDescriptionWithVisibility renders the bundled description with
// Rust's image-helper variant: image detail values stay documented unless the
// unified image budget hides them (codex-rs ImageDetailVisibility).
func BuildExecToolDescriptionWithVisibility(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageDetailHidden bool) string {
	return BuildExecToolDescriptionWithVisibilityAndDiscovery(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageDetailHidden, containsToolSearchDefinition(definitions))
}

// BuildExecToolDescriptionWithVisibilityAndDiscovery renders the bundled
// description with both the image-helper variant and the caller's deferred-tool
// discovery mode.
func BuildExecToolDescriptionWithVisibilityAndDiscovery(definitions []ToolDefinition, deferredDefinitions []ToolDefinition, namespaces map[string]NamespaceDescription, codeModeOnly bool, deferredToolsAvailable bool, messages *model.CodeModeToolMessages, defaultExecYieldTimeMS int, imageDetailHidden bool, rankedSearch bool) string {
	imageHelper := tool.CodeModeLegacyImageHelperDescription
	if imageDetailHidden {
		imageHelper = tool.CodeModeUnifiedImageHelperDescription
	}
	return buildExecToolDescription(definitions, deferredDefinitions, namespaces, codeModeOnly, deferredToolsAvailable, messages, defaultExecYieldTimeMS, imageHelper, rankedSearch)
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

func AugmentToolDefinition(definition ToolDefinition) ToolDefinition {
	if definition.Name == PublicToolName {
		return definition
	}
	definition.Description = RenderSample(definition)
	return definition
}

func RenderSample(definition ToolDefinition) string {
	if definition.Name == "" {
		return ""
	}
	inputName := "args"
	inputType := RenderJSONSchemaToTypeScriptWithBudget(definition.InputSchema, definition.InputSchemaMaxBytes)
	if definition.Kind == ToolKindFreeform {
		inputName = "input"
		inputType = "string"
	}
	outputType := RenderJSONSchemaToTypeScript(definition.OutputSchema)
	if structured, ok := mcpStructuredContentSchema(definition.OutputSchema); ok {
		structuredType := RenderJSONSchemaToTypeScript(structured)
		if structuredType == "unknown" {
			outputType = "CallToolResult"
		} else {
			outputType = "CallToolResult<" + structuredType + ">"
		}
	}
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
	outputSchema := spec.OutputSchema
	if len(spec.CodeModeOutputSchema) != 0 {
		outputSchema = spec.CodeModeOutputSchema
	}
	definition := ToolDefinition{
		Name:                NameForToolName(spec.Name),
		ToolName:            spec.Name,
		Description:         spec.Description,
		Kind:                ToolKindFunction,
		InputSchema:         spec.InputSchema,
		InputSchemaMaxBytes: spec.InputSchemaMaxBytes,
		OutputSchema:        outputSchema,
	}
	if spec.Freeform != nil {
		definition.Kind = ToolKindFreeform
		definition.InputSchema = nil
	}
	if !IsNestedTool(definition.Name) {
		return spec
	}
	spec.Description = AugmentToolDefinition(definition).Description
	return spec
}

func AugmentToolSpecs(specs []tool.Spec) []tool.Spec {
	out := append([]tool.Spec(nil), specs...)
	for index := range out {
		out[index] = AugmentToolSpec(out[index])
	}
	return out
}

func RenderJSONSchemaToTypeScript(schema any) string {
	return RenderJSONSchemaToTypeScriptWithBudget(schema, 0)
}

// RenderJSONSchemaToTypeScriptWithBudget renders an input type with an explicit
// UTF-8 byte budget (Rust #47936). A non-positive budget uses 16,000 bytes.
func RenderJSONSchemaToTypeScriptWithBudget(schema any, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = maxRenderedSchemaBytes
	}
	rendered := newJSONSchemaTypeRendererWithBudget(schema, maxBytes).render(schema)
	if len(rendered) > maxBytes {
		return "unknown"
	}
	return rendered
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
	nestedSchemaResourceDepth   int
	activeLocalRefExpansions    map[string]int
	remainingLocalRefExpansions int
	remainingRenderWorkBytes    int
	renderWorkBudgetExhausted   bool
}

func newJSONSchemaTypeRenderer(root any) *jsonSchemaTypeRenderer {
	return newJSONSchemaTypeRendererWithBudget(root, maxRenderedSchemaBytes)
}

func newJSONSchemaTypeRendererWithBudget(root any, maxBytes int) *jsonSchemaTypeRenderer {
	if maxBytes <= 0 {
		maxBytes = maxRenderedSchemaBytes
	}
	return &jsonSchemaTypeRenderer{
		root:                        root,
		activeLocalRefExpansions:    map[string]int{},
		remainingLocalRefExpansions: maxTotalLocalRefExpansions,
		remainingRenderWorkBytes:    maxBytes * 4,
	}
}

func (r *jsonSchemaTypeRenderer) render(schema any) string {
	if r.renderWorkBudgetExhausted {
		return "unknown"
	}
	// A nested `$id` starts a new schema resource. Fragment-only refs below it
	// are scoped to that resource, not to the outer document root.
	entersNestedSchemaResource := !sameSchemaValue(schema, r.root) && schemaHasID(schema)
	if entersNestedSchemaResource {
		r.nestedSchemaResourceDepth++
	}
	var rendered string
	switch typed := schema.(type) {
	case bool:
		if typed {
			rendered = "unknown"
		} else {
			rendered = "never"
		}
	case map[string]any:
		rendered = r.renderMap(typed)
	default:
		rendered = "unknown"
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

func (r *jsonSchemaTypeRenderer) renderMap(object map[string]any) string {
	if r.renderWorkBudgetExhausted {
		return "unknown"
	}
	if _, ok := object["$ref"]; ok {
		return r.renderRef(object)
	}
	if value, exists := object["const"]; exists {
		return r.renderLiteral(value)
	}
	if values := schemaArray(object["enum"]); len(values) > 0 {
		rendered := make([]string, 0, len(values))
		for _, value := range values {
			literal := r.renderLiteral(value)
			if r.renderWorkBudgetExhausted {
				return "unknown"
			}
			if !r.consumeRenderWork(len(literal)) {
				return "unknown"
			}
			rendered = append(rendered, literal)
		}
		if len(rendered) > 0 {
			return strings.Join(rendered, " | ")
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if variants := schemaArray(object[key]); len(variants) > 0 {
			rendered := make([]string, 0, len(variants))
			for _, variant := range variants {
				if r.renderWorkBudgetExhausted {
					return "unknown"
				}
				rendered = append(rendered, r.render(variant))
			}
			if len(rendered) > 0 {
				return strings.Join(rendered, " | ")
			}
		}
	}
	if variants := schemaArray(object["allOf"]); len(variants) > 0 {
		rendered := make([]string, 0, len(variants))
		for _, variant := range variants {
			if r.renderWorkBudgetExhausted {
				return "unknown"
			}
			rendered = append(rendered, parenthesizeUnionForIntersection(r.render(variant)))
		}
		if len(rendered) > 0 {
			return strings.Join(rendered, " & ")
		}
	}
	if schemaTypes := schemaArray(object["type"]); len(schemaTypes) > 0 {
		rendered := make([]string, 0, len(schemaTypes))
		for _, value := range schemaTypes {
			if schemaType, ok := value.(string); ok {
				if r.renderWorkBudgetExhausted {
					return "unknown"
				}
				rendered = append(rendered, r.renderTypeKeyword(object, schemaType))
			}
		}
		if len(rendered) > 0 {
			return strings.Join(rendered, " | ")
		}
	}
	if schemaType, ok := object["type"].(string); ok {
		return r.renderTypeKeyword(object, schemaType)
	}
	if _, ok := object["properties"]; ok {
		return r.renderObject(object)
	}
	if _, ok := object["additionalProperties"]; ok {
		return r.renderObject(object)
	}
	if _, ok := object["required"]; ok {
		return r.renderObject(object)
	}
	if _, ok := object["items"]; ok {
		return r.renderArray(object)
	}
	if _, ok := object["prefixItems"]; ok {
		return r.renderArray(object)
	}
	return "unknown"
}

func (r *jsonSchemaTypeRenderer) renderRef(object map[string]any) string {
	referencedType := "unknown"
	if r.nestedSchemaResourceDepth == 0 {
		if ref, ok := object["$ref"].(string); ok {
			if pointer, ok := localJSONPointer(ref); ok {
				active := r.activeLocalRefExpansions[pointer]
				resolved := "unknown"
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
						resolved = r.render(target)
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
		return "unknown"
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
	siblingType := r.renderMap(siblings)
	if referencedType == "unknown" {
		return siblingType
	}
	if siblingType == "unknown" {
		return referencedType
	}
	return "(" + referencedType + ") & (" + siblingType + ")"
}

func (r *jsonSchemaTypeRenderer) renderTypeKeyword(object map[string]any, schemaType string) string {
	switch schemaType {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		return r.renderArray(object)
	case "object":
		return r.renderObject(object)
	default:
		return "unknown"
	}
}

func (r *jsonSchemaTypeRenderer) renderArray(object map[string]any) string {
	if items, ok := object["items"]; ok {
		itemType := r.render(items)
		if r.renderWorkBudgetExhausted {
			return "unknown"
		}
		return "Array<" + itemType + ">"
	}
	if items := schemaArray(object["prefixItems"]); len(items) > 0 {
		itemTypes := make([]string, 0, len(items))
		for _, item := range items {
			if r.renderWorkBudgetExhausted {
				return "unknown"
			}
			itemTypes = append(itemTypes, r.render(item))
		}
		if len(itemTypes) > 0 {
			return "[" + strings.Join(itemTypes, ", ") + "]"
		}
	}
	return "unknown[]"
}

func (r *jsonSchemaTypeRenderer) appendAdditionalPropertiesLine(lines *[]string, object map[string]any, properties map[string]any, prefix string) bool {
	if additional, exists := object["additionalProperties"]; exists {
		switch value := additional.(type) {
		case bool:
			if value {
				return r.pushRenderLine(lines, prefix+"[key: string]: unknown;")
			}
		default:
			propertyType := r.render(value)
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
	propertyType := r.render(schema)
	if r.renderWorkBudgetExhausted {
		return "unknown"
	}
	return propertyName + optional + ": " + propertyType + ";"
}

func (r *jsonSchemaTypeRenderer) renderObject(object map[string]any) string {
	var required []string
	for _, value := range schemaArray(object["required"]) {
		if name, ok := value.(string); ok {
			required = append(required, name)
		}
	}
	properties, _ := schemaObject(object["properties"])
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	anyDescription := false
	for _, name := range names {
		if hasPropertyDescription(properties[name]) {
			anyDescription = true
			break
		}
	}
	if anyDescription {
		lines := []string{}
		if !r.pushRenderLine(&lines, "{") {
			return "unknown"
		}
		for _, name := range names {
			value := properties[name]
			if description := propertyDescription(value); description != "" {
				for _, line := range strings.Split(description, "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					if len(line)+5 > r.remainingRenderWorkBytes || !r.pushRenderLine(&lines, "  // "+line) {
						return "unknown"
					}
				}
			}
			property := r.renderObjectProperty(name, value, required)
			if r.renderWorkBudgetExhausted || !r.pushRenderLine(&lines, "  "+property) {
				return "unknown"
			}
		}
		if !r.appendAdditionalPropertiesLine(&lines, object, properties, "  ") || !r.pushRenderLine(&lines, "}") {
			return "unknown"
		}
		return strings.Join(lines, "\n")
	}
	lines := make([]string, 0, len(names)+1)
	for _, name := range names {
		property := r.renderObjectProperty(name, properties[name], required)
		if r.renderWorkBudgetExhausted || !r.pushRenderLine(&lines, property) {
			return "unknown"
		}
	}
	if !r.appendAdditionalPropertiesLine(&lines, object, properties, "") {
		return "unknown"
	}
	if len(lines) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(lines, " ") + " }"
}

func (r *jsonSchemaTypeRenderer) finishRender(rendered string) string {
	if r.consumeRenderWork(len(rendered)) {
		return rendered
	}
	return "unknown"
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

func parenthesizeUnionForIntersection(rendered string) string {
	if strings.Contains(rendered, " | ") {
		return "(" + rendered + ")"
	}
	return rendered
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
	definitions := CollectPromptDefinitions(specs)
	for index := range definitions {
		definitions[index] = AugmentToolDefinition(definitions[index])
	}
	return definitions
}

func CollectPromptDefinitions(specs []tool.Spec) []ToolDefinition {
	definitions := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		name := spec.Name
		definition := ToolDefinition{
			Name:         NameForToolName(name),
			ToolName:     name,
			Description:  spec.Description,
			Kind:         ToolKindFunction,
			InputSchema:  spec.InputSchema,
			OutputSchema: spec.OutputSchema,
		}
		if spec.Freeform != nil {
			definition.Kind = ToolKindFreeform
			definition.InputSchema = map[string]any{
				"type":       "grammar",
				"syntax":     spec.Freeform.Syntax,
				"definition": spec.Freeform.Definition,
			}
		}
		if IsNestedTool(definition.Name) {
			definitions = append(definitions, definition)
		}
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
