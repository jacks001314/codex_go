package config

import (
	"fmt"
	"strings"

	"codex_go/model"
)

func (r *ConfigRequirements) DefaultAllowedModelProvider() string {
	if r == nil {
		return ""
	}
	if r.ModelProvider != nil && strings.TrimSpace(*r.ModelProvider) != "" {
		return strings.TrimSpace(*r.ModelProvider)
	}
	if len(r.AllowedModelProviders) > 0 {
		return strings.TrimSpace(r.AllowedModelProviders[0])
	}
	return ""
}

func (r *ConfigRequirements) AllowsModelProvider(id string) bool {
	return r.CheckModelProvider(id) == nil
}

func (r *ConfigRequirements) CheckModelProvider(id string) error {
	if r == nil || r.AllowedModelProviders == nil {
		return nil
	}
	id = strings.TrimSpace(id)
	if len(r.AllowedModelProviders) == 0 {
		return fmt.Errorf("No inference provider is permitted because allowed_model_providers is empty in requirements.toml.")
	}
	if r.ModelProvider != nil && strings.TrimSpace(*r.ModelProvider) != id {
		return fmt.Errorf("Model provider '%s' is not permitted by requirements.toml.", id)
	}
	allowed := false
	for _, candidate := range r.AllowedModelProviders {
		if strings.TrimSpace(candidate) == id {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("Model provider '%s' is not permitted by requirements.toml.", id)
	}
	if id != model.OpenAIProviderID {
		if _, ok := r.ModelProviders[id]; !ok {
			return fmt.Errorf("Model provider '%s' is allowed but missing a managed definition. Add [model_providers.%s] to requirements.toml.", id, tomlProviderKey(id))
		}
	}
	return nil
}

func tomlProviderKey(id string) string {
	if id != "" {
		bare := true
		for _, r := range id {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
				bare = false
				break
			}
		}
		if bare {
			return id
		}
	}
	return fmt.Sprintf("%q", id)
}

func (r *ConfigRequirements) ManagesChatGPTRoute() bool {
	if r == nil || r.AllowedModelProviders == nil {
		return false
	}
	for _, rawID := range r.AllowedModelProviders {
		id := strings.TrimSpace(rawID)
		if id == model.OpenAIProviderID {
			return true
		}
		definition, _ := r.ModelProviders[id].(map[string]any)
		name, _ := definition["name"].(string)
		if name != model.OpenAIProviderName {
			continue
		}
		baseURL, hasBaseURL := definition["base_url"].(string)
		if !hasBaseURL || strings.HasSuffix(strings.TrimRight(baseURL, "/"), "/backend-api/codex") {
			return true
		}
	}
	return false
}

func (c *Config) ValidateModelProviderSelection() error {
	if c == nil || c.Requirements == nil || c.Requirements.AllowedModelProviders == nil {
		return nil
	}
	id := ""
	if c.Values != nil {
		id, _ = c.Values["model_provider"].(string)
		if strings.TrimSpace(id) == "" {
			id, _ = c.Values["modelProvider"].(string)
		}
	}
	if strings.TrimSpace(id) == "" {
		id = c.Requirements.DefaultAllowedModelProvider()
	}
	return c.Requirements.CheckModelProvider(id)
}
