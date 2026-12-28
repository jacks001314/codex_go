package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/utils"
)

var ErrInvalidPluginRequest = errors.New("invalid plugin request")

type Marketplace struct {
	Name         string    `json:"name"`
	SourceURL    string    `json:"sourceUrl,omitempty"`
	SourceType   string    `json:"sourceType,omitempty"`
	RefName      *string   `json:"refName,omitempty"`
	LastRevision *string   `json:"lastRevision,omitempty"`
	SparsePaths  []string  `json:"sparsePaths,omitempty"`
	RootPath     string    `json:"rootPath"`
	AddedAt      time.Time `json:"addedAt"`
}

type MarketplaceInterface struct {
	DisplayName *string `json:"displayName"`
}

type PluginAvailability string

const (
	PluginAvailable       PluginAvailability = "AVAILABLE"
	PluginDisabledByAdmin PluginAvailability = "DISABLED_BY_ADMIN"
)

type PluginDisabledReason string

const (
	PluginDisabledByAdminReason  PluginDisabledReason = "disabled_by_admin"
	PluginPlanNotEligibleReason  PluginDisabledReason = "plan_not_eligible"
	PluginRequiredAppUnavailable PluginDisabledReason = "required_app_unavailable"
	PluginDisabledReasonUnknown  PluginDisabledReason = "unknown"
)

func (r *PluginDisabledReason) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch PluginDisabledReason(value) {
	case PluginDisabledByAdminReason, PluginPlanNotEligibleReason, PluginRequiredAppUnavailable, PluginDisabledReasonUnknown:
		*r = PluginDisabledReason(value)
	default:
		*r = PluginDisabledReasonUnknown
	}
	return nil
}

type PluginInstallPolicy string

const (
	InstallAllowed            PluginInstallPolicy = "AVAILABLE"
	InstallBlocked            PluginInstallPolicy = "NOT_AVAILABLE"
	InstallInstalledByDefault PluginInstallPolicy = "INSTALLED_BY_DEFAULT"
)

type PluginInstallPolicySource string

const (
	PluginInstallPolicySourceWorkspaceSetting     PluginInstallPolicySource = "WORKSPACE_SETTING"
	PluginInstallPolicySourceImplicitCanonicalApp PluginInstallPolicySource = "IMPLICIT_CANONICAL_APP"
)

type PluginAuthPolicy string

const (
	AuthNone      PluginAuthPolicy = "ON_USE"
	AuthOptional  PluginAuthPolicy = "ON_USE"
	AuthRequired  PluginAuthPolicy = "ON_INSTALL"
	AuthOnUse     PluginAuthPolicy = "ON_USE"
	AuthOnInstall PluginAuthPolicy = "ON_INSTALL"
)

type PluginInterface struct {
	DisplayName       *string  `json:"displayName,omitempty"`
	ShortDescription  *string  `json:"shortDescription,omitempty"`
	LongDescription   *string  `json:"longDescription,omitempty"`
	DeveloperName     *string  `json:"developerName,omitempty"`
	Category          string   `json:"category,omitempty"`
	Capabilities      []string `json:"capabilities"`
	WebsiteURL        *string  `json:"websiteUrl,omitempty"`
	PrivacyPolicyURL  *string  `json:"privacyPolicyUrl,omitempty"`
	TermsOfServiceURL *string  `json:"termsOfServiceUrl,omitempty"`
	DefaultPrompt     []string `json:"defaultPrompt,omitempty"`
	BrandColor        *string  `json:"brandColor,omitempty"`
	ComposerIcon      *string  `json:"composerIcon,omitempty"`
	ComposerIconURL   *string  `json:"composerIconUrl,omitempty"`
	Logo              *string  `json:"logo,omitempty"`
	LogoDark          *string  `json:"logoDark,omitempty"`
	LogoURL           *string  `json:"logoUrl,omitempty"`
	LogoURLDark       *string  `json:"logoUrlDark,omitempty"`
	Screenshots       []string `json:"screenshots"`
	ScreenshotURLs    []string `json:"screenshotUrls"`
	Icon              string   `json:"icon,omitempty"`
}

func (i *PluginInterface) UnmarshalJSON(data []byte) error {
	var raw struct {
		DisplayName            *string         `json:"displayName"`
		DisplayNameSnake       *string         `json:"display_name"`
		ShortDescription       *string         `json:"shortDescription"`
		ShortDescriptionSnake  *string         `json:"short_description"`
		LongDescription        *string         `json:"longDescription"`
		LongDescriptionSnake   *string         `json:"long_description"`
		DeveloperName          *string         `json:"developerName"`
		DeveloperNameSnake     *string         `json:"developer_name"`
		Category               string          `json:"category"`
		Capabilities           []string        `json:"capabilities"`
		WebsiteURL             *string         `json:"websiteUrl"`
		WebsiteURLSnake        *string         `json:"website_url"`
		PrivacyPolicyURL       *string         `json:"privacyPolicyUrl"`
		PrivacyPolicyURLSnake  *string         `json:"privacy_policy_url"`
		TermsOfServiceURL      *string         `json:"termsOfServiceUrl"`
		TermsOfServiceURLSnake *string         `json:"terms_of_service_url"`
		DefaultPrompt          json.RawMessage `json:"defaultPrompt"`
		DefaultPromptSnake     json.RawMessage `json:"default_prompt"`
		DefaultPromptsSnake    json.RawMessage `json:"default_prompts"`
		BrandColor             *string         `json:"brandColor"`
		BrandColorSnake        *string         `json:"brand_color"`
		ComposerIcon           *string         `json:"composerIcon"`
		ComposerIconSnake      *string         `json:"composer_icon"`
		ComposerIconURL        *string         `json:"composerIconUrl"`
		ComposerIconURLSnake   *string         `json:"composer_icon_url"`
		Logo                   *string         `json:"logo"`
		LogoDark               *string         `json:"logoDark"`
		LogoDarkSnake          *string         `json:"logo_dark"`
		LogoURL                *string         `json:"logoUrl"`
		LogoURLSnake           *string         `json:"logo_url"`
		LogoURLDark            *string         `json:"logoUrlDark"`
		LogoURLDarkSnake       *string         `json:"logo_url_dark"`
		Screenshots            []string        `json:"screenshots"`
		ScreenshotURLs         []string        `json:"screenshotUrls"`
		ScreenshotURLsSnake    []string        `json:"screenshot_urls"`
		Icon                   string          `json:"icon"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	i.DisplayName = firstPluginInterfaceStringPtr(raw.DisplayName, raw.DisplayNameSnake)
	i.ShortDescription = firstPluginInterfaceStringPtr(raw.ShortDescription, raw.ShortDescriptionSnake)
	i.LongDescription = firstPluginInterfaceStringPtr(raw.LongDescription, raw.LongDescriptionSnake)
	i.DeveloperName = firstPluginInterfaceStringPtr(raw.DeveloperName, raw.DeveloperNameSnake)
	i.Category = strings.TrimSpace(raw.Category)
	i.Capabilities = trimPluginInterfaceStrings(raw.Capabilities)
	i.WebsiteURL = firstPluginInterfaceStringPtr(raw.WebsiteURL, raw.WebsiteURLSnake)
	i.PrivacyPolicyURL = firstPluginInterfaceStringPtr(raw.PrivacyPolicyURL, raw.PrivacyPolicyURLSnake)
	i.TermsOfServiceURL = firstPluginInterfaceStringPtr(raw.TermsOfServiceURL, raw.TermsOfServiceURLSnake)
	if prompts, ok := pluginInterfacePromptValues(raw.DefaultPromptsSnake); ok {
		i.DefaultPrompt = prompts
	} else if prompts, ok := pluginInterfacePromptValues(raw.DefaultPrompt); ok {
		i.DefaultPrompt = prompts
	} else if prompts, ok := pluginInterfacePromptValues(raw.DefaultPromptSnake); ok {
		i.DefaultPrompt = prompts
	} else {
		i.DefaultPrompt = nil
	}
	i.BrandColor = firstPluginInterfaceStringPtr(raw.BrandColor, raw.BrandColorSnake)
	i.ComposerIcon = firstPluginInterfaceStringPtr(raw.ComposerIcon, raw.ComposerIconSnake)
	i.ComposerIconURL = firstPluginInterfaceStringPtr(raw.ComposerIconURL, raw.ComposerIconURLSnake)
	i.Logo = firstPluginInterfaceStringPtr(raw.Logo)
	i.LogoDark = firstPluginInterfaceStringPtr(raw.LogoDark, raw.LogoDarkSnake)
	i.LogoURL = firstPluginInterfaceStringPtr(raw.LogoURL, raw.LogoURLSnake)
	i.LogoURLDark = firstPluginInterfaceStringPtr(raw.LogoURLDark, raw.LogoURLDarkSnake)
	i.Screenshots = trimPluginInterfaceStrings(raw.Screenshots)
	i.ScreenshotURLs = trimPluginInterfaceStrings(firstPluginInterfaceStringSlice(raw.ScreenshotURLs, raw.ScreenshotURLsSnake))
	i.Icon = strings.TrimSpace(raw.Icon)
	return nil
}

func (i *PluginInterface) MarshalJSON() ([]byte, error) {
	capabilities := append([]string(nil), i.Capabilities...)
	if capabilities == nil {
		capabilities = []string{}
	}
	defaultPrompt := append([]string(nil), i.DefaultPrompt...)
	screenshots := append([]string(nil), i.Screenshots...)
	if screenshots == nil {
		screenshots = []string{}
	}
	screenshotURLs := append([]string(nil), i.ScreenshotURLs...)
	if screenshotURLs == nil {
		screenshotURLs = []string{}
	}
	var category *string
	if strings.TrimSpace(i.Category) != "" {
		value := i.Category
		category = &value
	}
	return json.Marshal(struct {
		DisplayName       *string  `json:"displayName"`
		ShortDescription  *string  `json:"shortDescription"`
		LongDescription   *string  `json:"longDescription"`
		DeveloperName     *string  `json:"developerName"`
		Category          *string  `json:"category"`
		Capabilities      []string `json:"capabilities"`
		WebsiteURL        *string  `json:"websiteUrl"`
		PrivacyPolicyURL  *string  `json:"privacyPolicyUrl"`
		TermsOfServiceURL *string  `json:"termsOfServiceUrl"`
		DefaultPrompt     []string `json:"defaultPrompt"`
		BrandColor        *string  `json:"brandColor"`
		ComposerIcon      *string  `json:"composerIcon"`
		ComposerIconURL   *string  `json:"composerIconUrl"`
		Logo              *string  `json:"logo"`
		LogoDark          *string  `json:"logoDark"`
		LogoURL           *string  `json:"logoUrl"`
		LogoURLDark       *string  `json:"logoUrlDark"`
		Screenshots       []string `json:"screenshots"`
		ScreenshotURLs    []string `json:"screenshotUrls"`
	}{
		DisplayName:       i.DisplayName,
		ShortDescription:  i.ShortDescription,
		LongDescription:   i.LongDescription,
		DeveloperName:     i.DeveloperName,
		Category:          category,
		Capabilities:      capabilities,
		WebsiteURL:        i.WebsiteURL,
		PrivacyPolicyURL:  i.PrivacyPolicyURL,
		TermsOfServiceURL: i.TermsOfServiceURL,
		DefaultPrompt:     defaultPrompt,
		BrandColor:        i.BrandColor,
		ComposerIcon:      i.ComposerIcon,
		ComposerIconURL:   i.ComposerIconURL,
		Logo:              i.Logo,
		LogoDark:          i.LogoDark,
		LogoURL:           i.LogoURL,
		LogoURLDark:       i.LogoURLDark,
		Screenshots:       screenshots,
		ScreenshotURLs:    screenshotURLs,
	})
}

func firstPluginInterfaceStringPtr(values ...*string) *string {
	for _, value := range values {
		if value == nil {
			continue
		}
		trimmed := strings.TrimSpace(*value)
		if trimmed == "" {
			continue
		}
		return &trimmed
	}
	return nil
}

func firstPluginInterfaceStringSlice(values ...[]string) []string {
	for _, value := range values {
		if len(value) > 0 {
			return value
		}
	}
	return nil
}

func trimPluginInterfaceStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// clonePluginSkillPtr clones one skill summary so callers cannot mutate shared
// state through the onboarding reference.
func clonePluginSkillPtr(skill *PluginSkill) *PluginSkill {
	if skill == nil {
		return nil
	}
	cloned := pluginSkillsForJSON([]PluginSkill{*skill})[0]
	return &cloned
}

// onboardingSkillForDetail mirrors Rust #46544: the declared onboarding skill is
// returned only while the plugin and that skill are enabled. Local declarations
// match the resolved manifest path. Rust's remote variant matches the release
// metadata's onboarding skill name; Go's remote catalog carries no release skill
// list, so the installed bundle's own manifest declaration is what applies.
func onboardingSkillForDetail(detail PluginDetail) *PluginSkill {
	if !detail.Summary.Enabled {
		return nil
	}
	path := strings.TrimSpace(detail.onboardingSkillPath)
	if path == "" {
		return nil
	}
	onboardingKey, onboardingHasKey := pluginSkillPathIdentity(path)
	onboardingText := filepath.Clean(path)
	for i := range detail.Skills {
		skill := detail.Skills[i]
		if !skill.Enabled || skill.Path == nil {
			continue
		}
		if pluginSkillPathMatches(onboardingText, onboardingKey, onboardingHasKey, *skill.Path) {
			return clonePluginSkillPtr(&skill)
		}
	}
	return nil
}

// pluginSkillPathIdentity returns the PathUri identity key for a plugin skill
// path, mirroring Rust #51482 (c9870d0157) where skill identity and disabled
// path matching carry `PathUri`: equivalent Windows spellings (case and
// separator differences) match while literal spaces, `%` and `#` in native
// filenames are preserved. ok is false for text with no URI representation.
func pluginSkillPathIdentity(path string) (string, bool) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", false
	}
	return utils.PathIdentityKey(trimmed)
}

// pluginSkillPathMatches reports whether candidate denotes the onboarding path,
// mirroring Rust's app-server lookup
// (`skill.path.as_ref().and_then(LegacyAppPathString::to_inferred_path_uri) ==
// Some(&PathUri::from_abs_path(path))`, #51482). Identity keys decide when both
// spellings resolve to a path URI; otherwise the cleaned texts are compared so
// non-absolute inputs keep the pre-#51482 behavior.
func pluginSkillPathMatches(wantText, wantKey string, wantHasKey bool, candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	if candidateKey, ok := pluginSkillPathIdentity(candidate); ok && wantHasKey {
		return candidateKey == wantKey
	}
	return filepath.Clean(candidate) == wantText
}

func pluginInterfacePromptValues(raw json.RawMessage) ([]string, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, false
	}
	if text == "null" {
		return nil, true
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return trimPluginInterfaceStrings(list), true
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return trimPluginInterfaceStrings([]string{single}), true
	}
	return nil, false
}

type PluginSource struct {
	Type     string  `json:"type"`
	Path     string  `json:"path,omitempty"`
	URL      string  `json:"url,omitempty"`
	RefName  *string `json:"refName,omitempty"`
	SHA      *string `json:"sha,omitempty"`
	Package  string  `json:"package,omitempty"`
	Version  *string `json:"version,omitempty"`
	Registry *string `json:"registry,omitempty"`
}

func (s *PluginSource) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	switch strings.TrimSpace(s.Type) {
	case "local":
		return json.Marshal(struct {
			Type string `json:"type"`
			Path string `json:"path"`
		}{
			Type: "local",
			Path: s.Path,
		})
	case "git":
		return json.Marshal(struct {
			Type    string  `json:"type"`
			URL     string  `json:"url"`
			Path    *string `json:"path"`
			RefName *string `json:"refName"`
			SHA     *string `json:"sha"`
		}{
			Type:    "git",
			URL:     s.URL,
			Path:    stringPtrIfNotEmpty(s.Path),
			RefName: cloneStringPtr(s.RefName),
			SHA:     cloneStringPtr(s.SHA),
		})
	case "npm":
		return json.Marshal(struct {
			Type     string  `json:"type"`
			Package  string  `json:"package"`
			Version  *string `json:"version"`
			Registry *string `json:"registry"`
		}{
			Type:     "npm",
			Package:  s.Package,
			Version:  cloneStringPtr(s.Version),
			Registry: cloneStringPtr(s.Registry),
		})
	case "remote":
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: "remote"})
	default:
		if strings.TrimSpace(s.Path) != "" {
			return json.Marshal(struct {
				Type string `json:"type"`
				Path string `json:"path"`
			}{
				Type: "local",
				Path: s.Path,
			})
		}
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: "remote"})
	}
}

type PluginSummary struct {
	ID                               string                     `json:"id"`
	Name                             string                     `json:"name"`
	DisplayName                      string                     `json:"displayName"`
	Description                      string                     `json:"description,omitempty"`
	MarketplaceName                  string                     `json:"marketplaceName,omitempty"`
	RemotePluginID                   string                     `json:"remotePluginId,omitempty"`
	Version                          *string                    `json:"version"`
	LocalVersion                     *string                    `json:"localVersion"`
	InstalledPath                    *string                    `json:"installedPath"`
	ShareContext                     *PluginShareContext        `json:"shareContext"`
	Availability                     PluginAvailability         `json:"availability"`
	DisabledReason                   *PluginDisabledReason      `json:"disabledReason"`
	EligiblePlanTypes                *[]string                  `json:"eligiblePlanTypes"`
	InstallPolicy                    PluginInstallPolicy        `json:"installPolicy"`
	InstallPolicySource              *PluginInstallPolicySource `json:"installPolicySource"`
	MustShowInstallationInterstitial *bool                      `json:"mustShowInstallationInterstitial"`
	AuthPolicy                       PluginAuthPolicy           `json:"authPolicy"`
	Interface                        *PluginInterface           `json:"interface,omitempty"`
	Source                           PluginSource               `json:"source"`
	HasSkills                        bool                       `json:"hasSkills"`
	MCPServers                       []string                   `json:"mcpServers,omitempty"`
	AppConnectors                    []string                   `json:"appConnectors,omitempty"`
	Installed                        bool                       `json:"installed"`
	InstalledAt                      *int64                     `json:"installedAt"`
	Enabled                          bool                       `json:"enabled"`
	InstallSuggestion                bool                       `json:"installSuggestion,omitempty"`
	PluginDisplayNameTag             string                     `json:"pluginDisplayNameTag,omitempty"`
	Keywords                         []string                   `json:"keywords"`
}

func (s PluginSummary) MarshalJSON() ([]byte, error) {
	keywords := append([]string(nil), s.Keywords...)
	if keywords == nil {
		keywords = []string{}
	}
	return json.Marshal(struct {
		ID                               string                     `json:"id"`
		Name                             string                     `json:"name"`
		RemotePluginID                   *string                    `json:"remotePluginId"`
		Version                          *string                    `json:"version"`
		LocalVersion                     *string                    `json:"localVersion"`
		InstalledPath                    *string                    `json:"installedPath"`
		ShareContext                     *PluginShareContext        `json:"shareContext"`
		Availability                     PluginAvailability         `json:"availability"`
		DisabledReason                   *PluginDisabledReason      `json:"disabledReason"`
		EligiblePlanTypes                *[]string                  `json:"eligiblePlanTypes"`
		InstallPolicy                    PluginInstallPolicy        `json:"installPolicy"`
		InstallPolicySource              *PluginInstallPolicySource `json:"installPolicySource"`
		MustShowInstallationInterstitial *bool                      `json:"mustShowInstallationInterstitial"`
		AuthPolicy                       PluginAuthPolicy           `json:"authPolicy"`
		Interface                        *PluginInterface           `json:"interface"`
		Source                           PluginSource               `json:"source"`
		Installed                        bool                       `json:"installed"`
		InstalledAt                      *int64                     `json:"installedAt"`
		Enabled                          bool                       `json:"enabled"`
		Keywords                         []string                   `json:"keywords"`
	}{
		ID:                               s.ID,
		Name:                             s.Name,
		RemotePluginID:                   stringPtrIfNotEmpty(s.RemotePluginID),
		Version:                          cloneStringPtr(s.Version),
		LocalVersion:                     cloneStringPtr(s.LocalVersion),
		InstalledPath:                    cloneStringPtr(s.InstalledPath),
		ShareContext:                     cloneSharePtr(s.ShareContext),
		Availability:                     s.Availability,
		DisabledReason:                   clonePluginDisabledReasonPtr(s.DisabledReason),
		EligiblePlanTypes:                cloneStringSlicePtr(s.EligiblePlanTypes),
		InstallPolicy:                    s.InstallPolicy,
		InstallPolicySource:              clonePluginInstallPolicySourcePtr(s.InstallPolicySource),
		MustShowInstallationInterstitial: cloneBoolPtr(s.MustShowInstallationInterstitial),
		AuthPolicy:                       s.AuthPolicy,
		Interface:                        clonePluginInterfacePtr(s.Interface),
		Source:                           clonePluginSource(s.Source),
		Installed:                        s.Installed,
		InstalledAt:                      cloneInt64Ptr(s.InstalledAt),
		Enabled:                          s.Enabled,
		Keywords:                         keywords,
	})
}

type PluginDetail struct {
	MarketplaceName string        `json:"marketplaceName"`
	MarketplacePath *string       `json:"marketplacePath"`
	Summary         PluginSummary `json:"summary"`
	ShareURL        *string       `json:"shareUrl"`
	Description     *string       `json:"description"`
	Skills          []PluginSkill `json:"skills"`
	// OnboardingSkill is the plugin's declared onboarding skill, present only
	// when the plugin and that skill are enabled (Rust #46544).
	OnboardingSkill *PluginSkill         `json:"onboardingSkill"`
	Hooks           []PluginHookSummary  `json:"hooks"`
	Apps            []AppSummary         `json:"apps"`
	AppTemplates    []AppTemplateSummary `json:"appTemplates"`
	MCPServers      []string             `json:"mcpServers"`
	ManifestPath    string               `json:"manifestPath,omitempty"`
	MarketplaceRoot string               `json:"marketplaceRoot,omitempty"`
	// CanonicalAppID is the connector this remote plugin canonically owns. It
	// remains host-internal and is used to exclude shared connectors when the
	// canonical owner is disabled (Rust #45755).
	CanonicalAppID *string `json:"-"`
	// CanonicalAppAuthIdentity binds canonical ownership to the account whose
	// installed-plugin cache produced it. A different authentication identity
	// must ignore the metadata.
	CanonicalAppAuthIdentity string `json:"-"`
	// onboardingSkillPath is the resolved declaration from the plugin manifest;
	// it is internal and never serialized.
	onboardingSkillPath string
	// ActiveBundle is the bundle identity this host has materialized for an
	// enabled installed plugin (Rust #62105 `active_bundle`). It stays
	// host-internal: runtime invalidation compares it while catalog consumers
	// keep receiving the published metadata.
	ActiveBundle *PluginActiveBundle
	// manifestFallback preserves marketplace entry metadata for installation
	// when the source tree has no plugin manifest. It is internal and never
	// serialized (Rust #70386).
	manifestFallback []byte
	// materializedRoot is the host-internal root of a delayed or cached
	// install-materialized plugin source. It must not leak into the protocol
	// source.path, which retains the marketplace-declared subdirectory.
	materializedRoot string
}

// PluginActiveBundle identifies the materialized plugin bundle, mirroring
// Rust's `ActiveRemotePluginBundle` (#62105). The directory version is the
// active version segment under the plugin cache; the remote plugin id is the
// persisted install receipt, which another process may have rewritten.
type PluginActiveBundle struct {
	DirectoryVersion string
	RemotePluginID   *string
}

func (d *PluginDetail) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		MarketplaceName string               `json:"marketplaceName"`
		MarketplacePath *string              `json:"marketplacePath"`
		Summary         PluginSummary        `json:"summary"`
		ShareURL        *string              `json:"shareUrl"`
		Description     *string              `json:"description"`
		Skills          []PluginSkill        `json:"skills"`
		OnboardingSkill *PluginSkill         `json:"onboardingSkill"`
		Hooks           []PluginHookSummary  `json:"hooks"`
		Apps            []AppSummary         `json:"apps"`
		AppTemplates    []AppTemplateSummary `json:"appTemplates"`
		MCPServers      []string             `json:"mcpServers"`
	}{
		MarketplaceName: d.MarketplaceName,
		MarketplacePath: d.MarketplacePath,
		Summary:         d.Summary,
		ShareURL:        d.ShareURL,
		Description:     d.Description,
		Skills:          pluginSkillsForJSON(d.Skills),
		OnboardingSkill: clonePluginSkillPtr(d.OnboardingSkill),
		Hooks:           pluginHooksForJSON(d.Hooks),
		Apps:            appSummariesForJSON(d.Apps),
		AppTemplates:    appTemplateSummariesForJSON(d.AppTemplates),
		MCPServers:      stringSliceForJSON(d.MCPServers),
	})
}

type PluginSkill struct {
	Name             string          `json:"name"`
	Description      string          `json:"description"`
	ShortDescription *string         `json:"shortDescription"`
	Interface        *SkillInterface `json:"interface,omitempty"`
	Path             *string         `json:"path"`
	Enabled          bool            `json:"enabled"`
}

func (s *PluginSkill) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		Name             string          `json:"name"`
		Description      string          `json:"description"`
		ShortDescription *string         `json:"shortDescription"`
		Interface        *SkillInterface `json:"interface"`
		Path             *string         `json:"path"`
		Enabled          bool            `json:"enabled"`
	}{
		Name:             s.Name,
		Description:      s.Description,
		ShortDescription: cloneStringPtr(s.ShortDescription),
		Interface:        cloneSkillInterfacePtr(s.Interface),
		Path:             cloneStringPtr(s.Path),
		Enabled:          s.Enabled,
	})
}

type EnabledSkillRoot struct {
	PluginID        string
	RemotePluginID  string
	PluginNamespace string
	Root            string
	AgentPlugin     bool
}

type SkillInterface struct {
	DisplayName      string  `json:"displayName,omitempty"`
	ShortDescription string  `json:"shortDescription,omitempty"`
	IconSmall        *string `json:"iconSmall,omitempty"`
	IconLarge        *string `json:"iconLarge,omitempty"`
	BrandColor       *string `json:"brandColor,omitempty"`
	DefaultPrompt    *string `json:"defaultPrompt,omitempty"`
}

type PluginHookSummary struct {
	Key       string `json:"key"`
	EventName string `json:"eventName,omitempty"`
	Enabled   bool   `json:"enabled"`
}

func (h *PluginHookSummary) MarshalJSON() ([]byte, error) {
	if h == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		Key       string `json:"key"`
		EventName string `json:"eventName"`
	}{
		Key:       h.Key,
		EventName: h.EventName,
	})
}

type HookSource struct {
	PluginID           string
	PluginRoot         string
	PluginDataRoot     string
	SourcePath         string
	SourceRelativePath string
	// InlineHooks carries hook documents declared inside the plugin manifest
	// (Rust #65316 PluginManifestHooks::Inline). Every element is one hooks.json
	// shaped object, so discovery parses it exactly like a file-backed bundle.
	InlineHooks [][]byte
}

type AppSummary struct {
	ID          string  `json:"id"`
	Name        string  `json:"name,omitempty"`
	DisplayName string  `json:"displayName"`
	Description *string `json:"description,omitempty"`
	InstallURL  *string `json:"installUrl,omitempty"`
	Category    *string `json:"category,omitempty"`
}

func (a *AppSummary) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID               string  `json:"id"`
		Name             string  `json:"name"`
		DisplayName      string  `json:"displayName"`
		DisplayNameSnake string  `json:"display_name"`
		Description      *string `json:"description"`
		InstallURL       *string `json:"installUrl"`
		InstallURLSnake  *string `json:"install_url"`
		Category         *string `json:"category"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.ID = strings.TrimSpace(raw.ID)
	a.Name = strings.TrimSpace(raw.Name)
	a.DisplayName = strings.TrimSpace(firstNonEmpty(raw.DisplayName, raw.DisplayNameSnake, raw.Name, raw.ID))
	a.Description = cloneTrimmedStringPtr(raw.Description)
	a.InstallURL = cloneTrimmedStringPtr(firstStringPtr(raw.InstallURL, raw.InstallURLSnake))
	a.Category = cloneTrimmedStringPtr(raw.Category)
	return nil
}

func (a *AppSummary) MarshalJSON() ([]byte, error) {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.DisplayName
	}
	return json.Marshal(struct {
		ID          string  `json:"id"`
		Name        string  `json:"name"`
		Description *string `json:"description"`
		InstallURL  *string `json:"installUrl"`
		Category    *string `json:"category"`
	}{
		ID:          a.ID,
		Name:        name,
		Description: a.Description,
		InstallURL:  a.InstallURL,
		Category:    a.Category,
	})
}

type AppTemplateSummary struct {
	ID                   string   `json:"id,omitempty"`
	TemplateID           string   `json:"templateId,omitempty"`
	Name                 string   `json:"name,omitempty"`
	DisplayName          string   `json:"displayName,omitempty"`
	Description          *string  `json:"description,omitempty"`
	Category             *string  `json:"category,omitempty"`
	CanonicalConnectorID *string  `json:"canonicalConnectorId,omitempty"`
	LogoURL              *string  `json:"logoUrl,omitempty"`
	LogoURLDark          *string  `json:"logoUrlDark,omitempty"`
	MaterializedAppIDs   []string `json:"materializedAppIds,omitempty"`
	Reason               *string  `json:"reason,omitempty"`
}

func (a *AppTemplateSummary) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID                         string   `json:"id"`
		TemplateID                 string   `json:"templateId"`
		TemplateIDSnake            string   `json:"template_id"`
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		DisplayNameSnake           string   `json:"display_name"`
		Description                *string  `json:"description"`
		Category                   *string  `json:"category"`
		CanonicalConnectorID       *string  `json:"canonicalConnectorId"`
		CanonicalConnectorIDSnake  *string  `json:"canonical_connector_id"`
		LogoURL                    *string  `json:"logoUrl"`
		LogoURLSnake               *string  `json:"logo_url"`
		LogoURLDark                *string  `json:"logoUrlDark"`
		LogoURLDarkSnake           *string  `json:"logo_url_dark"`
		MaterializedAppIDs         []string `json:"materializedAppIds"`
		MaterializedAppIDsSnake    []string `json:"materialized_app_ids"`
		MaterializedAppIDsAltSnake []string `json:"materialized_appids"`
		Reason                     *string  `json:"reason"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.ID = strings.TrimSpace(raw.ID)
	a.TemplateID = strings.TrimSpace(firstNonEmpty(raw.TemplateID, raw.TemplateIDSnake, raw.ID))
	a.Name = strings.TrimSpace(raw.Name)
	a.DisplayName = strings.TrimSpace(firstNonEmpty(raw.DisplayName, raw.DisplayNameSnake, raw.Name, raw.TemplateID, raw.ID))
	a.Description = cloneTrimmedStringPtr(raw.Description)
	a.Category = cloneTrimmedStringPtr(raw.Category)
	a.CanonicalConnectorID = cloneTrimmedStringPtr(firstStringPtr(raw.CanonicalConnectorID, raw.CanonicalConnectorIDSnake))
	a.LogoURL = cloneTrimmedStringPtr(firstStringPtr(raw.LogoURL, raw.LogoURLSnake))
	a.LogoURLDark = cloneTrimmedStringPtr(firstStringPtr(raw.LogoURLDark, raw.LogoURLDarkSnake))
	a.MaterializedAppIDs = trimPluginInterfaceStrings(firstNonEmptyStringSlice(raw.MaterializedAppIDs, raw.MaterializedAppIDsSnake, raw.MaterializedAppIDsAltSnake))
	a.Reason = cloneTrimmedStringPtr(raw.Reason)
	return nil
}

func (a *AppTemplateSummary) MarshalJSON() ([]byte, error) {
	templateID := strings.TrimSpace(a.TemplateID)
	if templateID == "" {
		templateID = a.ID
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.DisplayName
	}
	materializedAppIDs := append([]string(nil), a.MaterializedAppIDs...)
	if materializedAppIDs == nil {
		materializedAppIDs = []string{}
	}
	return json.Marshal(struct {
		TemplateID           string   `json:"templateId"`
		Name                 string   `json:"name"`
		Description          *string  `json:"description"`
		Category             *string  `json:"category"`
		CanonicalConnectorID *string  `json:"canonicalConnectorId"`
		LogoURL              *string  `json:"logoUrl"`
		LogoURLDark          *string  `json:"logoUrlDark"`
		MaterializedAppIDs   []string `json:"materializedAppIds"`
		Reason               *string  `json:"reason"`
	}{
		TemplateID:           templateID,
		Name:                 name,
		Description:          a.Description,
		Category:             a.Category,
		CanonicalConnectorID: a.CanonicalConnectorID,
		LogoURL:              a.LogoURL,
		LogoURLDark:          a.LogoURLDark,
		MaterializedAppIDs:   materializedAppIDs,
		Reason:               a.Reason,
	})
}

type MarketplaceAddParams struct {
	Name        string   `json:"name,omitempty"`
	URL         string   `json:"url,omitempty"`
	Source      string   `json:"source,omitempty"`
	RefName     *string  `json:"refName,omitempty"`
	SparsePaths []string `json:"sparsePaths,omitempty"`
}

func (p *MarketplaceAddParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		Source      string    `json:"source"`
		RefName     *string   `json:"refName"`
		SparsePaths *[]string `json:"sparsePaths"`
	}{
		Source:      firstNonEmpty(p.Source, p.URL),
		RefName:     cloneStringPtr(p.RefName),
		SparsePaths: optionalStringSlicePtrForJSON(p.SparsePaths),
	})
}

type MarketplaceAddResponse struct {
	MarketplaceName string      `json:"marketplaceName"`
	InstalledRoot   string      `json:"installedRoot"`
	AlreadyAdded    bool        `json:"alreadyAdded"`
	Marketplace     Marketplace `json:"marketplace"`
	AlreadyPresent  bool        `json:"alreadyPresent"`
}

func (r *MarketplaceAddResponse) MarshalJSON() ([]byte, error) {
	alreadyAdded := r.AlreadyAdded || r.AlreadyPresent
	return json.Marshal(struct {
		MarketplaceName string `json:"marketplaceName"`
		InstalledRoot   string `json:"installedRoot"`
		AlreadyAdded    bool   `json:"alreadyAdded"`
	}{
		MarketplaceName: r.MarketplaceName,
		InstalledRoot:   r.InstalledRoot,
		AlreadyAdded:    alreadyAdded,
	})
}

type MarketplaceRemoveParams struct {
	MarketplaceName string `json:"marketplaceName,omitempty"`
	Name            string `json:"name,omitempty"`
}

func (p *MarketplaceRemoveParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		MarketplaceName string `json:"marketplaceName"`
	}{
		MarketplaceName: firstNonEmpty(p.MarketplaceName, p.Name),
	})
}

type MarketplaceRemoveResponse struct {
	MarketplaceName string  `json:"marketplaceName"`
	InstalledRoot   *string `json:"installedRoot"`
	Removed         bool    `json:"removed"`
}

func (r *MarketplaceRemoveResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		MarketplaceName string  `json:"marketplaceName"`
		InstalledRoot   *string `json:"installedRoot"`
	}{
		MarketplaceName: r.MarketplaceName,
		InstalledRoot:   cloneStringPtr(r.InstalledRoot),
	})
}

type MarketplaceUpgradeParams struct {
	MarketplaceName *string `json:"marketplaceName,omitempty"`
}

func (p *MarketplaceUpgradeParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		MarketplaceName *string `json:"marketplaceName"`
	}{
		MarketplaceName: cloneStringPtr(p.MarketplaceName),
	})
}

type MarketplaceUpgradeResponse struct {
	SelectedMarketplaces []string                      `json:"selectedMarketplaces"`
	UpgradedRoots        []string                      `json:"upgradedRoots"`
	Errors               []MarketplaceUpgradeErrorInfo `json:"errors"`
	ErrorMap             map[string]string             `json:"errorMap,omitempty"`
}

type MarketplaceUpgradeErrorInfo struct {
	MarketplaceName string `json:"marketplaceName"`
	Message         string `json:"message"`
}

func (r *MarketplaceUpgradeResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		SelectedMarketplaces []string                      `json:"selectedMarketplaces"`
		UpgradedRoots        []string                      `json:"upgradedRoots"`
		Errors               []MarketplaceUpgradeErrorInfo `json:"errors"`
	}{
		SelectedMarketplaces: stringSliceForJSON(r.SelectedMarketplaces),
		UpgradedRoots:        stringSliceForJSON(r.UpgradedRoots),
		Errors:               marketplaceUpgradeErrorsForJSON(r.Errors),
	})
}

type PluginListParams struct {
	CWDs             []string `json:"cwds,omitempty"`
	MarketplaceKinds []string `json:"marketplaceKinds,omitempty"`
	IncludeInstalled bool     `json:"includeInstalled,omitempty"`
	ForceRefetch     bool     `json:"forceRefetch,omitempty"`
}

func (p *PluginListParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		CWDs             []string `json:"cwds,omitempty"`
		MarketplaceKinds []string `json:"marketplaceKinds,omitempty"`
		IncludeInstalled bool     `json:"includeInstalled,omitempty"`
		ForceRefetch     bool     `json:"forceRefetch,omitempty"`
	}{
		CWDs:             optionalStringSliceForJSON(p.CWDs),
		MarketplaceKinds: optionalStringSliceForJSON(p.MarketplaceKinds),
		IncludeInstalled: p.IncludeInstalled,
		ForceRefetch:     p.ForceRefetch,
	})
}

type PluginListMarketplaceKind string

const (
	PluginListMarketplaceLocal        PluginListMarketplaceKind = "local"
	PluginListMarketplaceVertical     PluginListMarketplaceKind = "vertical"
	PluginListMarketplaceWorkspace    PluginListMarketplaceKind = "workspace-directory"
	PluginListMarketplaceSharedWithMe PluginListMarketplaceKind = "shared-with-me"
	PluginListMarketplaceCreatedByMe  PluginListMarketplaceKind = "created-by-me-remote"
)

type PluginListResponse struct {
	Marketplaces          []PluginMarketplaceEntry   `json:"marketplaces"`
	MarketplaceLoadErrors []MarketplaceLoadErrorInfo `json:"marketplaceLoadErrors"`
	FeaturedPluginIDs     []string                   `json:"featuredPluginIds"`
	Plugins               []PluginSummary            `json:"plugins,omitempty"`
}

func (r *PluginListResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Marketplaces          []PluginMarketplaceEntry   `json:"marketplaces"`
		MarketplaceLoadErrors []MarketplaceLoadErrorInfo `json:"marketplaceLoadErrors"`
		FeaturedPluginIDs     []string                   `json:"featuredPluginIds"`
	}{
		Marketplaces:          pluginMarketplaceEntriesForJSON(r.Marketplaces),
		MarketplaceLoadErrors: marketplaceLoadErrorsForJSON(r.MarketplaceLoadErrors),
		FeaturedPluginIDs:     stringSliceForJSON(r.FeaturedPluginIDs),
	})
}

type PluginMarketplaceEntry struct {
	Name      string          `json:"name"`
	Path      *string         `json:"path"`
	Interface any             `json:"interface"`
	Plugins   []PluginSummary `json:"plugins"`
}

func (e *PluginMarketplaceEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name      string                `json:"name"`
		Path      *string               `json:"path"`
		Interface *MarketplaceInterface `json:"interface"`
		Plugins   []PluginSummary       `json:"plugins"`
	}{
		Name:      e.Name,
		Path:      e.Path,
		Interface: marketplaceInterfaceForJSON(e.Interface),
		Plugins:   pluginSummariesForJSON(e.Plugins),
	})
}

type MarketplaceLoadErrorInfo struct {
	MarketplacePath string `json:"marketplacePath"`
	Message         string `json:"message"`
}

type PluginInstalledParams struct {
	CWDs                         []string `json:"cwds,omitempty"`
	InstallSuggestionPluginNames []string `json:"installSuggestionPluginNames,omitempty"`
}

func (p *PluginInstalledParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		CWDs                         *[]string `json:"cwds"`
		InstallSuggestionPluginNames *[]string `json:"installSuggestionPluginNames"`
	}{
		CWDs:                         optionalStringSlicePtrForJSON(p.CWDs),
		InstallSuggestionPluginNames: optionalStringSlicePtrForJSON(p.InstallSuggestionPluginNames),
	})
}

type PluginInstalledResponse struct {
	Marketplaces          []PluginMarketplaceEntry   `json:"marketplaces"`
	MarketplaceLoadErrors []MarketplaceLoadErrorInfo `json:"marketplaceLoadErrors"`
	Plugins               []PluginSummary            `json:"plugins,omitempty"`
}

// PluginReconcileParams mirrors Rust PluginReconcileParams (#41949). The
// optional reason is recorded with the reconciliation attempt.
type PluginReconcileParams struct {
	Reason *string `json:"reason,omitempty"`
}

// PluginReconcileChangedPlugin describes runtime categories affected by a
// plugin bundle, enablement, or removal change.
type PluginReconcileChangedPlugin struct {
	ID        string `json:"id"`
	HasMCPS   bool   `json:"hasMcps"`
	HasApps   bool   `json:"hasApps"`
	HasHooks  bool   `json:"hasHooks"`
	HasSkills bool   `json:"hasSkills"`
}

// PluginReconcileResponse reports plugins changed by a reconciliation pass and
// remote-plugin failures observed during that pass.
type PluginReconcileResponse struct {
	ChangedPlugins                       []PluginReconcileChangedPlugin `json:"changedPlugins"`
	FailedRemotePluginIDs                []string                       `json:"failedRemotePluginIds"`
	FailedMaterializationRemotePluginIDs []string                       `json:"failedMaterializationRemotePluginIds"`
}

func (r *PluginInstalledResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Marketplaces          []PluginMarketplaceEntry   `json:"marketplaces"`
		MarketplaceLoadErrors []MarketplaceLoadErrorInfo `json:"marketplaceLoadErrors"`
	}{
		Marketplaces:          pluginMarketplaceEntriesForJSON(r.Marketplaces),
		MarketplaceLoadErrors: marketplaceLoadErrorsForJSON(r.MarketplaceLoadErrors),
	})
}

type PluginReadParams struct {
	MarketplaceName       string `json:"marketplaceName,omitempty"`
	MarketplacePath       string `json:"marketplacePath,omitempty"`
	RemoteMarketplaceName string `json:"remoteMarketplaceName,omitempty"`
	PluginName            string `json:"pluginName"`
	RemotePluginID        string `json:"remotePluginId,omitempty"`
}

func (p *PluginReadParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		MarketplacePath       *string `json:"marketplacePath"`
		RemoteMarketplaceName *string `json:"remoteMarketplaceName"`
		PluginName            string  `json:"pluginName"`
	}{
		MarketplacePath:       stringPtrIfNotEmpty(p.MarketplacePath),
		RemoteMarketplaceName: stringPtrIfNotEmpty(p.RemoteMarketplaceName),
		PluginName:            p.PluginName,
	})
}

type PluginReadResponse struct {
	Plugin PluginDetail `json:"plugin"`
}

type PluginSkillReadParams struct {
	RemoteMarketplaceName string `json:"remoteMarketplaceName"`
	RemotePluginID        string `json:"remotePluginId"`
	SkillName             string `json:"skillName"`
}

type PluginSkillReadResponse struct {
	Contents *string `json:"contents"`
	Markdown string  `json:"markdown,omitempty"`
}

func (r *PluginSkillReadResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Contents *string `json:"contents"`
	}{
		Contents: cloneStringPtr(r.Contents),
	})
}

type PluginInstallParams struct {
	PluginID              string `json:"pluginId,omitempty"`
	PluginName            string `json:"pluginName,omitempty"`
	MarketplacePath       string `json:"marketplacePath,omitempty"`
	MarketplaceName       string `json:"marketplaceName,omitempty"`
	RemoteMarketplaceName string `json:"remoteMarketplaceName,omitempty"`
	// InstallAttemptID lets clients correlate a remote plugin installation
	// request with a specific installation attempt (Rust 89a335ed50).
	InstallAttemptID string `json:"installAttemptId,omitempty"`
}

func (p *PluginInstallParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	remoteMarketplaceName := p.RemoteMarketplaceName
	if remoteMarketplaceName == "" {
		remoteMarketplaceName = p.MarketplaceName
	}
	pluginName := p.PluginName
	if pluginName == "" {
		pluginName = pluginNameFromID(p.PluginID)
	}
	return json.Marshal(struct {
		MarketplacePath       *string `json:"marketplacePath"`
		RemoteMarketplaceName *string `json:"remoteMarketplaceName"`
		InstallAttemptID      *string `json:"installAttemptId"`
		PluginName            string  `json:"pluginName"`
	}{
		MarketplacePath:       stringPtrIfNotEmpty(p.MarketplacePath),
		RemoteMarketplaceName: stringPtrIfNotEmpty(remoteMarketplaceName),
		InstallAttemptID:      stringPtrIfNotEmpty(p.InstallAttemptID),
		PluginName:            pluginName,
	})
}

type PluginInstallResponse struct {
	PluginID        string           `json:"pluginId,omitempty"`
	AuthPolicy      PluginAuthPolicy `json:"authPolicy"`
	AppsNeedingAuth []AppSummary     `json:"appsNeedingAuth"`
}

func (r *PluginInstallResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AuthPolicy      PluginAuthPolicy `json:"authPolicy"`
		AppsNeedingAuth []AppSummary     `json:"appsNeedingAuth"`
	}{
		AuthPolicy:      r.AuthPolicy,
		AppsNeedingAuth: appSummariesForJSON(r.AppsNeedingAuth),
	})
}

type PluginUninstallParams struct {
	PluginID string `json:"pluginId"`
}

type PluginUninstallResponse struct{}

type PluginSharePrincipal struct {
	Type          string `json:"type,omitempty"`
	ID            string `json:"id,omitempty"`
	PrincipalType string `json:"principalType,omitempty"`
	PrincipalID   string `json:"principalId,omitempty"`
	Role          string `json:"role,omitempty"`
	Name          string `json:"name,omitempty"`
}

func (p *PluginSharePrincipal) MarshalJSON() ([]byte, error) {
	principalType := strings.TrimSpace(firstNonEmpty(p.PrincipalType, p.Type))
	principalID := strings.TrimSpace(firstNonEmpty(p.PrincipalID, p.ID))
	return json.Marshal(struct {
		PrincipalType string `json:"principalType"`
		PrincipalID   string `json:"principalId"`
		Role          string `json:"role"`
		Name          string `json:"name"`
	}{
		PrincipalType: principalType,
		PrincipalID:   principalID,
		Role:          strings.TrimSpace(p.Role),
		Name:          strings.TrimSpace(p.Name),
	})
}

type PluginShareDiscoverability string

const (
	PluginShareDiscoverabilityListed   PluginShareDiscoverability = "LISTED"
	PluginShareDiscoverabilityUnlisted PluginShareDiscoverability = "UNLISTED"
	PluginShareDiscoverabilityPrivate  PluginShareDiscoverability = "PRIVATE"
)

type PluginShareUpdateDiscoverability string

const (
	PluginShareUpdateDiscoverabilityUnlisted PluginShareUpdateDiscoverability = "UNLISTED"
	PluginShareUpdateDiscoverabilityPrivate  PluginShareUpdateDiscoverability = "PRIVATE"
	PluginShareUpdateDiscoverabilityListed   PluginShareUpdateDiscoverability = "LISTED"
)

type PluginSharePrincipalType string

const (
	PluginSharePrincipalUser      PluginSharePrincipalType = "user"
	PluginSharePrincipalGroup     PluginSharePrincipalType = "group"
	PluginSharePrincipalWorkspace PluginSharePrincipalType = "workspace"
)

type PluginSharePrincipalRole string

const (
	PluginSharePrincipalReader PluginSharePrincipalRole = "reader"
	PluginSharePrincipalEditor PluginSharePrincipalRole = "editor"
	PluginSharePrincipalOwner  PluginSharePrincipalRole = "owner"
)

type PluginShareTargetRole string

const (
	PluginShareTargetReader PluginShareTargetRole = "reader"
	PluginShareTargetEditor PluginShareTargetRole = "editor"
)

type PluginShareTarget struct {
	PrincipalType PluginSharePrincipalType `json:"principalType"`
	PrincipalID   string                   `json:"principalId"`
	Role          PluginShareTargetRole    `json:"role"`
}

type PluginShareContext struct {
	RemotePluginID        string                 `json:"remotePluginId"`
	RemoteVersion         *string                `json:"remoteVersion"`
	Discoverability       *string                `json:"discoverability"`
	ShareURL              *string                `json:"shareUrl"`
	CreatorAccountUserID  *string                `json:"creatorAccountUserId"`
	CreatorName           *string                `json:"creatorName"`
	SharePrincipals       []PluginSharePrincipal `json:"sharePrincipals"`
	Principals            []PluginSharePrincipal `json:"principals,omitempty"`
	CanPublishToWorkspace *bool                  `json:"canPublishToWorkspace,omitempty"`
}

func (c *PluginShareContext) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		RemotePluginID        string                 `json:"remotePluginId"`
		RemoteVersion         *string                `json:"remoteVersion"`
		Discoverability       *string                `json:"discoverability"`
		ShareURL              *string                `json:"shareUrl"`
		CreatorAccountUserID  *string                `json:"creatorAccountUserId"`
		CreatorName           *string                `json:"creatorName"`
		SharePrincipals       []PluginSharePrincipal `json:"sharePrincipals"`
		CanPublishToWorkspace *bool                  `json:"canPublishToWorkspace"`
	}{
		RemotePluginID:        c.RemotePluginID,
		RemoteVersion:         c.RemoteVersion,
		Discoverability:       c.Discoverability,
		ShareURL:              c.ShareURL,
		CreatorAccountUserID:  c.CreatorAccountUserID,
		CreatorName:           c.CreatorName,
		SharePrincipals:       pluginSharePrincipalsPtrForJSON(c.SharePrincipals),
		CanPublishToWorkspace: cloneBoolPtr(c.CanPublishToWorkspace),
	})
}

type PluginShareSaveParams struct {
	PluginPath      string                 `json:"pluginPath,omitempty"`
	RemotePluginID  string                 `json:"remotePluginId,omitempty"`
	Discoverability string                 `json:"discoverability,omitempty"`
	Targets         []PluginSharePrincipal `json:"targets,omitempty"`
	ShareTargets    []PluginSharePrincipal `json:"shareTargets,omitempty"`
}

func (p *PluginShareSaveParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	targets, hasTargets := pluginShareTargetsForParams(p.ShareTargets, p.Targets)
	return json.Marshal(struct {
		PluginPath      string               `json:"pluginPath"`
		RemotePluginID  *string              `json:"remotePluginId"`
		Discoverability *string              `json:"discoverability"`
		ShareTargets    *[]PluginShareTarget `json:"shareTargets"`
	}{
		PluginPath:      p.PluginPath,
		RemotePluginID:  stringPtrIfNotEmpty(p.RemotePluginID),
		Discoverability: stringPtrIfNotEmpty(p.Discoverability),
		ShareTargets:    shareTargetsPtrForOptionalJSON(targets, hasTargets),
	})
}

type PluginShareSaveResponse struct {
	RemotePluginID        string `json:"remotePluginId"`
	ShareURL              string `json:"shareUrl"`
	CanPublishToWorkspace *bool  `json:"canPublishToWorkspace"`
}

type PluginShareUpdateTargetsParams struct {
	RemotePluginID  string                 `json:"remotePluginId"`
	Discoverability string                 `json:"discoverability"`
	Targets         []PluginSharePrincipal `json:"targets,omitempty"`
	ShareTargets    []PluginSharePrincipal `json:"shareTargets"`
}

func (p *PluginShareUpdateTargetsParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	targets, _ := pluginShareTargetsForParams(p.ShareTargets, p.Targets)
	if targets == nil {
		targets = []PluginShareTarget{}
	}
	return json.Marshal(struct {
		RemotePluginID  string              `json:"remotePluginId"`
		Discoverability string              `json:"discoverability"`
		ShareTargets    []PluginShareTarget `json:"shareTargets"`
	}{
		RemotePluginID:  p.RemotePluginID,
		Discoverability: p.Discoverability,
		ShareTargets:    targets,
	})
}

type PluginShareUpdateTargetsResponse struct {
	Discoverability string                 `json:"discoverability,omitempty"`
	Principals      []PluginSharePrincipal `json:"principals,omitempty"`
}

func (r *PluginShareUpdateTargetsResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Discoverability string                 `json:"discoverability"`
		Principals      []PluginSharePrincipal `json:"principals"`
	}{
		Discoverability: r.Discoverability,
		Principals:      pluginSharePrincipalsForJSON(r.Principals),
	})
}

type PluginShareListParams struct{}

type PluginShareListResponse struct {
	Data  []PluginShareListItem `json:"data"`
	Items []PluginShareContext  `json:"items,omitempty"`
}

func (r *PluginShareListResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Data []PluginShareListItem `json:"data"`
	}{
		Data: pluginShareListItemsForJSON(r.Data),
	})
}

type PluginShareListItem struct {
	Plugin          PluginSummary `json:"plugin"`
	LocalPluginPath *string       `json:"localPluginPath"`
}

type PluginShareCheckoutParams struct {
	RemotePluginID string `json:"remotePluginId"`
}

type PluginShareCheckoutResponse struct {
	RemotePluginID  string  `json:"remotePluginId"`
	PluginID        string  `json:"pluginId"`
	PluginName      string  `json:"pluginName"`
	PluginPath      string  `json:"pluginPath"`
	MarketplaceName string  `json:"marketplaceName"`
	MarketplacePath string  `json:"marketplacePath"`
	RemoteVersion   *string `json:"remoteVersion"`
	LocalPath       string  `json:"localPath,omitempty"`
}

func (r *PluginShareCheckoutResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		RemotePluginID  string  `json:"remotePluginId"`
		PluginID        string  `json:"pluginId"`
		PluginName      string  `json:"pluginName"`
		PluginPath      string  `json:"pluginPath"`
		MarketplaceName string  `json:"marketplaceName"`
		MarketplacePath string  `json:"marketplacePath"`
		RemoteVersion   *string `json:"remoteVersion"`
	}{
		RemotePluginID:  r.RemotePluginID,
		PluginID:        r.PluginID,
		PluginName:      r.PluginName,
		PluginPath:      r.PluginPath,
		MarketplaceName: r.MarketplaceName,
		MarketplacePath: r.MarketplacePath,
		RemoteVersion:   cloneStringPtr(r.RemoteVersion),
	})
}

type PluginShareDeleteParams struct {
	RemotePluginID string `json:"remotePluginId"`
}

type PluginShareDeleteResponse struct{}

type PluginShareBackend interface {
	SaveShare(*PluginShareSaveParams) (*PluginShareSaveResponse, error)
}

type PluginService struct {
	mu                            sync.Mutex
	marketplaces                  map[string]Marketplace
	plugins                       map[string]PluginDetail
	activationPolicy              PluginsConfigToml
	configuredPluginStates        configuredPluginStates
	shares                        map[string]PluginShareContext
	now                           func() time.Time
	marketplaceInstallRoot        string
	marketplaceMaterializer       MarketplaceMaterializer
	marketplacePluginMaterializer MarketplacePluginMaterializer
	marketplaceRevision           MarketplaceRevisionResolver
	marketplaceConfigPath         string
	marketplaceStartupUpgradeBusy bool
	cacheRefresh                  *nonCuratedCacheRefreshState
	suggestedProvider             SuggestedPluginProvider
	suggestedProviderKey          string
	suggestedCache                *SuggestedPluginList
	suggestedCacheValid           bool
	suggestedCheckedAt            time.Time
	suggestedGeneration           uint64
	suggestedFetch                *suggestedPluginFetch
	cloudCapabilities             []CapabilitySummary
	cloudCatalogKey               string
	cloudCatalog                  *PluginCatalog
	shareBackend                  PluginShareBackend
	codexHome                     string
	authMode                      string
	modelProviderID               string
	targetCuratedMarketplace      TargetCuratedMarketplace
	marketplacePolicy             *MarketplacePolicy
	marketplacePolicyConfig       map[string]any
	// restrictionProduct is the session product used by marketplace entry
	// visibility rules (Rust SessionSource::restriction_product). App-server and
	// CLI surfaces are Codex, matching the default product.
	restrictionProduct         string
	curatedSyncInFlight        bool
	curatedSyncMetricsObserver CuratedSyncMetricsObserver
	// manifests reuses parsed manifest revisions across the service's
	// marketplace materialization (Rust #49099). Go's discovery path carries no
	// plugin store, so the service owns the cache; it is the same
	// manifestCache the store owns, with the same revision rules.
	manifests *manifestCache

	// remoteHTTPPool is the lazily created remote plugin connection pool shared
	// by every remote plugin service configuration this service builds (Rust
	// #49100 PluginsConfigInput::remote_http_clients). A shallow copy of the
	// service shares the pool; independently created services do not.
	remoteHTTPPool *RemotePluginHTTPPool
	// discoveryProvider selects and combines host plugin catalog layers. The
	// default stack combines local configured marketplaces and the account-
	// backed remote directory in that order.
	discoveryProvider           PluginDiscoveryProvider
	discoveryProviderConfigured bool
	// runtimeAuthProvider resolves runtime request credentials for remote
	// plugin traffic when runtime agent instances are enabled (Rust #59564).
	runtimeAuthProvider RuntimeAuthProvider
}

// SetRuntimeAuthProvider installs the per-request runtime credential provider
// for remote plugin traffic built by this service.
func (s *PluginService) SetRuntimeAuthProvider(provider RuntimeAuthProvider) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.runtimeAuthProvider = provider
	s.mu.Unlock()
}

// RuntimeAuthProvider returns the installed remote plugin runtime provider.
func (s *PluginService) RuntimeAuthProvider() RuntimeAuthProvider {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtimeAuthProvider
}

func (s *PluginService) SetShareBackend(backend PluginShareBackend) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.shareBackend = backend
	s.mu.Unlock()
}

// SetMarketplacePolicy installs the managed marketplace source policy and the
// effective config projection it evaluates. Both are copied so later config
// edits cannot mutate the policy in place.
func (s *PluginService) SetMarketplacePolicy(requirements *MarketplaceRequirements, configValues map[string]any) {
	if s == nil {
		return
	}
	policy := NewMarketplacePolicy(requirements)
	var config map[string]any
	if cloned, ok := cloneMarketplacePolicyValue(configValues).(map[string]any); ok {
		config = cloned
	}
	s.mu.Lock()
	s.marketplacePolicy = policy
	s.marketplacePolicyConfig = config
	s.mu.Unlock()
}

func NewPluginService() *PluginService {
	return &PluginService{
		marketplaces:                  map[string]Marketplace{},
		plugins:                       map[string]PluginDetail{},
		configuredPluginStates:        newConfiguredPluginStates(),
		shares:                        map[string]PluginShareContext{},
		now:                           time.Now,
		marketplaceInstallRoot:        defaultMarketplaceInstallRoot(),
		cacheRefresh:                  newNonCuratedCacheRefreshState(),
		marketplaceMaterializer:       &GitMarketplaceMaterializer{},
		marketplacePluginMaterializer: &GitMarketplaceMaterializer{},
		marketplaceRevision:           &GitMarketplaceRevisionResolver{},
		targetCuratedMarketplace:      TargetCuratedOpenAI,
		restrictionProduct:            "codex",
		manifests:                     newManifestCache(),
		remoteHTTPPool:                NewRemotePluginHTTPPool(),
		discoveryProvider: NewCompositePluginProvider(
			LocalMarketplaceProvider{},
			RemoteMarketplaceProvider{},
		),
	}
}

// SetDiscoveryProvider installs the host's plugin discovery layers. A nil
// provider intentionally disables implicit host discovery; use an empty
// CompositePluginProvider for the same behavior explicitly.
func (s *PluginService) SetDiscoveryProvider(provider PluginDiscoveryProvider) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.discoveryProvider = provider
	s.discoveryProviderConfigured = true
	s.mu.Unlock()
}

// DiscoveryProvider returns the installed discovery provider.
func (s *PluginService) DiscoveryProvider() PluginDiscoveryProvider {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.discoveryProvider
}

func (s *PluginService) discoveryProviderLocked() PluginDiscoveryProvider {
	if s == nil {
		return nil
	}
	return s.discoveryProvider
}

func (s *PluginService) hasLocalMarketplaceProviderLocked() bool {
	if s == nil {
		return false
	}
	if s.discoveryProvider == nil {
		// Preserve legacy behavior for zero-value services that never installed a
		// provider, while an explicit SetDiscoveryProvider(nil) disables local
		// discovery just like an empty provider stack.
		return !s.discoveryProviderConfigured
	}
	return s.discoveryProvider.LocalMarketplaces()
}

// HasLocalMarketplaceProvider reports whether the installed discovery stack
// contains a local marketplace layer.
func (s *PluginService) HasLocalMarketplaceProvider() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	hasLocal := s.hasLocalMarketplaceProviderLocked()
	s.mu.Unlock()
	return hasLocal
}

// MarketplaceSources selects the local and remote discovery sources for this
// request from the installed provider stack.
func (s *PluginService) MarketplaceSources(remotePluginEnabled bool, authMode string) MarketplaceSources {
	if s == nil {
		return MarketplaceSources{}
	}
	s.mu.Lock()
	provider := s.discoveryProviderLocked()
	// A zero-value service (no provider ever installed) predates provider
	// injection and keeps local discovery as its compatible default. An
	// explicit SetDiscoveryProvider(nil) or an empty composite disables it.
	hasLocal := s.hasLocalMarketplaceProviderLocked()
	s.mu.Unlock()
	if provider == nil {
		if hasLocal {
			return MarketplaceSources{Local: true}
		}
		return MarketplaceSources{}
	}
	return provider.MarketplaceSources(MarketplaceQuery{
		RemotePluginEnabled: remotePluginEnabled,
		AuthMode:            authMode,
	})
}

// SetRestrictionProduct overrides the session product matched against
// marketplace plugin `policy.products`, mirroring Rust's per-session
// restriction product. An empty value matches no product-restricted entry.
func (s *PluginService) SetRestrictionProduct(product string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.restrictionProduct = normalizeMarketplaceProduct(product)
	s.mu.Unlock()
}

// RestrictionProduct returns the normalized session product used for
// marketplace entry visibility.
func (s *PluginService) RestrictionProduct() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restrictionProduct
}

// RemotePluginHTTPPool returns the service's remote plugin connection pool
// (Rust #49100). Repeated service configurations built from this service share
// it; a new service owns a new pool.
func (s *PluginService) RemotePluginHTTPPool() *RemotePluginHTTPPool {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteHTTPPool == nil {
		s.remoteHTTPPool = NewRemotePluginHTTPPool()
	}
	return s.remoteHTTPPool
}

// NewRemotePluginProvider builds a remote plugin service configuration that
// shares this service's connection pool while using the bundled product SKU
// (Rust #49100 PluginsConfigInput::remote_plugin_service_config).
func (s *PluginService) NewRemotePluginProvider(baseURL string, accessToken string, accountID string, client HTTPDoer) *HTTPSuggestedPluginProvider {
	return s.NewRemotePluginProviderWithProductSKU(baseURL, accessToken, accountID, "", client)
}

// NewRemotePluginProviderWithProductSKU keeps the current endpoint, configured
// product SKU and authentication while sharing this service's connection pool
// (Rust #47116). An empty SKU falls back to CODEXProductSKU.
func (s *PluginService) NewRemotePluginProviderWithProductSKU(baseURL string, accessToken string, accountID string, productSKU string, client HTTPDoer) *HTTPSuggestedPluginProvider {
	var pool *RemotePluginHTTPPool
	if s != nil {
		pool = s.RemotePluginHTTPPool()
		// get_or_init: the first service configuration creates the shared pool.
		pool.Client()
	}
	provider := NewHTTPSuggestedPluginProviderWithPool(baseURL, accessToken, accountID, client, pool)
	provider.ProductSKU = strings.TrimSpace(productSKU)
	if s != nil {
		provider.RuntimeAuth = s.RuntimeAuthProvider()
	}
	return provider
}

func (s *PluginService) SetClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clock == nil {
		s.now = time.Now
		return
	}
	s.now = clock
}

func (s *PluginService) SetMarketplaceInstallRoot(root string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root = strings.TrimSpace(root)
	if root == "" {
		root = defaultMarketplaceInstallRoot()
	}
	s.marketplaceInstallRoot = root
}

func (s *PluginService) SetMarketplaceMaterializer(materializer MarketplaceMaterializer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if materializer == nil {
		materializer = &GitMarketplaceMaterializer{}
	}
	s.marketplaceMaterializer = materializer
}

func (s *PluginService) SetMarketplacePluginMaterializer(materializer MarketplacePluginMaterializer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if materializer == nil {
		materializer = &GitMarketplaceMaterializer{}
	}
	s.marketplacePluginMaterializer = materializer
}

func (s *PluginService) SetMarketplaceRevisionResolver(resolver MarketplaceRevisionResolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if resolver == nil {
		resolver = &GitMarketplaceRevisionResolver{}
	}
	s.marketplaceRevision = resolver
}

func (s *PluginService) AddMarketplace(params *MarketplaceAddParams) (*MarketplaceAddResponse, error) {
	if params == nil {
		return nil, fmt.Errorf("%w: params are nil", ErrInvalidPluginRequest)
	}
	name := strings.TrimSpace(params.Name)
	source := strings.TrimSpace(firstNonEmpty(params.Source, params.URL))
	parsedSource, err := ParseMarketplaceSource(source, params.RefName)
	if err != nil {
		return nil, err
	}
	if len(params.SparsePaths) > 0 && parsedSource.Kind != MarketplaceSourceGit {
		return nil, fmt.Errorf("%w: --sparse is only supported for git marketplace sources", ErrInvalidPluginRequest)
	}
	if name == "" {
		name = marketplaceNameFromURL(parsedSource.NameCandidate())
	}
	if name == "" {
		return nil, fmt.Errorf("%w: marketplace name and source are required", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	codexHome := s.codexHome
	marketplacePolicy := s.marketplacePolicy
	s.mu.Unlock()
	expectedManagedName, err := marketplacePolicy.ValidateMarketplaceSourceForAdd(codexHome, parsedSource)
	if err != nil {
		return nil, err
	}
	if err := ValidateMarketplaceNameForAdd(expectedManagedName, name); err != nil {
		return nil, err
	}
	safeName, err := safeMarketplaceDirName(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	installRoot := s.marketplaceInstallRoot
	materializer := s.marketplaceMaterializer
	configPath := s.marketplaceConfigPath
	now := s.now
	if existing, ok := s.marketplaces[name]; ok {
		s.mu.Unlock()
		return &MarketplaceAddResponse{
			MarketplaceName: name,
			InstalledRoot:   existing.RootPath,
			AlreadyAdded:    true,
			Marketplace:     existing,
			AlreadyPresent:  true,
		}, nil
	}
	// Rust #52696: an equivalent source that was already added resolves to the
	// recorded root, so spelling the same local directory another way (or
	// retargeting a junction) neither re-adds nor switches the returned root.
	if existing, ok := s.marketplaceForSourceLocked(parsedSource, params.SparsePaths); ok {
		s.mu.Unlock()
		return &MarketplaceAddResponse{
			MarketplaceName: existing.Name,
			InstalledRoot:   existing.RootPath,
			AlreadyAdded:    true,
			Marketplace:     existing,
			AlreadyPresent:  true,
		}, nil
	}
	s.mu.Unlock()

	rootPath := filepath.Join(installRoot, safeName)
	if parsedSource.Kind == MarketplaceSourceLocal {
		rootPath = parsedSource.Path
	}
	if parsedSource.Kind == MarketplaceSourceGit && materializer != nil {
		if err := materializer.MaterializeMarketplace(parsedSource, append([]string(nil), params.SparsePaths...), rootPath); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.marketplaces[name]; ok {
		return &MarketplaceAddResponse{
			MarketplaceName: name,
			InstalledRoot:   existing.RootPath,
			AlreadyAdded:    true,
			Marketplace:     existing,
			AlreadyPresent:  true,
		}, nil
	}
	marketplace := Marketplace{
		Name:        name,
		SourceURL:   parsedSource.Display(),
		SourceType:  string(parsedSource.Kind),
		RefName:     cloneStringPtr(parsedSource.RefName),
		SparsePaths: append([]string(nil), params.SparsePaths...),
		RootPath:    filepath.Clean(rootPath),
		AddedAt:     now().UTC(),
	}
	if err := recordMarketplaceConfig(configPath, &marketplace); err != nil {
		return nil, err
	}
	s.marketplaces[name] = marketplace
	s.recordPolicyMarketplaceLocked(marketplace)
	return &MarketplaceAddResponse{
		MarketplaceName: name,
		InstalledRoot:   marketplace.RootPath,
		Marketplace:     marketplace,
	}, nil
}

// marketplaceForSourceLocked mirrors Rust #52696
// installed_marketplace_root_for_source: local sources compare after filesystem
// normalization so canonical and junction spellings match, git sources compare
// the exact URL with its ref, and both also compare sparse paths.
func (s *PluginService) marketplaceForSourceLocked(source *ParsedMarketplaceSource, sparsePaths []string) (Marketplace, bool) {
	if source == nil {
		return Marketplace{}, false
	}
	for _, existing := range s.marketplaces {
		if existing.SourceType != string(source.Kind) || !slices.Equal(existing.SparsePaths, sparsePaths) {
			continue
		}
		switch source.Kind {
		case MarketplaceSourceLocal:
			if pathsMatchAfterNormalization(existing.RootPath, source.Path) ||
				pathsMatchAfterNormalization(existing.SourceURL, source.Path) {
				return existing, true
			}
		case MarketplaceSourceGit:
			if existing.SourceURL == source.Display() {
				return existing, true
			}
		}
	}
	return Marketplace{}, false
}

func (s *PluginService) RemoveMarketplace(params *MarketplaceRemoveParams) (*MarketplaceRemoveResponse, error) {
	if params == nil {
		return nil, fmt.Errorf("%w: params are nil", ErrInvalidPluginRequest)
	}
	name := strings.TrimSpace(firstNonEmpty(params.MarketplaceName, params.Name))
	if name == "" {
		return nil, fmt.Errorf("%w: marketplace name is required", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	configPath := s.marketplaceConfigPath
	installRoot := s.marketplaceInstallRoot
	marketplace, existed := s.marketplaces[name]
	delete(s.marketplaces, name)
	for id, detail := range s.plugins {
		if detail.Summary.MarketplaceName == name {
			delete(s.plugins, id)
		}
	}
	s.mu.Unlock()
	removedConfig, err := removeMarketplaceConfig(configPath, name)
	if err != nil {
		return nil, err
	}
	if err := removeInstalledPluginConfigsForMarketplace(configPath, name); err != nil {
		return nil, err
	}
	if err := removeMaterializedMarketplacePlugins(installRoot, name); err != nil {
		return nil, err
	}
	if codexHome := s.CodexHome(); strings.TrimSpace(codexHome) != "" {
		store, storeErr := NewPluginStore(codexHome)
		if storeErr != nil {
			return nil, storeErr
		}
		if err := removeStoreMarketplacePlugins(store, name); err != nil {
			return nil, err
		}
	}
	// Rust deletes `marketplace_install_root/<name>` for cloned marketplaces
	// and reports it as the removed root; a local marketplace root points at
	// the user's own directory and is never touched.
	removedClone := false
	if installRoot != "" && marketplace.SourceType == string(MarketplaceSourceGit) {
		if safeName, err := safeMarketplaceDirName(name); err == nil {
			destination := filepath.Join(installRoot, safeName)
			if info, statErr := os.Stat(destination); statErr == nil {
				if info.IsDir() {
					if err := os.RemoveAll(destination); err != nil {
						return nil, err
					}
				}
				removedClone = true
			} else if !os.IsNotExist(statErr) {
				return nil, statErr
			}
		}
	}
	if !existed && !removedConfig && !removedClone {
		return nil, fmt.Errorf("%w: marketplace `%s` is not configured or installed", ErrInvalidPluginRequest, name)
	}
	s.syncConfiguredPluginStatesFromConfig()
	var installedRoot *string
	if existed {
		installedRoot = &marketplace.RootPath
	}
	return &MarketplaceRemoveResponse{MarketplaceName: name, InstalledRoot: installedRoot, Removed: existed}, nil
}

func (s *PluginService) UpgradeMarketplace(params *MarketplaceUpgradeParams) (*MarketplaceUpgradeResponse, error) {
	if params == nil {
		params = &MarketplaceUpgradeParams{}
	}
	s.mu.Lock()
	marketplaces := make([]Marketplace, 0, len(s.marketplaces))
	for _, marketplace := range s.marketplaces {
		marketplaces = append(marketplaces, marketplace)
	}
	materializer := s.marketplaceMaterializer
	resolver := s.marketplaceRevision
	marketplacePolicy := s.marketplacePolicy
	s.mu.Unlock()

	selected := make([]string, 0, len(marketplaces))
	roots := make([]string, 0, len(marketplaces))
	var upgradeErrors []MarketplaceUpgradeErrorInfo
	updatedMarketplaces := map[string]Marketplace{}
	targetMarketplace := ""
	if params.MarketplaceName != nil {
		targetMarketplace = strings.TrimSpace(*params.MarketplaceName)
	}
	for _, marketplace := range marketplaces {
		name := marketplace.Name
		if targetMarketplace != "" && targetMarketplace != name {
			continue
		}
		if marketplace.SourceType != string(MarketplaceSourceGit) {
			continue
		}
		selected = append(selected, name)
		source := &ParsedMarketplaceSource{
			Kind:    MarketplaceSourceGit,
			URL:     marketplaceConfigSource(&marketplace),
			RefName: cloneStringPtr(marketplace.RefName),
		}
		normalizedSource, err := marketplacePolicy.ValidateGitSource(source.URL, source.RefName)
		if err != nil {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
			continue
		}
		if normalizedSource != nil {
			source = normalizedSource
		}
		revision := ""
		if resolver != nil {
			resolved, err := resolver.MarketplaceRevision(source)
			if err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
				continue
			}
			revision = strings.TrimSpace(resolved)
		}
		if installedRevision := installedMarketplaceRevision(marketplace.RootPath); revision != "" && installedRevision == revision {
			continue
		}
		if upgrader, ok := materializer.(MarketplaceUpgrader); ok {
			if err := upgrader.UpgradeMarketplace(source, marketplace.SparsePaths, marketplace.RootPath); err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
				continue
			}
		} else if materializer != nil {
			if err := materializer.MaterializeMarketplace(source, marketplace.SparsePaths, marketplace.RootPath); err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
				continue
			}
		}
		if revision != "" {
			// Rust #39595: keep marketplace upgrade state out of config.toml;
			// the activated revision lives in .codex-marketplace-install.json.
			if err := writeMarketplaceInstallState(marketplace.RootPath, revision); err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
				continue
			}
		}
		updatedMarketplaces[name] = marketplace
		roots = append(roots, marketplace.RootPath)
	}
	if targetMarketplace != "" && len(selected) == 0 {
		return nil, fmt.Errorf("%w: marketplace `%s` is not configured as a Git marketplace", ErrInvalidPluginRequest, targetMarketplace)
	}
	sort.Strings(selected)
	sort.Strings(roots)
	s.mu.Lock()
	for name, marketplace := range updatedMarketplaces {
		s.marketplaces[name] = marketplace
	}
	s.mu.Unlock()
	upgradeErrors = append(upgradeErrors, s.clearUninstalledMaterializedPluginsAfterMarketplaceUpgrade(updatedMarketplaces)...)
	upgradeErrors = append(upgradeErrors, s.refreshInstalledPluginsAfterMarketplaceUpgrade(updatedMarketplaces)...)
	sort.SliceStable(upgradeErrors, func(i int, j int) bool {
		return upgradeErrors[i].MarketplaceName < upgradeErrors[j].MarketplaceName
	})
	return &MarketplaceUpgradeResponse{SelectedMarketplaces: selected, UpgradedRoots: roots, Errors: upgradeErrors}, nil
}

func (s *PluginService) clearUninstalledMaterializedPluginsAfterMarketplaceUpgrade(marketplaces map[string]Marketplace) []MarketplaceUpgradeErrorInfo {
	if s == nil || len(marketplaces) == 0 {
		return nil
	}
	names := map[string]bool{}
	for _, marketplace := range marketplaces {
		if strings.TrimSpace(marketplace.Name) != "" {
			names[marketplace.Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	s.mu.Lock()
	installRoot := s.marketplaceInstallRoot
	installed := map[string]map[string]bool{}
	for _, detail := range s.plugins {
		if !detail.Summary.Installed || !names[detail.Summary.MarketplaceName] {
			continue
		}
		pluginName := sanitize(detail.Summary.Name)
		if pluginName == "" {
			continue
		}
		installedByName := installed[detail.Summary.MarketplaceName]
		if installedByName == nil {
			installedByName = map[string]bool{}
			installed[detail.Summary.MarketplaceName] = installedByName
		}
		installedByName[pluginName] = true
	}
	s.mu.Unlock()
	installRoot = strings.TrimSpace(installRoot)
	if installRoot == "" {
		return nil
	}
	var upgradeErrors []MarketplaceUpgradeErrorInfo
	for name := range names {
		root := filepath.Join(installRoot, InstalledMarketplacePluginsDir, sanitize(name))
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
			continue
		}
		installedByName := installed[name]
		for _, entry := range entries {
			if installedByName != nil && installedByName[entry.Name()] {
				continue
			}
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{MarketplaceName: name, Message: err.Error()})
			}
		}
	}
	return upgradeErrors
}

func (s *PluginService) refreshInstalledPluginsAfterMarketplaceUpgrade(marketplaces map[string]Marketplace) []MarketplaceUpgradeErrorInfo {
	if s == nil || len(marketplaces) == 0 {
		return nil
	}
	names := map[string]bool{}
	targets := make([]Marketplace, 0, len(marketplaces))
	for _, marketplace := range marketplaces {
		names[marketplace.Name] = true
		targets = append(targets, marketplace)
	}
	s.mu.Lock()
	installed := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		if detail.Summary.Installed && names[detail.Summary.MarketplaceName] {
			installed = append(installed, cloneDetail(detail))
		}
	}
	configPath := s.marketplaceConfigPath
	s.mu.Unlock()
	if len(installed) == 0 {
		return nil
	}
	loadedDetails, loadErrors := loadMarketplacePlugins(targets, s.manifests)
	upgradeErrors := make([]MarketplaceUpgradeErrorInfo, 0, len(loadErrors))
	for _, loadError := range loadErrors {
		upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
			MarketplaceName: marketplaceNameForLoadError(targets, loadError.MarketplacePath),
			Message:         loadError.Message,
		})
	}
	loadedByID := map[string]PluginDetail{}
	loadedByName := map[string]PluginDetail{}
	for _, detail := range loadedDetails {
		if detail.Summary.ID != "" {
			loadedByID[detail.Summary.ID] = cloneDetail(detail)
		}
		if detail.Summary.Name != "" {
			loadedByName[pluginID(detail.Summary.Name, detail.Summary.MarketplaceName)] = cloneDetail(detail)
		}
	}
	for _, installedDetail := range installed {
		refreshed, ok := loadedByID[installedDetail.Summary.ID]
		if !ok {
			refreshed, ok = loadedByName[pluginID(installedDetail.Summary.Name, installedDetail.Summary.MarketplaceName)]
		}
		if !ok {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
				MarketplaceName: installedDetail.Summary.MarketplaceName,
				Message:         fmt.Sprintf("installed plugin %q not found after marketplace upgrade", installedDetail.Summary.ID),
			})
			continue
		}
		materialized, err := s.materializeMarketplacePluginDetailForUpgrade(&refreshed)
		if err != nil {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
				MarketplaceName: installedDetail.Summary.MarketplaceName,
				Message:         err.Error(),
			})
			continue
		}
		refreshed = *materialized
		refreshed.Summary.Installed = true
		refreshed.Summary.Enabled = installedDetail.Summary.Enabled
		if refreshed.Summary.ID == "" {
			refreshed.Summary.ID = installedDetail.Summary.ID
		}
		if err := s.installDetailIntoStore(&refreshed); err != nil {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
				MarketplaceName: refreshed.Summary.MarketplaceName,
				Message:         err.Error(),
			})
			continue
		}
		if err := recordInstalledPluginConfig(configPath, &refreshed); err != nil {
			upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
				MarketplaceName: refreshed.Summary.MarketplaceName,
				Message:         err.Error(),
			})
			continue
		}
		if refreshed.Summary.ID != installedDetail.Summary.ID {
			if err := removeInstalledPluginConfig(configPath, installedDetail.Summary.ID); err != nil {
				upgradeErrors = append(upgradeErrors, MarketplaceUpgradeErrorInfo{
					MarketplaceName: refreshed.Summary.MarketplaceName,
					Message:         err.Error(),
				})
				continue
			}
		}
		s.mu.Lock()
		delete(s.plugins, installedDetail.Summary.ID)
		s.plugins[refreshed.Summary.ID] = cloneDetail(refreshed)
		s.mu.Unlock()
	}
	if len(upgradeErrors) == 0 {
		s.syncConfiguredPluginStatesFromConfig()
	}
	return upgradeErrors
}

func marketplaceNameForLoadError(marketplaces []Marketplace, marketplacePath string) string {
	cleanPath := cleanPluginPathForCompare(marketplacePath)
	for _, marketplace := range marketplaces {
		root := cleanPluginPathForCompare(marketplace.RootPath)
		if root != "" && (cleanPath == root || strings.HasPrefix(cleanPath, root+string(filepath.Separator))) {
			return marketplace.Name
		}
	}
	return ""
}

// RegisterRemoteInstall stores a materialized remote plugin after its backend
// mutation succeeds. Remote installation state belongs to Plugin Service, so
// this updates the in-memory installed inventory without writing a user
// [plugins] configuration override.
func (s *PluginService) RegisterRemoteInstall(detail PluginDetail) (*PluginDetail, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: plugin service is nil", ErrInvalidPluginRequest)
	}
	detail.Summary.Installed = true
	detail.Summary.Enabled = true
	if home := strings.TrimSpace(s.CodexHome()); home != "" {
		if store, err := NewPluginStore(home); err == nil && store != nil {
			if installation, ok := store.MatchingRemoteInstallation(detail.Summary.ID, detail.Summary.RemotePluginID); ok {
				detail.Summary.LocalVersion = stringPtrIfNotEmpty(installation.Version)
				detail.Summary.InstalledPath = stringPtrIfNotEmpty(installation.Root)
			}
		}
	}
	s.mu.Lock()
	stored := s.addPluginLocked(detail)
	s.mu.Unlock()
	s.invalidateCurrentRecommendations()
	return &stored, nil
}

func (s *PluginService) AddPlugin(detail PluginDetail) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addPluginLocked(detail)
}

// addPluginLocked stores one plugin and returns its normalized form. Callers
// holding s.mu use the returned detail so a comparison always sees the same
// normalization the store applied.
func (s *PluginService) addPluginLocked(detail PluginDetail) PluginDetail {
	summary := detail.Summary
	summary.ID = strings.TrimSpace(summary.ID)
	summary.Name = strings.TrimSpace(summary.Name)
	summary.DisplayName = strings.TrimSpace(summary.DisplayName)
	summary.MarketplaceName = strings.TrimSpace(summary.MarketplaceName)
	summary.RemotePluginID = strings.TrimSpace(summary.RemotePluginID)
	if summary.ID == "" {
		summary.ID = pluginID(summary.Name, summary.MarketplaceName)
	}
	if summary.DisplayName == "" {
		summary.DisplayName = summary.Name
	}
	if summary.Availability == "" {
		summary.Availability = PluginAvailable
	}
	if summary.InstallPolicy == "" {
		summary.InstallPolicy = InstallAllowed
	}
	if summary.AuthPolicy == "" {
		summary.AuthPolicy = AuthNone
	}
	if !summary.Enabled && !summary.Installed {
		summary.Enabled = true
	}
	if summary.Keywords == nil {
		summary.Keywords = []string{}
	}
	detail.Summary = summary
	detail.MarketplaceName = strings.TrimSpace(detail.MarketplaceName)
	if detail.MarketplaceName == "" {
		detail.MarketplaceName = summary.MarketplaceName
	}
	if detail.Description == nil && summary.Description != "" {
		value := summary.Description
		detail.Description = &value
	}
	detail.ActiveBundle = s.activePluginBundle(summary)
	s.plugins[summary.ID] = cloneDetail(detail)
	return detail
}

// activePluginBundle reports the bundle this host currently has materialized
// for an enabled installed plugin (Rust #62105
// `active_remote_plugin_bundle`). Disabled plugins carry no bundle so an
// enablement flip alone decides the runtime identity.
func (s *PluginService) activePluginBundle(summary PluginSummary) *PluginActiveBundle {
	if s == nil || !summary.Installed || !summary.Enabled {
		return nil
	}
	store, err := NewPluginStore(s.codexHome)
	if err != nil {
		return nil
	}
	pluginIDValue, err := ParsePluginId(pluginID(summary.Name, summary.MarketplaceName))
	if err != nil {
		return nil
	}
	root, ok := store.ActivePluginRoot(pluginIDValue)
	if !ok {
		return nil
	}
	version := filepath.Base(root)
	if version == "" || version == "." || version == string(filepath.Separator) {
		return nil
	}
	bundle := &PluginActiveBundle{DirectoryVersion: version}
	if remoteID, err := store.RemotePluginID(pluginIDValue); err == nil {
		if remoteID = strings.TrimSpace(remoteID); remoteID != "" {
			bundle.RemotePluginID = &remoteID
		}
	}
	return bundle
}

// ReplaceInstalledRemotePlugins replaces a marketplace's installed remote plugin
// metadata and reports whether the behavior-determining metadata changed
// (Rust #46309). A display-only refresh must not invalidate loaded plugins, so
// callers clear their caches only when this returns true.
func (s *PluginService) ReplaceInstalledRemotePlugins(marketplaceName string, details []PluginDetail) bool {
	changed, _ := s.ReplaceInstalledRemotePluginsWithChanges(marketplaceName, details)
	return changed
}

// ReplaceInstalledRemotePluginsWithChanges is ReplaceInstalledRemotePlugins
// plus the change id that attributes this invalidation (Rust #60505): callers
// pass the id to the MCP refresh they trigger so both diagnostics correlate.
// The id is empty when only display metadata changed.
func (s *PluginService) ReplaceInstalledRemotePluginsWithChanges(marketplaceName string, details []PluginDetail) (bool, string) {
	if s == nil {
		return false, ""
	}
	marketplaceName = strings.TrimSpace(marketplaceName)
	s.mu.Lock()
	previous := make([]PluginDetail, 0, len(details))
	for id, detail := range s.plugins {
		if detail.Summary.MarketplaceName == marketplaceName && strings.TrimSpace(detail.Summary.RemotePluginID) != "" {
			previous = append(previous, cloneDetail(detail))
			delete(s.plugins, id)
		}
	}
	if len(previous) > 0 {
		sortInstalledPluginDetailsForCompare(previous)
	}
	installed := make([]PluginDetail, 0, len(details))
	for _, detail := range details {
		stored := s.addPluginLocked(detail)
		if strings.TrimSpace(stored.Summary.RemotePluginID) != "" {
			// Compare the stored form, not the raw input, so the store's own
			// normalization (policy defaults, trimming, empty slices) cannot
			// look like a behavioral change.
			installed = append(installed, cloneDetail(stored))
		}
	}
	if len(installed) > 0 {
		sortInstalledPluginDetailsForCompare(installed)
	}
	changes := InstalledPluginMetadataChanges(previous, installed)
	s.mu.Unlock()
	if len(changes) == 0 {
		return false, ""
	}
	// Rust #62610: publishing a changed installed inventory (additions,
	// removals, or enabled-state changes) refreshes the recommendations.
	s.invalidateCurrentRecommendations()
	changeID := NewInstalledPluginMetadataChangeID()
	// Rust logs field names only, never plugin values.
	slog.Info("installed plugin runtime metadata invalidated",
		"change_id", changeID,
		"marketplace", marketplaceName,
		"changes", changes,
		"initial_snapshot", len(previous) == 0,
	)
	return true, changeID
}

// sortInstalledPluginDetailsForCompare gives the comparison a stable order by
// remote plugin id. The stored Go map is unordered, while Rust compares the
// published list positionally and publishes it in remote-plugin-id order.
func sortInstalledPluginDetailsForCompare(details []PluginDetail) {
	sort.SliceStable(details, func(i, j int) bool {
		return details[i].Summary.RemotePluginID < details[j].Summary.RemotePluginID
	})
}

// resolvePluginSummaryInstallation refreshes the protocol-facing installed
// metadata from the active package in the plugin store. Local detail loading
// still uses the materialized runtime root; this keeps the wire contract in
// step with Rust's PluginsManager::cached_plugin_path and
// matching_remote_installation (#70386, #70388, #70617).
func resolvePluginSummaryInstallation(codexHome string, summary *PluginSummary) {
	if summary == nil {
		return
	}
	summary.InstalledPath = nil
	store, err := NewPluginStore(codexHome)
	if err != nil {
		return
	}
	if strings.TrimSpace(summary.RemotePluginID) != "" {
		if !summary.Installed {
			summary.LocalVersion = nil
			return
		}
		installation, ok := store.MatchingRemoteInstallation(summary.ID, summary.RemotePluginID)
		if !ok {
			summary.LocalVersion = nil
			return
		}
		summary.LocalVersion = stringPtrIfNotEmpty(installation.Version)
		summary.InstalledPath = stringPtrIfNotEmpty(installation.Root)
		return
	}
	pluginIDValue, parseErr := ParsePluginId(summary.ID)
	if parseErr != nil || pluginIDValue == nil {
		return
	}
	version, ok := store.ActivePluginVersion(pluginIDValue)
	if !ok {
		return
	}
	summary.LocalVersion = stringPtrIfNotEmpty(version)
	summary.InstalledPath = store.CachedPluginPath(summary.ID, &version)
}

func resolvePluginDetailInstallation(codexHome string, detail *PluginDetail) {
	if detail == nil {
		return
	}
	resolvePluginSummaryInstallation(codexHome, &detail.Summary)
}

func (s *PluginService) List(params *PluginListParams) *PluginListResponse {
	return s.ListWithSources(params, s.MarketplaceSources(true, s.runtimeAuthMode()))
}

func (s *PluginService) runtimeAuthMode() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(s.authMode)
}

// ListWithSources returns the catalog selected by the caller's provider
// source set. Installed packages remain available independently of discovery.
func (s *PluginService) ListWithSources(params *PluginListParams, sources MarketplaceSources) *PluginListResponse {
	if params == nil {
		params = &PluginListParams{}
	}
	if s == nil {
		return &PluginListResponse{Marketplaces: []PluginMarketplaceEntry{}, MarketplaceLoadErrors: []MarketplaceLoadErrorInfo{}, FeaturedPluginIDs: []string{}}
	}
	s.mu.Lock()
	storedDetails := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		storedDetails = append(storedDetails, cloneDetail(detail))
	}
	provider := s.discoveryProviderLocked()
	target := s.targetCuratedMarketplace
	policy := s.activationPolicy
	marketplacePolicy := s.marketplacePolicy
	codexHome := s.codexHostForDiscovery()
	states := s.configuredPluginStatesLocked()
	s.mu.Unlock()
	var discoveredOutcome MarketplaceDiscoveryOutcome
	if provider != nil {
		discoveredOutcome = provider.ListMarketplaces(s, sources)
	}
	marketplaces := append([]Marketplace(nil), discoveredOutcome.Marketplaces...)
	loadedDetails, marketplaceLoadErrors := loadMarketplacePlugins(marketplaces, s.manifests)
	loadErrors := append(append([]MarketplaceLoadErrorInfo(nil), discoveredOutcome.Errors...), marketplaceLoadErrors...)
	// Rust #70386: a marketplace entry that is not configured reports neither
	// installed nor an installed path, even if a cached package exists on disk.
	for i := range loadedDetails {
		summary := &loadedDetails[i].Summary
		if strings.TrimSpace(summary.RemotePluginID) != "" || strings.TrimSpace(summary.ID) == "" {
			continue
		}
		if !states.configured[summary.ID] {
			summary.Installed = false
			summary.Enabled = false
			summary.LocalVersion = cloneStringPtr(summary.Version)
			summary.InstalledPath = nil
		}
	}
	// Stored installed packages survive missing discovery layers, while the
	// marketplace-derived rows are governed by the selected sources.
	details := routePluginDetails(filterPluginDetailsByMarketplacePolicy(mergePluginDetails(storedDetails, loadedDetails, policy), marketplaces, marketplacePolicy), target)
	plugins := make([]PluginSummary, 0, len(details))
	for _, detail := range details {
		summary := cloneSummary(detail.Summary)
		resolvePluginSummaryInstallation(codexHome, &summary)
		if !params.IncludeInstalled && summary.Installed {
			continue
		}
		plugins = append(plugins, summary)
	}
	sort.SliceStable(plugins, func(i int, j int) bool {
		return plugins[i].ID < plugins[j].ID
	})
	return &PluginListResponse{
		Marketplaces:          marketplaceEntries(marketplaces, plugins),
		MarketplaceLoadErrors: loadErrors,
		FeaturedPluginIDs:     []string{},
		Plugins:               plugins,
	}
}

func (s *PluginService) codexHostForDiscovery() string {
	if s == nil {
		return ""
	}
	return s.codexHome
}

func (s *PluginService) Installed(params *PluginInstalledParams) *PluginInstalledResponse {
	return s.InstalledWithSources(params, s.MarketplaceSources(true, s.runtimeAuthMode()))
}

// InstalledWithSources lists installed packages for the selected discovery
// sources. An empty provider stack keeps stored installed packages visible.
func (s *PluginService) InstalledWithSources(params *PluginInstalledParams, sources MarketplaceSources) *PluginInstalledResponse {
	if params == nil {
		params = &PluginInstalledParams{}
	}
	if s == nil {
		return &PluginInstalledResponse{Marketplaces: []PluginMarketplaceEntry{}, MarketplaceLoadErrors: []MarketplaceLoadErrorInfo{}}
	}
	s.mu.Lock()
	target := s.targetCuratedMarketplace
	provider := s.discoveryProviderLocked()
	codexHome := s.codexHostForDiscovery()
	marketplacePolicy := s.marketplacePolicy
	details := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		details = append(details, cloneDetail(detail))
	}
	s.mu.Unlock()
	var discovered MarketplaceDiscoveryOutcome
	if provider != nil {
		discovered = provider.ListInstalledPlugins(s, sources)
	}
	marketplaces := append([]Marketplace(nil), discovered.Marketplaces...)
	details = filterPluginDetailsByMarketplacePolicy(details, marketplaces, marketplacePolicy)
	plugins := make([]PluginSummary, 0, len(details))
	for _, detail := range details {
		if detail.Summary.Installed && pluginEligibleForCuratedTarget(detail.Summary.ID, detail.Summary.MarketplaceName, target) {
			summary := cloneSummary(detail.Summary)
			resolvePluginSummaryInstallation(codexHome, &summary)
			plugins = append(plugins, summary)
		}
	}
	for _, name := range params.InstallSuggestionPluginNames {
		plugins = append(plugins, PluginSummary{
			ID:                "suggestion:" + name,
			Name:              name,
			DisplayName:       name,
			Availability:      PluginAvailable,
			InstallPolicy:     InstallAllowed,
			AuthPolicy:        AuthNone,
			Source:            PluginSource{Type: "suggestion"},
			InstallSuggestion: true,
			Keywords:          []string{},
		})
	}
	plugins = routePluginSummaries(plugins, target)
	sort.SliceStable(plugins, func(i int, j int) bool {
		return plugins[i].ID < plugins[j].ID
	})
	return &PluginInstalledResponse{
		Marketplaces:          marketplaceEntries(marketplaces, plugins),
		MarketplaceLoadErrors: append([]MarketplaceLoadErrorInfo(nil), discovered.Errors...),
		Plugins:               plugins,
	}
}

// InstalledDetails returns deep copies of every installed plugin detail stored
// by the service, sorted by plugin ID. It is used by runtime reconciliation to
// diff bundle and enablement changes without leaking mutable plugin state.
func (s *PluginService) InstalledDetails() []PluginDetail {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	marketplaces := s.marketplaceListLocked()
	details := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		if detail.Summary.Installed && strings.TrimSpace(detail.Summary.ID) != "" {
			details = append(details, cloneDetail(detail))
		}
	}
	details = s.filterPluginDetailsForPolicyLocked(details, marketplaces)
	sort.SliceStable(details, func(i, j int) bool { return details[i].Summary.ID < details[j].Summary.ID })
	return details
}

// CanonicalAppIDsForDisabledPlugins returns connector IDs owned canonically by
// disabled plugins from the current authentication's installed-plugin cache
// (Rust #45755). An owner matches by plugin name and marketplace; metadata from
// another authentication identity is ignored. The owner's bundle need not be
// materialized on this host.
func (s *PluginService) CanonicalAppIDsForDisabledPlugins(disabledPluginIDs []string, authIdentity string) map[string]struct{} {
	if s == nil || len(disabledPluginIDs) == 0 {
		return nil
	}
	disabled := make(map[string]struct{}, len(disabledPluginIDs))
	for _, id := range disabledPluginIDs {
		if id = strings.TrimSpace(id); id != "" {
			disabled[id] = struct{}{}
		}
	}
	if len(disabled) == 0 {
		return nil
	}
	authIdentity = strings.TrimSpace(authIdentity)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]struct{}{}
	for _, detail := range s.plugins {
		if detail.CanonicalAppID == nil || strings.TrimSpace(*detail.CanonicalAppID) == "" {
			continue
		}
		if strings.TrimSpace(detail.CanonicalAppAuthIdentity) != authIdentity {
			continue
		}
		pluginID := strings.TrimSpace(detail.Summary.ID)
		if pluginID == "" {
			name := strings.TrimSpace(detail.Summary.Name)
			marketplace := strings.TrimSpace(detail.Summary.MarketplaceName)
			if name == "" || marketplace == "" {
				continue
			}
			pluginID = name + "@" + marketplace
		}
		if _, blocked := disabled[pluginID]; !blocked {
			continue
		}
		out[strings.TrimSpace(*detail.CanonicalAppID)] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *PluginService) EnabledCapabilities() []CapabilitySummary {
	if s == nil {
		return nil
	}
	details := s.enabledPluginDetailsSnapshot()
	details = s.materializePluginDetailsBestEffort(details)
	out := make([]CapabilitySummary, 0, len(details))
	for _, detail := range details {
		out = append(out, capabilityFromDetail(&detail))
	}
	s.mu.Lock()
	cloud := append([]CapabilitySummary(nil), s.cloudCapabilities...)
	s.mu.Unlock()
	if len(cloud) > 0 {
		seen := make(map[string]struct{}, len(out))
		for _, capability := range out {
			seen[capability.ConfigName] = struct{}{}
		}
		for _, capability := range cloud {
			if _, exists := seen[capability.ConfigName]; exists {
				continue
			}
			out = append(out, capability)
		}
	}
	sort.SliceStable(out, func(i int, j int) bool {
		return out[i].ConfigName < out[j].ConfigName
	})
	return out
}

// SetCloudPluginCatalog publishes the Apps-only projection of a cloud plugin
// catalog. Cloud entries never contribute MCP servers (Rust #46572). Each
// accepted result replaces the prior catalog, including partial results
// (Rust #61400).
func (s *PluginService) SetCloudPluginCatalog(catalog *PluginCatalog, cacheKey string) {
	if s == nil {
		return
	}
	cacheKey = strings.TrimSpace(cacheKey)
	capabilities := cloudCapabilitiesFromCatalog(catalog)
	s.mu.Lock()
	s.cloudCatalogKey = cacheKey
	s.cloudCapabilities = capabilities
	s.cloudCatalog = nil
	if catalog != nil {
		s.cloudCatalog = catalog.Clone()
	}
	s.mu.Unlock()
}

// CloudPluginCatalog returns a copy of the last published cloud catalog.
func (s *PluginService) CloudPluginCatalog() *PluginCatalog {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cloudCatalog.Clone()
}

func (s *PluginService) CloudPluginCatalogKey() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cloudCatalogKey
}

func cloudCapabilitiesFromCatalog(catalog *PluginCatalog) []CapabilitySummary {
	if catalog == nil {
		return nil
	}
	out := make([]CapabilitySummary, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		if entry.ID.Kind != PluginIdentityRemote {
			continue
		}
		displayName := entry.DisplayName
		if runes := []rune(displayName); len(runes) > 64 {
			displayName = string(runes[:64])
		}
		seen := map[string]struct{}{}
		connectors := make([]string, 0, len(entry.ConnectorIDs))
		for _, connector := range entry.ConnectorIDs {
			connector = strings.TrimSpace(connector)
			if connector == "" {
				continue
			}
			if _, ok := seen[connector]; ok {
				continue
			}
			seen[connector] = struct{}{}
			connectors = append(connectors, connector)
			if len(connectors) == 64 {
				break
			}
		}
		out = append(out, CapabilitySummary{
			Name:           entry.ID.AsString(),
			ConfigName:     entry.ID.AsString(),
			DisplayName:    displayName,
			RemotePluginID: entry.ID.RemotePluginID,
			AppConnectors:  connectors,
		})
		if len(out) == 100 {
			break
		}
	}
	return out
}

func (s *PluginService) materializePluginDetailsBestEffort(details []PluginDetail) []PluginDetail {
	out := make([]PluginDetail, 0, len(details))
	for _, detail := range details {
		out = append(out, s.materializePluginDetailBestEffort(detail))
	}
	return out
}

func (s *PluginService) materializePluginDetailBestEffort(detail PluginDetail) PluginDetail {
	if s == nil || !pluginDetailNeedsMarketplaceMaterialization(&detail) {
		return detail
	}
	materialized, err := s.materializeMarketplacePluginDetail(&detail)
	if err != nil || materialized == nil {
		return detail
	}
	refreshed := *materialized
	refreshed.Summary.Installed = detail.Summary.Installed
	refreshed.Summary.Enabled = detail.Summary.Enabled
	if refreshed.Summary.ID == "" {
		refreshed.Summary.ID = detail.Summary.ID
	}
	s.mu.Lock()
	if detail.Summary.ID != "" && detail.Summary.ID != refreshed.Summary.ID {
		delete(s.plugins, detail.Summary.ID)
	}
	if refreshed.Summary.ID != "" {
		s.plugins[refreshed.Summary.ID] = cloneDetail(refreshed)
	}
	s.mu.Unlock()
	return refreshed
}

func (s *PluginService) DiscoverableInstallCandidates() []DiscoverableInfo {
	return s.DiscoverableInstallCandidatesContext(context.Background())
}

func (s *PluginService) DiscoverableInstallCandidatesContext(ctx context.Context) []DiscoverableInfo {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	remoteEnabled := s.targetCuratedMarketplace == TargetCuratedOpenAIWithRemote
	authMode := strings.TrimSpace(s.authMode)
	provider := s.discoveryProviderLocked()
	hasLocal := s.hasLocalMarketplaceProviderLocked()
	s.mu.Unlock()
	input := &PluginDiscoveryInput{}
	if provider == nil {
		if !hasLocal {
			return nil
		}
		out, err := s.localDiscoverySuggestions(ctx, input)
		if err != nil {
			return nil
		}
		return out
	}
	sources := provider.MarketplaceSources(MarketplaceQuery{
		RemotePluginEnabled: remoteEnabled,
		AuthMode:            authMode,
	})
	if !hasLocal && !sources.Local && !sources.Remote {
		return nil
	}
	out, err := provider.ListSuggestions(s, ctx, input, sources)
	if err != nil {
		return nil
	}
	return out
}

func (s *PluginService) materializeInstalledDiscoverableDetailsBestEffort(details []PluginDetail) []PluginDetail {
	out := make([]PluginDetail, 0, len(details))
	for _, detail := range details {
		if detail.Summary.Installed && detail.Summary.Enabled {
			detail = s.materializePluginDetailBestEffort(detail)
		}
		out = append(out, detail)
	}
	return out
}

func discoverablePluginCandidateFromDetail(detail *PluginDetail) DiscoverableInfo {
	if detail == nil {
		return DiscoverableInfo{}
	}
	summary := detail.Summary
	return DiscoverableInfo{
		ID:              summary.ID,
		RemotePluginID:  summary.RemotePluginID,
		Name:            firstNonEmpty(summary.DisplayName, summary.Name, summary.ID),
		Description:     summary.Description,
		ToolType:        "plugin",
		HasSkills:       summary.HasSkills,
		MCPServerNames:  append([]string(nil), summary.MCPServers...),
		AppConnectorIDs: append([]string(nil), summary.AppConnectors...),
	}
}

func discoverableConnectorCandidatesFromDetail(detail *PluginDetail) []DiscoverableInfo {
	if detail == nil || !detail.Summary.Enabled {
		return nil
	}
	pluginDisplayNames := discoverablePluginDisplayNames(detail)
	out := make([]DiscoverableInfo, 0, len(detail.Apps)+len(detail.AppTemplates))
	for _, app := range detail.Apps {
		id := strings.TrimSpace(app.ID)
		if id == "" {
			continue
		}
		out = append(out, DiscoverableInfo{
			ID:                 id,
			Name:               firstNonEmpty(app.DisplayName, app.Name, id),
			Description:        stringValuePtr(app.Description),
			ToolType:           "connector",
			InstallURL:         stringValuePtr(app.InstallURL),
			PluginDisplayNames: append([]string(nil), pluginDisplayNames...),
			AppConnectorIDs:    []string{id},
		})
	}
	for _, template := range detail.AppTemplates {
		out = append(out, discoverableConnectorCandidatesFromTemplate(template, pluginDisplayNames)...)
	}
	return out
}

func discoverablePluginDisplayNames(detail *PluginDetail) []string {
	if detail == nil {
		return nil
	}
	name := strings.TrimSpace(firstNonEmpty(detail.Summary.DisplayName, detail.Summary.Name, detail.Summary.ID))
	if name == "" {
		return nil
	}
	return []string{name}
}

func discoverableConnectorCandidatesFromTemplate(template AppTemplateSummary, pluginDisplayNames []string) []DiscoverableInfo {
	name := firstNonEmpty(template.DisplayName, template.Name, template.TemplateID, template.ID)
	description := stringValuePtr(template.Description)
	ids := make([]string, 0, 1+len(template.MaterializedAppIDs))
	if template.CanonicalConnectorID != nil {
		ids = append(ids, *template.CanonicalConnectorID)
	}
	ids = append(ids, template.MaterializedAppIDs...)
	out := make([]DiscoverableInfo, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		candidateName := firstNonEmpty(name, id)
		out = append(out, DiscoverableInfo{
			ID:                 id,
			Name:               candidateName,
			Description:        description,
			ToolType:           "connector",
			InstallURL:         pluginConnectorInstallURL(candidateName, id),
			PluginDisplayNames: append([]string(nil), pluginDisplayNames...),
			AppConnectorIDs:    []string{id},
		})
	}
	return out
}

func pluginConnectorInstallURL(name string, connectorID string) string {
	return "https://chatgpt.com/apps/" + pluginConnectorMentionSlugFromName(name) + "/" + strings.TrimSpace(connectorID)
}

func pluginConnectorMentionSlugFromName(name string) string {
	name = strings.TrimSpace(name)
	var builder strings.Builder
	builder.Grow(len(name))
	for _, ch := range name {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' {
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			builder.WriteRune(ch)
			continue
		}
		builder.WriteByte('-')
	}
	slug := strings.Trim(builder.String(), "-")
	if slug == "" {
		return "app"
	}
	return slug
}

func dedupeDiscoverableCandidates(candidates []DiscoverableInfo) []DiscoverableInfo {
	seen := map[string]int{}
	out := make([]DiscoverableInfo, 0, len(candidates))
	for _, candidate := range candidates {
		key := strings.TrimSpace(candidate.ToolType) + "\x00" + strings.TrimSpace(candidate.ID)
		if strings.TrimSpace(candidate.ID) == "" {
			continue
		}
		if index, ok := seen[key]; ok {
			out[index] = mergeDiscoverableCandidate(out[index], candidate)
			continue
		}
		seen[key] = len(out)
		out = append(out, candidate)
	}
	return out
}

func mergeDiscoverableCandidate(existing DiscoverableInfo, candidate DiscoverableInfo) DiscoverableInfo {
	if strings.TrimSpace(existing.Name) == "" {
		existing.Name = candidate.Name
	}
	if strings.TrimSpace(existing.Description) == "" {
		existing.Description = candidate.Description
	}
	if strings.TrimSpace(existing.InstallURL) == "" {
		existing.InstallURL = candidate.InstallURL
	}
	if strings.TrimSpace(existing.RemotePluginID) == "" {
		existing.RemotePluginID = candidate.RemotePluginID
	}
	existing.HasSkills = existing.HasSkills || candidate.HasSkills
	existing.PluginDisplayNames = mergeDiscoverableStringSlices(existing.PluginDisplayNames, candidate.PluginDisplayNames)
	existing.MCPServerNames = mergeDiscoverableStringSlices(existing.MCPServerNames, candidate.MCPServerNames)
	existing.AppConnectorIDs = mergeDiscoverableStringSlices(existing.AppConnectorIDs, candidate.AppConnectorIDs)
	return existing
}

func mergeDiscoverableStringSlices(left []string, right []string) []string {
	out := make([]string, 0, len(left)+len(right))
	seen := map[string]bool{}
	for _, values := range [][]string{left, right} {
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" || seen[value] {
				continue
			}
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func (s *PluginService) Read(params *PluginReadParams) (*PluginReadResponse, error) {
	if params == nil {
		params = &PluginReadParams{}
	}
	s.mu.Lock()
	storedDetails := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		storedDetails = append(storedDetails, cloneDetail(detail))
	}
	hasLocal := s.hasLocalMarketplaceProviderLocked()
	marketplaces := s.marketplaceListLocked()
	target := s.targetCuratedMarketplace
	policy := s.activationPolicy
	marketplacePolicy := s.marketplacePolicy
	codexHome := s.codexHome
	states := s.configuredPluginStatesLocked()
	s.mu.Unlock()
	loadedDetails, _ := loadMarketplacePlugins(marketplaces, s.manifests)
	merged := mergePluginDetails(storedDetails, loadedDetails, policy)
	if hasLocal {
		merged = filterPluginDetailsByMarketplacePolicy(merged, marketplaces, marketplacePolicy)
	} else {
		merged = storedDetails
	}
	details := merged
	for _, detail := range routePluginDetails(details, target) {
		response := readPluginDetailResponse(detail, params)
		if response == nil {
			continue
		}
		read, err := s.readMarketplacePluginDetailForConfig(&response.Plugin, states, codexHome)
		if err != nil {
			return nil, err
		}
		response.Plugin = *read
		return response, nil
	}
	return nil, fmt.Errorf("plugin not found")
}

// readMarketplacePluginDetailForConfig implements the configured-plugin read
// path from Rust #70386/#70388/#70617. Remote-source plugins are read from the
// active store cache when installed and otherwise return the install prompt
// without materializing a tree. Local marketplace plugins retain the existing
// manifest validation and materialization behavior.
func (s *PluginService) readMarketplacePluginDetailForConfig(detail *PluginDetail, states configuredPluginStates, codexHome string) (*PluginDetail, error) {
	if detail == nil {
		return nil, fmt.Errorf("%w: plugin detail is required", ErrInvalidPluginRequest)
	}
	if !pluginSourceIsInstallMaterialized(&detail.Summary.Source) {
		cloned := cloneDetail(*detail)
		if err := requireLocalMarketplaceManifest(&cloned); err != nil {
			return nil, err
		}
		materialized, err := s.materializeMarketplacePluginDetail(&cloned)
		if err != nil {
			return nil, err
		}
		resolvePluginDetailInstallation(codexHome, materialized)
		return materialized, nil
	}

	configured := states.configured[detail.Summary.ID]
	enabled := configured && states.enabled[detail.Summary.ID]
	var (
		store   *PluginStore
		version string
		ok      bool
	)
	// Rust #70386/#70388: only a configured plugin resolves its installed
	// version, and the store lookup is re-run so an upgrade that landed between
	// listing and reading resolves the same active version and cached package.
	if configured && strings.TrimSpace(codexHome) != "" {
		if parsed, err := NewPluginStore(codexHome); err == nil && parsed != nil {
			store = parsed
			if pid, parseErr := ParsePluginId(detail.Summary.ID); parseErr == nil && pid != nil {
				version, ok = store.ActivePluginVersion(pid)
			}
		}
	}
	if !configured || !ok || version == "" {
		cloned := cloneDetail(*detail)
		cloned.Summary.Installed = false
		cloned.Summary.Enabled = enabled
		cloned.Summary.LocalVersion = nil
		cloned.Summary.InstalledPath = nil
		cloned.Description = stringPtrIfNotEmpty(remotePluginInstallRequiredDescription(&cloned.Summary.Source))
		cloned.Skills = nil
		cloned.OnboardingSkill = nil
		cloned.onboardingSkillPath = ""
		cloned.Hooks = nil
		cloned.Apps = nil
		cloned.AppTemplates = nil
		cloned.MCPServers = nil
		cloned.ManifestPath = ""
		cloned.Summary.HasSkills = false
		cloned.Summary.MCPServers = nil
		cloned.Summary.AppConnectors = nil
		return &cloned, nil
	}

	pid, err := ParsePluginId(detail.Summary.ID)
	if err != nil || pid == nil {
		return nil, fmt.Errorf("%w: invalid plugin id %q", ErrInvalidPluginRequest, detail.Summary.ID)
	}
	root := store.PluginRoot(pid, version)
	manifest := readPluginManifestForRoot(root, s.manifests)
	if manifest == nil {
		return nil, fmt.Errorf("missing or invalid plugin.json")
	}
	marketplaceCategory := ""
	if detail.Summary.Interface != nil {
		marketplaceCategory = strings.TrimSpace(detail.Summary.Interface.Category)
	}
	pluginSource := detail.Summary.Source
	// Keep marketplace-declared source.path on the wire; it is a repository
	// subdirectory, not the host cache directory used to read the manifest.
	if strings.TrimSpace(pluginSource.Path) == "" && strings.TrimSpace(detail.materializedRoot) != "" {
		pluginSource.Path = detail.materializedRoot
	}
	plugin := marketplaceManifestPlugin{
		Name:         detail.Summary.Name,
		Source:       marketplacePluginSourceFromSummary(&pluginSource, pluginSource.Path),
		Interface:    clonePluginInterfacePtr(detail.Summary.Interface),
		Keywords:     append([]string(nil), detail.Summary.Keywords...),
		Apps:         cloneAppSummaries(detail.Apps),
		AppTemplates: cloneAppTemplateSummaries(detail.AppTemplates),
	}
	marketplacePath := ""
	if detail.MarketplacePath != nil {
		marketplacePath = *detail.MarketplacePath
	}
	read := marketplacePluginDetailFromManifest(
		detail.Summary.Name,
		detail.Summary.MarketplaceName,
		detail.MarketplaceRoot,
		marketplacePath,
		root,
		plugin,
		manifest,
	)
	read.Summary.ID = detail.Summary.ID
	read.Summary.Installed = true
	read.Summary.Enabled = enabled
	read.Summary.LocalVersion = stringPtrIfNotEmpty(version)
	read.Summary.InstalledPath = store.CachedPluginPath(detail.Summary.ID, &version)
	read.Summary.Interface = pluginInterfaceWithMarketplaceCategory(read.Summary.Interface, marketplaceCategory)
	read.Summary.Source = clonePluginSource(detail.Summary.Source)
	read.MarketplacePath = detail.MarketplacePath
	read.MarketplaceRoot = detail.MarketplaceRoot
	read.materializedRoot = root
	read.OnboardingSkill = onboardingSkillForDetail(read)
	read.manifestFallback = append([]byte(nil), detail.manifestFallback...)
	return &read, nil
}

func remotePluginInstallRequiredDescription(source *PluginSource) string {
	if source == nil {
		return "This is a cross-repo plugin. Install it to view more detailed information. The source of the plugin is ."
	}
	kind := strings.ToLower(strings.TrimSpace(source.Type))
	if kind == "npm" {
		parts := []string{}
		if packageName := strings.TrimSpace(source.Package); packageName != "" {
			parts = append(parts, packageName)
		}
		if source.Version != nil && strings.TrimSpace(*source.Version) != "" {
			parts = append(parts, fmt.Sprintf("version `%s`", strings.TrimSpace(*source.Version)))
		}
		if source.Registry != nil && strings.TrimSpace(*source.Registry) != "" {
			parts = append(parts, fmt.Sprintf("registry `%s`", strings.TrimSpace(*source.Registry)))
		}
		return "This is an npm plugin. Install it to view more detailed information. The source of the plugin is " + strings.Join(parts, ", ") + "."
	}
	parts := []string{}
	if url := strings.TrimSpace(source.URL); url != "" {
		parts = append(parts, url)
	}
	if path := strings.TrimSpace(source.Path); path != "" {
		parts = append(parts, fmt.Sprintf("path `%s`", path))
	}
	if source.RefName != nil && strings.TrimSpace(*source.RefName) != "" {
		parts = append(parts, fmt.Sprintf("ref `%s`", strings.TrimSpace(*source.RefName)))
	}
	if source.SHA != nil && strings.TrimSpace(*source.SHA) != "" {
		parts = append(parts, fmt.Sprintf("sha `%s`", strings.TrimSpace(*source.SHA)))
	}
	return "This is a cross-repo plugin. Install it to view more detailed information. The source of the plugin is " + strings.Join(parts, ", ") + "."
}

func (s *PluginService) ReadSkill(params *PluginSkillReadParams) (*PluginSkillReadResponse, error) {
	if params == nil {
		params = &PluginSkillReadParams{}
	}
	normalized := *params
	normalized.RemoteMarketplaceName = strings.TrimSpace(normalized.RemoteMarketplaceName)
	normalized.RemotePluginID = strings.TrimSpace(normalized.RemotePluginID)
	normalized.SkillName = strings.TrimSpace(normalized.SkillName)
	if normalized.RemotePluginID == "" || normalized.SkillName == "" {
		return nil, fmt.Errorf("%w: remotePluginId and skillName are required", ErrInvalidPluginRequest)
	}
	if contents, ok, err := s.readInstalledPluginSkill(&normalized); err != nil {
		return nil, err
	} else if ok {
		return &PluginSkillReadResponse{Contents: &contents, Markdown: contents}, nil
	}
	contents := "# " + normalized.SkillName + "\n"
	return &PluginSkillReadResponse{Contents: &contents, Markdown: contents}, nil
}

func (s *PluginService) readInstalledPluginSkill(params *PluginSkillReadParams) (string, bool, error) {
	if s == nil || params == nil {
		return "", false, nil
	}
	s.mu.Lock()
	storedDetails := make([]PluginDetail, 0, len(s.plugins))
	for _, detail := range s.plugins {
		storedDetails = append(storedDetails, cloneDetail(detail))
	}
	hasLocal := s.hasLocalMarketplaceProviderLocked()
	marketplaces := s.marketplaceListLocked()
	target := s.targetCuratedMarketplace
	policy := s.activationPolicy
	marketplacePolicy := s.marketplacePolicy
	s.mu.Unlock()
	loadedDetails, _ := loadMarketplacePlugins(marketplaces, s.manifests)
	merged := mergePluginDetails(storedDetails, loadedDetails, policy)
	if hasLocal {
		merged = filterPluginDetailsByMarketplacePolicy(merged, marketplaces, marketplacePolicy)
	} else {
		merged = storedDetails
	}
	details := merged
	for _, detail := range routePluginDetails(details, target) {
		if !pluginDetailMatchesSkillRead(&detail, params) {
			continue
		}
		root := pluginRootForSkillRead(&detail)
		if root != "" {
			if contents, ok := readPluginSkillFile(root, params.SkillName); ok {
				return contents, true, nil
			}
		}
		if !pluginDetailNeedsMarketplaceMaterialization(&detail) {
			continue
		}
		materialized, err := s.materializeMarketplacePluginDetail(&detail)
		if err != nil {
			return "", false, err
		}
		root = pluginRootForSkillRead(materialized)
		if root == "" {
			continue
		}
		if contents, ok := readPluginSkillFile(root, params.SkillName); ok {
			return contents, true, nil
		}
	}
	return "", false, nil
}

func pluginDetailMatchesSkillRead(detail *PluginDetail, params *PluginSkillReadParams) bool {
	if detail == nil || params == nil {
		return false
	}
	marketplace := strings.TrimSpace(params.RemoteMarketplaceName)
	if marketplace != "" && detail.Summary.MarketplaceName != marketplace {
		return false
	}
	remoteID := strings.TrimSpace(params.RemotePluginID)
	if remoteID == "" {
		return false
	}
	if detail.Summary.RemotePluginID == remoteID || detail.Summary.ID == remoteID {
		return true
	}
	return marketplace != "" && detail.Summary.Name == remoteID
}

func pluginRootForSkillRead(detail *PluginDetail) string {
	if detail == nil {
		return ""
	}
	if root := pluginRootFromManifestPath(detail.ManifestPath); root != "" {
		return root
	}
	sourcePath := strings.TrimSpace(detail.Summary.Source.Path)
	if sourcePath == "" {
		return ""
	}
	if detail.Summary.Source.Type == "local" || filepath.IsAbs(sourcePath) {
		return filepath.Clean(sourcePath)
	}
	return ""
}

func pluginExecutionRoot(detail *PluginDetail) string {
	if detail == nil {
		return ""
	}
	if root := pluginRootFromManifestPath(detail.ManifestPath); root != "" {
		return root
	}
	sourcePath := strings.TrimSpace(detail.Summary.Source.Path)
	if sourcePath != "" && (detail.Summary.Source.Type == "local" || filepath.IsAbs(sourcePath)) {
		return filepath.Clean(sourcePath)
	}
	return strings.TrimSpace(detail.MarketplaceRoot)
}

func readPluginSkillFile(pluginRoot string, skillName string) (string, bool) {
	pluginRoot = strings.TrimSpace(pluginRoot)
	skillName = strings.TrimSpace(skillName)
	if pluginRoot == "" || skillName == "" {
		return "", false
	}
	skillsRoot := filepath.Join(pluginRoot, "skills")
	candidates := []string{
		filepath.Join(skillsRoot, skillName, "SKILL.md"),
		filepath.Join(skillsRoot, "SKILL.md"),
	}
	for _, candidate := range candidates {
		if contents, ok := readPluginSkillCandidate(candidate, skillName); ok {
			return contents, true
		}
	}
	var found string
	_ = filepath.WalkDir(skillsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return err
		}
		if d.IsDir() {
			if path != skillsRoot && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "SKILL.md" {
			return nil
		}
		if contents, ok := readPluginSkillCandidate(path, skillName); ok {
			found = contents
			return filepath.SkipAll
		}
		return nil
	})
	return found, found != ""
}

func readPluginSkillCandidate(path string, skillName string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	if filepath.Base(filepath.Dir(path)) == skillName || pluginSkillFrontmatterName(string(data)) == skillName {
		return string(data), true
	}
	return "", false
}

func pluginSkillFrontmatterName(contents string) string {
	contents = strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(contents, "\ufeff"), "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(contents, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			return ""
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "name" {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}

func (s *PluginService) EnabledHookSources() []HookSource {
	if s == nil {
		return nil
	}
	details := s.enabledPluginDetailsSnapshot()
	details = s.materializePluginDetailsBestEffort(details)
	sources := make([]HookSource, 0, len(details))
	for _, detail := range details {
		pluginRoot := pluginExecutionRoot(&detail)
		if pluginRoot == "" {
			continue
		}
		if detail.Hooks != nil && len(detail.Hooks) == 0 {
			continue
		}
		if detail.Summary.ID == "" {
			continue
		}
		declared, explicit := declaredPluginHookSources(pluginRoot)
		if !explicit {
			// No manifest declaration: the conventional bundle stays in charge.
			declared = []HookSource{{
				SourcePath:         filepath.Join(pluginRoot, "hooks", "hooks.json"),
				SourceRelativePath: filepath.ToSlash(filepath.Join("hooks", "hooks.json")),
			}}
		}
		for _, source := range declared {
			source.PluginID = detail.Summary.ID
			source.PluginRoot = pluginRoot
			source.PluginDataRoot = filepath.Join(pluginRoot, "data")
			sources = append(sources, source)
		}
	}
	sort.SliceStable(sources, func(i int, j int) bool {
		if sources[i].PluginID != sources[j].PluginID {
			return sources[i].PluginID < sources[j].PluginID
		}
		return sources[i].SourceRelativePath < sources[j].SourceRelativePath
	})
	return sources
}

// declaredPluginHookSources reads the plugin manifest and returns the hook
// sources it declares (Rust #65316). explicit is false when the manifest has no
// `hooks` field, which leaves the conventional hooks/hooks.json discovery in
// charge; an explicit declaration owns the result, so a path that escapes the
// plugin root is dropped rather than replaced by the conventional bundle
// (Rust's resource mapping refuses such a manifest).
func declaredPluginHookSources(pluginRoot string) ([]HookSource, bool) {
	pluginRoot = strings.TrimSpace(pluginRoot)
	if pluginRoot == "" {
		return nil, false
	}
	manifest, err := loadPluginManifest(pluginRoot)
	if err != nil || manifest == nil {
		return nil, false
	}
	hooks := manifest.Manifest
	if !hooks.hooksDeclared {
		return nil, false
	}
	sources := make([]HookSource, 0, len(hooks.hookPaths)+1)
	for _, declaredPath := range hooks.hookPaths {
		resolved := resolvePluginHookPath(pluginRoot, declaredPath)
		if resolved == "" {
			continue
		}
		relative, ok := pluginRelativeHookPath(pluginRoot, resolved)
		if !ok {
			continue
		}
		sources = append(sources, HookSource{SourcePath: resolved, SourceRelativePath: relative})
	}
	if len(hooks.inlineHooks) > 0 {
		inline := make([][]byte, 0, len(hooks.inlineHooks))
		for _, raw := range hooks.inlineHooks {
			inline = append(inline, append([]byte(nil), raw...))
		}
		relative, ok := pluginRelativeHookPath(pluginRoot, manifest.Path)
		if !ok {
			relative = filepath.ToSlash(filepath.Base(manifest.Path))
		}
		sources = append(sources, HookSource{SourcePath: manifest.Path, SourceRelativePath: relative, InlineHooks: inline})
	}
	return sources, true
}

func resolvePluginHookPath(pluginRoot string, declared string) string {
	declared = strings.TrimSpace(declared)
	// A hook path is relative to the plugin root. Rooted spellings are refused on
	// every host, not only where filepath.IsAbs recognizes them, so a POSIX-rooted
	// path in a manifest cannot become an in-root file on Windows.
	if declared == "" || filepath.IsAbs(declared) || path.IsAbs(declared) ||
		filepath.VolumeName(declared) != "" || strings.HasPrefix(declared, `\\`) {
		return ""
	}
	resolved := filepath.Join(pluginRoot, filepath.FromSlash(declared))
	if !pathWithinRoot(pluginRoot, resolved) {
		return ""
	}
	return filepath.Clean(resolved)
}

func pluginRelativeHookPath(pluginRoot string, target string) (string, bool) {
	relative, err := filepath.Rel(pluginRoot, target)
	if err != nil {
		return "", false
	}
	relative = filepath.ToSlash(relative)
	if relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
		return "", false
	}
	return relative, true
}

// pluginRootUsesAgentPluginManifest reports whether the plugin at pluginRoot is
// an Agent Plugins v1 plugin. Rust models those roots with
// SkillDiscoveryMode::DirectChildren and bounds their skill prompts.
func pluginRootUsesAgentPluginManifest(pluginRoot string) bool {
	data, err := os.ReadFile(filepath.Join(strings.TrimSpace(pluginRoot), AgentPluginManifestRelativePath))
	if err != nil {
		return false
	}
	status, err := AgentPluginSchemaStatusForContents(data)
	return err == nil && status == AgentPluginSchemaSupported
}

func (s *PluginService) EnabledSkillRoots() []EnabledSkillRoot {
	if s == nil {
		return nil
	}
	details := s.enabledPluginDetailsSnapshot()
	details = s.materializePluginDetailsBestEffort(details)
	roots := make([]EnabledSkillRoot, 0, len(details))
	for _, detail := range details {
		if !detail.Summary.HasSkills && len(detail.Skills) == 0 {
			continue
		}
		pluginRoot := pluginExecutionRoot(&detail)
		if pluginRoot == "" || detail.Summary.ID == "" {
			continue
		}
		roots = append(roots, EnabledSkillRoot{
			PluginID:        detail.Summary.ID,
			RemotePluginID:  detail.Summary.RemotePluginID,
			PluginNamespace: firstNonEmpty(detail.Summary.Name, detail.Summary.ID),
			AgentPlugin:     pluginRootUsesAgentPluginManifest(pluginRoot),
			Root:            filepath.Join(pluginRoot, "skills"),
		})
	}
	sort.SliceStable(roots, func(i int, j int) bool {
		return roots[i].PluginID < roots[j].PluginID
	})
	return roots
}

// PluginInstallOutcome is the structured result of a plugin install performed
// through the shared manager gate (Rust #42114).
type PluginInstallOutcome struct {
	Response                *PluginInstallResponse
	Detail                  *PluginDetail
	EffectivePluginsChanged bool
}

// PluginUninstallOutcome is the structured result of a plugin uninstall.
type PluginUninstallOutcome struct {
	Response                *PluginUninstallResponse
	Detail                  *PluginDetail
	EffectivePluginsChanged bool
	CacheRemovalError       error
}

func (s *PluginService) detailByID(pluginID string) *PluginDetail {
	pluginID = strings.TrimSpace(pluginID)
	if s == nil || pluginID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	detail, ok := s.plugins[pluginID]
	if !ok {
		return nil
	}
	cloned := cloneDetail(detail)
	return &cloned
}

// InstallWithOutcome holds the installed-plugin cache mutation gate while the
// install mutates the cache and configuration, then returns the staged outcome
// for the caller's analytics and runtime refresh work (Rust #42114).
func (s *PluginService) InstallWithOutcome(params *PluginInstallParams) (*PluginInstallOutcome, error) {
	release := AcquireRemoteInstalledPluginCacheMutation(s.CodexHome())
	defer release()
	response, err := s.Install(params)
	if err != nil {
		return nil, err
	}
	outcome := &PluginInstallOutcome{Response: response, EffectivePluginsChanged: true}
	if response != nil {
		outcome.Detail = s.detailByID(response.PluginID)
	}
	// Rust #62610: a known install event invalidates the recommendation
	// catalog for this plugin service scope so the next lookup refetches it.
	s.invalidateCurrentRecommendations()
	return outcome, nil
}

// installDetailIntoStore materializes a marketplace/local plugin into the
// persistent plugin store, mirroring Rust's install_resolved_plugin (#70386).
// Remote-source installs are first materialized into the runtime marketplace
// root so the store receives a complete, versioned tree.
func (s *PluginService) installDetailIntoStore(detail *PluginDetail) error {
	if s == nil || detail == nil {
		return nil
	}
	codexHome := s.CodexHome()
	if strings.TrimSpace(codexHome) == "" {
		return nil
	}
	store, err := NewPluginStore(codexHome)
	if err != nil {
		return err
	}
	pluginIDValue, err := ParsePluginId(detail.Summary.ID)
	if err != nil || pluginIDValue == nil {
		return fmt.Errorf("%w: invalid plugin id %q", ErrInvalidPluginRequest, detail.Summary.ID)
	}
	sourceRoot := strings.TrimSpace(detail.materializedRoot)
	if sourceRoot == "" {
		sourceRoot = pluginRootFromManifestPath(detail.ManifestPath)
	}
	if sourceRoot == "" {
		sourceRoot = strings.TrimSpace(detail.Summary.Source.Path)
	}
	if sourceRoot == "" {
		// In-memory catalog entries (tests and synthetic remote placeholders) can
		// carry no filesystem source. Keep them usable without changing the
		// persisted store path for real marketplace installs.
		return nil
	}
	// Rust #70386: marketplace entry metadata is used as the fallback manifest
	// whenever it carries metadata, for local and remote sources alike.
	fallback := detail.manifestFallback
	version := ""
	if isOpenAICuratedMarketplaceName(detail.Summary.MarketplaceName) {
		sha, shaErr := readCuratedPluginsSha(codexHome)
		if shaErr != nil {
			return shaErr
		}
		version = curatedPluginCacheVersion(sha)
	}
	var result *PluginInstallResult
	if version != "" {
		result, err = store.InstallWithVersionAndFallbackManifest(sourceRoot, pluginIDValue, version, fallback)
	} else {
		result, err = store.InstallWithFallbackManifest(sourceRoot, pluginIDValue, fallback)
	}
	if err != nil {
		return err
	}
	if result != nil {
		detail.Summary.LocalVersion = stringPtrIfNotEmpty(result.PluginVersion)
		detail.Summary.InstalledPath = store.CachedPluginPath(detail.Summary.ID, stringPtrIfNotEmpty(result.PluginVersion))
	}
	return nil
}

// readCuratedPluginsSha mirrors Rust startup_sync::read_curated_plugins_sha: the
// curated marketplace cache version comes from <codexHome>/.tmp/plugins.sha.
func readCuratedPluginsSha(codexHome string) (string, error) {
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return "", fmt.Errorf("local curated marketplace sha is not available")
	}
	data, err := os.ReadFile(filepath.Join(codexHome, ".tmp", "plugins.sha"))
	if err != nil {
		return "", fmt.Errorf("local curated marketplace sha is not available")
	}
	sha := strings.TrimSpace(string(data))
	if sha == "" {
		return "", fmt.Errorf("local curated marketplace sha is not available")
	}
	return sha, nil
}

// curatedPluginCacheVersion mirrors Rust loader::curated_plugin_cache_version:
// a full 40-character hexadecimal Git SHA is shortened to its 8-character
// prefix, and any other version is kept verbatim.
func curatedPluginCacheVersion(version string) string {
	version = strings.TrimSpace(version)
	if len(version) != 40 {
		return version
	}
	for _, ch := range version {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return version
		}
	}
	return version[:8]
}

func removeStoreMarketplacePlugins(store *PluginStore, marketplaceName string) error {
	if store == nil || strings.TrimSpace(marketplaceName) == "" {
		return nil
	}
	entries, err := os.ReadDir(store.Root())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() != marketplaceName {
			continue
		}
		marketRoot := filepath.Join(store.Root(), entry.Name())
		plugins, readErr := os.ReadDir(marketRoot)
		if readErr != nil {
			return readErr
		}
		for _, plugin := range plugins {
			if plugin.IsDir() {
				if err := os.RemoveAll(filepath.Join(marketRoot, plugin.Name())); err != nil {
					return err
				}
			}
		}
		if err := os.Remove(marketRoot); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *PluginService) Install(params *PluginInstallParams) (*PluginInstallResponse, error) {
	if params == nil {
		params = &PluginInstallParams{}
	}
	id := strings.TrimSpace(params.PluginID)
	if id == "" {
		if strings.TrimSpace(params.PluginName) == "" {
			return nil, fmt.Errorf("%w: plugin id or plugin name is required", ErrInvalidPluginRequest)
		}
		localSource := strings.TrimSpace(params.MarketplaceName) != "" || strings.TrimSpace(params.MarketplacePath) != ""
		remoteSource := strings.TrimSpace(params.RemoteMarketplaceName) != ""
		if localSource == remoteSource {
			return nil, fmt.Errorf("%w: plugin/install requires exactly one of marketplacePath or remoteMarketplaceName", ErrInvalidPluginRequest)
		}
		if remoteSource {
			id = pluginID(params.PluginName, params.RemoteMarketplaceName)
		} else {
			id = pluginID(params.PluginName, params.MarketplaceName)
		}
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: plugin id or plugin name is required", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	if detail, ok := s.plugins[id]; ok {
		if !s.pluginEligibleForRuntimeLocked(detail) {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: plugin %q is not available for the active authentication mode", ErrInvalidPluginRequest, id)
		}
		if err := s.validatePluginInstallPolicyLocked(detail); err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: %v", ErrInvalidPluginRequest, err)
		}
		configPath := s.marketplaceConfigPath
		s.mu.Unlock()
		if detail.Summary.InstallPolicy == InstallBlocked {
			return nil, fmt.Errorf("%w: plugin %q is not available for install", ErrInvalidPluginRequest, id)
		}
		if pluginDetailNeedsMarketplaceMaterialization(&detail) {
			materialized, err := s.materializeMarketplacePluginDetail(&detail)
			if err != nil {
				return nil, err
			}
			detail = *materialized
			if detail.Summary.InstallPolicy == InstallBlocked {
				return nil, fmt.Errorf("%w: plugin %q is not available for install", ErrInvalidPluginRequest, detail.Summary.ID)
			}
		}
		detail.Summary.ID = firstNonEmpty(detail.Summary.ID, id)
		detail.Summary.Installed = true
		detail.Summary.Enabled = true
		if err := s.installDetailIntoStore(&detail); err != nil {
			return nil, err
		}
		if err := recordInstalledPluginConfig(configPath, &detail); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if id != detail.Summary.ID {
			delete(s.plugins, id)
		}
		s.plugins[detail.Summary.ID] = detail
		s.mu.Unlock()
		s.syncConfiguredPluginStatesFromConfig()
		return &PluginInstallResponse{PluginID: detail.Summary.ID, AuthPolicy: detail.Summary.AuthPolicy, AppsNeedingAuth: appsNeedingAuthForInstall(&detail)}, nil
	}
	marketplaces := s.runtimeLocalMarketplaceListLocked()
	target := s.targetCuratedMarketplace
	s.mu.Unlock()
	loadedDetails, _ := loadMarketplacePlugins(marketplaces, s.manifests)
	for _, detail := range routePluginDetails(loadedDetails, target) {
		if !pluginInstallRequestMatchesDetail(params, id, &detail) {
			continue
		}
		materialized, err := s.materializeMarketplacePluginDetail(&detail)
		if err != nil {
			return nil, err
		}
		detail = *materialized
		if detail.Summary.InstallPolicy == InstallBlocked {
			return nil, fmt.Errorf("%w: plugin %q is not available for install", ErrInvalidPluginRequest, detail.Summary.ID)
		}
		detail.Summary.Installed = true
		detail.Summary.Enabled = true
		if detail.Summary.ID == "" {
			detail.Summary.ID = pluginID(detail.Summary.Name, detail.Summary.MarketplaceName)
		}
		if err := s.installDetailIntoStore(&detail); err != nil {
			return nil, err
		}
		s.mu.Lock()
		configPath := s.marketplaceConfigPath
		s.mu.Unlock()
		if err := recordInstalledPluginConfig(configPath, &detail); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.plugins[detail.Summary.ID] = cloneDetail(detail)
		s.mu.Unlock()
		s.syncConfiguredPluginStatesFromConfig()
		return &PluginInstallResponse{PluginID: detail.Summary.ID, AuthPolicy: detail.Summary.AuthPolicy, AppsNeedingAuth: appsNeedingAuthForInstall(&detail)}, nil
	}
	return nil, fmt.Errorf("%w: plugin %q not found", ErrInvalidPluginRequest, id)
}

// HydrateRecommendedPluginMetadata mirrors Rust #39143: fetch the selected
// recommended plugin's details before presenting an install request, using
// them to verify availability and populate connector metadata. It returns
// (detail, true) when the plugin is available, (nil, false) when the plugin is
// no longer available, and an error when its metadata cannot be verified.
func (s *PluginService) HydrateRecommendedPluginMetadata(remotePluginID string) (*PluginDetail, bool, error) {
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return nil, false, fmt.Errorf("%w: remote plugin id is required", ErrInvalidPluginRequest)
	}
	if s == nil {
		return nil, false, fmt.Errorf("%w: plugin service is nil", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	var found *PluginDetail
	for _, detail := range s.plugins {
		if strings.TrimSpace(detail.Summary.RemotePluginID) == remotePluginID ||
			strings.TrimSpace(detail.Summary.ID) == remotePluginID ||
			strings.TrimSpace(detail.Summary.Name) == remotePluginID {
			copyDetail := cloneDetail(detail)
			found = &copyDetail
			break
		}
	}
	if found != nil {
		if err := s.validatePluginInstallPolicyLocked(*found); err != nil {
			s.mu.Unlock()
			return nil, false, nil
		}
		s.mu.Unlock()
		materialized, err := s.materializeMarketplacePluginDetail(found)
		if err != nil {
			return nil, false, err
		}
		if materialized == nil || materialized.Summary.InstallPolicy == InstallBlocked {
			return nil, false, nil
		}
		return materialized, true, nil
	}
	marketplaces := s.runtimeLocalMarketplaceListLocked()
	target := s.targetCuratedMarketplace
	s.mu.Unlock()
	loadedDetails, _ := loadMarketplacePlugins(marketplaces, s.manifests)
	for _, detail := range routePluginDetails(loadedDetails, target) {
		if strings.TrimSpace(detail.Summary.RemotePluginID) != remotePluginID &&
			strings.TrimSpace(detail.Summary.ID) != remotePluginID &&
			strings.TrimSpace(detail.Summary.Name) != remotePluginID {
			continue
		}
		materialized, err := s.materializeMarketplacePluginDetail(&detail)
		if err != nil {
			return nil, false, err
		}
		if materialized == nil {
			return nil, false, nil
		}
		if materialized.Summary.InstallPolicy == InstallBlocked {
			return nil, false, nil
		}
		return materialized, true, nil
	}
	return nil, false, nil
}

// readPluginManifestForRootCached is readPluginManifestForRoot through the
// service's shared manifest cache (Rust #49099). The store-owned path is
// identical; the service has no plugin store in scope.
func (s *PluginService) readPluginManifestForRootCached(pluginRoot string) *pluginManifestFile {
	cache := disabledManifestCache()
	if s != nil {
		cache = s.manifests
	}
	return readPluginManifestForRoot(pluginRoot, cache)
}

func (s *PluginService) materializeMarketplacePluginDetail(detail *PluginDetail) (*PluginDetail, error) {
	return s.materializeMarketplacePluginDetailWithOptions(detail, false)
}

func (s *PluginService) materializeMarketplacePluginDetailForUpgrade(detail *PluginDetail) (*PluginDetail, error) {
	return s.materializeMarketplacePluginDetailWithOptions(detail, true)
}

// reloadMarketplacePluginDetailAfterRefresh rebuilds the catalog entry from the
// tree that the version refresh just activated. Clearing the cached manifest
// path forces the normal materialization path to re-read version, description,
// and skills instead of cloning stale metadata.
func (s *PluginService) reloadMarketplacePluginDetailAfterRefresh(detail *PluginDetail) (*PluginDetail, error) {
	if detail == nil {
		return nil, fmt.Errorf("%w: plugin detail is required", ErrInvalidPluginRequest)
	}
	reload := cloneDetail(*detail)
	reload.ManifestPath = ""
	return s.materializeMarketplacePluginDetail(&reload)
}

func (s *PluginService) materializeMarketplacePluginDetailWithOptions(detail *PluginDetail, force bool) (*PluginDetail, error) {
	if detail == nil {
		return nil, fmt.Errorf("%w: plugin detail is required", ErrInvalidPluginRequest)
	}
	if !pluginDetailNeedsMarketplaceMaterialization(detail) {
		cloned := cloneDetail(*detail)
		return &cloned, nil
	}
	// Installed Git/NPM sources live in the plugin store; the runtime cache
	// under .tmp/marketplaces is only a staging/materialization convenience.
	if !force && strings.TrimSpace(s.CodexHome()) != "" {
		if store, err := NewPluginStore(s.CodexHome()); err == nil && store != nil {
			if pid, parseErr := ParsePluginId(detail.Summary.ID); parseErr == nil && pid != nil {
				if version, ok := store.ActivePluginVersion(pid); ok && version != "" {
					root := store.PluginRoot(pid, version)
					if manifest := s.readPluginManifestForRootCached(root); manifest != nil {
						marketplaceCategory := ""
						if detail.Summary.Interface != nil {
							marketplaceCategory = strings.TrimSpace(detail.Summary.Interface.Category)
						}
						materialized := marketplacePluginDetailFromManifest(
							detail.Summary.Name,
							detail.Summary.MarketplaceName,
							detail.MarketplaceRoot,
							firstNonEmptyStringPointer(detail.MarketplacePath),
							root,
							marketplaceManifestPlugin{Name: detail.Summary.Name},
							manifest,
						)
						materialized.Summary.ID = detail.Summary.ID
						materialized.Summary.Source = clonePluginSource(detail.Summary.Source)
						materialized.Summary.Installed = detail.Summary.Installed
						materialized.Summary.Enabled = detail.Summary.Enabled
						materialized.Summary.LocalVersion = stringPtrIfNotEmpty(version)
						materialized.Summary.InstalledPath = store.CachedPluginPath(detail.Summary.ID, &version)
						materialized.Summary.Interface = pluginInterfaceWithMarketplaceCategory(materialized.Summary.Interface, marketplaceCategory)
						materialized.MarketplaceRoot = detail.MarketplaceRoot
						materialized.MarketplacePath = detail.MarketplacePath
						materialized.materializedRoot = root
						materialized.manifestFallback = append([]byte(nil), detail.manifestFallback...)
						return &materialized, nil
					}
				}
			}
		}
	}
	source, pluginSubdir, err := parsedMarketplacePluginSource(&detail.Summary.Source)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	installRoot := s.marketplaceInstallRoot
	materializer := s.marketplacePluginMaterializer
	s.mu.Unlock()
	if materializer == nil {
		return nil, fmt.Errorf("%w: marketplace plugin materializer is not configured", ErrInvalidPluginRequest)
	}
	destination := marketplacePluginInstallDestination(installRoot, detail.Summary.MarketplaceName, detail.Summary.Name)
	pluginSubdir = marketplacePluginSubdirForMaterialization(pluginSubdir, destination)
	pluginRoot := materializedMarketplacePluginRoot(destination, pluginSubdir)
	plugin := marketplaceManifestPlugin{
		Name:         detail.Summary.Name,
		Source:       marketplacePluginSourceFromSummary(&detail.Summary.Source, pluginSubdir),
		Interface:    clonePluginInterfacePtr(detail.Summary.Interface),
		Keywords:     append([]string(nil), detail.Summary.Keywords...),
		Apps:         cloneAppSummaries(detail.Apps),
		AppTemplates: cloneAppTemplateSummaries(detail.AppTemplates),
	}
	detailFromManifest := func(manifest *pluginManifestFile) PluginDetail {
		marketplacePath := ""
		if detail.MarketplacePath != nil {
			marketplacePath = *detail.MarketplacePath
		}
		materialized := marketplacePluginDetailFromManifest(
			detail.Summary.Name,
			detail.Summary.MarketplaceName,
			detail.MarketplaceRoot,
			marketplacePath,
			pluginRoot,
			plugin,
			manifest,
		)
		materialized.materializedRoot = pluginRoot
		materialized.Summary.Source = clonePluginSource(detail.Summary.Source)
		materialized.manifestFallback = append([]byte(nil), detail.manifestFallback...)
		return materialized
	}
	if !force {
		if manifest := s.readPluginManifestForRootCached(pluginRoot); manifest != nil {
			materialized := detailFromManifest(manifest)
			return &materialized, nil
		}
	}
	if force {
		if err := os.RemoveAll(destination); err != nil {
			return nil, fmt.Errorf("failed to refresh materialized marketplace plugin %s: %w", destination, err)
		}
	}
	if err := materializer.MaterializeMarketplacePlugin(source, destination); err != nil {
		return nil, err
	}
	manifest := s.readPluginManifestForRootCached(pluginRoot)
	if manifest == nil {
		return nil, fmt.Errorf("%w: materialized marketplace plugin %q has no supported plugin manifest", ErrInvalidPluginRequest, detail.Summary.ID)
	}
	materialized := detailFromManifest(manifest)
	return &materialized, nil
}

func parsedMarketplacePluginSource(source *PluginSource) (*ParsedMarketplaceSource, string, error) {
	if source == nil {
		return nil, "", fmt.Errorf("%w: marketplace plugin source is required", ErrInvalidPluginRequest)
	}
	sourceType := strings.TrimSpace(source.Type)
	if sourceType == "" || sourceType == "local" {
		return nil, "", fmt.Errorf("%w: marketplace plugin source must be remote", ErrInvalidPluginRequest)
	}
	refName := cloneStringPtr(source.RefName)
	if refName == nil {
		refName = cloneStringPtr(source.SHA)
	}
	parsed, err := ParseMarketplaceSource(source.URL, refName)
	// Typed plugin Git sources can use a local Git URL (Rust #61129).
	// Keep the separate marketplace CLI shorthand parser unchanged.
	if strings.HasPrefix(strings.TrimSpace(source.URL), "file://") {
		parsed = &ParsedMarketplaceSource{Kind: MarketplaceSourceGit, URL: strings.TrimSpace(source.URL), RefName: refName}
		err = nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: invalid marketplace plugin source: %v", ErrInvalidPluginRequest, err)
	}
	if parsed.Kind != MarketplaceSourceGit {
		return nil, "", fmt.Errorf("%w: marketplace plugin source %q is not supported", ErrInvalidPluginRequest, sourceType)
	}
	return parsed, strings.TrimSpace(source.Path), nil
}

func marketplacePluginSourceFromSummary(source *PluginSource, pluginSubdir string) marketplacePluginSource {
	if source == nil {
		return marketplacePluginSource{}
	}
	return marketplacePluginSource{
		Source:   strings.TrimSpace(source.Type),
		URL:      strings.TrimSpace(source.URL),
		Ref:      cloneStringPtr(source.RefName),
		SHA:      cloneStringPtr(source.SHA),
		Path:     strings.TrimSpace(pluginSubdir),
		Package:  strings.TrimSpace(source.Package),
		Version:  cloneStringPtr(source.Version),
		Registry: cloneStringPtr(source.Registry),
	}
}

func marketplacePluginInstallDestination(installRoot string, marketplaceName string, pluginName string) string {
	return filepath.Join(
		strings.TrimSpace(installRoot),
		InstalledMarketplacePluginsDir,
		sanitize(marketplaceName),
		sanitize(pluginName),
	)
}

func materializedMarketplacePluginRoot(destination string, pluginSubdir string) string {
	pluginSubdir = strings.TrimSpace(pluginSubdir)
	if pluginSubdir == "" {
		return filepath.Clean(destination)
	}
	return resolveMarketplacePluginPath(destination, pluginSubdir)
}

func marketplacePluginSubdirForMaterialization(pluginSubdir string, destination string) string {
	pluginSubdir = strings.TrimSpace(pluginSubdir)
	if pluginSubdir == "" || !filepath.IsAbs(pluginSubdir) {
		return pluginSubdir
	}
	destination = filepath.Clean(strings.TrimSpace(destination))
	pluginRoot := filepath.Clean(pluginSubdir)
	rel, err := filepath.Rel(destination, pluginRoot)
	if err != nil || rel == "" || filepath.IsAbs(rel) {
		return pluginSubdir
	}
	if rel == "." {
		return ""
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return pluginSubdir
	}
	return rel
}

// UninstallWithOutcome holds the installed-plugin cache mutation gate while
// the uninstall mutates the cache and configuration (Rust #42114).
func (s *PluginService) UninstallWithOutcome(params *PluginUninstallParams) (*PluginUninstallOutcome, error) {
	pluginID := ""
	if params != nil {
		pluginID = strings.TrimSpace(params.PluginID)
	}
	detail := s.detailByID(pluginID)
	release := AcquireRemoteInstalledPluginCacheMutation(s.CodexHome())
	defer release()
	response, err := s.Uninstall(params)
	if err != nil {
		return nil, err
	}
	// Rust #62610: uninstalling changes the installed inventory that the
	// endpoint filters recommendations against.
	s.invalidateCurrentRecommendations()
	return &PluginUninstallOutcome{
		Response:                response,
		Detail:                  detail,
		EffectivePluginsChanged: true,
	}, nil
}

func (s *PluginService) Uninstall(params *PluginUninstallParams) (*PluginUninstallResponse, error) {
	if params == nil {
		params = &PluginUninstallParams{}
	}
	pluginID := strings.TrimSpace(params.PluginID)
	if pluginID == "" {
		return nil, fmt.Errorf("%w: pluginId is required", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	configPath := s.marketplaceConfigPath
	installRoot := s.marketplaceInstallRoot
	detail, detailOK := s.plugins[pluginID]
	materializedRoot := ""
	if detailOK {
		materializedRoot = materializedMarketplacePluginDestinationForUninstall(installRoot, &detail)
	}
	s.mu.Unlock()
	if err := removeInstalledPluginConfig(configPath, pluginID); err != nil {
		return nil, err
	}
	if parsed, parseErr := ParsePluginId(pluginID); parseErr == nil && parsed != nil {
		if store, storeErr := NewPluginStore(s.CodexHome()); storeErr == nil && store != nil {
			if err := store.Uninstall(parsed); err != nil {
				return nil, err
			}
		}
	}
	if materializedRoot != "" {
		if err := os.RemoveAll(materializedRoot); err != nil {
			return nil, err
		}
	}
	s.syncConfiguredPluginStatesFromConfig()
	s.mu.Lock()
	defer s.mu.Unlock()
	if detail, ok := s.plugins[pluginID]; ok {
		detail.Summary.Installed = false
		detail.Summary.Enabled = false
		detail.Summary.LocalVersion = nil
		detail.Summary.InstalledPath = nil
		s.plugins[pluginID] = detail
	}
	return &PluginUninstallResponse{}, nil
}

func materializedMarketplacePluginDestinationForUninstall(installRoot string, detail *PluginDetail) string {
	if detail == nil {
		return ""
	}
	sourceType := strings.TrimSpace(detail.Summary.Source.Type)
	if sourceType == "" || sourceType == "local" {
		return ""
	}
	marketplaceName := strings.TrimSpace(detail.Summary.MarketplaceName)
	pluginName := strings.TrimSpace(detail.Summary.Name)
	if strings.TrimSpace(installRoot) == "" || marketplaceName == "" || pluginName == "" {
		return ""
	}
	return marketplacePluginInstallDestination(installRoot, marketplaceName, pluginName)
}

func appsNeedingAuthForInstall(detail *PluginDetail) []AppSummary {
	if detail == nil || detail.Summary.AuthPolicy != AuthOnInstall {
		return []AppSummary{}
	}
	return cloneAppSummaries(detail.Apps)
}

func (s *PluginService) SaveShare(params *PluginShareSaveParams) (*PluginShareSaveResponse, error) {
	if params == nil {
		params = &PluginShareSaveParams{}
	}
	remoteID := strings.TrimSpace(params.RemotePluginID)
	if remoteID == "" {
		remoteID = sanitize(params.PluginPath)
	}
	if remoteID == "" {
		return nil, fmt.Errorf("%w: remotePluginId or pluginPath is required", ErrInvalidPluginRequest)
	}
	targets := params.ShareTargets
	if len(targets) == 0 {
		targets = params.Targets
	}
	targets = normalizePluginSharePrincipals(targets)
	discoverability := strings.TrimSpace(params.Discoverability)
	normalizedParams := &PluginShareSaveParams{
		PluginPath:      strings.TrimSpace(params.PluginPath),
		RemotePluginID:  remoteID,
		Discoverability: discoverability,
		ShareTargets:    append([]PluginSharePrincipal(nil), targets...),
	}
	s.mu.Lock()
	backend := s.shareBackend
	s.mu.Unlock()
	response := &PluginShareSaveResponse{
		RemotePluginID: remoteID,
		ShareURL:       "https://chatgpt.com/codex/plugins/" + remoteID,
	}
	if backend != nil {
		remoteResponse, err := backend.SaveShare(normalizedParams)
		if err != nil {
			return nil, err
		}
		if remoteResponse == nil {
			return nil, fmt.Errorf("%w: plugin share backend returned an empty response", ErrInvalidPluginRequest)
		}
		response = &PluginShareSaveResponse{
			RemotePluginID:        firstNonEmpty(strings.TrimSpace(remoteResponse.RemotePluginID), remoteID),
			ShareURL:              strings.TrimSpace(remoteResponse.ShareURL),
			CanPublishToWorkspace: cloneBoolPtr(remoteResponse.CanPublishToWorkspace),
		}
		remoteID = response.RemotePluginID
	}
	shareURL := response.ShareURL
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shares[remoteID] = PluginShareContext{
		RemotePluginID:        remoteID,
		Discoverability:       stringPtrIfNotEmpty(discoverability),
		ShareURL:              stringPtrIfNotEmpty(shareURL),
		SharePrincipals:       append([]PluginSharePrincipal(nil), targets...),
		Principals:            append([]PluginSharePrincipal(nil), targets...),
		CanPublishToWorkspace: cloneBoolPtr(response.CanPublishToWorkspace),
	}
	return response, nil
}

func (s *PluginService) UpdateShareTargets(params *PluginShareUpdateTargetsParams) (*PluginShareUpdateTargetsResponse, error) {
	if params == nil {
		params = &PluginShareUpdateTargetsParams{}
	}
	remoteID := strings.TrimSpace(params.RemotePluginID)
	saveParams := PluginShareSaveParams{
		RemotePluginID:  remoteID,
		Discoverability: params.Discoverability,
		Targets:         append([]PluginSharePrincipal(nil), params.Targets...),
		ShareTargets:    append([]PluginSharePrincipal(nil), params.ShareTargets...),
	}
	if _, err := s.SaveShare(&saveParams); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	share := s.shares[remoteID]
	discoverability := ""
	if share.Discoverability != nil {
		discoverability = *share.Discoverability
	}
	return &PluginShareUpdateTargetsResponse{Discoverability: discoverability, Principals: append([]PluginSharePrincipal(nil), share.SharePrincipals...)}, nil
}

func (s *PluginService) ListShares(params *PluginShareListParams) *PluginShareListResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	contexts := make([]PluginShareContext, 0, len(s.shares))
	items := make([]PluginShareListItem, 0, len(s.shares))
	for _, share := range s.shares {
		cloned := cloneShare(share)
		contexts = append(contexts, cloned)
		items = append(items, PluginShareListItem{
			Plugin: PluginSummary{
				ID:            cloned.RemotePluginID,
				Name:          cloned.RemotePluginID,
				DisplayName:   cloned.RemotePluginID,
				Availability:  PluginAvailable,
				InstallPolicy: InstallAllowed,
				AuthPolicy:    AuthNone,
				ShareContext:  &cloned,
				Source:        PluginSource{Type: "remote"},
				Enabled:       true,
				Keywords:      []string{},
			},
		})
	}
	sort.SliceStable(contexts, func(i int, j int) bool {
		return contexts[i].RemotePluginID < contexts[j].RemotePluginID
	})
	sort.SliceStable(items, func(i int, j int) bool {
		return items[i].Plugin.ID < items[j].Plugin.ID
	})
	return &PluginShareListResponse{Data: items, Items: contexts}
}

func (s *PluginService) CheckoutShare(params *PluginShareCheckoutParams) (*PluginShareCheckoutResponse, error) {
	if params == nil {
		params = &PluginShareCheckoutParams{}
	}
	remoteID := strings.TrimSpace(params.RemotePluginID)
	if remoteID == "" {
		return nil, fmt.Errorf("%w: remotePluginId is required", ErrInvalidPluginRequest)
	}
	path := "remote-plugins/" + sanitize(remoteID)
	return &PluginShareCheckoutResponse{
		RemotePluginID:  remoteID,
		PluginID:        remoteID,
		PluginName:      remoteID,
		PluginPath:      path,
		MarketplaceName: "remote",
		MarketplacePath: "remote",
		LocalPath:       path,
	}, nil
}

func (s *PluginService) DeleteShare(params *PluginShareDeleteParams) (*PluginShareDeleteResponse, error) {
	if params == nil {
		params = &PluginShareDeleteParams{}
	}
	remoteID := strings.TrimSpace(params.RemotePluginID)
	if remoteID == "" {
		return nil, fmt.Errorf("%w: remotePluginId is required", ErrInvalidPluginRequest)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.shares, remoteID)
	return &PluginShareDeleteResponse{}, nil
}

func (s *PluginService) runtimeLocalMarketplaceListLocked() []Marketplace {
	if !s.hasLocalMarketplaceProviderLocked() {
		return nil
	}
	return s.marketplaceListLocked()
}

func (s *PluginService) marketplaceListLocked() []Marketplace {
	if !s.hasLocalMarketplaceProviderLocked() {
		return nil
	}
	return s.localMarketplacesLocked(true)
}

// filterReservedMarketplaceSpoofs drops marketplaces that claim names reserved
// for managed/remote marketplaces unless they live at the expected managed
// path (Rust #39165). The implicit curated marketplace is appended at the
// managed path before this filter runs, so it survives; user-configured or
// repository spoofs at other paths are rejected.
func filterReservedMarketplaceSpoofs(marketplaces []Marketplace, curated *Marketplace) []Marketplace {
	if len(marketplaces) == 0 {
		return marketplaces
	}
	var managedPath string
	if curated != nil {
		managedPath = filepath.Clean(curated.RootPath)
	}
	out := make([]Marketplace, 0, len(marketplaces))
	for _, marketplace := range marketplaces {
		if IsReservedMarketplaceName(marketplace.Name) &&
			marketplace.Name != OpenAIRemoteCuratedMarketplaceName &&
			(managedPath == "" || filepath.Clean(marketplace.RootPath) != managedPath) {
			continue
		}
		out = append(out, marketplace)
	}
	return out
}

func marketplaceEntries(marketplaces []Marketplace, plugins []PluginSummary) []PluginMarketplaceEntry {
	if len(marketplaces) == 0 {
		return []PluginMarketplaceEntry{{Name: "", Plugins: append([]PluginSummary(nil), plugins...)}}
	}
	byMarketplace := map[string][]PluginSummary{}
	for _, summary := range plugins {
		byMarketplace[summary.MarketplaceName] = append(byMarketplace[summary.MarketplaceName], cloneSummary(summary))
	}
	entries := make([]PluginMarketplaceEntry, 0, len(marketplaces)+len(byMarketplace))
	seen := map[string]bool{}
	for _, marketplace := range marketplaces {
		path := marketplace.RootPath
		seen[marketplace.Name] = true
		entries = append(entries, PluginMarketplaceEntry{
			Name:    marketplace.Name,
			Path:    &path,
			Plugins: byMarketplace[marketplace.Name],
		})
	}
	for marketplaceName, summaries := range byMarketplace {
		if marketplaceName == "" || seen[marketplaceName] {
			continue
		}
		entries = append(entries, PluginMarketplaceEntry{Name: marketplaceName, Plugins: summaries})
	}
	sort.SliceStable(entries, func(i int, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

// mergePluginDetails folds the configured (stored) details over the ones
// discovered from marketplaces, then narrows the result with the activation
// policy (`plugins._default`), mirroring Rust's
// `enabled.unwrap_or(true) && plugin_policy.allows_plugin(plugin_id)`
// (core-plugins/src/loader.rs:184-187).
//
// The pass only ever clears `Enabled`. For a detail that exists only in a
// marketplace manifest it is therefore a no-op: marketplacePluginDetailFromManifest
// leaves `Enabled` unset and `Installed` false, and addPluginLocked is the only
// place that normalizes `!Enabled && !Installed` to true for stored details.
// Upstream applies the policy to `configured_plugins` alone, so keeping this
// pass is a pure narrowing guard: it cannot activate anything, and it still
// narrows a stored detail when the configured table no longer covers it.
func mergePluginDetails(primary []PluginDetail, discovered []PluginDetail, policy PluginsConfigToml) []PluginDetail {
	byID := map[string]PluginDetail{}
	for _, detail := range discovered {
		if detail.Summary.ID == "" {
			continue
		}
		byID[detail.Summary.ID] = cloneDetail(detail)
	}
	for _, detail := range primary {
		if detail.Summary.ID == "" {
			continue
		}
		if catalogDetail, ok := byID[detail.Summary.ID]; ok {
			byID[detail.Summary.ID] = mergeConfiguredPluginDetail(catalogDetail, detail)
		} else {
			byID[detail.Summary.ID] = cloneDetail(detail)
		}
	}
	out := make([]PluginDetail, 0, len(byID))
	for _, detail := range byID {
		out = append(out, detail)
	}
	applyPluginActivationPolicy(out, policy)
	sort.SliceStable(out, func(i int, j int) bool {
		return out[i].Summary.ID < out[j].Summary.ID
	})
	return out
}

func mergeConfiguredPluginDetail(catalog PluginDetail, configured PluginDetail) PluginDetail {
	merged := cloneDetail(catalog)
	merged.Summary.Installed = configured.Summary.Installed
	merged.Summary.Enabled = configured.Summary.Enabled
	if configured.Summary.RemotePluginID != "" {
		merged.Summary.RemotePluginID = configured.Summary.RemotePluginID
	}
	if configured.Summary.Source.Path != "" || configured.ManifestPath != "" {
		merged = cloneDetail(configured)
	}
	// The onboarding declaration comes from the manifest side of the merge; keep
	// it even when the installed detail wins.
	if merged.onboardingSkillPath == "" {
		merged.onboardingSkillPath = catalog.onboardingSkillPath
	}
	return merged
}

// requireLocalMarketplaceManifest mirrors Rust's read_plugin_for_config
// (#66312): a local marketplace plugin is readable only when its source yields
// a manifest, either from disk or from the entry metadata fallback. An existing
// but invalid manifest never falls back, so it surfaces here as well.
func requireLocalMarketplaceManifest(detail *PluginDetail) error {
	if detail == nil || strings.TrimSpace(detail.MarketplaceRoot) == "" {
		return nil
	}
	if sourceType := strings.TrimSpace(detail.Summary.Source.Type); sourceType != "" && !strings.EqualFold(sourceType, "local") {
		return nil
	}
	if strings.TrimSpace(detail.ManifestPath) != "" {
		return nil
	}
	return fmt.Errorf("missing or invalid plugin.json")
}
func readPluginDetailResponse(detail PluginDetail, params *PluginReadParams) *PluginReadResponse {
	pluginName := strings.TrimSpace(params.PluginName)
	remotePluginID := strings.TrimSpace(params.RemotePluginID)
	remoteMarketplaceName := strings.TrimSpace(params.RemoteMarketplaceName)
	marketplaceName := strings.TrimSpace(params.MarketplaceName)
	marketplacePath := strings.TrimSpace(params.MarketplacePath)
	if pluginName != "" && detail.Summary.Name != pluginName {
		return nil
	}
	if remotePluginID != "" && detail.Summary.RemotePluginID != remotePluginID && detail.Summary.ID != remotePluginID {
		return nil
	}
	marketplaceName = firstNonEmpty(remoteMarketplaceName, marketplaceName)
	if marketplaceName != "" && detail.Summary.MarketplaceName != marketplaceName {
		return nil
	}
	if marketplacePath != "" && !pluginDetailMatchesMarketplacePath(&detail, marketplacePath) {
		return nil
	}
	cloned := cloneDetail(detail)
	cloned.OnboardingSkill = onboardingSkillForDetail(cloned)
	if cloned.MarketplaceName == "" {
		cloned.MarketplaceName = cloned.Summary.MarketplaceName
	}
	if cloned.MarketplacePath == nil && marketplacePath != "" {
		value := marketplacePath
		cloned.MarketplacePath = &value
	}
	return &PluginReadResponse{Plugin: cloned}
}

func pluginInstallRequestMatchesDetail(params *PluginInstallParams, id string, detail *PluginDetail) bool {
	if detail == nil {
		return false
	}
	if strings.TrimSpace(params.PluginID) != "" {
		return detail.Summary.ID == strings.TrimSpace(params.PluginID)
	}
	if strings.TrimSpace(params.PluginName) != "" && detail.Summary.Name != strings.TrimSpace(params.PluginName) {
		return false
	}
	if strings.TrimSpace(params.RemoteMarketplaceName) != "" && detail.Summary.MarketplaceName != strings.TrimSpace(params.RemoteMarketplaceName) {
		return false
	}
	if strings.TrimSpace(params.MarketplaceName) != "" && detail.Summary.MarketplaceName != strings.TrimSpace(params.MarketplaceName) {
		return false
	}
	if strings.TrimSpace(params.MarketplacePath) != "" {
		return pluginDetailMatchesMarketplacePath(detail, params.MarketplacePath)
	}
	if strings.TrimSpace(id) != "" {
		return detail.Summary.ID == strings.TrimSpace(id)
	}
	return false
}

func pluginDetailMatchesMarketplacePath(detail *PluginDetail, value string) bool {
	value = cleanPluginPathForCompare(value)
	if detail == nil || value == "" {
		return false
	}
	candidates := []string{
		detail.MarketplaceRoot,
	}
	if detail.MarketplacePath != nil {
		candidates = append(candidates, *detail.MarketplacePath, filepath.Dir(*detail.MarketplacePath))
	}
	if detail.ManifestPath != "" {
		pluginRoot := pluginRootFromManifestPath(detail.ManifestPath)
		candidates = append(candidates, pluginRoot, filepath.Dir(pluginRoot))
	}
	for _, candidate := range candidates {
		candidate = cleanPluginPathForCompare(candidate)
		if candidate != "" && (candidate == value || strings.EqualFold(candidate, value)) {
			return true
		}
	}
	return false
}

func cleanPluginPathForCompare(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return filepath.Clean(value)
}

func CapabilityToSummary(capability CapabilitySummary, marketplace string) PluginSummary {
	name := firstNonEmpty(capability.Name, capability.ConfigName)
	return PluginSummary{
		ID:              pluginID(name, marketplace),
		Name:            name,
		DisplayName:     firstNonEmpty(capability.DisplayName, name),
		Description:     capability.Description,
		MarketplaceName: marketplace,
		RemotePluginID:  capability.RemotePluginID,
		Availability:    PluginAvailable,
		InstallPolicy:   InstallAllowed,
		AuthPolicy:      AuthNone,
		Source:          PluginSource{Type: "local"},
		HasSkills:       capability.HasSkills,
		MCPServers:      append([]string(nil), capability.MCPServers...),
		AppConnectors:   append([]string(nil), capability.AppConnectors...),
		Keywords:        []string{},
	}
}

func capabilityFromDetail(detail *PluginDetail) CapabilitySummary {
	if detail == nil {
		return CapabilitySummary{}
	}
	summary := detail.Summary
	return CapabilitySummary{
		Name:           summary.Name,
		ConfigName:     summary.ID,
		DisplayName:    firstNonEmpty(summary.DisplayName, summary.Name),
		RemotePluginID: summary.RemotePluginID,
		Description:    summary.Description,
		HasSkills:      summary.HasSkills,
		MCPServers:     append([]string(nil), summary.MCPServers...),
		AppConnectors:  append([]string(nil), summary.AppConnectors...),
		Apps:           cloneAppSummaries(detail.Apps),
		AppTemplates:   cloneAppTemplateSummaries(detail.AppTemplates),
	}
}

func pluginID(name string, marketplace string) string {
	name = strings.TrimSpace(name)
	marketplace = strings.TrimSpace(marketplace)
	if name == "" {
		return ""
	}
	if marketplace == "" {
		return name
	}
	return name + "@" + marketplace
}

func marketplaceNameFromURL(value string) string {
	value = strings.TrimSuffix(strings.TrimSpace(value), "/")
	if value == "" {
		return ""
	}
	if index := strings.LastIndexAny(value, `/\`); index >= 0 {
		value = value[index+1:]
	}
	value = strings.TrimSuffix(value, ".git")
	return sanitize(value)
}

func sanitize(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "plugin"
	}
	return out
}

func pluginRootFromManifestPath(path string) string {
	clean := filepath.Clean(strings.TrimSpace(path))
	if filepath.Base(clean) == AgentPluginManifestRelativePath && filepath.Base(filepath.Dir(clean)) != ".codex-plugin" && filepath.Base(filepath.Dir(clean)) != ".claude-plugin" && filepath.Base(filepath.Dir(clean)) != ".cursor-plugin" {
		return filepath.Dir(clean)
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	dir := filepath.Dir(path)
	if filepath.Base(dir) == ".codex-plugin" {
		return filepath.Dir(dir)
	}
	return dir
}

func cloneDetail(detail PluginDetail) PluginDetail {
	detail.Summary = cloneSummary(detail.Summary)
	detail.manifestFallback = append([]byte(nil), detail.manifestFallback...)
	detail.materializedRoot = strings.TrimSpace(detail.materializedRoot)
	detail.Skills = pluginSkillsForJSON(detail.Skills)
	detail.OnboardingSkill = clonePluginSkillPtr(detail.OnboardingSkill)
	detail.Hooks = append([]PluginHookSummary(nil), detail.Hooks...)
	detail.Apps = cloneAppSummaries(detail.Apps)
	detail.AppTemplates = cloneAppTemplateSummaries(detail.AppTemplates)
	detail.MCPServers = append([]string(nil), detail.MCPServers...)
	if detail.MarketplacePath != nil {
		value := *detail.MarketplacePath
		detail.MarketplacePath = &value
	}
	if detail.ShareURL != nil {
		value := *detail.ShareURL
		detail.ShareURL = &value
	}
	if detail.Description != nil {
		value := *detail.Description
		detail.Description = &value
	}
	if detail.CanonicalAppID != nil {
		value := *detail.CanonicalAppID
		detail.CanonicalAppID = &value
	}
	if detail.ActiveBundle != nil {
		bundle := *detail.ActiveBundle
		if bundle.RemotePluginID != nil {
			value := *bundle.RemotePluginID
			bundle.RemotePluginID = &value
		}
		detail.ActiveBundle = &bundle
	}
	return detail
}

func cloneSummary(summary PluginSummary) PluginSummary {
	summary.MCPServers = append([]string(nil), summary.MCPServers...)
	summary.AppConnectors = append([]string(nil), summary.AppConnectors...)
	summary.Source = clonePluginSource(summary.Source)
	if summary.Keywords == nil {
		summary.Keywords = []string{}
	} else {
		summary.Keywords = append([]string(nil), summary.Keywords...)
	}
	if summary.LocalVersion != nil {
		value := *summary.LocalVersion
		summary.LocalVersion = &value
	}
	if summary.InstalledPath != nil {
		value := *summary.InstalledPath
		summary.InstalledPath = &value
	}
	if summary.Version != nil {
		value := *summary.Version
		summary.Version = &value
	}
	summary.InstallPolicySource = clonePluginInstallPolicySourcePtr(summary.InstallPolicySource)
	summary.MustShowInstallationInterstitial = cloneBoolPtr(summary.MustShowInstallationInterstitial)
	summary.DisabledReason = clonePluginDisabledReasonPtr(summary.DisabledReason)
	summary.EligiblePlanTypes = cloneStringSlicePtr(summary.EligiblePlanTypes)
	summary.InstalledAt = cloneInt64Ptr(summary.InstalledAt)
	if summary.ShareContext != nil {
		value := cloneShare(*summary.ShareContext)
		summary.ShareContext = &value
	}
	if summary.Interface != nil {
		value := clonePluginInterface(*summary.Interface)
		summary.Interface = &value
	}
	return summary
}

func clonePluginDisabledReasonPtr(value *PluginDisabledReason) *PluginDisabledReason {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneStringSlicePtr(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	cloned := append([]string{}, (*value)...)
	return &cloned
}

func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func clonePluginInterface(value PluginInterface) PluginInterface {
	value.DisplayName = cloneStringPtr(value.DisplayName)
	value.ShortDescription = cloneStringPtr(value.ShortDescription)
	value.LongDescription = cloneStringPtr(value.LongDescription)
	value.DeveloperName = cloneStringPtr(value.DeveloperName)
	value.Capabilities = append([]string(nil), value.Capabilities...)
	value.WebsiteURL = cloneStringPtr(value.WebsiteURL)
	value.PrivacyPolicyURL = cloneStringPtr(value.PrivacyPolicyURL)
	value.TermsOfServiceURL = cloneStringPtr(value.TermsOfServiceURL)
	value.DefaultPrompt = append([]string(nil), value.DefaultPrompt...)
	value.BrandColor = cloneStringPtr(value.BrandColor)
	value.ComposerIcon = cloneStringPtr(value.ComposerIcon)
	value.ComposerIconURL = cloneStringPtr(value.ComposerIconURL)
	value.Logo = cloneStringPtr(value.Logo)
	value.LogoDark = cloneStringPtr(value.LogoDark)
	value.LogoURL = cloneStringPtr(value.LogoURL)
	value.LogoURLDark = cloneStringPtr(value.LogoURLDark)
	value.Screenshots = append([]string(nil), value.Screenshots...)
	value.ScreenshotURLs = append([]string(nil), value.ScreenshotURLs...)
	return value
}

func clonePluginInterfacePtr(value *PluginInterface) *PluginInterface {
	if value == nil {
		return nil
	}
	clone := clonePluginInterface(*value)
	return &clone
}

func marketplaceInterfaceForJSON(value any) *MarketplaceInterface {
	switch typed := value.(type) {
	case nil:
		return nil
	case MarketplaceInterface:
		return cloneMarketplaceInterface(&typed)
	case *MarketplaceInterface:
		return cloneMarketplaceInterface(typed)
	case map[string]any:
		return &MarketplaceInterface{DisplayName: stringPtrFromAnyPlugin(typed["displayName"])}
	default:
		return nil
	}
}

func cloneMarketplaceInterface(value *MarketplaceInterface) *MarketplaceInterface {
	if value == nil {
		return nil
	}
	return &MarketplaceInterface{DisplayName: cloneStringPtr(value.DisplayName)}
}

func cloneSkillInterface(value SkillInterface) SkillInterface {
	value.IconSmall = cloneStringPtr(value.IconSmall)
	value.IconLarge = cloneStringPtr(value.IconLarge)
	value.BrandColor = cloneStringPtr(value.BrandColor)
	value.DefaultPrompt = cloneStringPtr(value.DefaultPrompt)
	return value
}

func cloneSkillInterfacePtr(value *SkillInterface) *SkillInterface {
	if value == nil {
		return nil
	}
	clone := cloneSkillInterface(*value)
	return &clone
}

func stringSliceForJSON(values []string) []string {
	out := append([]string(nil), values...)
	if out == nil {
		return []string{}
	}
	return out
}

func optionalStringSliceForJSON(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), values...)
}

func optionalStringSlicePtrForJSON(values []string) *[]string {
	if values == nil {
		return nil
	}
	out := append([]string(nil), values...)
	return &out
}

func pluginSummariesForJSON(values []PluginSummary) []PluginSummary {
	if values == nil {
		return []PluginSummary{}
	}
	out := make([]PluginSummary, len(values))
	for i := range values {
		out[i] = cloneSummary(values[i])
	}
	return out
}

func pluginSkillsForJSON(values []PluginSkill) []PluginSkill {
	if values == nil {
		return []PluginSkill{}
	}
	out := make([]PluginSkill, len(values))
	for i := range values {
		out[i] = values[i]
		if values[i].Path != nil {
			path := *values[i].Path
			out[i].Path = &path
		}
		if values[i].Interface != nil {
			value := cloneSkillInterface(*values[i].Interface)
			out[i].Interface = &value
		}
	}
	return out
}

func pluginHooksForJSON(values []PluginHookSummary) []PluginHookSummary {
	out := append([]PluginHookSummary(nil), values...)
	if out == nil {
		return []PluginHookSummary{}
	}
	return out
}

func appSummariesForJSON(values []AppSummary) []AppSummary {
	out := cloneAppSummaries(values)
	if out == nil {
		return []AppSummary{}
	}
	return out
}

func appTemplateSummariesForJSON(values []AppTemplateSummary) []AppTemplateSummary {
	out := cloneAppTemplateSummaries(values)
	if out == nil {
		return []AppTemplateSummary{}
	}
	return out
}

func pluginMarketplaceEntriesForJSON(values []PluginMarketplaceEntry) []PluginMarketplaceEntry {
	if values == nil {
		return []PluginMarketplaceEntry{}
	}
	out := make([]PluginMarketplaceEntry, len(values))
	for i := range values {
		out[i] = values[i]
		if values[i].Path != nil {
			path := *values[i].Path
			out[i].Path = &path
		}
		out[i].Plugins = pluginSummariesForJSON(values[i].Plugins)
	}
	return out
}

func pluginShareListItemsForJSON(values []PluginShareListItem) []PluginShareListItem {
	if values == nil {
		return []PluginShareListItem{}
	}
	out := make([]PluginShareListItem, len(values))
	for i := range values {
		out[i] = values[i]
		out[i].Plugin = cloneSummary(values[i].Plugin)
		if values[i].LocalPluginPath != nil {
			path := *values[i].LocalPluginPath
			out[i].LocalPluginPath = &path
		}
	}
	return out
}

func pluginSharePrincipalsForJSON(values []PluginSharePrincipal) []PluginSharePrincipal {
	out := append([]PluginSharePrincipal(nil), values...)
	if out == nil {
		return []PluginSharePrincipal{}
	}
	return out
}

func pluginSharePrincipalsPtrForJSON(values []PluginSharePrincipal) []PluginSharePrincipal {
	if values == nil {
		return nil
	}
	return append([]PluginSharePrincipal(nil), values...)
}

func normalizePluginSharePrincipals(values []PluginSharePrincipal) []PluginSharePrincipal {
	if values == nil {
		return nil
	}
	out := make([]PluginSharePrincipal, 0, len(values))
	for _, value := range values {
		out = append(out, PluginSharePrincipal{
			PrincipalType: strings.TrimSpace(firstNonEmpty(value.PrincipalType, value.Type)),
			PrincipalID:   strings.TrimSpace(firstNonEmpty(value.PrincipalID, value.ID)),
			Role:          strings.TrimSpace(value.Role),
			Name:          strings.TrimSpace(value.Name),
		})
	}
	return out
}

func pluginShareTargetsForParams(primary []PluginSharePrincipal, fallback []PluginSharePrincipal) ([]PluginShareTarget, bool) {
	if primary != nil {
		return pluginShareTargetsForJSON(primary), true
	}
	if fallback != nil {
		return pluginShareTargetsForJSON(fallback), true
	}
	return nil, false
}

func pluginShareTargetsForJSON(values []PluginSharePrincipal) []PluginShareTarget {
	if values == nil {
		return nil
	}
	out := make([]PluginShareTarget, 0, len(values))
	for _, value := range values {
		out = append(out, PluginShareTarget{
			PrincipalType: PluginSharePrincipalType(strings.TrimSpace(firstNonEmpty(value.PrincipalType, value.Type))),
			PrincipalID:   strings.TrimSpace(firstNonEmpty(value.PrincipalID, value.ID)),
			Role:          PluginShareTargetRole(strings.TrimSpace(value.Role)),
		})
	}
	return out
}

func shareTargetsForOptionalJSON(values []PluginShareTarget, ok bool) []PluginShareTarget {
	if !ok {
		return nil
	}
	if values == nil {
		return []PluginShareTarget{}
	}
	return values
}

func shareTargetsPtrForOptionalJSON(values []PluginShareTarget, ok bool) *[]PluginShareTarget {
	if !ok {
		return nil
	}
	if values == nil {
		values = []PluginShareTarget{}
	}
	out := append([]PluginShareTarget(nil), values...)
	return &out
}

func marketplaceLoadErrorsForJSON(values []MarketplaceLoadErrorInfo) []MarketplaceLoadErrorInfo {
	out := append([]MarketplaceLoadErrorInfo(nil), values...)
	if out == nil {
		return []MarketplaceLoadErrorInfo{}
	}
	return out
}

func marketplaceUpgradeErrorsForJSON(values []MarketplaceUpgradeErrorInfo) []MarketplaceUpgradeErrorInfo {
	out := append([]MarketplaceUpgradeErrorInfo(nil), values...)
	if out == nil {
		return []MarketplaceUpgradeErrorInfo{}
	}
	return out
}

func clonePluginSource(value PluginSource) PluginSource {
	value.RefName = cloneStringPtr(value.RefName)
	value.SHA = cloneStringPtr(value.SHA)
	value.Version = cloneStringPtr(value.Version)
	value.Registry = cloneStringPtr(value.Registry)
	return value
}

func cloneAppSummaries(apps []AppSummary) []AppSummary {
	if apps == nil {
		return nil
	}
	out := make([]AppSummary, len(apps))
	for i := range apps {
		out[i] = apps[i]
		out[i].Description = cloneStringPtr(apps[i].Description)
		out[i].InstallURL = cloneStringPtr(apps[i].InstallURL)
		out[i].Category = cloneStringPtr(apps[i].Category)
	}
	return out
}

func cloneAppTemplateSummaries(templates []AppTemplateSummary) []AppTemplateSummary {
	if templates == nil {
		return nil
	}
	out := make([]AppTemplateSummary, len(templates))
	for i := range templates {
		out[i] = templates[i]
		out[i].Description = cloneStringPtr(templates[i].Description)
		out[i].Category = cloneStringPtr(templates[i].Category)
		out[i].CanonicalConnectorID = cloneStringPtr(templates[i].CanonicalConnectorID)
		out[i].LogoURL = cloneStringPtr(templates[i].LogoURL)
		out[i].LogoURLDark = cloneStringPtr(templates[i].LogoURLDark)
		out[i].MaterializedAppIDs = append([]string(nil), templates[i].MaterializedAppIDs...)
		out[i].Reason = cloneStringPtr(templates[i].Reason)
	}
	return out
}

func cloneShare(share PluginShareContext) PluginShareContext {
	if share.RemoteVersion != nil {
		value := *share.RemoteVersion
		share.RemoteVersion = &value
	}
	if share.Discoverability != nil {
		value := *share.Discoverability
		share.Discoverability = &value
	}
	if share.ShareURL != nil {
		value := *share.ShareURL
		share.ShareURL = &value
	}
	if share.CreatorAccountUserID != nil {
		value := *share.CreatorAccountUserID
		share.CreatorAccountUserID = &value
	}
	if share.CreatorName != nil {
		value := *share.CreatorName
		share.CreatorName = &value
	}
	share.CanPublishToWorkspace = cloneBoolPtr(share.CanPublishToWorkspace)
	share.SharePrincipals = append([]PluginSharePrincipal(nil), share.SharePrincipals...)
	share.Principals = append([]PluginSharePrincipal(nil), share.Principals...)
	return share
}

func cloneSharePtr(share *PluginShareContext) *PluginShareContext {
	if share == nil {
		return nil
	}
	clone := cloneShare(*share)
	return &clone
}

func stringPtrIfNotEmpty(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func stringPtrFromAnyPlugin(value any) *string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		return stringPtrIfNotEmpty(typed)
	case *string:
		if typed == nil {
			return nil
		}
		return stringPtrIfNotEmpty(*typed)
	default:
		return nil
	}
}

func cloneTrimmedStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	return stringPtrIfNotEmpty(*value)
}

func firstStringPtr(values ...*string) *string {
	for _, value := range values {
		if value == nil {
			continue
		}
		if strings.TrimSpace(*value) != "" {
			return value
		}
	}
	return nil
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func clonePluginInstallPolicySourcePtr(value *PluginInstallPolicySource) *PluginInstallPolicySource {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstNonEmptyStringSlice(values ...[]string) []string {
	for _, value := range values {
		if len(trimPluginInterfaceStrings(value)) != 0 {
			return value
		}
	}
	return nil
}
