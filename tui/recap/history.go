package recap

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/rollout"
)

const Year = 2026

// Account is the local ChatGPT identity used to filter account-scoped history.
type Account struct {
	UserID    string
	AccountID string
}

type threadActivity struct {
	days    map[time.Time]struct{}
	prompts int
}

type threadStats struct {
	prompts       map[string]promptUsage
	models        map[string]string
	turn          string
	completed     map[int64]struct{}
	longestGoal   int64
	calls         map[string]struct{}
	images        map[string]struct{}
	agents        map[string]struct{}
	unkeyedSearch int
	previousToken int64
	tokens        int64
	legacy        int
}

type promptUsage struct {
	at   time.Time
	turn string
}

func newThreadStats() *threadStats {
	return &threadStats{
		prompts: map[string]promptUsage{}, models: map[string]string{},
		completed: map[int64]struct{}{}, calls: map[string]struct{}{},
		images: map[string]struct{}{}, agents: map[string]struct{}{},
	}
}

// Collect scans local rollouts for the recap year. It returns only aggregates;
// transcript text never leaves this function.
func Collect(home string, account Account, now time.Time) (Stats, error) {
	return CollectWithProgress(home, account, now, nil)
}

// CollectWithProgress reports completed rollout files as collection advances.
func CollectWithProgress(home string, account Account, now time.Time, progress func(completed, total int)) (Stats, error) {
	var stats Stats
	stats.Days = map[time.Time]struct{}{}
	stats.Models = map[string]ModelUsage{}
	paths, headers := recapRolloutPaths(home)
	if len(paths) == 0 {
		return stats, nil
	}
	if progress != nil {
		progress(0, len(paths))
	}
	originals := originalRollouts(paths)
	type readResult struct {
		index     int
		id        string
		rolloutID string
		thread    *threadStats
	}
	results := make(chan readResult, len(paths))
	workers := 4
	if workers > len(paths) {
		workers = len(paths)
	}
	jobs := make(chan int)
	var group sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range jobs {
				path := paths[index]
				id, _ := rollout.ThreadIDFromRolloutPath(path)
				header := headers[path]
				if header == nil || header.ID != id || !interactive(header) {
					results <- readResult{index: index}
					continue
				}
				parsed, ok := rollout.ParseRolloutFileName(path)
				if !ok || !accountIncludes(account, header, parsed, originals, headers) {
					results <- readResult{index: index}
					continue
				}
				thread, _ := readRecapThread(path, header, now)
				results <- readResult{index: index, id: id, rolloutID: parsed.RolloutID, thread: thread}
			}
		}()
	}
	go func() {
		for index := range paths {
			jobs <- index
		}
		close(jobs)
		group.Wait()
		close(results)
	}()
	ordered := make([]readResult, len(paths))
	completed := 0
	for result := range results {
		ordered[result.index] = result
		completed++
		if progress != nil {
			progress(completed, len(paths))
		}
	}
	seen := map[string]struct{}{}
	activity := map[string]*threadActivity{}
	for _, result := range ordered {
		if result.thread == nil {
			continue
		}
		if _, duplicate := seen[result.rolloutID]; duplicate {
			continue
		}
		seen[result.rolloutID] = struct{}{}
		addThread(&stats, result.id, result.thread, activity)
	}
	return stats, nil
}

// ShouldInvite implements the cheap filename-only invitation heuristic. It
// counts unique interactive rollout filenames for the recap year, without
// decoding any rollout contents.
func ShouldInvite(home string, year int) bool {
	return ShouldInviteCancel(home, year, nil)
}

// ShouldInviteCancel is ShouldInvite with cooperative cancellation during the
// filename walk.
func ShouldInviteCancel(home string, year int, cancel <-chan struct{}) bool {
	threads := map[string]struct{}{}
	days := map[[2]int]struct{}{}
	for _, subdir := range []string{rollout.ArchivedSessionsSubdir, rollout.SessionsSubdir} {
		root := filepath.Join(home, subdir)
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if cancel != nil {
				select {
				case <-cancel:
					return filepath.SkipAll
				default:
				}
			}
			if err != nil || entry.IsDir() {
				return nil
			}
			parsed, ok := rollout.ParseRolloutFileName(path)
			if !ok || parsed.ThreadID != parsed.RolloutID || parsed.Timestamp.Year() != year {
				return nil
			}
			if _, seen := threads[parsed.ThreadID]; seen {
				return nil
			}
			threads[parsed.ThreadID] = struct{}{}
			days[[2]int{int(parsed.Timestamp.Month()), parsed.Timestamp.Day()}] = struct{}{}
			return nil
		})
	}
	return len(threads) >= 10 && len(days) >= 5
}

func recapRolloutPaths(home string) ([]string, map[string]*rollout.SessionMeta) {
	set := map[string]struct{}{}
	for _, subdir := range []string{rollout.ArchivedSessionsSubdir, rollout.SessionsSubdir} {
		root := filepath.Join(home, subdir)
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			name := strings.ToLower(entry.Name())
			if !strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".jsonl.zst") {
				return nil
			}
			if _, ok := rollout.ThreadIDFromRolloutPath(path); ok {
				set[path] = struct{}{}
			}
			return nil
		})
	}
	paths := make([]string, 0, len(set))
	for path := range set {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool {
		return rollout.PlainRolloutPath(paths[i]) > rollout.PlainRolloutPath(paths[j])
	})
	headers := make(map[string]*rollout.SessionMeta, len(paths))
	for _, path := range paths {
		if header, err := rollout.FirstSessionMeta(path); err == nil {
			headers[path] = header
		}
	}
	return paths, headers
}

func originalRollouts(paths []string) map[string]string {
	result := map[string]string{}
	for _, path := range paths {
		parsed, ok := rollout.ParseRolloutFileName(path)
		if !ok || parsed.ThreadID != parsed.RolloutID {
			continue
		}
		// Paths are newest first, matching the thread store's precedence.
		if _, exists := result[parsed.ThreadID]; !exists {
			result[parsed.ThreadID] = path
		}
	}
	return result
}

func accountIncludes(account Account, header *rollout.SessionMeta, parsed rollout.RolloutFileName, originals map[string]string, headers map[string]*rollout.SessionMeta) bool {
	meta := header
	if !meta.AccountScoped && parsed.RolloutID != parsed.ThreadID {
		if original := headers[originals[parsed.ThreadID]]; original != nil && original.ID == parsed.ThreadID {
			meta = original
		} else {
			return false
		}
	}
	if !meta.AccountScoped {
		return true
	}
	user, workspace := strings.TrimSpace(account.UserID), strings.TrimSpace(account.AccountID)
	return (meta.CreatorUserID == "" || (user != "" && meta.CreatorUserID == user)) &&
		(meta.CreatorAccountID == "" || (workspace != "" && meta.CreatorAccountID == workspace))
}

func interactive(meta *rollout.SessionMeta) bool {
	source := strings.TrimSpace(meta.Source)
	if source != "cli" && source != "vscode" && source != "atlas" && source != "chatgpt" {
		return false
	}
	return meta.ParentThreadID == "" && meta.AgentNickname == "" && !meta.AttachedThread &&
		(meta.ThreadSource == "" || meta.ThreadSource == "user")
}

func readRecapThread(path string, expected *rollout.SessionMeta, now time.Time) (*threadStats, error) {
	reader, err := rollout.OpenRolloutLineReader(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	thread := newThreadStats()
	verified := false
	localTokens := int64(0)
	for {
		raw, readErr := reader.ReadLine()
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
		line, parseErr := rollout.ParseRolloutLine([]byte(strings.TrimRight(string(raw), "\r\n")))
		if parseErr != nil {
			continue
		}
		if line.Type == "session_meta" && line.Meta != nil {
			meta := line.Meta
			if verified {
				continue
			}
			if !interactive(meta) || meta.ID != expected.ID || meta.AccountScoped != expected.AccountScoped ||
				meta.CreatorUserID != expected.CreatorUserID || meta.CreatorAccountID != expected.CreatorAccountID {
				return nil, nil
			}
			verified = true
			continue
		}
		if !verified {
			continue
		}
		if line.Type == "compacted" || line.Type == "world_state" || line.Type == "retained_context" {
			continue
		}
		if line.Type == "response_item" || line.Type == "event_msg" {
			payloadType := compactPayloadType(line.Payload)
			if compactSkipPayload(line.Type, payloadType) {
				continue
			}
		}
		at, err := time.Parse(time.RFC3339Nano, line.Timestamp)
		if err != nil || at.After(now) {
			continue
		}
		localYear := at.In(time.Local).Year()
		if localYear > Year {
			continue
		}
		if line.Type == "token_usage_record" && expected.HistoryBase != nil {
			if localYear == Year {
				var record struct {
					Usage struct {
						Total int64 `json:"total_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal(line.Payload, &record) == nil && record.Usage.Total > 0 {
					localTokens = saturatingAdd(localTokens, record.Usage.Total)
				}
			}
			continue
		}
		thread.record(line, at, localYear == Year)
	}
	if expected.HistoryBase != nil {
		thread.tokens = localTokens
	}
	if !verified {
		return nil, nil
	}
	return thread, nil
}

func (thread *threadStats) record(line rollout.Line, at time.Time, inYear bool) {
	switch line.Type {
	case "turn_context":
		var context struct {
			TurnID string `json:"turn_id"`
			Model  string `json:"model"`
		}
		if json.Unmarshal(line.TurnContext, &context) != nil {
			return
		}
		if context.TurnID != "" {
			thread.turn = context.TurnID
		}
		if _, exists := thread.models[thread.turn]; !exists {
			thread.models[thread.turn] = context.Model
		}
	case "response_item", "item":
		if inYear {
			thread.recordResponse(line.Item)
		}
	case "event_msg":
		thread.recordEvent(line.Payload, line.TurnID, at, inYear)
	}
}

func (thread *threadStats) recordResponse(raw json.RawMessage) {
	var item struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Status    string `json:"status"`
		Execution string `json:"execution"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return
	}
	switch item.Type {
	case "function_call", "custom_tool_call":
		addKey(thread.calls, item.CallID)
	case "web_search_call":
		addKey(thread.calls, item.ID)
	case "local_shell_call":
		addKey(thread.calls, firstNonEmpty(item.CallID, item.ID))
	case "tool_search_call":
		addKey(thread.calls, firstNonEmpty(item.CallID, item.ID))
		if item.Execution == "server" && item.CallID == "" && item.ID == "" {
			thread.unkeyedSearch++
		}
	case "image_generation_call":
		if item.Status == "completed" {
			addKey(thread.images, item.ID)
		} else {
			addKey(thread.calls, item.ID)
		}
	}
}

func (thread *threadStats) recordEvent(raw json.RawMessage, eventTurnID string, at time.Time, inYear bool) {
	var event struct {
		Type       string          `json:"type"`
		TurnID     string          `json:"turn_id"`
		CallID     string          `json:"call_id"`
		Message    string          `json:"message"`
		Images     json.RawMessage `json:"images"`
		FileIDs    json.RawMessage `json:"file_ids"`
		LocalImgs  json.RawMessage `json:"local_images"`
		Audio      json.RawMessage `json:"audio"`
		AudioRefs  json.RawMessage `json:"audio_references"`
		LocalAudio json.RawMessage `json:"local_audio"`
		Info       *struct {
			ModelContextWindow *int64 `json:"model_context_window"`
			TotalTokenUsage    struct {
				Total  int64 `json:"total_tokens"`
				Input  int64 `json:"input_tokens"`
				Output int64 `json:"output_tokens"`
			} `json:"total_token_usage"`
		} `json:"info"`
		Goal *struct {
			Status       string `json:"status"`
			CreatedAt    int64  `json:"created_at"`
			TimeUsedSecs int64  `json:"time_used_seconds"`
		} `json:"goal"`
		Kind           string          `json:"kind"`
		AgentThreadID  string          `json:"agent_thread_id"`
		Item           json.RawMessage `json:"item"`
		Status         string          `json:"status"`
		SavedPath      string          `json:"saved_path"`
		SavedPathCamel string          `json:"savedPath"`
		Failure        json.RawMessage `json:"failure"`
		Result         json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	switch event.Type {
	case "turn_started", "task_started":
		if event.TurnID != "" {
			thread.turn = event.TurnID
		}
	case "token_count":
		if event.Info != nil {
			total := max(event.Info.TotalTokenUsage.Total, 0)
			estimate := event.Info.ModelContextWindow != nil && *event.Info.ModelContextWindow == total && event.Info.TotalTokenUsage.Input == 0 && event.Info.TotalTokenUsage.Output == 0
			if inYear && !estimate && total > thread.previousToken {
				thread.tokens = saturatingAdd(thread.tokens, total-thread.previousToken)
			}
			thread.previousToken = total
		}
	case "thread_goal_updated":
		if inYear && event.Goal != nil && event.Goal.Status == "complete" {
			if _, seen := thread.completed[event.Goal.CreatedAt]; !seen {
				thread.completed[event.Goal.CreatedAt] = struct{}{}
			}
			thread.longestGoal = max(thread.longestGoal, event.Goal.TimeUsedSecs)
		}
	case "sub_agent_activity":
		if inYear && event.Kind == "started" {
			addKey(thread.agents, event.AgentThreadID)
		}
	case "image_generation_end":
		if inYear {
			success := (event.Status == "completed" || event.Status == "generating" && (event.SavedPath != "" || event.SavedPathCamel != "") && len(event.Result) > 0 && string(event.Result) != "null" && string(event.Result) != `""`)
			if success {
				addKey(thread.images, event.CallID)
			} else {
				addKey(thread.calls, event.CallID)
			}
		}
	case "mcp_tool_call_end", "patch_apply_end", "web_search_end":
		if inYear {
			addKey(thread.calls, event.CallID)
		}
	case "user_message":
		if inYear && (strings.TrimSpace(event.Message) != "" || nonemptyJSON(event.Images) || nonemptyJSON(event.FileIDs) || nonemptyJSON(event.LocalImgs) || nonemptyJSON(event.Audio) || nonemptyJSON(event.AudioRefs) || nonemptyJSON(event.LocalAudio)) {
			thread.legacy++
			key := fmt.Sprintf("legacy:%d", thread.legacy)
			if _, exists := thread.prompts[key]; !exists {
				thread.prompts[key] = promptUsage{at: at, turn: thread.turn}
			}
		}
	case "item_completed":
		thread.recordCompleted(event.Item, eventTurnID, at, inYear)
	}
}

func (thread *threadStats) recordCompleted(raw json.RawMessage, eventTurnID string, at time.Time, inYear bool) {
	var item struct {
		Type    string `json:"type"`
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Source  string `json:"source"`
		Status  string `json:"status"`
		TurnID  string `json:"turn_id"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Failure        json.RawMessage `json:"failure"`
		SavedPath      string          `json:"savedPath"`
		SavedPathSnake string          `json:"saved_path"`
		Result         json.RawMessage `json:"result"`
		Receivers      []string        `json:"receiver_thread_ids"`
		Tool           string          `json:"tool"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return
	}
	switch item.Type {
	case "UserMessage":
		hasInput := false
		for _, part := range item.Content {
			if part.Type != "text" || strings.TrimSpace(part.Text) != "" {
				hasInput = true
			}
		}
		if inYear && hasInput {
			key := "item:" + item.ID
			if _, exists := thread.prompts[key]; !exists {
				turn := thread.turn
				if item.TurnID != "" {
					turn = item.TurnID
				}
				thread.prompts[key] = promptUsage{at: at, turn: turn}
			}
		}
	case "SubAgentActivity":
		if inYear && item.Status == "started" {
			addKey(thread.agents, item.ID)
		}
	case "ImageGeneration":
		if inYear {
			if item.Status == "completed" {
				addKey(thread.images, item.ID)
			} else {
				addKey(thread.calls, item.ID)
			}
		}
	case "Extension":
		if !inYear {
			return
		}
		switch item.Kind {
		case "image_gen.generation":
			validInline := len(item.Result) > 0 && string(item.Result) != "null" && string(item.Result) != `""`
			success := string(item.Failure) == "" || string(item.Failure) == "null"
			success = success && (item.Status == "completed" || item.Status == "generating" && (item.SavedPath != "" || item.SavedPathSnake != "") && validInline)
			if success {
				addKey(thread.images, item.ID)
			} else {
				addKey(thread.calls, item.ID)
			}
		case "web.search":
			addKey(thread.calls, item.ID)
		}
	case "CommandExecution":
		if inYear && item.Source != "user_shell" {
			addKey(thread.calls, item.ID)
		}
	case "McpToolCall", "FileChange", "WebSearch", "DynamicToolCall", "ImageView":
		if inYear {
			addKey(thread.calls, item.ID)
		}
	case "CollabAgentToolCall":
		if !inYear {
			return
		}
		if item.Tool == "spawn_agent" {
			for _, receiver := range item.Receivers {
				addKey(thread.agents, receiver)
			}
		}
		addKey(thread.calls, item.ID)
	}
}

func addThread(stats *Stats, id string, thread *threadStats, activity map[string]*threadActivity) {
	local := activity[id]
	if local == nil {
		local = &threadActivity{days: map[time.Time]struct{}{}}
		activity[id] = local
	}
	if local.prompts == 0 && len(thread.prompts) > 0 {
		stats.Conversations++
	}
	for _, prompt := range thread.prompts {
		day := dateInLocal(prompt.at)
		local.days[day] = struct{}{}
		local.prompts++
		stats.Prompts++
		stats.Days[day] = struct{}{}
		weekday := (int(day.Weekday()) + 6) % 7
		stats.Weekdays[weekday]++
		if model := thread.models[prompt.turn]; model != "" {
			usage := stats.Models[model]
			if usage.First.IsZero() || prompt.at.Before(usage.First) {
				usage.First = prompt.at
			}
			usage.Count++
			stats.Models[model] = usage
		}
	}
	if candidate := [2]int{len(local.days), local.prompts}; candidate[0] > stats.LongestThread[0] || candidate[0] == stats.LongestThread[0] && candidate[1] > stats.LongestThread[1] {
		stats.LongestThread = candidate
	}
	stats.Goals += len(thread.completed)
	stats.LongestGoal = max(stats.LongestGoal, thread.longestGoal)
	stats.Images += len(thread.images)
	stats.Agents += len(thread.agents)
	union := map[string]struct{}{}
	for key := range thread.calls {
		union[key] = struct{}{}
	}
	for key := range thread.images {
		union[key] = struct{}{}
	}
	stats.Tools += len(union) + thread.unkeyedSearch
	stats.Tokens = saturatingAdd(stats.Tokens, thread.tokens)
}

func dateInLocal(at time.Time) time.Time {
	year, month, day := at.In(time.Local).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func addKey(set map[string]struct{}, key string) {
	if strings.TrimSpace(key) != "" {
		set[key] = struct{}{}
	}
}
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > (1<<63-1)-b {
		return 1<<63 - 1
	}
	return a + b
}
func nonemptyJSON(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "" && value != "null" && value != "[]" && value != "{}"
}

func compactPayloadType(raw json.RawMessage) string {
	var envelope struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	return envelope.Type
}

func compactSkipPayload(lineType, payloadType string) bool {
	if lineType == "response_item" {
		switch payloadType {
		case "function_call", "custom_tool_call", "web_search_call", "tool_search_call", "local_shell_call", "image_generation_call":
			return false
		default:
			return payloadType != ""
		}
	}
	if lineType == "event_msg" {
		switch payloadType {
		case "mcp_tool_call_end", "patch_apply_end", "web_search_end", "token_count", "item_completed", "user_message", "task_started", "turn_started", "thread_goal_updated", "sub_agent_activity", "image_generation_end":
			return false
		default:
			return payloadType != ""
		}
	}
	return false
}
