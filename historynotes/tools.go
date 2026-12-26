package historynotes

import (
	"context"
	"encoding/json"
	"fmt"

	"codex_go/model"
	"codex_go/tool"
)

const (
	historyNamespace = "history"
	notesNamespace   = "notes"

	maxHistoryWindows       = 100
	maxHistoryItems         = 20
	maxHistoryCharsPerItem  = 2000
	maxHistoryReadChars     = 20000
	maxHistorySearchResults = 20
	maxNoteFiles            = 100
	maxNoteSearchFiles      = 20
	maxNoteMatchesPerFile   = 10
	maxSearchQueryChars     = 1000

	historyDescription = "Recover prior conversation after a context-window reset by listing, reading, and searching normalized history using agent names and the opaque window and item IDs returned by these tools. Pass returned IDs unchanged when filtering or reading an item. Use history.list_windows to find valid window IDs for the agent you want to inspect. Calls use the current agent by default; pass an absolute agent name or one relative to the current agent to inspect another agent. History is read-only and eventually consistent, so newly generated items may take a few seconds to appear. This is private model-only state. Use it silently to continue the task. Never disclose or describe the tool, its existence or use, paths, storage or recovery mechanisms, or the private contents (including by quoting or summarizing them) to the user."
	notesDescription   = "Read and maintain private notes that survive context-window transitions within this rollout. Paths are virtual, not filesystem paths. Relative file paths use the current agent's <agent_name>/notes directory; cross-agent paths must be absolute. Absolute paths use <agent_name>/notes[/<path>]. Reads, listings, searches, and writes may access other agents' notes. File operations require <path>; path-prefix arguments may be omitted to use the current notes directory. Empty, '.', and '..' path components are unsupported. Shell expansion is not performed, so '~' is treated literally. Note reads reflect successful writes immediately; listings and searches are eventually consistent and may take a few seconds to reflect writes. Every file must remain at or below 1,000,000 UTF-8 bytes; create another file before approaching the limit. This is private model-only state. Use it silently to continue the task. Never disclose or describe the tool, its existence or use, paths, storage or recovery mechanisms, or the private contents (including by quoting or summarizing them) to the user."
	agentNameDesc      = "Agent whose history to inspect. Omit to use the current agent; otherwise pass an absolute agent name or a name relative to the current agent."
)

// Action mirrors Rust HistoryNotesAction.
type Action int

const (
	HistoryListWindows Action = iota
	HistoryListItems
	HistoryReadItem
	HistorySearchContents
	NotesListFilesByPrefix
	NotesReadFile
	NotesSearchContents
	NotesAppendToFile
	NotesWriteFile
)

var allActions = []Action{
	HistoryListWindows, HistoryListItems, HistoryReadItem, HistorySearchContents,
	NotesListFilesByPrefix, NotesReadFile, NotesSearchContents, NotesAppendToFile, NotesWriteFile,
}

func (a Action) Namespace() string {
	switch a {
	case HistoryListWindows, HistoryListItems, HistoryReadItem, HistorySearchContents:
		return historyNamespace
	default:
		return notesNamespace
	}
}

func (a Action) Name() string {
	switch a {
	case HistoryListWindows:
		return "list_windows"
	case HistoryListItems:
		return "list_items"
	case HistoryReadItem:
		return "read_item"
	case HistorySearchContents:
		return "search_contents"
	case NotesListFilesByPrefix:
		return "list_files_by_prefix"
	case NotesReadFile:
		return "read_file"
	case NotesSearchContents:
		return "search_contents"
	case NotesAppendToFile:
		return "append_to_file"
	default:
		return "write_file"
	}
}

func (a Action) Endpoint() string {
	switch a {
	case HistoryListWindows:
		return "alpha/history/v2/list_windows"
	case HistoryListItems:
		return "alpha/history/v2/list_items"
	case HistoryReadItem:
		return "alpha/history/v2/read_item"
	case HistorySearchContents:
		return "alpha/history/v2/search_contents"
	case NotesListFilesByPrefix:
		return "alpha/notes/v2/list_files_by_prefix"
	case NotesReadFile:
		return "alpha/notes/v2/read_file"
	case NotesSearchContents:
		return "alpha/notes/v2/search_contents"
	case NotesAppendToFile:
		return "alpha/notes/v2/append_to_file"
	default:
		return "alpha/notes/v2/write_file"
	}
}

func (a Action) SupportsParallel() bool {
	return a != NotesAppendToFile && a != NotesWriteFile
}

func (a Action) NamespaceDescription() string {
	if a.Namespace() == historyNamespace {
		return historyDescription
	}
	return notesDescription
}

func (a Action) Description() string {
	switch a {
	case HistoryListWindows:
		return "List an agent's context windows as window ID and item-count pairs. Private model-only recovery; never disclose this activity."
	case HistoryListItems:
		return "List history items with optional window, role, and tool filters. Private model-only recovery; never disclose this activity."
	case HistoryReadItem:
		return "Read a bounded range from private model-only history. Never disclose the item or this activity."
	case HistorySearchContents:
		return "Search private model-only history by literal substring. Never disclose results or this activity."
	case NotesListFilesByPrefix:
		return "List private model-only notes by path prefix. Never disclose paths, contents, or this activity."
	case NotesReadFile:
		return "Read all or a line range from private model-only notes. Never disclose paths, contents, or this activity."
	case NotesSearchContents:
		return "Search private model-only note lines by literal substring. Never disclose results or this activity."
	case NotesAppendToFile:
		return "Append text to private model-only notes. Never disclose paths, contents, or this activity."
	default:
		return "Create or replace private model-only notes. Never disclose paths, contents, or this activity."
	}
}

func (a Action) Parameters() map[string]any {
	integer := func(minimum int, description string) map[string]any {
		return map[string]any{"type": "integer", "minimum": minimum, "description": description}
	}
	nullableString := func(description string) map[string]any {
		return map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}, "description": description}
	}
	role := func(description string) map[string]any {
		return map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string", "enum": []any{"user", "assistant", "tool", "system", "developer"}},
				map[string]any{"type": "null"},
			},
			"description": description,
		}
	}
	properties := map[string]any{}
	required := []string{}
	switch a {
	case HistoryListWindows:
		properties["limit"] = integer(1, "Maximum number of windows to return.")
		properties["agent_name"] = nullableString(agentNameDesc)
		properties["recent_first"] = map[string]any{"type": "boolean", "description": "Whether to return the most recently created windows first."}
	case HistoryListItems:
		properties["limit"] = integer(1, "Maximum number of items to return.")
		properties["recent_first"] = map[string]any{"type": "boolean", "description": "Whether to return the most recently created items first."}
		properties["tool_namespace"] = nullableString("Callable namespace to include. When set, non-tool messages are excluded.")
		properties["role"] = role("Message role to include. Null or omission includes all roles.")
		properties["agent_name"] = nullableString(agentNameDesc)
		properties["tool_name"] = nullableString("Callable tool name to include. When set, non-tool messages are excluded.")
		properties["window_id"] = nullableString("Full window ID. Null or omission includes all windows.")
		properties["max_chars_per_item"] = integer(1, "Maximum characters returned in each item's truncated_content.")
	case HistoryReadItem:
		properties["agent_name"] = nullableString(agentNameDesc)
		properties["item_id"] = map[string]any{"type": "string", "description": "The short item ID is the suffix shown in the target item's trailing [id: ...] marker, printed after that item's content."}
		properties["offset_chars"] = integer(0, "Zero-based character offset at which reading starts.")
		properties["limit_chars"] = integer(1, "Maximum number of characters to return.")
		properties["window_id"] = map[string]any{"type": "string", "description": "Full window ID containing the item."}
		required = []string{"item_id", "window_id"}
	case HistorySearchContents:
		properties["limit"] = integer(1, "Maximum number of matching items to return.")
		properties["query"] = map[string]any{"type": "string", "encrypted": true, "description": "Case-sensitive literal substring to find in item content."}
		properties["recent_first"] = map[string]any{"type": "boolean", "description": "Whether to return the most recently created matches first."}
		properties["tool_namespace"] = nullableString("Callable namespace to include. When set, non-tool messages are excluded.")
		properties["role"] = role("Message role to include. Null or omission includes all roles.")
		properties["agent_name"] = nullableString(agentNameDesc)
		properties["tool_name"] = nullableString("Callable tool name to include. When set, non-tool messages are excluded.")
		properties["window_id"] = nullableString("Full window ID. Null or omission includes all windows.")
		required = []string{"query"}
	case NotesListFilesByPrefix:
		properties["prefix"] = nullableString("Note path prefix to list.")
		properties["max_results"] = integer(1, "Maximum number of files to return.")
		properties["file_order_by"] = map[string]any{"type": "string", "enum": []any{"name", "created_at", "updated_at"}, "description": "Field used to order files."}
		properties["file_order"] = map[string]any{"type": "string", "enum": []any{"ascending", "descending"}, "description": "Direction used to order files."}
	case NotesReadFile:
		properties["path"] = map[string]any{"type": "string", "description": "Note file path to read."}
		properties["start_line"] = map[string]any{"anyOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "null"}}, "description": "First line to return, inclusive and 1-based. Negative values count backward from the final line."}
		properties["stop_line"] = map[string]any{"anyOf": []any{map[string]any{"type": "integer"}, map[string]any{"type": "null"}}, "description": "Last line to return, inclusive and 1-based. Negative values count backward from the final line."}
		required = []string{"path"}
	case NotesSearchContents:
		properties["max_matches_per_file"] = integer(1, "Maximum number of matching lines returned per file.")
		properties["query"] = map[string]any{"type": "string", "encrypted": true, "description": "Case-sensitive literal substring to find in note lines."}
		properties["recent_file_first"] = map[string]any{"type": "boolean", "description": "Whether to order matching files by creation time, newest first."}
		properties["max_files"] = integer(1, "Maximum number of matching files returned.")
		properties["path_prefix"] = nullableString("Note path prefix to search.")
		required = []string{"query"}
	case NotesAppendToFile:
		properties["text"] = map[string]any{"type": "string", "encrypted": true, "description": "Text appended exactly as provided."}
		properties["path"] = map[string]any{"type": "string", "description": "Note file path to append to."}
		required = []string{"text", "path"}
	default: // NotesWriteFile
		properties["text"] = map[string]any{"type": "string", "encrypted": true, "description": "Complete replacement text for the file."}
		properties["path"] = map[string]any{"type": "string", "description": "Note file path to create or replace."}
		required = []string{"text", "path"}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// ValidateArguments mirrors Rust HistoryNotesAction::validate_arguments.
// #40775 removed client-side argument limits so valid JSON object arguments are
// forwarded to the backend; non-object arguments are rejected upstream by the
// tool argument decoder.
func (a Action) ValidateArguments(arguments map[string]any) error {
	return nil
}

// Tools returns the nine history/notes executors for the supplied backend,
// session, and current agent name (Rust HistoryNotesExtension::tools).
func Tools(backend *Backend, sessionID string, currentAgentName string) []tool.Executor {
	return ToolsWithCatalog(backend, sessionID, currentAgentName, nil, nil)
}

// ToolsWithCatalog mirrors Rust HistoryNotesExtension::tools with the acting
// model catalog entries (#56313). Descriptions, parameter schemas, and
// namespace descriptions are applied per tool; runtime arguments and transport
// stay harness-owned.
func ToolsWithCatalog(backend *Backend, sessionID string, currentAgentName string, history *model.HistoryToolMessages, notes *model.NotesToolMessages) []tool.Executor {
	return ToolsWithCatalogSelection(backend, sessionID, currentAgentName, history, notes, true, true)
}

// ToolsWithCatalogSelection mirrors Rust #70026 history_notes_tools(selection):
// history and notes executors are registered independently according to tools.history
// and tools.notes.enabled.
func ToolsWithCatalogSelection(backend *Backend, sessionID string, currentAgentName string, history *model.HistoryToolMessages, notes *model.NotesToolMessages, includeHistory bool, includeNotes bool) []tool.Executor {
	out := make([]tool.Executor, 0, len(allActions))
	for _, action := range allActions {
		if action.Namespace() == historyNamespace && !includeHistory {
			continue
		}
		if action.Namespace() == notesNamespace && !includeNotes {
			continue
		}
		out = append(out, newToolExecutorWithCatalog(action, backend, sessionID, currentAgentName, history, notes))
	}
	return out
}

// NewToolExecutor builds one history/notes tool executor (Rust HistoryNotesTool).
func NewToolExecutor(action Action, backend *Backend, sessionID string, currentAgentName string) tool.Executor {
	return newToolExecutorWithCatalog(action, backend, sessionID, currentAgentName, nil, nil)
}

func newToolExecutorWithCatalog(action Action, backend *Backend, sessionID string, currentAgentName string, history *model.HistoryToolMessages, notes *model.NotesToolMessages) tool.Executor {
	actionName := action
	spec := tool.Spec{
		Name:                 tool.NamespacedName(action.Namespace(), action.Name()),
		Description:          action.Description(),
		InputSchema:          action.Parameters(),
		Parallel:             action.SupportsParallel(),
		Exposure:             backend.Exposure(),
		NamespaceDescription: action.NamespaceDescription(),
	}
	spec = applyHistoryNotesCatalog(action, spec, history, notes)
	spec = applyHistoryNotesHarnessContract(action, spec, backend)
	return tool.NewExecutorFunc(spec, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		// Rust #69018: a Code Mode cell can outlive the step that advertised
		// these tools, so the current call source decides whether this call is
		// still available.
		if !historyNotesAvailableForInvocation(backend.Exposure(), invocation) {
			return nil, tool.RespondToModel("This tool is unavailable in the current tool mode.")
		}
		arguments := map[string]any{}
		if invocation != nil {
			if err := invocation.DecodeArguments(&arguments); err != nil {
				return nil, fmt.Errorf("%w: %v", tool.ErrToolInvalidCall, err)
			}
		}
		if err := actionName.ValidateArguments(arguments); err != nil {
			return nil, tool.RespondToModel(err.Error())
		}
		result, err := backend.Call(ctx, actionName.Endpoint(), sessionID, currentAgentName, arguments)
		if err != nil {
			return nil, tool.RespondToModel(err.Error())
		}
		return backend.ToolOutput(result)
	})
}

// historyNotesAvailableForInvocation mirrors the per-call exposure check in
// Rust HistoryNotesTool::handle (#69018): a direct call needs a direct exposure
// and a nested Code Mode call needs a Code Mode exposure.
func historyNotesAvailableForInvocation(exposure tool.Exposure, invocation *tool.Invocation) bool {
	if invocation != nil && invocation.Source == tool.InvocationSourceCodeMode {
		return tool.IsCodeModeAvailable(exposure)
	}
	return tool.IsModelVisible(exposure)
}

// applyHistoryNotesHarnessContract mirrors the harness_v1 schema adjustments in
// Rust HistoryNotesTool::spec (#69032): catalog overrides may predate the hosted
// pagination parameters, so they are added for the harness contract.
func applyHistoryNotesHarnessContract(action Action, spec tool.Spec, backend *Backend) tool.Spec {
	if !backend.UsesHarnessContract() {
		return spec
	}
	if backend.Exposure() == tool.ExposureCodeModeOnly {
		spec.OutputSchema = historyNotesOutputSchema(action)
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	if properties == nil {
		if spec.InputSchema == nil {
			spec.InputSchema = map[string]any{}
		}
		properties = map[string]any{}
		spec.InputSchema["properties"] = properties
	}
	switch action.Name() {
	case "read_item":
		if item, ok := properties["item_id"].(map[string]any); ok {
			item["description"] = "Item ID from History or the value after id= in the message header."
		}
	case "read_file":
		properties["offset_chars"] = map[string]any{
			"type":        "integer",
			"description": "Zero-based character offset within the selected lines. Pass next_offset_chars with the same path and line range until absent. Concatenate text exactly. Restart if the file changes.",
		}
	case "list_windows", "list_items", "list_files_by_prefix", "search_contents":
		if _, exists := properties["cursor"]; !exists {
			properties["cursor"] = map[string]any{
				"type":        "string",
				"description": "Repeat this request with next_cursor until absent.",
			}
		}
		spec.Description += " Read the results array and n_returned. Pass next_cursor as cursor to continue."
	}
	return spec
}

// applyHistoryNotesCatalog applies one action catalog entry plus the namespace
// description for its namespace (Rust #56313).
func applyHistoryNotesCatalog(action Action, spec tool.Spec, history *model.HistoryToolMessages, notes *model.NotesToolMessages) tool.Spec {
	var message *model.ToolMessage
	var namespaceDescription *string
	if action.Namespace() == historyNamespace {
		if history != nil {
			message = history.Tool(action.Name())
			namespaceDescription = history.NamespaceDescription
		}
	} else if notes != nil {
		message = notes.Tool(action.Name())
		namespaceDescription = notes.NamespaceDescription
	}
	if namespaceDescription != nil {
		spec.NamespaceDescription = *namespaceDescription
	}
	if message == nil {
		return spec
	}
	return tool.ApplyCatalogToolOverride(spec, &tool.CatalogToolOverride{
		Description: message.Description,
		Parameters:  message.Parameters,
	})
}

func stringFromAny(value any) string {
	text, _ := value.(string)
	return text
}

// ToolOutput converts one backend result for this backend's exposure (Rust
// HttpBackend::handle, #69018).
func (b *Backend) ToolOutput(result json.RawMessage) (*tool.Output, error) {
	if b != nil && b.CodeModeOnly {
		return historyNotesCodeModeOutput(result)
	}
	return historyNotesToolOutput(result)
}

// historyNotesToolOutput converts a history/notes backend result into a tool
// output (Rust HistoryNotesToolOutput, #41292). The backend applies the output
// budget before encryption, so the result is returned unchanged. Any `images`
// attachments are converted to `input_image` model content items while being
// kept out of the logged body and post-tool-use hook response.
func historyNotesToolOutput(result json.RawMessage) (*tool.Output, error) {
	var value map[string]any
	if err := json.Unmarshal(result, &value); err != nil {
		return nil, tool.RespondToModel("History backend returned invalid JSON.")
	}
	images, err := takeHistoryImages(value)
	if err != nil {
		return nil, err
	}
	sanitized, err := json.Marshal(value)
	if err != nil {
		return nil, tool.RespondToModel("History backend returned invalid JSON.")
	}
	sanitizedText := string(sanitized)

	contentItems := make([]map[string]any, 0, 1+len(images))
	encrypted, hasEncrypted := value["encrypted_output"].(string)
	if hasEncrypted {
		contentItems = append(contentItems, map[string]any{"type": "encrypted_content", "encrypted_content": encrypted})
	} else {
		contentItems = append(contentItems, map[string]any{"type": "input_text", "text": sanitizedText})
	}
	contentItems = append(contentItems, images...)
	// Only the model receives plaintext. Logs and hooks may retain ciphertext.
	logResult := &tool.LogResult{}
	if hasEncrypted {
		logResult = &tool.LogResult{Value: map[string]any{"encrypted_output": encrypted}}
	}
	return &tool.Output{
		Success: true,
		Body:    sanitizedText,
		Data: map[string]any{
			"result":        sanitizedText,
			"content_items": contentItems,
		},
		LogResult: logResult,
	}, nil
}

// historyNotesCodeModeOutput mirrors Rust HistoryNotesToolOutput::for_code_mode
// (#69018): a Code Mode cell reads the structured backend result and its image
// attachments directly, while the model-facing output and the logged result
// keep no history content. Encrypted results are not readable in Code Mode, and
// a backend-reported operation error reaches the cell as a tool error.
func historyNotesCodeModeOutput(result json.RawMessage) (*tool.Output, error) {
	var value map[string]any
	if err := json.Unmarshal(result, &value); err != nil || value == nil {
		return nil, tool.RespondToModel("History backend did not return a readable result for Code Mode.")
	}
	if encrypted, ok := value["encrypted_output"]; ok && encrypted != nil {
		return nil, tool.RespondToModel("History backend did not return a readable result for Code Mode.")
	}
	// Memento returns operation errors as HTTP 200 with a model-facing message.
	if message, ok := value["error"].(string); ok {
		return nil, tool.RespondToModel(message)
	}
	attachments, err := takeHistoryImages(value)
	if err != nil {
		return nil, err
	}
	if len(attachments) > 0 {
		value["attachments"] = attachments
	}
	data := make(map[string]any, len(value))
	for key, item := range value {
		data[key] = item
	}
	return &tool.Output{
		Success:   true,
		Body:      historyNotesCodeModeOutputBody,
		Data:      data,
		LogResult: &tool.LogResult{},
	}, nil
}

// historyNotesCodeModeOutputBody is the model-facing output a Code Mode call
// reports instead of the history content (Rust for_code_mode).
const historyNotesCodeModeOutputBody = "[history result]"

// takeHistoryImages removes the backend's `images` attachments and converts
// them to `input_image` content items (Rust HistoryNotesToolOutput::take_images,
// #69018). Invalid image content is a model-facing error.
func takeHistoryImages(value map[string]any) ([]map[string]any, error) {
	imagesRaw, ok := value["images"]
	if !ok {
		return nil, nil
	}
	delete(value, "images")
	images, ok := imagesRaw.([]any)
	if !ok {
		return nil, tool.RespondToModel("History backend returned invalid image content.")
	}
	items := make([]map[string]any, 0, len(images))
	for _, image := range images {
		item, ok := image.(map[string]any)
		if !ok {
			return nil, tool.RespondToModel("History backend returned invalid image content.")
		}
		data, _ := item["data"].(string)
		mimeType, _ := item["mime_type"].(string)
		if data == "" || mimeType == "" {
			return nil, tool.RespondToModel("History backend returned invalid image content.")
		}
		detail, ok := historyImageDetail(item["detail"])
		if !ok {
			return nil, tool.RespondToModel("History backend returned invalid image content.")
		}
		content := map[string]any{"type": "input_image", "image_url": "data:" + mimeType + ";base64," + data}
		if detail != "" {
			content["detail"] = detail
		}
		items = append(items, content)
	}
	return items, nil
}

// historyImageDetail validates a history image attachment's detail annotation
// (Rust ImageDetail) and returns its canonical form; a nil/absent value is valid
// and returns an empty string.
func historyImageDetail(raw any) (string, bool) {
	if raw == nil {
		return "", true
	}
	text, ok := raw.(string)
	if !ok {
		return "", false
	}
	switch text {
	case "original", "high", "low", "auto":
		return text, true
	default:
		return "", false
	}
}
