package appserver

// Rust parity: codex-rs/ext/guardian-v3/src/housekeeper.rs and sampling.rs
// (#62372). The routing pass itself has no model runtime: a host supplies a
// sampler, the prompt is composed once, and each batch's answer becomes the
// routes and description updates the housekeeper commits.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"codex_go/agentboard"
)

// GuardianRoutingSampler runs one tool-free routing request: the housekeeper
// instructions plus the JSON input the model sees, returning its JSON answer.
type GuardianRoutingSampler func(ctx context.Context, instructions string, input string) (string, error)

// GuardianV3DeciderOptions configures the routing decider.
type GuardianV3DeciderOptions struct {
	// RoutingInstructions replaces the built-in routing sentence when set
	// (features.guardianv3.housekeeper.routing_instructions).
	RoutingInstructions string
	// MaxInputBytes caps one serialized batch; zero leaves it uncapped.
	MaxInputBytes int
	// DescriptionBytes receives the UTF-8 byte length of every description a
	// routing answer generated, before filtering, deduplication or truncation
	// (Rust #65727 HousekeeperSampler::record_description_bytes). Nil disables
	// the measurement.
	DescriptionBytes func(bytes int)
}

// GuardianHousekeeperInput is the routing batch exactly as the model sees it:
// the number of routes the answer must carry, the board's channel descriptions,
// and the originals in source order (Rust RoutingInput, #65610).
type GuardianHousekeeperInput struct {
	SourceCount int                `json:"source_count"`
	Catalog     map[string]*string `json:"catalog"`
	Sources     []json.RawMessage  `json:"sources"`
}

// NewGuardianRoutingDecider composes the routing prompt once and decodes each
// batch's answer into the destinations the housekeeper commits.
func NewGuardianRoutingDecider(sampler GuardianRoutingSampler, options GuardianV3DeciderOptions) (agentboard.GuardianRoutingDecider, error) {
	if sampler == nil {
		return nil, errors.New("Guardian routing requires a sampler")
	}
	instructions := agentboard.GuardianHousekeeperPrompt(options.RoutingInstructions)
	return func(ctx context.Context, batch agentboard.GuardianRoutingBatch) (agentboard.GuardianRoutingDecision, error) {
		input, err := GuardianHousekeeperInputJSON(batch, options.MaxInputBytes)
		if err != nil {
			return agentboard.GuardianRoutingDecision{}, err
		}
		answer, err := sampler(ctx, instructions, input)
		if err != nil {
			return agentboard.GuardianRoutingDecision{}, err
		}
		return parseGuardianRoutingDecision(answer, options.DescriptionBytes)
	}, nil
}

// GuardianHousekeeperInputJSON serializes one batch in source order with sorted
// catalog keys, so the same batch always produces the same prompt bytes.
func GuardianHousekeeperInputJSON(batch agentboard.GuardianRoutingBatch, limit int) (string, error) {
	input := GuardianHousekeeperInput{Catalog: map[string]*string{}, SourceCount: len(batch.Sources)}
	names := make([]string, 0, len(batch.Catalog))
	for name := range batch.Catalog {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		description := batch.Catalog[name]
		if description == nil {
			input.Catalog[name] = nil
			continue
		}
		trimmed := *description
		input.Catalog[name] = &trimmed
	}
	for _, source := range batch.Sources {
		original := bytes.TrimSpace([]byte(source.Text))
		if len(original) == 0 || original[0] != '{' || !json.Valid(original) {
			encoded, err := json.Marshal(struct {
				ID       agentboard.GuardianEvidenceID `json:"id"`
				Original string                        `json:"original"`
			}{ID: source.ID, Original: source.Text})
			if err != nil {
				return "", err
			}
			original = encoded
		}
		input.Sources = append(input.Sources, json.RawMessage(original))
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	if limit > 0 && len(encoded) > limit {
		return "", fmt.Errorf("Guardian routing input is %d bytes, over the %d-byte budget", len(encoded), limit)
	}
	return string(encoded), nil
}

// ParseGuardianRoutingDecision reads the model's JSON answer (Rust
// RoutingOutput, deny_unknown_fields). An undecodable answer is classified as
// an unusable reply the housekeeper skips (Rust #65777), while route destinations
// and description updates stay repairable housekeeper input.
func ParseGuardianRoutingDecision(answer string) (agentboard.GuardianRoutingDecision, error) {
	return parseGuardianRoutingDecision(answer, nil)
}

// parseGuardianRoutingDecision reports each generated description's byte length
// as soon as the answer decodes, before any entry is filtered, deduplicated,
// trimmed or truncated (Rust #65727).
func parseGuardianRoutingDecision(answer string, descriptionBytes func(bytes int)) (agentboard.GuardianRoutingDecision, error) {
	payload := trimGuardianJSONFence(answer)
	if payload == "" {
		// Rust #65777: a missing assistant reply is SampleOutcome::Skipped, not
		// a fatal sampling error.
		return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedError("invalid_response")
	}
	// Rust's RoutingOutput has no serde defaults, so both top-level arrays and
	// each route/description field are required; pointers preserve the
	// difference between an absent field and an empty value.
	var decoded struct {
		Routes *[]struct {
			ID       *uint64   `json:"id"`
			Channels *[]string `json:"channels"`
		} `json:"routes"`
		Descriptions *[]struct {
			Channel     *string `json:"channel"`
			Description *string `json:"description"`
		} `json:"descriptions"`
	}
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		// Rust #65777 turns a deserialization failure into a skipped reply. The
		// cause carries only the decoder's position/kind, never the answer text.
		return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedErrorWithCause(
			"invalid_response",
			fmt.Errorf("decode Guardian routing answer: %w", err),
		)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedErrorWithCause(
			"invalid_response",
			errors.New("Guardian routing answer contains trailing JSON data"),
		)
	}
	if decoded.Routes == nil || decoded.Descriptions == nil {
		return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedErrorWithCause(
			"invalid_response",
			errors.New("Guardian routing answer is missing routes or descriptions"),
		)
	}
	// An empty route is a valid answer: the housekeeper consumes the original
	// without publishing it and records an output violation (Rust #65610). The
	// housekeeper matches each route by its id, so a duplicate or unknown id is
	// repaired there rather than rejected here (Rust #65644).
	decision := agentboard.GuardianRoutingDecision{Routes: make([]agentboard.GuardianRoute, 0, len(*decoded.Routes))}
	for _, route := range *decoded.Routes {
		// Rust's Route requires both fields, so an answer missing either one is
		// undecodable rather than a route the housekeeper has to repair.
		if route.ID == nil || route.Channels == nil {
			return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedErrorWithCause(
				"invalid_response",
				errors.New("Guardian routing answer has a route without id and channels"),
			)
		}
		decision.Routes = append(decision.Routes, agentboard.GuardianRoute{ID: *route.ID, Channels: *route.Channels})
	}
	// Rust #65777 leaves channel repair and duplicate collapsing to the
	// housekeeper: an invalid channel is dropped with invalid_channel, a missing
	// description with missing_description, and a repeated update keeps the last
	// one with duplicate_description. Keep the model's raw channel and text here.
	for _, update := range *decoded.Descriptions {
		if update.Channel == nil || update.Description == nil {
			return agentboard.GuardianRoutingDecision{}, agentboard.NewGuardianRoutingSkippedErrorWithCause(
				"invalid_response",
				errors.New("Guardian routing answer has a description without channel and description"),
			)
		}
		decision.Descriptions = append(decision.Descriptions, agentboard.GuardianDescriptionUpdate{
			Channel:     *update.Channel,
			Description: *update.Description,
		})
	}
	// The description byte observer sees only answers that decoded as Rust's
	// RoutingOutput, before the housekeeper filters, deduplicates or truncates
	// them (Rust #65727).
	if descriptionBytes != nil {
		for _, update := range decision.Descriptions {
			descriptionBytes(len(update.Description))
		}
	}
	return decision, nil
}

// trimGuardianJSONFence unwraps a fenced JSON block, because models commonly
// answer with a ```json body even when asked for bare JSON.
func trimGuardianJSONFence(answer string) string {
	trimmed := strings.TrimSpace(answer)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	if newline := strings.IndexByte(trimmed, '\n'); newline >= 0 {
		trimmed = trimmed[newline+1:]
	} else {
		return ""
	}
	if end := strings.LastIndex(trimmed, "```"); end >= 0 {
		trimmed = trimmed[:end]
	}
	return strings.TrimSpace(trimmed)
}
