package appserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/rollout"

	"github.com/google/uuid"
)

var ErrInvalidFeedbackRequest = errors.New("invalid feedback request")

const FeedbackDiagnosticsAttachmentFilename = "codex-connectivity-diagnostics.txt"
const FeedbackDoctorReportAttachmentFilename = "codex-doctor-report.json"
const FeedbackGuardianMessageBoardAttachmentFilename = "guardian-message-board.json"
const FeedbackWindowsSandboxLogAttachmentFilename = "codex-windows-sandbox.log"
const FeedbackMaxTreeThreads = 8

var FeedbackProxyEnvVars = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"}

type FeedbackUploadParams struct {
	Classification string            `json:"classification"`
	Reason         *string           `json:"reason,omitempty"`
	ThreadID       *string           `json:"threadId,omitempty"`
	IncludeLogs    bool              `json:"includeLogs,omitempty"`
	ExtraLogFiles  []string          `json:"extraLogFiles,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
}

func (p *FeedbackUploadParams) MarshalJSON() ([]byte, error) {
	payload := map[string]any{
		"classification": p.Classification,
		"reason":         cloneStringPtrAppserver(p.Reason),
		"threadId":       cloneStringPtrAppserver(p.ThreadID),
		"extraLogFiles":  cloneStringSliceForNullable(p.ExtraLogFiles),
		"tags":           cloneStringMapForNullable(p.Tags),
	}
	if p.IncludeLogs {
		payload["includeLogs"] = true
	}
	return json.Marshal(payload)
}

// FeedbackSaveParams mirrors Rust `FeedbackSaveParams` (Rust #55940): the
// feedback/upload options plus an absolute, previously unused ZIP path on the
// app-server host. The caller owns the file, including after a disconnected
// RPC.
type FeedbackSaveParams struct {
	FeedbackUploadParams
	SavePath string `json:"savePath"`
}

func (p *FeedbackSaveParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidFeedbackRequest)
	}
	if err := p.FeedbackUploadParams.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(p.SavePath) == "" {
		return fmt.Errorf("%w: savePath is required", ErrInvalidFeedbackRequest)
	}
	if !filepath.IsAbs(p.SavePath) {
		return fmt.Errorf("%w: feedback savePath must be an absolute host path", ErrInvalidFeedbackRequest)
	}
	return nil
}

func (p FeedbackSaveParams) MarshalJSON() ([]byte, error) {
	base, err := p.FeedbackUploadParams.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil {
		return nil, err
	}
	savePath, err := json.Marshal(p.SavePath)
	if err != nil {
		return nil, err
	}
	fields["savePath"] = savePath
	return json.Marshal(fields)
}

// FeedbackSaveResponse mirrors Rust `FeedbackSaveResponse` (Rust #55940).
type FeedbackSaveResponse struct {
	SavedPath string `json:"savedPath"`
	ThreadID  string `json:"threadId"`
	// PromptHash is the same value as feedback/upload; null when prompt
	// metadata is absent.
	PromptHash *string `json:"promptHash"`
}

// FeedbackMaxEventBytes mirrors Rust `MAX_EVENT_BYTES`: the serialized report
// in a local export is bounded before the archive is published.
const FeedbackMaxEventBytes = 1024 * 1024

// feedbackReportEvent is the subset of Sentry's event JSON that Rust's
// `feedback_event` serializes (codex-rs/feedback/src/lib.rs).
type feedbackReportEvent struct {
	EventID     string                   `json:"event_id"`
	Timestamp   string                   `json:"timestamp"`
	Level       string                   `json:"level"`
	Message     string                   `json:"message"`
	Tags        map[string]string        `json:"tags"`
	Fingerprint []string                 `json:"fingerprint,omitempty"`
	Exception   *feedbackReportException `json:"exception,omitempty"`
}

type feedbackReportException struct {
	Values []feedbackReportExceptionValue `json:"values"`
}

type feedbackReportExceptionValue struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// FeedbackReport renders the local-export report event. The title and level
// rules mirror Rust's `feedback_event`: a non-blank `feedback_title` tag wins,
// otherwise the display classification and thread id form the title, and a
// reason becomes the exception value.
func (s *FeedbackSnapshot) FeedbackReport(classification string, reason *string, clientTags map[string]string, sessionSource *string) ([]byte, error) {
	return json.Marshal(s.feedbackReportEvent(classification, reason, clientTags, sessionSource, strings.ReplaceAll(uuid.NewString(), "-", "")))
}

// feedbackReportEvent builds the report event. A caller that must reuse a
// stable id (the Sentry envelope's event id) passes it instead of a fresh UUID.
func (s *FeedbackSnapshot) feedbackReportEvent(classification string, reason *string, clientTags map[string]string, sessionSource *string, eventID string) *feedbackReportEvent {
	threadID := ""
	if s != nil {
		threadID = s.ThreadID
	}
	level := "info"
	switch classification {
	case "bug", "bad_result", "safety_check":
		level = "error"
	}
	title := fmt.Sprintf("[%s]: Codex session %s", FeedbackDisplayClassification(classification), threadID)
	customTitle := ""
	if clientTags != nil {
		customTitle = strings.TrimSpace(clientTags["feedback_title"])
	}
	if customTitle != "" {
		title = customTitle
	}
	event := &feedbackReportEvent{
		EventID:   eventID,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Level:     level,
		Message:   title,
		Tags:      s.UploadTags(classification, reason, clientTags, sessionSource),
	}
	if customTitle != "" {
		// A shared title must not merge independent reports.
		event.Fingerprint = []string{event.EventID}
	}
	if reason != nil {
		event.Exception = &feedbackReportException{Values: []feedbackReportExceptionValue{{Type: title, Value: *reason}}}
	}
	return event
}

// SaveFeedback writes the report, selected attachments, and a manifest to path
// without uploading (Rust `FeedbackSnapshot::save_feedback`, #55940). Local
// exports remain available when uploads are disabled, are published atomically
// without replacing existing files, and bound their uncompressed contents and
// attachment count. Selected attachment paths are strict: a missing,
// nonregular, or oversized file fails the export without publishing a partial
// ZIP.
func (s *FeedbackSnapshot) SaveFeedback(options *FeedbackUploadOptions, path string) error {
	if options == nil {
		options = &FeedbackUploadOptions{}
	}
	report, err := s.FeedbackReport(options.Classification, options.Reason, options.ClientTags, options.SessionSource)
	if err != nil {
		return err
	}
	if len(report) > FeedbackMaxEventBytes {
		return errors.New("feedback event exceeds the size limit")
	}
	attachments := s.Attachments(options.IncludeLogs, options.ExtraAttachments, options.LogsOverride)
	entries := make([]feedbackArchiveEntry, 0, len(attachments)+len(options.AttachmentPaths)+len(options.ExtraAttachmentPath))
	for i := range attachments {
		attachment := attachments[i].Clone()
		entries = append(entries, feedbackArchiveEntry{attachment: &attachment})
	}
	for _, paths := range [][]FeedbackAttachmentPath{options.AttachmentPaths, options.ExtraAttachmentPath} {
		for i := range paths {
			attachmentPath := paths[i]
			entries = append(entries, feedbackArchiveEntry{path: &attachmentPath})
		}
	}
	return SaveFeedbackArchive(path, report, entries, DefaultFeedbackArchiveLimits())
}

func (p *FeedbackUploadParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidFeedbackRequest)
	}
	if strings.TrimSpace(p.Classification) == "" {
		return fmt.Errorf("%w: classification is required", ErrInvalidFeedbackRequest)
	}
	return nil
}

type FeedbackUploadResponse struct {
	ThreadID string `json:"threadId"`
	// PromptHash is the whitespace-normalized SHA-256 of the session base
	// instructions, matching the uploaded `prompt_hash` tag. It does not include
	// later developer messages and is null when the reported rollout has no
	// prompt metadata (Rust #44325).
	PromptHash *string `json:"promptHash"`
}

type FeedbackDiagnostic struct {
	Headline string   `json:"headline"`
	Details  []string `json:"details"`
}

type FeedbackDiagnostics struct {
	diagnostics []FeedbackDiagnostic
}

func NewFeedbackDiagnostics(diagnostics []FeedbackDiagnostic) *FeedbackDiagnostics {
	cloned := make([]FeedbackDiagnostic, len(diagnostics))
	for i := range diagnostics {
		cloned[i] = diagnostics[i]
		cloned[i].Details = append([]string(nil), diagnostics[i].Details...)
	}
	return &FeedbackDiagnostics{diagnostics: cloned}
}

func CollectFeedbackDiagnosticsFromPairs(pairs map[string]string) *FeedbackDiagnostics {
	var details []string
	for _, key := range FeedbackProxyEnvVars {
		value, ok := pairs[key]
		if !ok {
			continue
		}
		details = append(details, key+" = "+value)
	}
	if len(details) == 0 {
		return &FeedbackDiagnostics{}
	}
	return NewFeedbackDiagnostics([]FeedbackDiagnostic{{
		Headline: "Proxy environment variables are set and may affect connectivity.",
		Details:  details,
	}})
}

func (d *FeedbackDiagnostics) IsEmpty() bool {
	return d == nil || len(d.diagnostics) == 0
}

func (d *FeedbackDiagnostics) Items() []FeedbackDiagnostic {
	if d == nil {
		return nil
	}
	return NewFeedbackDiagnostics(d.diagnostics).diagnostics
}

func (d *FeedbackDiagnostics) AttachmentText() *string {
	if d == nil || len(d.diagnostics) == 0 {
		return nil
	}
	lines := []string{"Connectivity diagnostics", ""}
	for _, diagnostic := range d.diagnostics {
		lines = append(lines, "- "+diagnostic.Headline)
		for _, detail := range diagnostic.Details {
			lines = append(lines, "  - "+detail)
		}
	}
	text := strings.Join(lines, "\n")
	return &text
}

type FeedbackSnapshot struct {
	Logs []byte
	Tags map[string]string
	// COTRemoved is the latest completed sampling request's reasoning-removal
	// status for the live thread (Rust #62883). Nil omits the `cot_removed` tag.
	COTRemoved   *bool
	Diagnostics  *FeedbackDiagnostics
	ThreadID     string
	LastPrepared *PreparedFeedbackUpload
}

// Clone returns a request-private copy. Rust's feedback processor takes
// `self.feedback.snapshot(conversation_id)` for every upload, so concurrent
// requests never share one mutable snapshot.
func (s *FeedbackSnapshot) Clone() *FeedbackSnapshot {
	if s == nil {
		return nil
	}
	clone := &FeedbackSnapshot{
		Logs:     append([]byte(nil), s.Logs...),
		Tags:     cloneStringMap(s.Tags),
		ThreadID: s.ThreadID,
	}
	if s.COTRemoved != nil {
		removed := *s.COTRemoved
		clone.COTRemoved = &removed
	}
	if s.Diagnostics != nil {
		clone.Diagnostics = NewFeedbackDiagnostics(s.Diagnostics.diagnostics)
	}
	return clone
}

type FeedbackAttachment struct {
	Filename    string
	ContentType string
	Buffer      []byte
}

type FeedbackAttachmentPath struct {
	Path                       string
	AttachmentFilenameOverride *string
}

func (s *FeedbackSnapshot) UploadTags(classification string, reason *string, clientTags map[string]string, sessionSource *string) map[string]string {
	tags := map[string]string{
		"thread_id":      s.ThreadID,
		"classification": classification,
	}
	if reason != nil {
		tags["reason"] = sentryReasonTag(*reason)
	}
	if sessionSource != nil {
		tags["session_source"] = *sessionSource
	}
	for _, source := range []map[string]string{clientTags, s.Tags} {
		for key, value := range source {
			if isReservedTag(key) {
				continue
			}
			if _, exists := tags[key]; !exists {
				tags[key] = value
			}
		}
	}
	// Rust #62883: the latest completed sampling request on the live thread owns
	// `cot_removed`, and any caller-supplied value is discarded.
	delete(tags, "cot_removed")
	if s.COTRemoved != nil {
		tags["cot_removed"] = strconv.FormatBool(*s.COTRemoved)
	}
	return tags
}

// sentryReasonTag mirrors Rust #47325: Sentry tags cannot contain newlines or
// exceed 200 characters, so the reason tag carries a bounded preview while the
// full comment stays in the report body.
func sentryReasonTag(reason string) string {
	runes := []rune(reason)
	if len(runes) > 200 {
		runes = runes[:200]
	}
	for i, value := range runes {
		if value == '\r' || value == '\n' {
			runes[i] = ' '
		}
	}
	return string(runes)
}

func (s *FeedbackSnapshot) Attachments(includeLogs bool, extra []FeedbackAttachment, logsOverride []byte) []FeedbackAttachment {
	var attachments []FeedbackAttachment
	if includeLogs {
		logs := append([]byte(nil), s.Logs...)
		if logsOverride != nil {
			logs = append([]byte(nil), logsOverride...)
		}
		attachments = append(attachments, FeedbackAttachment{
			Filename:    "codex-logs.log",
			ContentType: "text/plain",
			Buffer:      logs,
		})
	}
	attachments = append(attachments, cloneAttachments(extra)...)
	if text := s.Diagnostics.AttachmentText(); includeLogs && text != nil {
		attachments = append(attachments, FeedbackAttachment{
			Filename:    FeedbackDiagnosticsAttachmentFilename,
			ContentType: "text/plain",
			Buffer:      []byte(*text),
		})
	}
	return attachments
}

type FeedbackUploadOptions struct {
	Classification      string
	Reason              *string
	ClientTags          map[string]string
	SessionSource       *string
	IncludeLogs         bool
	ExtraAttachments    []FeedbackAttachment
	DoctorReport        *FeedbackDoctorReport
	LogsOverride        []byte
	AttachmentPaths     []FeedbackAttachmentPath
	ExtraAttachmentPath []FeedbackAttachmentPath
	// FeedbackArchiveDir is where a rollout archive is written before its bytes
	// are attached (Rust #50446); empty uses the system temporary directory.
	FeedbackArchiveDir string
}

type PreparedFeedbackUpload struct {
	Tags            map[string]string
	Attachments     []FeedbackAttachment
	AttachmentPaths []FeedbackAttachmentPath
}

func (s *FeedbackSnapshot) PrepareUpload(options *FeedbackUploadOptions) *PreparedFeedbackUpload {
	if options == nil {
		options = &FeedbackUploadOptions{}
	}
	if s.Diagnostics == nil {
		s.Diagnostics = &FeedbackDiagnostics{}
	}
	tags := s.UploadTags(options.Classification, options.Reason, options.ClientTags, options.SessionSource)
	extra := cloneAttachments(options.ExtraAttachments)
	if report := options.DoctorReport; report != nil {
		extra = append(extra, report.Attachment.Clone())
		for key, value := range report.Tags {
			if _, exists := tags[key]; !exists && !isReservedTag(key) {
				tags[key] = value
			}
		}
	}
	paths := cloneAttachmentPaths(options.AttachmentPaths)
	paths = append(paths, cloneAttachmentPaths(options.ExtraAttachmentPath)...)
	// Rust #50446: rollouts are bundled into `rollouts.tar.gz`, diagnostics stay
	// separate attachments, and a failed archive falls back to the individual
	// rollout attachments.
	rolloutAttachments, diagnosticAttachments, rolloutPaths, diagnosticPaths := feedbackPartitionRollouts(extra, paths)
	archiveAttachments, fallbackPaths := FeedbackRolloutArchive(options.FeedbackArchiveDir, rolloutPaths, rolloutAttachments, FeedbackMaxDecodedUploadBytes)
	attachments := s.Attachments(options.IncludeLogs, diagnosticAttachments, options.LogsOverride)
	attachments = append(attachments, archiveAttachments...)
	prepared := &PreparedFeedbackUpload{
		Tags:            tags,
		Attachments:     attachments,
		AttachmentPaths: DeduplicateFeedbackAttachmentPaths(append(diagnosticPaths, fallbackPaths...)),
	}
	s.LastPrepared = prepared.Clone()
	return prepared
}

type feedbackTurnContext struct {
	TurnID *string `json:"turn_id"`
	Model  string  `json:"model"`
	Effort *string `json:"effort"`
}

type feedbackTurnMetadata struct {
	Model      string
	Effort     string
	PromptHash string
	// HasModel records an explicit turn-context match. A bounded scan may retain
	// only the prompt hash when it cannot prove which turn was last.
	HasModel bool
}

func feedbackTurnMetadataFromRollout(path string, turnID *string) (feedbackTurnMetadata, bool) {
	return feedbackTurnMetadataFromRolloutBounded(path, turnID, FeedbackMaxDecodedUploadBytes)
}

// feedbackTurnMetadataFromRolloutBounded is the testable form of the bounded
// scan. Rust's read_bounded_rollout_lines accepts the byte budget per call.
func feedbackTurnMetadataFromRolloutBounded(path string, turnID *string, maxBytes int64) (feedbackTurnMetadata, bool) {
	// A thread without a rollout is a normal outcome for feedback upload, so
	// probe for the file rather than paying the reader's retry budget.
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return feedbackTurnMetadata{}, false
	}
	reader, err := rollout.OpenBoundedRolloutLineReader(path, maxBytes)
	if err != nil {
		return feedbackTurnMetadata{}, false
	}
	defer reader.Close()
	metadata := feedbackTurnMetadata{}
	partial := false
	for {
		raw, readErr := reader.ReadLine()
		if readErr != nil {
			switch {
			case errors.Is(readErr, io.EOF):
			case errors.Is(readErr, rollout.ErrRolloutTooLarge):
				partial = true
				if turnID == nil {
					metadata.Model = ""
					metadata.Effort = ""
					metadata.HasModel = false
				}
			default:
				return feedbackTurnMetadata{}, false
			}
			break
		}
		line, parseErr := rollout.ParseRolloutLine(bytes.TrimRight(raw, "\r\n"))
		if parseErr != nil {
			continue
		}
		if line.Meta != nil && metadata.PromptHash == "" && strings.TrimSpace(line.Meta.BaseInstructions) != "" {
			metadata.PromptHash = normalizedFeedbackPromptHash(line.Meta.BaseInstructions)
			continue
		}
		if len(line.TurnContext) == 0 {
			continue
		}
		var context feedbackTurnContext
		if err := json.Unmarshal(line.TurnContext, &context); err != nil {
			continue
		}
		if turnID != nil && (context.TurnID == nil || *context.TurnID != *turnID) {
			continue
		}
		metadata.Model = context.Model
		metadata.Effort = feedbackReasoningEffortTag(context.Effort)
		metadata.HasModel = true
	}
	if !partial && !metadata.HasModel {
		return feedbackTurnMetadata{}, false
	}
	if partial && !metadata.HasModel && metadata.PromptHash == "" {
		return feedbackTurnMetadata{}, false
	}
	return metadata, true
}

func applyFeedbackTurnMetadata(tags map[string]string, metadata feedbackTurnMetadata, ok bool) map[string]string {
	if tags == nil {
		tags = map[string]string{}
	}
	delete(tags, "prompt_hash")
	delete(tags, "prompt_version")
	if !ok {
		return tags
	}
	// Rust only inserts model/effort for an explicit turn-context match. A
	// partial scan may retain just the prompt hash.
	if metadata.HasModel {
		tags["model"] = metadata.Model
		tags["effort"] = metadata.Effort
	}
	if metadata.PromptHash != "" {
		tags["prompt_hash"] = metadata.PromptHash
	}
	return tags
}

func normalizedFeedbackPromptHash(prompt string) string {
	normalized := strings.Join(strings.Fields(prompt), " ")
	sum := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%x", sum[:])
}

func feedbackReasoningEffortTag(effort *string) string {
	if effort == nil {
		return "None"
	}
	name := strings.ToLower(strings.TrimSpace(*effort))
	variants := map[string]string{
		"none": "None", "minimal": "Minimal", "low": "Low", "medium": "Medium",
		"high": "High", "xhigh": "XHigh", "max": "Max", "ultra": "Ultra",
	}
	if variant, ok := variants[name]; ok {
		return "Some(" + variant + ")"
	}
	return fmt.Sprintf("Some(Custom(%q))", strings.TrimSpace(*effort))
}

func (p *PreparedFeedbackUpload) Clone() *PreparedFeedbackUpload {
	if p == nil {
		return nil
	}
	tags := map[string]string{}
	for key, value := range p.Tags {
		tags[key] = value
	}
	if len(tags) == 0 && p.Tags == nil {
		tags = nil
	}
	return &PreparedFeedbackUpload{
		Tags:            tags,
		Attachments:     cloneAttachments(p.Attachments),
		AttachmentPaths: cloneAttachmentPaths(p.AttachmentPaths),
	}
}

func FeedbackAutoReviewRolloutFilename(threadID string) string {
	return fmt.Sprintf("auto-review-rollout-%s.jsonl", threadID)
}

func FeedbackThreadIDs(root string, descendants []string) []string {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	filtered := make([]string, 0, len(descendants))
	for _, id := range descendants {
		if strings.TrimSpace(id) == "" || id == root {
			continue
		}
		filtered = append(filtered, id)
	}
	sort.Strings(filtered)
	keepDescendants := FeedbackMaxTreeThreads - 1
	if keepDescendants < 0 {
		keepDescendants = 0
	}
	if len(filtered) > keepDescendants {
		filtered = filtered[len(filtered)-keepDescendants:]
	}
	out := make([]string, 0, len(filtered)+1)
	out = append(out, root)
	out = append(out, filtered...)
	return out
}

func FeedbackAttachmentPaths(rolloutPaths []string, guardianRolloutPath *string, threadID string, sandboxLogPath *string, extraLogFiles []string) []FeedbackAttachmentPath {
	seen := map[string]bool{}
	var out []FeedbackAttachmentPath
	add := func(path string, override *string) {
		if strings.TrimSpace(path) == "" || seen[path] {
			return
		}
		seen[path] = true
		out = append(out, FeedbackAttachmentPath{Path: path, AttachmentFilenameOverride: cloneString(override)})
	}
	for _, path := range rolloutPaths {
		add(path, nil)
	}
	if guardianRolloutPath != nil {
		override := FeedbackAutoReviewRolloutFilename(threadID)
		add(*guardianRolloutPath, &override)
	}
	if sandboxLogPath != nil {
		override := FeedbackWindowsSandboxLogAttachmentFilename
		add(*sandboxLogPath, &override)
	}
	for _, path := range extraLogFiles {
		add(path, nil)
	}
	return out
}

func DeduplicateFeedbackAttachmentPaths(paths []FeedbackAttachmentPath) []FeedbackAttachmentPath {
	seen := map[string]bool{}
	out := make([]FeedbackAttachmentPath, 0, len(paths))
	for i := range paths {
		path := strings.TrimSpace(paths[i].Path)
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, FeedbackAttachmentPath{
			Path:                       path,
			AttachmentFilenameOverride: cloneString(paths[i].AttachmentFilenameOverride),
		})
	}
	return out
}

type FeedbackRingBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func NewFeedbackRingBuffer(max int) *FeedbackRingBuffer {
	if max <= 0 {
		max = 1
	}
	return &FeedbackRingBuffer{max: max}
}

func (b *FeedbackRingBuffer) Write(data []byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(data) >= b.max {
		b.buf = append([]byte(nil), data[len(data)-b.max:]...)
		return len(data)
	}
	needed := len(b.buf) + len(data)
	if needed > b.max {
		drop := needed - b.max
		b.buf = append([]byte(nil), b.buf[drop:]...)
	}
	b.buf = append(b.buf, data...)
	return len(data)
}

func (b *FeedbackRingBuffer) FeedbackSnapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

func FeedbackDisplayClassification(classification string) string {
	switch classification {
	case "bug":
		return "Bug"
	case "bad_result":
		return "Bad result"
	case "good_result":
		return "Good result"
	case "safety_check":
		return "Safety check"
	default:
		return "Other"
	}
}

func isReservedTag(key string) bool {
	switch key {
	case "thread_id", "classification", "cli_version", "session_source", "reason":
		return true
	default:
		return false
	}
}

func cloneAttachments(attachments []FeedbackAttachment) []FeedbackAttachment {
	out := make([]FeedbackAttachment, len(attachments))
	for i := range attachments {
		out[i] = attachments[i].Clone()
	}
	return out
}

func (a *FeedbackAttachment) Clone() FeedbackAttachment {
	if a == nil {
		return FeedbackAttachment{}
	}
	out := *a
	out.Buffer = append([]byte(nil), a.Buffer...)
	return out
}

func cloneAttachmentPaths(paths []FeedbackAttachmentPath) []FeedbackAttachmentPath {
	out := make([]FeedbackAttachmentPath, len(paths))
	for i := range paths {
		out[i] = FeedbackAttachmentPath{
			Path:                       paths[i].Path,
			AttachmentFilenameOverride: cloneString(paths[i].AttachmentFilenameOverride),
		}
	}
	return out
}

func cloneStringSliceForNullable(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), values...)
}

func cloneStringMapForNullable(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func FeedbackSortedTagKeys(tags map[string]string) []string {
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// appendUniqueThreadIDs appends extra thread ids that are not already present,
// preserving the existing order (Rust #57824 extends the spawned subtree with
// directly attached threads before selection).
func appendUniqueThreadIDs(existing []string, extra []string) []string {
	if len(extra) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(extra))
	for _, id := range existing {
		seen[id] = struct{}{}
	}
	for _, id := range extra {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		existing = append(existing, id)
	}
	return existing
}
