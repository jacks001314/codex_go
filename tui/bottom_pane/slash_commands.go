package bottompane

import (
	"runtime"
	"strings"

	codextui "codex_go/tui"
)

// Rust parity: codex-rs/tui/src/bottom_pane/slash_commands.rs.

type SlashCommandPopupItem struct {
	Command string
	Args    string
}

type ServiceTierCommand struct {
	ID          string
	Name        string
	Description string
}

// ServiceTierCommandsFromIDs builds the slash-command service-tier entries from
// a model catalog's ordered service-tier IDs, skipping the implicit "default"
// tier and naming the fast ("priority") tier "fast" (mirrors Rust
// service_tiers.rs current_model_service_tier_commands).
func ServiceTierCommandsFromIDs(ids []string) []ServiceTierCommand {
	const (
		defaultRequestValue = "default"
		fastRequestValue    = "priority"
	)
	commands := make([]ServiceTierCommand, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || id == defaultRequestValue {
			continue
		}
		name := id
		if id == fastRequestValue {
			name = "fast"
		}
		commands = append(commands, ServiceTierCommand{
			ID:          id,
			Name:        name,
			Description: "1.5x speed, increased usage",
		})
	}
	return commands
}

type SlashCommandItemKind string

const (
	SlashCommandItemBuiltin     SlashCommandItemKind = "builtin"
	SlashCommandItemServiceTier SlashCommandItemKind = "service_tier"
)

type SlashCommandItem struct {
	Kind        SlashCommandItemKind
	Name        string
	Command     codextui.Command
	Aliases     []string
	Description string
	IsAlias     bool
	ServiceTier *ServiceTierCommand
}

func (i SlashCommandItem) CommandText() string {
	return strings.TrimSpace(i.Name)
}

// SupportsInlineArgs reports whether the item takes inline arguments. Rust's
// SlashCommandItem delegates to SlashCommand::supports_inline_args and rejects
// service-tier entries (bottom_pane/slash_commands.rs:34-39); the command list
// itself is the shared one in tui/slash_command_inline_args.go.
func (i SlashCommandItem) SupportsInlineArgs() bool {
	if i.Kind == SlashCommandItemServiceTier {
		return false
	}
	return i.Command.SupportsInlineArgs()
}
func (i SlashCommandItem) AvailableInSideConversation() bool {
	if i.Kind == SlashCommandItemServiceTier {
		return false
	}
	return i.Command.AvailableInSideConversation()
}

// AvailableWhenDisconnected reports whether the row can run without the
// app-server (Rust #63258). Service-tier rows need the server.
func (i SlashCommandItem) AvailableWhenDisconnected() bool {
	if i.Kind == SlashCommandItemServiceTier {
		return false
	}
	return i.Command.AvailableWhenDisconnected()
}

// AvailableDuringTask reports whether the command can run while a task is in
// progress. The list lives on codextui.Command (tui/slash_command_availability.go),
// mirroring Rust where every caller reads SlashCommand::available_during_task
// (codex-rs/tui/src/slash_command.rs:249-313).
func (i SlashCommandItem) AvailableDuringTask() bool {
	if i.Kind == SlashCommandItemServiceTier {
		return true
	}
	return i.Command.AvailableDuringTask()
}

type BuiltinCommandFlags struct {
	CollaborationModesEnabled   bool
	ConnectorsEnabled           bool
	PluginsCommandEnabled       bool
	TokenActivityCommandEnabled bool
	ServiceTierCommandsEnabled  bool
	// DaybreakCommandDescription gates /daybreak in the popup and overrides its
	// row text. A nil value hides the command (Rust
	// BuiltinCommandFlags::daybreak_command_description).
	DaybreakCommandDescription *string
	// ModelCommandDescription overrides the /model row text with the selected
	// model's display name (Rust #67878
	// BuiltinCommandFlags::model_command_description). A nil value keeps the
	// default description when no model is selected.
	ModelCommandDescription *string
	GoalCommandEnabled      bool
	PetsCommandEnabled      bool
	AllowElevateSandbox     bool
	SideConversationActive  bool
}

func BuiltinsForInput(flags BuiltinCommandFlags) []SlashCommandItem {
	frames := slashCommandFramesByName()
	out := []SlashCommandItem{}
	for _, name := range rustSlashCommandOrder {
		frame, ok := frames[name]
		if !ok {
			continue
		}
		out = appendBuiltinFrameIfAvailable(out, frame, false, flags)
	}
	return out
}

func CommandsForInput(flags BuiltinCommandFlags, serviceTierCommands []ServiceTierCommand) []SlashCommandItem {
	commands := []SlashCommandItem{}
	tiersEnabled := flags.ServiceTierCommandsEnabled
	for _, item := range BuiltinsForInput(flags) {
		commands = append(commands, item)
		if item.Command == codextui.CommandModel && !item.IsAlias && tiersEnabled {
			for _, tier := range serviceTierCommands {
				tierCopy := tier
				commands = append(commands, SlashCommandItem{
					Kind:        SlashCommandItemServiceTier,
					Name:        tier.Name,
					Description: tier.Description,
					ServiceTier: &tierCopy,
				})
			}
		}
	}
	if !flags.SideConversationActive {
		return commands
	}
	filtered := commands[:0]
	for _, item := range commands {
		if item.AvailableInSideConversation() {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// CommandsForPopup returns the catalog shared by popup activation and
// rendering. Side-unavailable commands remain present so the popup can explain
// why they cannot run, while debug and apps commands stay hidden.
func CommandsForPopup(flags BuiltinCommandFlags, serviceTierCommands []ServiceTierCommand) []SlashCommandItem {
	flags.SideConversationActive = false
	commands := CommandsForInput(flags, serviceTierCommands)
	out := make([]SlashCommandItem, 0, len(commands))
	for _, command := range commands {
		if command.Kind == SlashCommandItemBuiltin &&
			(strings.HasPrefix(command.CommandText(), "debug") || command.Command == codextui.CommandApps) {
			continue
		}
		out = append(out, command)
	}
	return out
}

func FindBuiltinCommand(name string, flags BuiltinCommandFlags) (SlashCommandItem, bool) {
	name = normalizeSlashCommandName(name)
	if repeatedGoalAlias(name) {
		name = "goal"
	}
	lookupFlags := flags
	lookupFlags.TokenActivityCommandEnabled = true
	lookupFlags.SideConversationActive = false
	// Rust find_builtin_command keeps a typed /daybreak dispatchable even while
	// the popup hides it, so dispatch can produce the feature-specific result.
	daybreakDescription := ""
	lookupFlags.DaybreakCommandDescription = &daybreakDescription
	for _, frame := range codextui.SlashCommandFrames() {
		isAlias := false
		matches := frame.Name == name
		if !matches {
			for _, alias := range frame.Aliases {
				if alias == name {
					matches = true
					isAlias = true
					break
				}
			}
		}
		if !matches || !builtinFrameAvailable(frame, lookupFlags) {
			continue
		}
		item := SlashCommandItem{
			Kind:        SlashCommandItemBuiltin,
			Name:        frame.Name,
			Command:     frame.Command,
			Aliases:     append([]string(nil), frame.Aliases...),
			Description: builtinFrameDescription(frame, lookupFlags),
			IsAlias:     isAlias,
		}
		if isAlias {
			item.Name = name
		}
		return item, true
	}
	return SlashCommandItem{}, false
}

func FindSlashCommand(name string, flags BuiltinCommandFlags, serviceTierCommands []ServiceTierCommand) (SlashCommandItem, bool) {
	if command, ok := FindBuiltinCommand(name, flags); ok {
		return command, true
	}
	if !flags.ServiceTierCommandsEnabled {
		return SlashCommandItem{}, false
	}
	name = normalizeSlashCommandName(name)
	for _, command := range serviceTierCommands {
		if command.Name == name {
			commandCopy := command
			return SlashCommandItem{
				Kind:        SlashCommandItemServiceTier,
				Name:        command.Name,
				Description: command.Description,
				ServiceTier: &commandCopy,
			}, true
		}
	}
	return SlashCommandItem{}, false
}

func HasSlashCommandPrefix(name string, flags BuiltinCommandFlags, serviceTierCommands []ServiceTierCommand) bool {
	name = normalizeSlashCommandName(name)
	for _, command := range CommandsForPopup(flags, serviceTierCommands) {
		if _, ok := MatchCommandName(command.CommandText(), name); ok {
			return true
		}
	}
	return false
}

type CommandMatch int

const (
	CommandMatchExact CommandMatch = iota
	CommandMatchPrefix
)

// MatchCommandName applies the exact-or-prefix rule shared by popup activation
// and filtering. lowercaseFilter must already be normalized to lowercase.
func MatchCommandName(command string, lowercaseFilter string) (CommandMatch, bool) {
	name := strings.ToLower(strings.TrimSpace(command))
	switch {
	case name == lowercaseFilter:
		return CommandMatchExact, true
	case strings.HasPrefix(name, lowercaseFilter):
		return CommandMatchPrefix, true
	default:
		return 0, false
	}
}

func appendBuiltinFrameIfAvailable(out []SlashCommandItem, frame codextui.SlashCommandFrame, isAlias bool, flags BuiltinCommandFlags) []SlashCommandItem {
	if !builtinFrameAvailable(frame, flags) {
		return out
	}
	return append(out, SlashCommandItem{
		Kind:        SlashCommandItemBuiltin,
		Name:        frame.Name,
		Command:     frame.Command,
		Aliases:     append([]string(nil), frame.Aliases...),
		Description: builtinFrameDescription(frame, flags),
		IsAlias:     isAlias,
	})
}

func builtinFrameAvailable(frame codextui.SlashCommandFrame, flags BuiltinCommandFlags) bool {
	switch frame.Command {
	case codextui.CommandApp:
		if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
			return false
		}
	case codextui.CommandElevateSandbox:
		if !flags.AllowElevateSandbox {
			return false
		}
	case codextui.CommandPlan:
		if !flags.CollaborationModesEnabled {
			return false
		}
	case codextui.CommandApps:
		if !flags.ConnectorsEnabled {
			return false
		}
	case codextui.CommandPlugins:
		if !flags.PluginsCommandEnabled {
			return false
		}
	case codextui.CommandUsage:
		if !flags.TokenActivityCommandEnabled {
			return false
		}
	case codextui.CommandDaybreak:
		if flags.DaybreakCommandDescription == nil {
			return false
		}
	case codextui.CommandGoal:
		if !flags.GoalCommandEnabled {
			return false
		}
	case codextui.CommandPets:
		if !flags.PetsCommandEnabled {
			return false
		}
	}
	if flags.SideConversationActive && !frame.Command.AvailableInSideConversation() {
		return false
	}
	return true
}

func builtinFrameDescription(frame codextui.SlashCommandFrame, flags BuiltinCommandFlags) string {
	if frame.Command == codextui.CommandDaybreak && flags.DaybreakCommandDescription != nil {
		if description := *flags.DaybreakCommandDescription; description != "" {
			return description
		}
	}
	if frame.Command == codextui.CommandModel && flags.ModelCommandDescription != nil {
		if description := *flags.ModelCommandDescription; description != "" {
			return description
		}
	}
	return slashCommandDescription(frame)
}

func slashCommandFramesByName() map[string]codextui.SlashCommandFrame {
	frames := map[string]codextui.SlashCommandFrame{}
	for _, frame := range codextui.SlashCommandFrames() {
		frames[frame.Name] = frame
	}
	return frames
}

func slashCommandDescription(frame codextui.SlashCommandFrame) string {
	if override := rustSlashCommandDescriptions[frame.Name]; override != "" {
		return override
	}
	return frame.Description
}

func normalizeSlashCommandName(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	name = strings.TrimPrefix(name, "/")
	return name
}

func repeatedGoalAlias(name string) bool {
	rest, ok := strings.CutPrefix(name, "g")
	if !ok {
		return false
	}
	middle, ok := strings.CutSuffix(rest, "al")
	if !ok || middle == "" {
		return false
	}
	for _, r := range middle {
		if r != 'o' {
			return false
		}
	}
	return true
}

// rustSlashCommandOrder is the upstream popup presentation order: the order of the
// SlashCommand enum in codex-rs/tui/src/slash_command.rs:12-89, which is
// deliberately not alphabetical (upstream: "DO NOT ALPHA-SORT! Enum order is
// presentation order in the popup"). BuiltinsForInput walks this table and skips
// any name that has no Go frame, so an entry whose carrier is still missing is
// inert; those names are recorded in rustSlashCommandsWithoutFrame below.
//
// The Agents slot carries the upstream name (slash_command.rs:47 SlashCommand::Agents,
// serialized as "agents" by the strum kebab-case rule at :11, description at :144)
// and dispatches to codextui.CommandAgents (the agent command center), matching
// Go's /agents routing in tui/state.go:1076. The previous "agent" spelling was a
// Go-only legacy frame with no upstream counterpart (D-1, closed here).
var rustSlashCommandOrder = []string{
	"model",
	"presets",
	"daybreak",
	"ide",
	"permissions",
	"keymap",
	"vim",
	"setup-default-sandbox",
	"experimental",
	"approve",
	"memories",
	"skills",
	"import",
	"hooks",
	"review",
	"rename",
	"new",
	"archive",
	"delete",
	"resume",
	"fork",
	"worktree",
	"app",
	"init",
	"compact",
	"config",
	"recap",
	"plan",
	"voice",
	"goal",
	"agents",
	"side",
	"btw",
	"copy",
	"export",
	"raw",
	"tui",
	"diff",
	"mention",
	"status",
	"daemon",
	"rc",
	"warnings",
	"cd",
	"pwd",
	"usage",
	"debug-config",
	"title",
	"statusline",
	"theme",
	"pets",
	"mcp",
	"apps",
	"plugins",
	"logout",
	"quit",
	"exit",
	"feedback",
	"rollout",
	"ps",
	"stop",
	"clear",
	"test-approval",
	"subagents",
	"debug-m-drop",
	"debug-m-update",
}

// rustSlashCommandsWithoutFrame lists the upstream commands that appear in
// rustSlashCommandOrder without a Go carrier: the popup omits them until a frame
// exists. They are new subsystems, tracked as round-90 立项 candidates and not
// started, so adding a frame is what removes an entry here.
var rustSlashCommandsWithoutFrame = map[string]bool{}

var rustSlashCommandDescriptions = map[string]string{
	"model":                 "choose what model and reasoning effort to use",
	"presets":               "run or save reusable prompts and slash commands",
	"ide":                   "include current selection, open files, and other context from your IDE",
	"permissions":           "choose what Codex is allowed to do",
	"keymap":                "remap TUI shortcuts",
	"vim":                   "toggle Vim mode for the composer",
	"setup-default-sandbox": "set up elevated agent sandbox",
	"experimental":          "toggle experimental features",
	"approve":               "approve one retry of a recent auto-review denial",
	"memories":              "configure memory use and generation",
	"skills":                "use skills to improve how Codex performs specific tasks",
	"import":                "import setup, this project, and recent chats from Claude Code",
	"hooks":                 "view and manage lifecycle hooks",
	"review":                "review my current changes and find issues",
	"rename":                "rename the current thread",
	"new":                   "start a new chat during a conversation",
	"archive":               "archive this session",
	"delete":                "permanently delete this session",
	"resume":                "resume a saved chat",
	"fork":                  "fork the current chat",
	"app":                   "continue this session in the Desktop app",
	"init":                  "create an AGENTS.md file with instructions for Codex",
	"compact":               "summarize conversation to prevent hitting the context limit",
	"plan":                  "switch to Plan mode",
	"goal":                  "set or view the goal for a long-running task",
	"agents":                "open the agent command center",
	"side":                  "start a side conversation in an ephemeral fork",
	"btw":                   "start a side conversation in an ephemeral fork",
	"copy":                  "copy the last response or part of it",
	"raw":                   "toggle raw scrollback mode for copy-friendly terminal selection",
	"diff":                  "show git diff (including untracked files)",
	"mention":               "mention a file",
	"status":                "show current session configuration and token usage",
	"config":                "configure Codex preferences",
	"warnings":              "view retained warnings and diagnostic details",
	"usage":                 "view account usage or use a usage limit reset",
	"debug-config":          "show config layers and requirement sources for debugging",
	"title":                 "configure which items appear in the terminal title",
	"statusline":            "configure which items appear in the status line",
	"theme":                 "choose a syntax highlighting theme",
	"pets":                  "choose or hide the terminal pet",
	"mcp":                   "list MCP tools; use /mcp verbose or /mcp login <name>",
	"apps":                  "manage apps",
	"plugins":               "browse plugins",
	"logout":                "log out of Codex",
	"quit":                  "exit Codex",
	"exit":                  "exit Codex",
	"feedback":              "send logs to maintainers",
	"rollout":               "print the rollout file path",
	"ps":                    "list background terminals",
	"stop":                  "stop all background terminals",
	"clear":                 "clear the terminal and start a new chat",
	"test-approval":         "test approval request",
	"subagents":             "switch between this session's subagents",
	"debug-m-drop":          "DO NOT USE",
	"debug-m-update":        "DO NOT USE",
}
