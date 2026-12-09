package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"codex_go/compact"
	contextfrag "codex_go/context"
	"codex_go/retainedctx"
)

type PlanStatus string

const (
	PlanPending    PlanStatus = "pending"
	PlanInProgress PlanStatus = "in_progress"
	PlanCompleted  PlanStatus = "completed"
)

type PlanItem struct {
	Step   string     `json:"step"`
	Status PlanStatus `json:"status"`
}

type UpdatePlanArgs struct {
	Explanation string     `json:"explanation,omitempty"`
	Plan        []PlanItem `json:"plan"`
}

func (a *UpdatePlanArgs) Validate() error {
	if a == nil {
		return fmt.Errorf("plan args are nil")
	}
	for _, item := range a.Plan {
		if strings.TrimSpace(item.Step) == "" {
			return fmt.Errorf("plan step is required")
		}
		switch item.Status {
		case PlanPending, PlanInProgress, PlanCompleted:
		default:
			return fmt.Errorf("invalid plan status %q", item.Status)
		}
	}
	return nil
}

type PlanStore struct {
	mu          sync.Mutex
	explanation string
	plan        []PlanItem
	updatedAt   time.Time
	now         func() time.Time
}

func NewPlanStore() *PlanStore {
	return &PlanStore{now: time.Now}
}

func (s *PlanStore) SetClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clock == nil {
		s.now = time.Now
		return
	}
	s.now = clock
}

func (s *PlanStore) Update(args UpdatePlanArgs) error {
	if err := args.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.explanation = args.Explanation
	s.plan = append([]PlanItem(nil), args.Plan...)
	s.updatedAt = s.now().UTC()
	return nil
}

func (s *PlanStore) Snapshot() (string, []PlanItem, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.explanation, append([]PlanItem(nil), s.plan...), s.updatedAt
}

type PlanHandler struct {
	store *PlanStore
}

func NewPlanHandler(store *PlanStore) *PlanHandler {
	if store == nil {
		store = NewPlanStore()
	}
	return &PlanHandler{store: store}
}

func (h *PlanHandler) Spec() Spec {
	return Spec{
		Name: PlainName("update_plan"),
		// Mirrors Rust's plan_spec.rs description. "At most one step can be
		// in_progress at a time" is model guidance, not a runtime constraint:
		// parallel agent workflows may mark several steps in_progress at once.
		Description: "Updates the task plan.\nProvide an optional explanation and a list of plan items, each with a step and status.\nAt most one step can be in_progress at a time.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"explanation": map[string]any{
					"type":        "string",
					"description": "Optional explanation for this plan update.",
				},
				"plan": map[string]any{
					"type":        "array",
					"description": "The list of steps",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"step": map[string]any{
								"type":        "string",
								"description": "Task step text.",
							},
							"status": map[string]any{
								"type":        "string",
								"enum":        []string{"pending", "in_progress", "completed"},
								"description": "Step status.",
							},
						},
						"required":             []string{"step", "status"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"plan"},
			"additionalProperties": false,
		},
	}
}

func (h *PlanHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	_ = ctx
	var args UpdatePlanArgs
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	if err := h.store.Update(args); err != nil {
		// Rust's plan handler only reports JSON parse failures to the model and
		// never aborts the turn; validation failures must stay non-fatal too.
		return nil, RespondToModel(err.Error())
	}
	data := map[string]any{
		"planUpdate": true,
		"plan":       append([]PlanItem(nil), args.Plan...),
	}
	if strings.TrimSpace(args.Explanation) != "" {
		data["explanation"] = args.Explanation
	}
	return &Output{
		Success: true,
		Body:    "Plan updated",
		Data:    data,
	}, nil
}

type UserInputChoice struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type UserInputQuestion struct {
	Header   string            `json:"header"`
	ID       string            `json:"id"`
	Question string            `json:"question"`
	IsOther  bool              `json:"isOther,omitempty"`
	IsSecret bool              `json:"isSecret,omitempty"`
	Options  []UserInputChoice `json:"options,omitempty"`
}

type RequestUserInputArgs struct {
	Questions        []UserInputQuestion `json:"questions"`
	AutoResolutionMS *int                `json:"autoResolutionMs,omitempty"`
}

func (a *RequestUserInputArgs) Normalize() error {
	if a == nil {
		return fmt.Errorf("request_user_input args are nil")
	}
	if len(a.Questions) == 0 || len(a.Questions) > 3 {
		return fmt.Errorf("request_user_input requires one to three questions")
	}
	for index := range a.Questions {
		q := &a.Questions[index]
		q.Header = strings.TrimSpace(q.Header)
		q.ID = strings.TrimSpace(q.ID)
		q.Question = strings.TrimSpace(q.Question)
		if q.ID == "" || q.Question == "" {
			return fmt.Errorf("question id and question are required")
		}
		if len(q.Header) > 12 {
			q.Header = q.Header[:12]
		}
		if len(q.Options) > 3 {
			q.Options = q.Options[:3]
		}
	}
	if a.AutoResolutionMS != nil && (*a.AutoResolutionMS < 60000 || *a.AutoResolutionMS > 240000) {
		return fmt.Errorf("autoResolutionMs must be between 60000 and 240000")
	}
	return nil
}

type UserInputResponse struct {
	Answers           map[string]string   `json:"answers"`
	StructuredAnswers map[string][]string `json:"structured_answers,omitempty"`
	TimedOut          bool                `json:"timed_out,omitempty"`
}

type UserInputResponder func(context.Context, *RequestUserInputArgs) (*UserInputResponse, error)

// UserInputCallIDResponder is the call-ID-aware form of UserInputResponder. The
// request_user_input handler prefers it so the host can attribute the human wait
// to the owning tool invocation (Rust #57207).
type UserInputCallIDResponder func(context.Context, string, *RequestUserInputArgs) (*UserInputResponse, error)

// VerifiedAnswerRecorder receives the host-verified answers of an accepted
// `request_user_input` call (Rust request_user_input.rs records a
// `RetainedContextEvent::VerifiedAnswer` for the Guardian review evidence). It
// is only installed when the guardian-approval feature is enabled.
type VerifiedAnswerRecorder func(callID string, questions []retainedctx.VerifiedQuestionAnswer)

type RequestUserInputHandler struct {
	responder       UserInputResponder
	callIDResponder UserInputCallIDResponder
	availableModes  []string
	verifiedAnswer  VerifiedAnswerRecorder
}

func NewRequestUserInputHandler(responder UserInputResponder) *RequestUserInputHandler {
	return NewRequestUserInputHandlerWithModes(responder, nil)
}

func NewRequestUserInputHandlerWithModes(responder UserInputResponder, modes []string) *RequestUserInputHandler {
	return &RequestUserInputHandler{
		responder:      responder,
		availableModes: normalizeRequestUserInputAvailableModes(modes),
	}
}

func (h *RequestUserInputHandler) Spec() Spec {
	return Spec{
		Name:        PlainName("request_user_input"),
		Description: requestUserInputToolDescription(h.availableModes),
		InputSchema: requestUserInputInputSchema(),
		Exposure:    ExposureDirectModelOnly,
	}
}

// requestUserInputInputSchema mirrors Rust's create_request_user_input_tool
// (core/src/tools/handlers/request_user_input_spec.rs). Without it the tool was
// advertised with an empty parameter object, so a model following the tool list
// called it with no questions and the handler rejected the call.
//
// autoResolutionMs stays part of the Go contract because the Go description
// advertises it; Rust #36410 deprecated the field but keeps accepting it on the
// wire.
func requestUserInputInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"questions": map[string]any{
				"type":        "array",
				"description": "Questions to show the user. Prefer 1 and do not exceed 3",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id": map[string]any{
							"type":        "string",
							"description": "Stable identifier for mapping answers (snake_case).",
						},
						"header": map[string]any{
							"type":        "string",
							"description": "Short header label shown in the UI (12 or fewer chars).",
						},
						"question": map[string]any{
							"type":        "string",
							"description": "Single-sentence prompt shown to the user.",
						},
						"options": map[string]any{
							"type":        "array",
							"description": "Provide 2-3 mutually exclusive choices. Put the recommended option first and suffix its label with \"(Recommended)\". Do not include an \"Other\" option in this list; the client will add a free-form \"Other\" option automatically.",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"label": map[string]any{
										"type":        "string",
										"description": "User-facing label (1-5 words).",
									},
									"description": map[string]any{
										"type":        "string",
										"description": "One short sentence explaining impact/tradeoff if selected.",
									},
								},
								"required":             []string{"label", "description"},
								"additionalProperties": false,
							},
						},
					},
					"required":             []string{"id", "header", "question", "options"},
					"additionalProperties": false,
				},
			},
			"autoResolutionMs": map[string]any{
				"type":        "integer",
				"description": "Optional non-blocking timeout in milliseconds; must be between 60000 and 240000. Omit when explicit user input is required.",
			},
		},
		"required":             []string{"questions"},
		"additionalProperties": false,
	}
}

func normalizeRequestUserInputAvailableModes(modes []string) []string {
	if len(modes) == 0 {
		return []string{"Plan"}
	}
	out := make([]string, 0, len(modes))
	for _, mode := range modes {
		mode = strings.TrimSpace(mode)
		if mode != "" {
			out = append(out, mode)
		}
	}
	if len(out) == 0 {
		return []string{"Plan"}
	}
	return out
}

func requestUserInputToolDescription(modes []string) string {
	allowedModes := requestUserInputAllowedModesText(normalizeRequestUserInputAvailableModes(modes))
	return "Request user input for one to three short questions and wait for the response. Set autoResolutionMs, from 60000 to 240000 milliseconds, only when the question is useful but non-blocking and continuing with best judgment is acceptable if the user does not answer; omit it when explicit user input is required. This tool is only available in " + allowedModes + "."
}

func requestUserInputAllowedModesText(modes []string) string {
	switch len(modes) {
	case 0:
		return "no modes"
	case 1:
		return modes[0] + " mode"
	case 2:
		return modes[0] + " or " + modes[1] + " mode"
	default:
		return "modes: " + strings.Join(modes, ",")
	}
}

func (h *RequestUserInputHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	var args RequestUserInputArgs
	if err := invocation.DecodeArguments(&args); err != nil {
		// Rust's parse_arguments reports malformed tool arguments to the model
		// (FunctionCallError::RespondToModel) so the turn can continue; a raw
		// error here would be escalated to a fatal turn error instead.
		return nil, RespondToModel("failed to parse function arguments: " + err.Error())
	}
	if err := args.Normalize(); err != nil {
		// Rust's normalize_request_user_input_tool_args maps validation failures
		// to RespondToModel for the same reason.
		return nil, RespondToModel(err.Error())
	}
	response := &UserInputResponse{Answers: map[string]string{}}
	var err error
	if h.callIDResponder != nil {
		// Rust #57207: the host binds the human wait to the owning tool
		// invocation, so it needs the call ID before the request is issued.
		response, err = h.callIDResponder(ctx, strings.TrimSpace(invocation.CallID), &args)
		if err != nil {
			return nil, err
		}
	} else if h.responder != nil {
		response, err = h.responder(ctx, &args)
		if err != nil {
			return nil, err
		}
	}
	if h.verifiedAnswer != nil && response != nil && !response.TimedOut {
		if answers := verifiedQuestionAnswers(&args, response); len(answers) > 0 {
			h.verifiedAnswer(strings.TrimSpace(invocation.CallID), answers)
		}
	}
	body, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &Output{Success: true, Body: string(body)}, nil
}

// verifiedQuestionAnswers mirrors Rust's request_user_input capture: for each
// requested question, the answers the host submitted (blank answers dropped) and
// the question text extended with one line per *selected* option. A question with
// no submission, or only blank answers, contributes nothing.
func verifiedQuestionAnswers(args *RequestUserInputArgs, response *UserInputResponse) []retainedctx.VerifiedQuestionAnswer {
	if args == nil || response == nil {
		return nil
	}
	out := []retainedctx.VerifiedQuestionAnswer{}
	for index := range args.Questions {
		question := &args.Questions[index]
		submitted, ok := submittedAnswersForQuestion(response, question.ID)
		if !ok {
			continue
		}
		answers := make([]string, 0, len(submitted))
		for _, answer := range submitted {
			if strings.TrimSpace(answer) == "" {
				continue
			}
			answers = append(answers, answer)
		}
		if len(answers) == 0 {
			continue
		}
		questionText := question.Question
		for optionIndex := range question.Options {
			option := &question.Options[optionIndex]
			if !containsSubmittedAnswer(submitted, option.Label) {
				continue
			}
			questionText += "\n" + option.Label + ": " + option.Description
		}
		out = append(out, retainedctx.VerifiedQuestionAnswer{
			Question: questionText,
			Answer:   strings.Join(answers, "\n"),
		})
	}
	return out
}

// submittedAnswersForQuestion returns the host's answers for one question. Rust
// models them as a list; Go's responders also expose the first non-empty answer
// as a single string, so an absent list falls back to it.
func submittedAnswersForQuestion(response *UserInputResponse, questionID string) ([]string, bool) {
	if response == nil {
		return nil, false
	}
	if answers, ok := response.StructuredAnswers[questionID]; ok {
		return answers, true
	}
	answer, ok := response.Answers[questionID]
	if !ok {
		return nil, false
	}
	return []string{answer}, true
}

// containsSubmittedAnswer reports whether the host submitted exactly this value,
// mirroring Rust's `response.answers.contains(&option.label)`.
func containsSubmittedAnswer(answers []string, value string) bool {
	for _, answer := range answers {
		if answer == value {
			return true
		}
	}
	return false
}

type GetContextRemainingHandler struct {
	status  func() compact.TokenStatus
	catalog *CatalogToolOverride
}

func NewGetContextRemainingHandler(status func() compact.TokenStatus) *GetContextRemainingHandler {
	return &GetContextRemainingHandler{status: status}
}

// NewGetContextRemainingHandlerWithCatalog mirrors Rust get_context_remaining
// catalog overrides (#56313).
func NewGetContextRemainingHandlerWithCatalog(status func() compact.TokenStatus, catalog *CatalogToolOverride) *GetContextRemainingHandler {
	return &GetContextRemainingHandler{status: status, catalog: catalog}
}

func (h *GetContextRemainingHandler) Spec() Spec {
	return ApplyCatalogToolOverride(Spec{Name: PlainName("get_context_remaining"), Description: "Returns context tokens left before compaction.", Parallel: true}, h.catalog)
}

func (h *GetContextRemainingHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	_ = ctx
	_ = invocation
	status := compact.TokenStatus{}
	if h.status != nil {
		status = h.status()
	}
	payload := map[string]any{"tokens_left": status.TokensUntilCompaction}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &Output{Success: true, Body: string(body), Data: payload}, nil
}

// ContextWindowHandler mirrors Rust's new_context_window.rs: the model can
// request a fresh context window without summarizing the conversation history.
// The request callback performs the window reset through the turn runtime.
type ContextWindowHandler struct {
	request func() error
	catalog *CatalogToolOverride
}

func NewContextWindowHandler(request func() error) *ContextWindowHandler {
	return &ContextWindowHandler{request: request}
}

// NewContextWindowHandlerWithCatalog mirrors Rust new_context_window catalog
// overrides (#56313).
func NewContextWindowHandlerWithCatalog(request func() error, catalog *CatalogToolOverride) *ContextWindowHandler {
	return &ContextWindowHandler{request: request, catalog: catalog}
}

func (h *ContextWindowHandler) Spec() Spec {
	return ApplyCatalogToolOverride(Spec{
		Name:        PlainName("new_context"),
		Description: "Start a new context window. Does not clear, reset, or otherwise affect environment state.",
	}, h.catalog)
}

func (h *ContextWindowHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	_ = ctx
	_ = invocation
	if h.request != nil {
		if err := h.request(); err != nil {
			// Rust new_context_window.rs answers the model with
			// `FunctionCallError::RespondToModel` when the thread disables
			// automatic compaction (#65473).
			return nil, RespondToModel(err.Error())
		}
	}
	return &Output{Success: true, Body: "A new context window will start without summarizing conversation history."}, nil
}

type SleepHandler struct{}

func (h *SleepHandler) Spec() Spec {
	return Spec{Name: PlainName("sleep"), Description: "Sleeps for the requested duration."}
}

func (h *SleepHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	var args struct {
		DurationMS int `json:"duration_ms"`
	}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	if args.DurationMS < 0 {
		return nil, fmt.Errorf("duration_ms must be non-negative")
	}
	timer := time.NewTimer(time.Duration(args.DurationMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return &Output{Success: true, Body: "ok"}, nil
	}
}

const (
	clockToolNamespace       = "clock"
	currentTimeToolName      = "curr_time"
	maxSleepToolDurationMS   = 12 * 60 * 60 * 1000
	formattedCurrentTimeSpec = "2006-01-02 15:04:05 UTC"
)

type ClockProvider interface {
	CurrentTime(ctx context.Context, threadID string) (time.Time, error)
	Sleep(ctx context.Context, threadID string, duration time.Duration) error
}

type systemClockProvider struct{}

func (systemClockProvider) CurrentTime(ctx context.Context, threadID string) (time.Time, error) {
	_ = threadID
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	return time.Now().UTC(), nil
}

func (systemClockProvider) Sleep(ctx context.Context, threadID string, duration time.Duration) error {
	_ = threadID
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type CurrentTimeHandler struct {
	provider                ClockProvider
	threadID                string
	nonfatalClockReadErrors bool
	// CurrentTimeExposure overrides the clock tool's exposure for this registry
	// (Rust #66580's `add_with_exposure`): a deferred clock stays callable from
	// Code Mode and is discoverable through `ALL_TOOLS`, but it is not part of
	// the model's initial tool list. Empty keeps the handler's own exposure.
	CurrentTimeExposure Exposure
}

func NewCurrentTimeHandler(provider ClockProvider, threadID string) *CurrentTimeHandler {
	return NewCurrentTimeHandlerWithOptions(provider, threadID, false)
}

// NewCurrentTimeHandlerWithOptions mirrors Rust's NonfatalClockReadErrors gate
// for the clock tool (#46006): a stalled clock provider becomes a model-visible
// notice instead of a fatal tool error.
func NewCurrentTimeHandlerWithOptions(provider ClockProvider, threadID string, nonfatalClockReadErrors bool) *CurrentTimeHandler {
	return &CurrentTimeHandler{
		provider:                provider,
		threadID:                strings.TrimSpace(threadID),
		nonfatalClockReadErrors: nonfatalClockReadErrors,
	}
}

func (h *CurrentTimeHandler) Spec() Spec {
	return Spec{
		Name:        NamespacedName(clockToolNamespace, currentTimeToolName),
		Description: "Return the current time in UTC.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		NamespaceDescription: "Tools for reading and waiting on time.",
	}
}

func (h *CurrentTimeHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	_ = invocation
	current, err := h.clockProvider().CurrentTime(ctx, h.threadID)
	if err != nil {
		if h != nil && h.nonfatalClockReadErrors {
			return nil, RespondToModel(contextfrag.CurrentTimeUnavailableMessage)
		}
		return nil, Fatal("failed to read current time: " + err.Error())
	}
	formatted := current.UTC().Format(formattedCurrentTimeSpec)
	return &Output{
		Success: true,
		Body:    "It is " + formatted + ".",
		Data:    map[string]any{"current_time": formatted},
	}, nil
}

func (h *CurrentTimeHandler) clockProvider() ClockProvider {
	if h != nil && h.provider != nil {
		return h.provider
	}
	return systemClockProvider{}
}

type ClockSleepHandler struct {
	provider                ClockProvider
	threadID                string
	nonfatalClockReadErrors bool
	// CurrentTimeExposure overrides the clock tool's exposure for this registry
	// (Rust #66580's `add_with_exposure`): a deferred clock stays callable from
	// Code Mode and is discoverable through `ALL_TOOLS`, but it is not part of
	// the model's initial tool list. Empty keeps the handler's own exposure.
	CurrentTimeExposure Exposure
}

func NewClockSleepHandler(provider ClockProvider, threadID string) *ClockSleepHandler {
	return NewClockSleepHandlerWithOptions(provider, threadID, false)
}

// NewClockSleepHandlerWithOptions mirrors Rust's NonfatalClockReadErrors gate
// for the sleep tool (#46006).
func NewClockSleepHandlerWithOptions(provider ClockProvider, threadID string, nonfatalClockReadErrors bool) *ClockSleepHandler {
	return &ClockSleepHandler{
		provider:                provider,
		threadID:                strings.TrimSpace(threadID),
		nonfatalClockReadErrors: nonfatalClockReadErrors,
	}
}

func (h *ClockSleepHandler) Spec() Spec {
	return Spec{
		Name:        NamespacedName(clockToolNamespace, "sleep"),
		Description: "Pause execution for a specified duration. The sleep ends early when new input arrives for the active turn. Returns the elapsed wall-clock time.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"duration_ms": map[string]any{
					"type":        "number",
					"description": fmt.Sprintf("How long to sleep in milliseconds. Must be between 1 and %d.", maxSleepToolDurationMS),
				},
			},
			"required":             []string{"duration_ms"},
			"additionalProperties": false,
		},
		NamespaceDescription: "Tools for reading and waiting on time.",
	}
}

func (h *ClockSleepHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	var args struct {
		DurationMS uint64 `json:"duration_ms"`
	}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	if args.DurationMS < 1 || args.DurationMS > maxSleepToolDurationMS {
		return nil, fmt.Errorf("duration_ms must be between 1 and %d", maxSleepToolDurationMS)
	}
	started := time.Now()
	// Rust #55644: the sleep handler subscribes to the turn's input-queue
	// activity, so input that arrived before the sleep or while it runs ends the
	// wait. Passive context alone leaves the sleep running.
	signal := StepActivityFromContext(ctx)
	if signal == nil {
		signal = ActivitySignalFromInvocation(invocation)
	}
	interrupted := signal.Cancelled()
	if !interrupted {
		sleepCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if signal != nil {
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				select {
				case <-signal.Done():
					cancel()
				case <-stop:
				}
			}()
		}
		err := h.clockProvider().Sleep(sleepCtx, h.threadID, time.Duration(args.DurationMS)*time.Millisecond)
		// A provider that honours the cancelled context reports an error; the
		// activity signal is what distinguishes an interruption from a failure.
		interrupted = signal.Cancelled()
		if err != nil && !interrupted {
			if h != nil && h.nonfatalClockReadErrors {
				return nil, RespondToModel(contextfrag.CurrentTimeUnavailableMessage)
			}
			return nil, Fatal("failed to sleep: " + err.Error())
		}
	}
	message := "Sleep completed."
	if interrupted {
		message = "Sleep interrupted by new input."
	}
	return &Output{
		Success: true,
		Body:    fmt.Sprintf("Wall time: %.4f seconds\n%s", time.Since(started).Seconds(), message),
	}, nil
}

func (h *ClockSleepHandler) clockProvider() ClockProvider {
	if h != nil && h.provider != nil {
		return h.provider
	}
	return systemClockProvider{}
}

type CoreHandlerOptions struct {
	PlanStore                      *PlanStore
	ContextStatus                  func() compact.TokenStatus
	UserInputResponder             UserInputResponder
	RequestUserInputAvailableModes []string
	// UserInputCallIDResponder takes precedence over UserInputResponder so the
	// host can attribute the user wait to the calling tool (Rust #57207).
	UserInputCallIDResponder UserInputCallIDResponder
	// DisableRequestUserInput omits the direct request_user_input handler
	// (Rust tools.experimental_request_user_input.enabled, #51908).
	DisableRequestUserInput bool
	// VerifiedAnswerRecorder receives the accepted answers of a
	// `request_user_input` call. Rust installs it whenever the guardian-approval
	// feature is enabled (request_user_input.rs).
	VerifiedAnswerRecorder VerifiedAnswerRecorder
	ClockProvider          ClockProvider
	ThreadID               string
	EnableCurrentTime      bool
	EnableClockSleep       bool
	EnableLegacySleep      bool
	DisableUpdatePlan      bool
	// DisableGetContextRemaining mirrors Rust's token-budget gate: the handler
	// is registered only when the `token_budget` feature is enabled
	// (codex-rs/core/src/tools/spec_plan.rs), which is off by default.
	DisableGetContextRemaining bool
	// NonfatalClockReadErrors mirrors the feature of the same name (#46006):
	// clock and sleep failures become model-visible notices instead of fatal
	// tool errors.
	NonfatalClockReadErrors bool
	// CurrentTimeExposure overrides the clock tool's exposure for this registry
	// (Rust #66580's `add_with_exposure`): a deferred clock stays callable from
	// Code Mode and is discoverable through `ALL_TOOLS`, but it is not part of
	// the model's initial tool list. Empty keeps the handler's own exposure.
	CurrentTimeExposure Exposure
	NewContextWindow    func() error
	// NewContextCatalog and GetContextRemainingCatalog carry the acting model
	// catalog entries for the context-management tools (Rust #56313).
	NewContextCatalog          *CatalogToolOverride
	GetContextRemainingCatalog *CatalogToolOverride
}

func RegisterCoreHandlers(registry *Registry, planStore *PlanStore, status func() compact.TokenStatus, responder UserInputResponder) error {
	return RegisterCoreHandlersWithOptions(registry, &CoreHandlerOptions{
		PlanStore:          planStore,
		ContextStatus:      status,
		UserInputResponder: responder,
		EnableLegacySleep:  true,
	})
}

func RegisterCoreHandlersWithOptions(registry *Registry, options *CoreHandlerOptions) error {
	if options == nil {
		options = &CoreHandlerOptions{}
	}
	handlers := []Executor{}
	exposures := map[string]Exposure{}
	if !options.DisableRequestUserInput {
		handler := NewRequestUserInputHandlerWithModes(options.UserInputResponder, options.RequestUserInputAvailableModes)
		handler.callIDResponder = options.UserInputCallIDResponder
		handler.verifiedAnswer = options.VerifiedAnswerRecorder
		handlers = append(handlers, handler)
	}
	if !options.DisableGetContextRemaining {
		handlers = append(handlers, NewGetContextRemainingHandlerWithCatalog(options.ContextStatus, options.GetContextRemainingCatalog))
	}
	if !options.DisableUpdatePlan {
		handlers = append(handlers, NewPlanHandler(options.PlanStore))
	}
	if options.EnableLegacySleep {
		handlers = append(handlers, &SleepHandler{})
	}
	if options.EnableCurrentTime {
		handler := NewCurrentTimeHandlerWithOptions(options.ClockProvider, options.ThreadID, options.NonfatalClockReadErrors)
		if len(options.CurrentTimeExposure) != 0 {
			name := handler.Spec().Name
			exposures[name.Key()] = options.CurrentTimeExposure
		}
		handlers = append(handlers, handler)
	}
	if options.EnableClockSleep {
		handlers = append(handlers, NewClockSleepHandlerWithOptions(options.ClockProvider, options.ThreadID, options.NonfatalClockReadErrors))
	}
	if options.NewContextWindow != nil {
		handlers = append(handlers, NewContextWindowHandlerWithCatalog(options.NewContextWindow, options.NewContextCatalog))
	}
	for _, handler := range handlers {
		name := handler.Spec().Name
		if err := registry.RegisterWithExposure(handler, exposures[name.Key()]); err != nil {
			return err
		}
	}
	return nil
}
