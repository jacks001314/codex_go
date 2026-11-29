package statsig

import (
	"fmt"
	"time"
)

// Gate is a named local feature-gate decision.
type Gate struct {
	name string
}

// NewGate declares a named Statsig feature gate.
func NewGate(name string) Gate {
	return Gate{name: name}
}

// IsEnabled returns the latest local decision, defaulting to false before
// setup, after shutdown, or after an authentication-owner change.
func (g Gate) IsEnabled() bool {
	state, values := currentEvaluations()
	if values == nil {
		return false
	}
	evaluation, ok := values.gates[g.name]
	if !ok {
		return false
	}
	metadata := map[string]any{
		"gate":      g.name,
		"gateValue": fmt.Sprint(evaluation.Value),
		"ruleID":    evaluation.RuleID,
		"reason":    "Network:Recognized",
	}
	if values.time != 0 {
		metadata["lcut"] = fmt.Sprint(values.time)
	}
	if values.exposureLoggingEligible {
		state.queueEvent(fmt.Sprintf("gate\x00%d\x00%s\x00%s\x00%t", values.generation, g.name, evaluation.RuleID, evaluation.Value), map[string]any{
			"eventName":          "statsig::gate_exposure",
			"user":               cloneObject(values.user),
			"value":              nil,
			"metadata":           metadata,
			"secondaryExposures": cloneArray(evaluation.SecondaryExposures),
			"time":               time.Now().UnixMilli(),
		})
	}
	return evaluation.Value
}

// DynamicConfig is a named local JSON-object configuration.
type DynamicConfig struct {
	name string
}

// NewDynamicConfig declares a named Statsig dynamic configuration.
func NewDynamicConfig(name string) DynamicConfig {
	return DynamicConfig{name: name}
}

// Value returns the latest local object, defaulting to an empty object when no
// current evaluation exists. The returned map may be safely mutated by callers.
func (c DynamicConfig) Value() map[string]any {
	state, values := currentEvaluations()
	if values == nil {
		return map[string]any{}
	}
	evaluation, ok := values.configs[c.name]
	if !ok {
		return map[string]any{}
	}
	metadata := map[string]any{
		"config": c.name,
		"ruleID": evaluation.RuleID,
		"reason": "Network:Recognized",
	}
	if evaluation.Passed != nil {
		metadata["rulePassed"] = fmt.Sprint(*evaluation.Passed)
	}
	if values.time != 0 {
		metadata["lcut"] = fmt.Sprint(values.time)
	}
	if values.exposureLoggingEligible {
		passed := ""
		if evaluation.Passed != nil {
			passed = fmt.Sprint(*evaluation.Passed)
		}
		state.queueEvent(fmt.Sprintf("config\x00%d\x00%s\x00%s\x00%s", values.generation, c.name, evaluation.RuleID, passed), map[string]any{
			"eventName":          "statsig::config_exposure",
			"user":               cloneObject(values.user),
			"value":              nil,
			"metadata":           metadata,
			"secondaryExposures": cloneArray(evaluation.SecondaryExposures),
			"time":               time.Now().UnixMilli(),
		})
	}
	return cloneObject(evaluation.Value)
}
