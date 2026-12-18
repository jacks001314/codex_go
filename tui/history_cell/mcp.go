package historycell

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"codex_go/tui"
)

// Rust parity: codex-rs/tui/src/history_cell/mcp.rs.

type McpInvocation struct {
	Server    string
	Tool      string
	Arguments string
	// EnvironmentID names the MCP registration scope the call reached (Rust
	// #61257). It is empty for local and thread-wide registrations.
	EnvironmentID string
}

type McpToolResult struct {
	Content []string
	Error   string
	IsError bool
	// HasImage reports that the result carried image content, which computer
	// activity previews prefer as the row summary (Rust #43576).
	HasImage bool
}

type McpToolCallCell struct {
	CallID     string
	Invocation McpInvocation
	Result     *McpToolResult
}

func NewActiveMcpToolCall(callID string, invocation McpInvocation) McpToolCallCell {
	return McpToolCallCell{CallID: strings.TrimSpace(callID), Invocation: invocation}
}

func NewMcpToolCall(callID string, invocation McpInvocation, result McpToolResult) McpToolCallCell {
	return McpToolCallCell{
		CallID:     strings.TrimSpace(callID),
		Invocation: invocation,
		Result:     cloneMcpToolResult(&result),
	}
}

func (c *McpToolCallCell) Complete(result McpToolResult) {
	if c == nil {
		return
	}
	c.Result = cloneMcpToolResult(&result)
}

func (c *McpToolCallCell) MarkFailed(message string) {
	if c == nil {
		return
	}
	c.Result = &McpToolResult{Error: firstNonEmptyHistory(strings.TrimSpace(message), "interrupted"), IsError: true}
}

// ToolCallLabels returns this call's status and compact invocation name
// without any result text (Rust McpToolCallCell::tool_call_labels).
func (c McpToolCallCell) ToolCallLabels() []string {
	verb := "Calling"
	if c.Result != nil {
		verb = "Called"
		if c.Result.IsError || strings.TrimSpace(c.Result.Error) != "" {
			verb = "Failed"
		}
	}
	return []string{verb + " " + c.compactToolName()}
}

func (c McpToolCallCell) compactToolName() string {
	name := strings.TrimSpace(c.Invocation.Server) + "." + strings.TrimSpace(c.Invocation.Tool)
	if (c.Invocation.Server == "node_repl" && c.Invocation.Tool == "js") || IsComputerActivityServer(c.Invocation.Server) {
		if title := mcpNodeREPLTitle(c.Invocation.Arguments); title != "" {
			name = title
		}
	}
	if environment := strings.TrimSpace(c.Invocation.EnvironmentID); environment != "" {
		name += " (environment " + environment + ")"
	}
	return name
}

func (c McpToolCallCell) DisplayLines(width int) []string {
	return c.renderLines(width, false)
}

// TranscriptLines renders the full invocation and result used by the Ctrl+T
// transcript view (Rust #38044): node_repl.js calls keep their complete
// invocation and untruncated output in transcript mode.
func (c McpToolCallCell) TranscriptLines(width int) []string {
	return c.renderLines(width, true)
}

func (c McpToolCallCell) renderLines(width int, transcript bool) []string {
	width = max(width, 1)
	header := "Calling"
	if c.Result != nil {
		header = "Called"
	}
	headerLine := "\u2022 " + header
	nodeREPL := c.Invocation.Server == "node_repl" && c.Invocation.Tool == "js"
	compact := nodeREPL && !transcript
	invocation := formatMcpInvocation(c.Invocation)
	if compact {
		invocation = mcpNodeREPLTitle(c.Invocation.Arguments)
	}
	inlineInvocation := tui.DisplayWidth(headerLine+" "+invocation) <= width
	lines := []string{}
	if inlineInvocation {
		lines = append(lines, headerLine+" "+invocation)
	} else {
		lines = append(lines, headerLine)
		lines = append(lines, tui.AdaptiveWrapLine(invocation, tui.WrapOptions{
			Width:            width,
			InitialIndent:    "  \u2514 ",
			SubsequentIndent: "    ",
			BreakWords:       true,
		})...)
	}
	detailPrefix := "  \u2514 "
	if !inlineInvocation {
		detailPrefix = "    "
	}
	for _, detail := range c.detailLines(width, nodeREPL, compact) {
		lines = append(lines, tui.AdaptiveWrapLine(detail, tui.WrapOptions{
			Width:            width,
			InitialIndent:    detailPrefix,
			SubsequentIndent: "    ",
			BreakWords:       true,
		})...)
	}
	return lines
}

func (c McpToolCallCell) RawLines() []string {
	header := "Calling"
	if c.Result != nil {
		header = "Called"
	}
	lines := []string{header + " " + formatMcpInvocation(c.Invocation)}
	nodeREPL := c.Invocation.Server == "node_repl" && c.Invocation.Tool == "js"
	lines = append(lines, c.detailLines(120, nodeREPL, false)...)
	return lines
}

func (c McpToolCallCell) detailLines(width int, nodeREPL bool, compact bool) []string {
	if c.Result == nil {
		return nil
	}
	if strings.TrimSpace(c.Result.Error) != "" {
		errorLines := []string{"Error: " + strings.TrimSpace(c.Result.Error)}
		if compact {
			return tui.ToolOutputPreviewLines(errorLines, detailPreviewWidth(width), len(errorLines))
		}
		return errorLines
	}
	out := []string{}
	for _, block := range c.Result.Content {
		block = strings.TrimRight(block, "\r\n")
		if block == "" {
			continue
		}
		if nodeREPL && !compact && !c.Result.IsError {
			// Transcript/raw mode: full untruncated output.
			for _, segment := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
				out = append(out, segment)
			}
			continue
		}
		if compact && !c.Result.IsError {
			if meaningful, ok := mcpNodeREPLMeaningfulOutput(block); ok {
				if meaningful == "" {
					continue
				}
				out = append(out, rawLinesFromSource(meaningful)...)
				continue
			}
		}
		out = append(out, rawLinesFromSource(block)...)
	}
	if compact {
		// Rust #46492: the compact preview shares one rendered-row budget across
		// every result block and reports the hidden logical lines; the transcript
		// and raw output keep the complete text.
		return tui.ToolOutputPreviewLines(out, detailPreviewWidth(width), len(out))
	}
	return out
}

// detailPreviewWidth reserves four columns for the tree prefix, mirroring Rust's
// detail_wrap_width, so the caller's prefix never re-wraps a preview row.
func detailPreviewWidth(width int) int {
	return max(width-4, 1)
}

// mcpNodeREPLTitle extracts the short title for a compact node_repl.js history
// entry (Rust #38044): the arguments "title" field, whitespace-normalized and
// truncated to 80 runes, falling back to "node_repl.js".
func mcpNodeREPLTitle(arguments string) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err == nil {
		if title, ok := args["title"].(string); ok {
			title = strings.Join(strings.Fields(title), " ")
			if title != "" {
				runes := []rune(title)
				if len(runes) > 80 {
					title = string(runes[:80])
				}
				return title
			}
		}
	}
	return "node_repl.js"
}

// mcpNodeREPLMeaningfulOutput extracts the meaningful output of a successful
// node_repl.js execution (Rust #38044): the portion after "Script completed /
// Output:" or the "output" field of a zero-exit-code NodeReplExecOutput JSON
// payload. The second result reports whether the block is a node_repl
// structured result at all.
func mcpNodeREPLMeaningfulOutput(text string) (string, bool) {
	if strings.HasPrefix(text, "Script completed\n") {
		if _, after, ok := strings.Cut(text, "\nOutput:\n"); ok {
			return after, true
		}
		return "", false
	}
	var output struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal([]byte(text), &output); err == nil && output.ExitCode == 0 {
		return output.Output, true
	}
	return "", false
}

func NewCompletedMcpToolCallWithImageOutput() PlainHistoryCell {
	return NewPlainHistoryCell([]string{"tool result (image output)"})
}

func EmptyMCPOutput() PlainHistoryCell {
	return NewPlainHistoryCell([]string{
		"/mcp",
		"",
		"\U0001f50c  MCP Tools",
		"",
		"  \u2022 No MCP servers configured.",
		"    See the " + tui.OSC8Hyperlink("https://developers.openai.com/codex/mcp", "MCP docs") + " to configure them.",
	})
}

type McpServerStatus struct {
	Name string
	// EnvironmentID names the registration scope this status describes
	// (Rust #61257); empty for local and thread-wide registrations.
	EnvironmentID     string
	RuntimeStatus     string
	Auth              string
	Tools             []string
	Resources         []McpResource
	ResourceTemplates []McpResourceTemplate
	// Disabled marks a configured server that the effective configuration
	// disables; DisabledReason explains why when one is recorded.
	Disabled       bool
	DisabledReason string
	// Command, Args and Cwd describe a stdio server (Rust #63619 /mcp output).
	Command string
	Args    []string
	Cwd     string
	// URL describes a Streamable HTTP server (Rust #63619 /mcp output).
	URL string
	// Env lists configured environment variable names, HTTPHeaders lists
	// configured header names, and EnvHTTPHeaders maps a header to the
	// environment variable that supplies it. Values are never carried here:
	// /mcp masks them so the inventory cannot leak credentials.
	Env            []string
	HTTPHeaders    []string
	EnvHTTPHeaders map[string]string
}

type McpResource struct {
	Name  string
	Title string
	URI   string
}

type McpResourceTemplate struct {
	Name        string
	Title       string
	URITemplate string
}

type McpToolsOutputCell struct {
	Lines []string
}

func (c McpToolsOutputCell) DisplayLines(width int) []string {
	width = max(width, 1)
	out := make([]string, 0, len(c.Lines))
	for _, line := range c.Lines {
		out = append(out, wrapMcpInventoryLine(line, width)...)
	}
	return out
}

func (c McpToolsOutputCell) RawLines() []string {
	return plainLines(c.Lines)
}

func NewMCPToolsOutputFromStatuses(statuses []McpServerStatus, detail bool) McpToolsOutputCell {
	lines := []string{"/mcp", "", "\U0001f50c  MCP Tools", ""}
	statuses = append([]McpServerStatus(nil), statuses...)
	sort.Slice(statuses, func(i, j int) bool {
		if statuses[i].Name != statuses[j].Name {
			return statuses[i].Name < statuses[j].Name
		}
		return statuses[i].EnvironmentID < statuses[j].EnvironmentID
	})
	hasTools := false
	for _, status := range statuses {
		if len(status.Tools) > 0 {
			hasTools = true
			break
		}
	}
	if !hasTools && detail {
		lines = append(lines, "  \u2022 No MCP tools available.", "")
	}
	for _, status := range statuses {
		label := mcpRuntimeStatusLabel(status.RuntimeStatus, status.Auth)
		count := len(status.Tools)
		unit := "tools"
		if count == 1 {
			unit = "tool"
		}
		name := strings.TrimSpace(status.Name)
		if environment := strings.TrimSpace(status.EnvironmentID); environment != "" {
			name += " (environment " + environment + ")"
		}
		header := "  \u2022 " + name
		if !detail {
			header += ": " + label + " (" + strconv.Itoa(count) + " " + unit + ")"
			lines = append(lines, header)
			continue
		}
		if status.Disabled {
			// Rust #63619: a disabled server reports only its reason; transport
			// details would expose configuration that is not in effect.
			lines = append(lines, header+" (disabled)")
			if reason := strings.TrimSpace(status.DisabledReason); reason != "" {
				lines = append(lines, "    \u2022 Reason: "+reason)
			}
			lines = append(lines, "")
			continue
		}
		lines = append(lines, header)
		lines = append(lines, "    \u2022 Status: enabled")
		lines = append(lines, "    \u2022 Auth: "+firstNonEmptyHistory(strings.TrimSpace(status.Auth), "Unsupported"))
		lines = append(lines, mcpServerTransportLines(status)...)
		tools := append([]string(nil), status.Tools...)
		sort.Strings(tools)
		if len(tools) == 0 {
			lines = append(lines, "    \u2022 Tools: (none)")
		} else {
			lines = append(lines, "    \u2022 Tools: "+strings.Join(tools, ", "))
		}
		if detail {
			lines = append(lines, "    \u2022 Resources: "+formatMcpResources(status.Resources))
			lines = append(lines, "    \u2022 Resource templates: "+formatMcpResourceTemplates(status.ResourceTemplates))
		}
		lines = append(lines, "")
	}
	if !detail {
		lines = append(lines, "")
		lines = append(lines, "  Use /mcp verbose for tools and resources.")
	}
	return McpToolsOutputCell{Lines: lines}
}

// mcpServerTransportLines renders the configured transport for a verbose /mcp
// inventory (Rust #63619). Secret-bearing values are masked; env HTTP header
// rows name the variable that supplies the value.
func mcpServerTransportLines(status McpServerStatus) []string {
	lines := []string{}
	if command := strings.TrimSpace(status.Command); command != "" {
		if len(status.Args) > 0 {
			command += " " + strings.Join(status.Args, " ")
		}
		lines = append(lines, "    \u2022 Command: "+command)
		if cwd := strings.TrimSpace(status.Cwd); cwd != "" {
			lines = append(lines, "    \u2022 Cwd: "+cwd)
		}
		if env := formatMcpEnvDisplay(status.Env); env != "" {
			lines = append(lines, "    \u2022 Env: "+env)
		}
	}
	if url := strings.TrimSpace(status.URL); url != "" {
		lines = append(lines, "    \u2022 URL: "+url)
	}
	if headers := formatMcpMaskedNames(status.HTTPHeaders); headers != "" {
		lines = append(lines, "    \u2022 HTTP headers: "+headers)
	}
	if headers := formatMcpEnvHeaders(status.EnvHTTPHeaders); headers != "" {
		lines = append(lines, "    \u2022 Env HTTP headers: "+headers)
	}
	return lines
}

// formatMcpEnvDisplay mirrors Rust format_env_display: sorted names, masked
// values, and an empty string when nothing is configured.
func formatMcpEnvDisplay(names []string) string {
	return formatMcpMaskedNames(names)
}

// formatMcpMaskedNames renders sorted "NAME=*****" entries.
func formatMcpMaskedNames(names []string) string {
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			filtered = append(filtered, name)
		}
	}
	if len(filtered) == 0 {
		return ""
	}
	sort.Strings(filtered)
	out := make([]string, 0, len(filtered))
	for _, name := range filtered {
		out = append(out, name+"=*****")
	}
	return strings.Join(out, ", ")
}

// formatMcpEnvHeaders renders sorted "HEADER=ENV_VAR" entries.
func formatMcpEnvHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		if strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+strings.TrimSpace(headers[name]))
	}
	return strings.Join(out, ", ")
}

// mcpRuntimeStatusLabel renders the connection state label for the compact
// /mcp view (Rust #40068). A server with no runtimeStatus falls back to the
// authentication state, and otherwise reports an unknown state.
func mcpRuntimeStatusLabel(runtimeStatus string, auth string) string {
	switch runtimeStatus {
	case "connected":
		return "connected"
	case "starting":
		return "starting"
	case "authenticationRequired":
		return "authentication required"
	case "failed":
		return "failed"
	case "notStarted":
		return "not started"
	case "disabled":
		return "disabled"
	case "cancelled":
		return "cancelled"
	}
	if auth == "Not logged in" {
		return "authentication required"
	}
	return "unknown"
}

func NewMcpInventoryLoading() PlainHistoryCell {
	return NewPlainHistoryCell([]string{"\u2022 Loading MCP inventory..."})
}

func formatMcpInvocation(invocation McpInvocation) string {
	args := strings.TrimSpace(invocation.Arguments)
	line := strings.TrimSpace(invocation.Server) + "." + strings.TrimSpace(invocation.Tool) + "(" + args + ")"
	if environment := strings.TrimSpace(invocation.EnvironmentID); environment != "" {
		line += " (environment " + environment + ")"
	}
	return line
}

func formatMcpResources(resources []McpResource) string {
	if len(resources) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(resources))
	for _, resource := range resources {
		label := firstNonEmptyHistory(strings.TrimSpace(resource.Title), strings.TrimSpace(resource.Name))
		if strings.TrimSpace(resource.URI) != "" {
			label += " (" + strings.TrimSpace(resource.URI) + ")"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func formatMcpResourceTemplates(templates []McpResourceTemplate) string {
	if len(templates) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(templates))
	for _, template := range templates {
		label := firstNonEmptyHistory(strings.TrimSpace(template.Title), strings.TrimSpace(template.Name))
		if strings.TrimSpace(template.URITemplate) != "" {
			label += " (" + strings.TrimSpace(template.URITemplate) + ")"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func wrapMcpInventoryLine(line string, width int) []string {
	for _, prefix := range []string{
		"    \u2022 Tools: ",
		"    \u2022 Resources: ",
		"    \u2022 Resource templates: ",
	} {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		return tui.AdaptiveWrapLine(strings.TrimPrefix(line, prefix), tui.WrapOptions{
			Width:            width,
			InitialIndent:    prefix,
			SubsequentIndent: strings.Repeat(" ", len([]rune(prefix))),
			BreakWords:       true,
		})
	}
	return []string{line}
}

func cloneMcpToolResult(result *McpToolResult) *McpToolResult {
	if result == nil {
		return nil
	}
	return &McpToolResult{
		Content:  append([]string(nil), result.Content...),
		Error:    result.Error,
		IsError:  result.IsError,
		HasImage: result.HasImage,
	}
}

func firstNonEmptyHistory(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
