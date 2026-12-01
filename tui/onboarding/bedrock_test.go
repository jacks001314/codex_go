package onboarding

import (
	"context"
	"strings"
	"testing"

	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/tui/keymsg"
)

func bedrockKeyRune(value rune) keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{value}}
}

func bedrockKeyType(value string) keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune(value)}
}

func bedrockTestState(profiles []appserver.BedrockAwsProfile, environment []appserver.BedrockEnvironmentCredential) *bedrockState {
	state := newBedrockStateDiscovered(&appserver.BedrockDiscoverResponse{
		Profiles:               profiles,
		EnvironmentCredentials: environment,
	})
	return state
}

// TestBedrockMethodMenuGroupsAPIKeyLikeRust pins #56023: detected credentials
// fold manual API key entry under "Other AWS sign-in methods", while the
// all-methods menu keeps it as a top-level option.
func TestBedrockMethodMenuGroupsAPIKeyLikeRust(t *testing.T) {
	region := "us-east-1"
	cases := []struct {
		name  string
		state *bedrockState
		want  []bedrockMethodKind
	}{
		{
			name:  "profiles and environment",
			state: bedrockTestState([]appserver.BedrockAwsProfile{{Name: "engineering", Region: &region}}, []appserver.BedrockEnvironmentCredential{{CredentialType: appserver.AwsCredentialTypeAccessKeys}}),
			want:  []bedrockMethodKind{bedrockMethodProfile, bedrockMethodEnvironment, bedrockMethodOther},
		},
		{
			name:  "environment only",
			state: bedrockTestState(nil, []appserver.BedrockEnvironmentCredential{{CredentialType: appserver.AwsCredentialTypeBedrockAPIKey}}),
			want:  []bedrockMethodKind{bedrockMethodEnvironment, bedrockMethodOther},
		},
		{
			name: "other sign-in methods",
			state: func() *bedrockState {
				state := bedrockTestState(nil, nil)
				state.view = bedrockViewMethodsAll
				return state
			}(),
			want: []bedrockMethodKind{bedrockMethodManualProfile, bedrockMethodAccessKeys, bedrockMethodEnvironmentInstructions, bedrockMethodAPIKey},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			methods := tc.state.methods()
			got := make([]bedrockMethodKind, 0, len(methods))
			for _, method := range methods {
				got = append(got, method.kind)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("methods = %#v, want %#v", got, tc.want)
			}
			for index := range got {
				if got[index] != tc.want[index] {
					t.Fatalf("methods = %#v, want %#v", got, tc.want)
				}
			}
		})
	}
}

func TestAuthOptionsIncludeBedrockOnlyWithAPIAndFeature(t *testing.T) {
	options := AuthOptionsForPolicyWithBedrock(true, true, true)
	if len(options) != 3 || options[2].Choice != AuthChoiceOtherMethods {
		t.Fatalf("bedrock options = %#v", options)
	}
	alternatives := AlternativeAuthOptions(true, false)
	if len(alternatives) != 2 || alternatives[1].Choice != AuthChoiceBedrock {
		t.Fatalf("bedrock submenu = %#v", alternatives)
	}
	if options := AuthOptionsForPolicyWithBedrock(true, false, true); len(options) != 2 {
		t.Fatalf("bedrock must require API login: %#v", options)
	}
	if options := AuthOptionsForPolicyWithBedrock(true, true, false); len(options) != 3 {
		t.Fatalf("disabled bedrock leaked into options: %#v", options)
	}
}

func TestBedrockProfileFlowConfiguresAndCompletes(t *testing.T) {
	region := "us-east-2"
	var setup appserver.BedrockSetupParams
	model := newAuthFlowModel(context.Background(), AuthFlowOptions{
		ChatGPTAllowed: true,
		APIKeyAllowed:  true,
		BedrockAllowed: true,
		BedrockDiscover: func(context.Context) (*appserver.BedrockDiscoverResponse, error) {
			return &appserver.BedrockDiscoverResponse{
				Profiles: []appserver.BedrockAwsProfile{{Name: "engineering", Region: &region}},
			}, nil
		},
		BedrockSetup: func(_ context.Context, params appserver.BedrockSetupParams) error {
			setup = params
			return nil
		},
		BedrockCheckGovCloud: func(context.Context) (bool, error) { return false, nil },
	})
	model.highlighted = AuthChoiceBedrock
	updated, command := model.startChoice(AuthChoiceBedrock)
	model = updated.(*authFlowModel)
	if model.state != SignInBedrock || command == nil {
		t.Fatalf("bedrock start state=%s cmd=%v", model.state, command)
	}
	model.Update(command())
	if model.bedrock == nil || model.bedrock.view != bedrockViewMethodsDetected {
		t.Fatalf("discovery state = %#v", model.bedrock)
	}
	updated, command = model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if command == nil || model.bedrock.view != bedrockViewConfiguring {
		t.Fatalf("profile selection state = %#v cmd=%v", model.bedrock, command)
	}
	updated, command = model.Update(command())
	model = updated.(*authFlowModel)
	if command == nil {
		t.Fatalf("GovCloud check command missing")
	}
	updated, _ = model.Update(command())
	model = updated.(*authFlowModel)
	if !model.completed || model.state != SignInBedrockConfigured {
		t.Fatalf("completion state = %s completed=%v", model.state, model.completed)
	}
	if setup.Type != appserver.BedrockSetupTypeProfile || setup.Profile != "engineering" || setup.Region != region {
		t.Fatalf("setup params = %#v", setup)
	}
	if setup.ProviderID == nil || *setup.ProviderID != appserver.BedrockProviderIDAmazonBedrockRuntime {
		t.Fatalf("setup provider = %v, want %q", setup.ProviderID, appserver.BedrockProviderIDAmazonBedrockRuntime)
	}
}

// TestBedrockEnvironmentFlowSelectsRuntimeProviderLikeRust pins Rust #64790:
// detected environment credentials also ask for `amazon-bedrock-runtime`.
func TestBedrockEnvironmentFlowSelectsRuntimeProviderLikeRust(t *testing.T) {
	region := "us-west-2"
	var setup appserver.BedrockSetupParams
	model := newAuthFlowModel(context.Background(), AuthFlowOptions{
		ChatGPTAllowed: true,
		APIKeyAllowed:  true,
		BedrockAllowed: true,
		BedrockDiscover: func(context.Context) (*appserver.BedrockDiscoverResponse, error) {
			return &appserver.BedrockDiscoverResponse{
				EnvironmentCredentials: []appserver.BedrockEnvironmentCredential{{Region: &region}},
			}, nil
		},
		BedrockSetup: func(_ context.Context, params appserver.BedrockSetupParams) error {
			setup = params
			return nil
		},
	})
	model.bedrock = bedrockTestState(nil, []appserver.BedrockEnvironmentCredential{{Region: &region}})
	model.state = SignInBedrock
	updated, command := model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if command == nil || model.bedrock.view != bedrockViewConfiguring {
		t.Fatalf("environment selection state = %#v cmd=%v", model.bedrock, command)
	}
	model.Update(command())
	if setup.Type != appserver.BedrockSetupTypeEnvironment || setup.Region != region {
		t.Fatalf("setup params = %#v", setup)
	}
	if setup.ProviderID == nil || *setup.ProviderID != appserver.BedrockProviderIDAmazonBedrockRuntime {
		t.Fatalf("environment provider = %v, want %q", setup.ProviderID, appserver.BedrockProviderIDAmazonBedrockRuntime)
	}
}

func TestBedrockAccessKeyFlowUsesAccessKeyLogin(t *testing.T) {
	var login auth.LoginAccountParams
	model := newAuthFlowModel(context.Background(), AuthFlowOptions{
		ChatGPTAllowed: true,
		APIKeyAllowed:  true,
		BedrockAllowed: true,
		BedrockDiscover: func(context.Context) (*appserver.BedrockDiscoverResponse, error) {
			return &appserver.BedrockDiscoverResponse{}, nil
		},
		BedrockLoginAccessKeys: func(_ context.Context, params auth.LoginAccountParams) error {
			login = params
			return nil
		},
	})
	model.bedrock = bedrockTestState(nil, nil)
	model.state = SignInBedrock
	// Manual profile -> access keys.
	model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyDown})
	updated, _ := model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if model.bedrock.view != bedrockViewAccessKeyEntry {
		t.Fatalf("access key view = %v", model.bedrock.view)
	}
	model.handleBedrockKey(bedrockKeyType("AKID"))
	model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model.handleBedrockKey(bedrockKeyType("SECRET"))
	model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model.handleBedrockKey(bedrockKeyType("us-west-2"))
	updated, command := model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if command == nil {
		t.Fatal("access-key configuration returned no command")
	}
	model.Update(command())
	if login.Type != "amazonBedrockAccessKeys" || login.AccessKeyID != "AKID" ||
		login.SecretAccessKey != "SECRET" || login.Region != "us-west-2" {
		t.Fatalf("login params = %#v", login)
	}
	if login.ProviderID == nil || *login.ProviderID != appserver.BedrockProviderIDAmazonBedrockRuntime {
		t.Fatalf("access-key provider = %v, want %q", login.ProviderID, appserver.BedrockProviderIDAmazonBedrockRuntime)
	}
}

func TestBedrockAPIKeyFlowAndGovCloudGuidance(t *testing.T) {
	var login auth.LoginAccountParams
	model := newAuthFlowModel(context.Background(), AuthFlowOptions{
		ChatGPTAllowed: true,
		APIKeyAllowed:  true,
		BedrockAllowed: true,
		BedrockDiscover: func(context.Context) (*appserver.BedrockDiscoverResponse, error) {
			return &appserver.BedrockDiscoverResponse{}, nil
		},
		BedrockLoginAPIKey: func(_ context.Context, params auth.LoginAccountParams) error {
			login = params
			return nil
		},
		BedrockCheckGovCloud: func(context.Context) (bool, error) { return true, nil },
	})
	model.bedrock = bedrockTestState(nil, nil)
	model.state = SignInBedrock
	for range 3 {
		model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyDown})
	}
	updated, _ := model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if model.bedrock.view != bedrockViewAPIKeyEntry {
		t.Fatalf("api key view = %v", model.bedrock.view)
	}
	model.handleBedrockKey(bedrockKeyType("bedrock-key"))
	model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model.handleBedrockKey(bedrockKeyType("us-gov-west-1"))
	updated, command := model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	updated, govCommand := model.Update(command())
	model = updated.(*authFlowModel)
	if login.Type != auth.AccountAmazonBedrock || login.APIKey != "bedrock-key" || login.Region != "us-gov-west-1" {
		t.Fatalf("api key login = %#v", login)
	}
	if login.ProviderID == nil || *login.ProviderID != appserver.BedrockProviderIDAmazonBedrockRuntime {
		t.Fatalf("api-key provider = %v, want %q", login.ProviderID, appserver.BedrockProviderIDAmazonBedrockRuntime)
	}
	if govCommand == nil {
		t.Fatal("GovCloud command missing")
	}
	updated, _ = model.Update(govCommand())
	model = updated.(*authFlowModel)
	if model.bedrock.view != bedrockViewGovCloudWarning {
		t.Fatalf("GovCloud view = %v", model.bedrock.view)
	}
	if !strings.Contains(model.viewString(), "Using Codex with AWS GovCloud") {
		t.Fatalf("guidance render:\n%s", model.viewString())
	}
	updated, command = model.handleBedrockKey(keymsg.KeyMsg{Type: keymsg.KeyEnter})
	model = updated.(*authFlowModel)
	if !model.completed || command == nil {
		t.Fatalf("guidance acknowledge state=%s cmd=%v", model.state, command)
	}
}
