package tool

// CodeModeToolResultFormat records how Code Mode renders one nested tool
// result, mirroring Rust's `CodeModeToolResult` enum (Rust #63540). Only the
// value a nested call actually returned carries a format; a script copy of an
// MCP result is ordinary JSON that prints in full.
type CodeModeToolResultFormat string

const (
	// CodeModeToolResultFormatJSON is the default: text() prints the complete
	// JSON value, including any text fallback.
	CodeModeToolResultFormatJSON CodeModeToolResultFormat = ""
	// CodeModeToolResultFormatMCPCallToolResult marks a server's MCP call
	// result, whose text fallback may duplicate its structuredContent.
	CodeModeToolResultFormatMCPCallToolResult CodeModeToolResultFormat = "mcp_call_tool_result"
)
