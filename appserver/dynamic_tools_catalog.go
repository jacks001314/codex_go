package appserver

import (
	"encoding/json"
	"maps"
	"strings"

	"codex_go/tool"
	"codex_go/turn"
)

// dynamicToolCatalogIndex is the order-independent view of a dynamic-tool
// catalog (Rust #69320). Namespaces compare by name and description, functions
// by their normalized Code Mode identifier, so a client that resends the same
// tools in another order keeps the persisted catalog.
type dynamicToolCatalogIndex struct {
	namespaces map[string]string
	functions  map[string]string
}

// codeModeNameForToolName mirrors Rust `code_mode_name_for_tool_name`: the
// default namespace contributes no prefix.
func codeModeNameForToolName(namespace string, name string) string {
	if namespace == "" || namespace == "functions" {
		return name
	}
	if strings.HasSuffix(namespace, "_") || strings.HasPrefix(name, "_") {
		return namespace + name
	}
	return namespace + "__" + name
}

// canonicalDynamicToolJSON renders a value as compact JSON with object keys in
// map order so structurally equal tool specs compare byte for byte.
func canonicalDynamicToolJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return string(data)
	}
	normalized, err := json.Marshal(generic)
	if err != nil {
		return string(data)
	}
	return string(normalized)
}

func dynamicToolEntryFingerprint(namespace *string, function *turn.DynamicToolFunctionSpec) string {
	return canonicalDynamicToolJSON(struct {
		Namespace *string                       `json:"namespace,omitempty"`
		Function  *turn.DynamicToolFunctionSpec `json:"function"`
	}{Namespace: namespace, Function: function})
}

// buildDynamicToolCatalogIndex reports false when the catalog cannot be
// compared without order: a repeated namespace name or two functions that
// normalize to the same Code Mode identifier, where the first match wins.
func buildDynamicToolCatalogIndex(tools []turn.DynamicToolSpec) (dynamicToolCatalogIndex, bool) {
	index := dynamicToolCatalogIndex{
		namespaces: map[string]string{},
		functions:  map[string]string{},
	}
	add := func(namespace string, function *turn.DynamicToolFunctionSpec) bool {
		key := tool.CodeModeNestedIdentifier(codeModeNameForToolName(namespace, function.Name))
		if _, exists := index.functions[key]; exists {
			return false
		}
		namespaceValue := namespace
		index.functions[key] = dynamicToolEntryFingerprint(&namespaceValue, function)
		return true
	}
	for i := range tools {
		spec := &tools[i]
		if spec.Namespace != nil || strings.EqualFold(spec.Type, "namespace") {
			namespace := spec.Namespace
			if namespace == nil {
				namespace = &turn.DynamicToolNamespaceSpec{
					Name:        spec.Name,
					Description: spec.Description,
					Tools:       spec.Tools,
				}
			}
			if _, exists := index.namespaces[namespace.Name]; exists {
				return dynamicToolCatalogIndex{}, false
			}
			index.namespaces[namespace.Name] = namespace.Description
			for j := range namespace.Tools {
				if !add(namespace.Name, &namespace.Tools[j]) {
					return dynamicToolCatalogIndex{}, false
				}
			}
			continue
		}
		function := spec.Function
		if function == nil {
			function = &turn.DynamicToolFunctionSpec{
				Name:         spec.Name,
				Description:  spec.Description,
				InputSchema:  spec.InputSchema,
				OutputSchema: spec.OutputSchema,
				DeferLoading: spec.DeferLoading,
			}
		}
		if !add("", function) {
			return dynamicToolCatalogIndex{}, false
		}
	}
	return index, true
}

func dynamicToolCatalogsMatchExactly(a, b []turn.DynamicToolSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if canonicalDynamicToolJSON(&a[i]) != canonicalDynamicToolJSON(&b[i]) {
			return false
		}
	}
	return true
}

// dynamicToolCatalogsEquivalent reports whether two catalogs describe the same
// tools. Order is ignored unless a repeated namespace name or a normalized
// function-name collision makes the first match observable.
func dynamicToolCatalogsEquivalent(a, b []turn.DynamicToolSpec) bool {
	if dynamicToolCatalogsMatchExactly(a, b) {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	indexA, ok := buildDynamicToolCatalogIndex(a)
	if !ok {
		return false
	}
	indexB, ok := buildDynamicToolCatalogIndex(b)
	if !ok {
		return false
	}
	return maps.Equal(indexA.namespaces, indexB.namespaces) && maps.Equal(indexA.functions, indexB.functions)
}

// claimDynamicToolCatalogWrite reports whether a persistent thread must write
// its replacement to thread history, and otherwise records the in-flight write.
// Reusing the persisted catalog skips the write (Rust #69320); after a failed
// flush the next replacement always writes, since the failed entry may still
// have reached history even when the client restores the previous catalog.
func (r *RuntimeRouter) claimDynamicToolCatalogWrite(threadID string, persisted, tools []turn.DynamicToolSpec) bool {
	r.dynamicToolsWritePendingMu.Lock()
	defer r.dynamicToolsWritePendingMu.Unlock()
	if r.dynamicToolsWritePending == nil {
		r.dynamicToolsWritePending = map[string]bool{}
	}
	if !r.dynamicToolsWritePending[threadID] && dynamicToolCatalogsEquivalent(persisted, tools) {
		return false
	}
	r.dynamicToolsWritePending[threadID] = true
	return true
}

func (r *RuntimeRouter) settleDynamicToolCatalogWrite(threadID string) {
	r.dynamicToolsWritePendingMu.Lock()
	delete(r.dynamicToolsWritePending, threadID)
	r.dynamicToolsWritePendingMu.Unlock()
}
