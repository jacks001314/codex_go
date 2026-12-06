package onboarding

import (
	mousemsg "codex_go/tui/mousemsg"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	sysclipboard "github.com/atotto/clipboard"

	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/tui/keymsg"
)

const (
	chatGPTLoginDisabledMessage = "ChatGPT login is disabled."
	apiKeyLoginDisabledMessage  = "API key login is disabled."
)

var (
	authCyanStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	authCyanDimStyle  = authCyanStyle.Copy().Faint(true)
	authDimStyle      = lipgloss.NewStyle().Faint(true)
	authErrorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	authSuccessStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	authInputBoxStyle = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("6")).Padding(0, 1)
)

type AuthFlowOptions struct {
	CodexHome        string
	StoreOptions     *auth.StoreOptions
	ChatGPTAllowed   bool
	APIKeyAllowed    bool
	ForcedWorkspaces []string
	APIKeyFromEnv    string
	NoAltScreen      bool
	// HTTPClient, when set, carries the application network policy the login
	// requests must observe (Rust's `EmbeddedNetworkPolicy::bind_bootstrap_auth`
	// applied to the embedded TUI's login flow). Nil keeps the auth package's
	// own default client.
	HTTPClient *http.Client
	// BedrockAllowed enables the Amazon Bedrock setup wizard. The callbacks
	// come from the local app server; nil callbacks disable the wizard.
	BedrockAllowed         bool
	BedrockDiscover        func(context.Context) (*appserver.BedrockDiscoverResponse, error)
	BedrockSetup           func(context.Context, appserver.BedrockSetupParams) error
	BedrockLoginAPIKey     func(context.Context, auth.LoginAccountParams) error
	BedrockLoginAccessKeys func(context.Context, auth.LoginAccountParams) error
	BedrockCheckGovCloud   func(context.Context) (bool, error)
	// GcpAllowed enables the Google Cloud Vertex AI setup wizard. GcpSetup
	// persists the collected settings through the local app server; a nil
	// callback disables the wizard.
	GcpAllowed bool
	GcpSetup   func(context.Context, appserver.GcpSetupParams) error

	services *authFlowServices
}

type AuthFlowResult struct {
	Authenticated bool
	ShouldExit    bool
}

type authFlowServices struct {
	startBrowser       func(context.Context, *auth.OAuthOptions) (*auth.BrowserLoginServer, error)
	requestDeviceCode  func(context.Context, *auth.OAuthOptions) (*auth.DeviceCode, error)
	completeDeviceCode func(context.Context, *auth.OAuthOptions, *auth.DeviceCode) error
	saveAPIKey         func(*auth.Store, string) error
	// copyText writes the browser sign-in URL to the clipboard (Rust's
	// `clipboard.copy` for the onboarding copy shortcut).
	copyText func(string) error
}

func defaultAuthFlowServices() *authFlowServices {
	return &authFlowServices{
		startBrowser:       auth.StartBrowserLogin,
		requestDeviceCode:  auth.RequestDeviceCode,
		completeDeviceCode: auth.CompleteDeviceCodeLogin,
		saveAPIKey: func(store *auth.Store, apiKey string) error {
			return store.Save(auth.FromAPIKey(apiKey))
		},
		copyText: sysclipboard.WriteAll,
	}
}

type authFlowModel struct {
	ctx                context.Context
	options            AuthFlowOptions
	services           *authFlowServices
	state              SignInState
	highlighted        AuthChoice
	errorMessage       string
	width              int
	apiKey             string
	apiKeyPrepopulated bool
	savingAPIKey       bool
	browserURL         string
	// browserNotice is the dim status line under the browser sign-in URL
	// (Rust's auth widget error slot used for the copy result).
	browserNotice       string
	browserServer       *auth.BrowserLoginServer
	deviceCode          *auth.DeviceCode
	nextAttemptID       uint64
	activeAttemptID     uint64
	activeAttemptCtx    context.Context
	activeAttemptCancel context.CancelFunc
	bedrock             *bedrockState
	gcp                 *gcpState
	completed           bool
	shouldExit          bool
	noAltScreen         bool

	// otherMethodsOpen switches the picker to the "Sign in another way"
	// submenu (Rust #58427).
	otherMethodsOpen bool
	// activationGuard drops a key held across a picker transition, so one
	// long Enter press cannot open the submenu and submit its first entry.
	activationGuard *activationKeyGuard
	// now is the clock the activation guard reads; tests swap it.
	now func() time.Time
}

type browserStartedMsg struct {
	attemptID uint64
	server    *auth.BrowserLoginServer
	err       error
}

type deviceCodeStartedMsg struct {
	attemptID uint64
	code      *auth.DeviceCode
	err       error
}

type loginCompletedMsg struct {
	attemptID uint64
	err       error
}

type apiKeySavedMsg struct {
	err error
}

func RunAuthFlow(ctx context.Context, options AuthFlowOptions, input io.Reader, output io.Writer) (AuthFlowResult, error) {
	model := newAuthFlowModel(ctx, options)
	programOptions := make([]bubbletea.ProgramOption, 0, 4)
	if ctx != nil {
		programOptions = append(programOptions, bubbletea.WithContext(ctx))
	}
	if input != nil {
		programOptions = append(programOptions, bubbletea.WithInput(input))
	}
	if output != nil {
		programOptions = append(programOptions, bubbletea.WithOutput(output))
	}
	final, err := bubbletea.NewProgram(model, programOptions...).Run()
	if err != nil {
		return AuthFlowResult{}, err
	}
	finalModel, ok := final.(*authFlowModel)
	if !ok || finalModel == nil {
		return AuthFlowResult{}, errors.New("authentication onboarding returned an unexpected model")
	}
	return finalModel.result(), nil
}

func newAuthFlowModel(ctx context.Context, options AuthFlowOptions) *authFlowModel {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(options.CodexHome) == "" {
		options.CodexHome = auth.DefaultCodexHome()
	}
	services := options.services
	if services == nil {
		services = defaultAuthFlowServices()
	}
	apiKeyFromEnv := strings.TrimSpace(options.APIKeyFromEnv)
	if apiKeyFromEnv == "" {
		apiKeyFromEnv = strings.TrimSpace(os.Getenv(auth.OpenAIAPIKeyEnv))
	}
	options.APIKeyFromEnv = apiKeyFromEnv
	model := &authFlowModel{
		noAltScreen: options.NoAltScreen,
		ctx:         ctx,
		options:     options,
		services:    services,
		state:       SignInPickMode,
		width:       80,
	}
	model.highlighted = model.firstSelectableChoice()
	return model
}

func (m *authFlowModel) Init() bubbletea.Cmd {
	return nil
}

func (m *authFlowModel) Update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	if key, ok := keymsg.FromTea(message); ok {
		// Standalone prompts have fixed shortcuts and no keymap, so they take
		// the base-layout fallback unconditionally (Rust #65162
		// Tui::prompt_event_stream).
		message = keymsg.KeyMsg(keymsg.ApplyBaseLayoutShortcut(keymsg.Key(key)))
	} else if mouse, ok := mousemsg.FromTea(message); ok {
		message = mouse
	}
	switch message := message.(type) {
	case bubbletea.WindowSizeMsg:
		if message.Width > 0 {
			m.width = message.Width
		}
		return m, nil
	case browserStartedMsg:
		return m.handleBrowserStarted(message)
	case deviceCodeStartedMsg:
		return m.handleDeviceCodeStarted(message)
	case loginCompletedMsg:
		return m.handleLoginCompleted(message)
	case apiKeySavedMsg:
		m.savingAPIKey = false
		if message.err != nil {
			m.errorMessage = "Failed to save API key: " + message.err.Error()
			return m, nil
		}
		m.errorMessage = ""
		m.state = SignInAPIKeyConfigured
		m.completed = true
		return m, bubbletea.Quit
	case bedrockDiscoveredMsg:
		return m.handleBedrockDiscovered(message)
	case bedrockConfiguredMsg:
		return m.handleBedrockConfigured(message)
	case bedrockGovCloudMsg:
		return m.handleBedrockGovCloud(message)
	case gcpConfiguredMsg:
		return m.handleGCPConfigured(message)
	case keymsg.KeyMsg:
		return m.handleKey(message)
	default:
		return m, nil
	}
}

func (m *authFlowModel) View() bubbletea.View {
	v := bubbletea.NewView(m.viewString())
	v.AltScreen = !m.noAltScreen
	return v
}

func (m *authFlowModel) viewString() string {
	if m.completed || m.shouldExit {
		return ""
	}
	switch m.state {
	case SignInChatGPTContinueInBrowser:
		return m.renderBrowserLogin()
	case SignInChatGPTDeviceCode:
		return m.renderDeviceCodeLogin()
	case SignInChatGPTSuccessMessage:
		return m.renderChatGPTSuccessMessage()
	case SignInChatGPTSuccess:
		return authSuccessStyle.Render("? Signed in with your ChatGPT account")
	case SignInAPIKeyEntry:
		return m.renderAPIKeyEntry()
	case SignInAPIKeyConfigured:
		return authSuccessStyle.Render("? API key configured")
	case SignInBedrock:
		if m.bedrock == nil {
			return ""
		}
		return m.bedrock.render(m.width, m.errorMessage)
	case SignInBedrockConfigured:
		return authSuccessStyle.Render("? Amazon Bedrock configured")
	case SignInGCP:
		if m.gcp == nil {
			return ""
		}
		return m.gcp.render(m.width, m.errorMessage)
	case SignInGCPConfigured:
		return authSuccessStyle.Render("? Google Cloud Vertex AI configured")
	default:
		return m.renderPickMode()
	}
}

func (m *authFlowModel) result() AuthFlowResult {
	return AuthFlowResult{Authenticated: m.completed, ShouldExit: m.shouldExit}
}

func (m *authFlowModel) handleKey(message keymsg.KeyMsg) (bubbletea.Model, bubbletea.Cmd) {
	if message.Type == keymsg.KeyCtrlC {
		m.shouldExit = true
		return m, bubbletea.Batch(m.cancelActiveAttempt(), bubbletea.Quit)
	}
	if m.activationGuard != nil && m.activationGuard.consume(message) {
		return m, nil
	}
	if m.state == SignInBedrock {
		return m.handleBedrockKey(message)
	}
	if m.state == SignInGCP {
		return m.handleGCPKey(message)
	}
	if m.state == SignInAPIKeyEntry {
		return m.handleAPIKeyEntryKey(message)
	}
	if message.Type == keymsg.KeyEsc {
		// Esc backs out of the alternative methods submenu instead of
		// cancelling onboarding (Rust #58427).
		if m.state == SignInPickMode && m.otherMethodsOpen {
			m.closeOtherMethods()
			return m, nil
		}
		switch m.state {
		case SignInChatGPTContinueInBrowser, SignInChatGPTDeviceCode:
			m.state = SignInPickMode
			m.errorMessage = ""
			m.browserURL = ""
			m.browserNotice = ""
			m.deviceCode = nil
			return m, m.cancelActiveAttempt()
		}
		return m, nil
	}
	if m.state == SignInChatGPTSuccessMessage && message.Type == keymsg.KeyEnter {
		m.state = SignInChatGPTSuccess
		m.completed = true
		return m, bubbletea.Quit
	}
	if m.state == SignInChatGPTContinueInBrowser && m.browserURL != "" && isCopyLinkKey(message) {
		m.copyBrowserLoginURL()
		return m, nil
	}
	if m.state != SignInPickMode {
		return m, nil
	}
	switch message.Type {
	case keymsg.KeyUp:
		m.moveHighlight(-1)
		return m, nil
	case keymsg.KeyDown:
		m.moveHighlight(1)
		return m, nil
	case keymsg.KeyEnter:
		return m.activateChoice(m.highlighted, message)
	case keymsg.KeyRunes:
		if len(message.Runes) == 0 {
			return m, nil
		}
		switch strings.ToLower(string(message.Runes)) {
		case "k":
			m.moveHighlight(-1)
		case "j":
			m.moveHighlight(1)
		case "y":
			return m.selectDisplayedOption(0, message)
		case "n":
			return m.selectDisplayedOption(1, message)
		case "q":
			m.shouldExit = true
			return m, bubbletea.Quit
		default:
			if len(message.Runes) == 1 && message.Runes[0] >= '1' && message.Runes[0] <= '9' {
				return m.selectDisplayedOption(int(message.Runes[0]-'1'), message)
			}
		}
	}
	return m, nil
}

// isCopyLinkKey mirrors Rust's `keys::COPY_LINK` press: a plain `c` in the
// browser sign-in step copies the login URL without touching the login attempt.
func isCopyLinkKey(message keymsg.KeyMsg) bool {
	return message.Type == keymsg.KeyRunes && len(message.Runes) == 1 &&
		!message.Alt && message.Runes[0] == 'c'
}

// copyBrowserLoginURL mirrors Rust's onboarding copy shortcut: the sign-in URL
// goes to the clipboard and the result is shown under it. Go's clipboard write
// is synchronous, so Rust's pending/busy/unconfirmed async statuses collapse to
// success or failure.
func (m *authFlowModel) copyBrowserLoginURL() {
	if m == nil || strings.TrimSpace(m.browserURL) == "" {
		return
	}
	if m.services == nil || m.services.copyText == nil {
		m.browserNotice = "Could not copy link: clipboard unavailable"
		return
	}
	if err := m.services.copyText(m.browserURL); err != nil {
		m.browserNotice = "Could not copy link: " + err.Error()
		return
	}
	m.browserNotice = "Copied link to clipboard"
}

func (m *authFlowModel) handleAPIKeyEntryKey(message keymsg.KeyMsg) (bubbletea.Model, bubbletea.Cmd) {
	switch message.Type {
	case keymsg.KeyEsc:
		m.state = SignInPickMode
		m.errorMessage = ""
		m.savingAPIKey = false
		return m, nil
	case keymsg.KeyEnter:
		if m.savingAPIKey {
			return m, nil
		}
		apiKey := strings.TrimSpace(m.apiKey)
		if apiKey == "" {
			m.errorMessage = "API key cannot be empty"
			return m, nil
		}
		m.savingAPIKey = true
		m.errorMessage = ""
		store := auth.NewStoreWithOptions(m.options.CodexHome, m.options.StoreOptions)
		return m, func() bubbletea.Msg {
			return apiKeySavedMsg{err: m.services.saveAPIKey(store, apiKey)}
		}
	case keymsg.KeyBackspace, keymsg.KeyDelete:
		if m.savingAPIKey {
			return m, nil
		}
		if m.apiKeyPrepopulated {
			m.apiKey = ""
			m.apiKeyPrepopulated = false
		} else {
			runes := []rune(m.apiKey)
			if len(runes) > 0 {
				m.apiKey = string(runes[:len(runes)-1])
			}
		}
		m.errorMessage = ""
		return m, nil
	case keymsg.KeyRunes:
		if m.savingAPIKey || message.Alt || len(message.Runes) == 0 {
			return m, nil
		}
		value := string(message.Runes)
		if message.Paste {
			value = strings.TrimSpace(value)
		}
		if value == "" {
			return m, nil
		}
		if m.apiKeyPrepopulated {
			m.apiKey = value
			m.apiKeyPrepopulated = false
		} else {
			m.apiKey += value
		}
		m.errorMessage = ""
	}
	return m, nil
}

func (m *authFlowModel) startChoice(choice AuthChoice) (bubbletea.Model, bubbletea.Cmd) {
	switch choice {
	case AuthChoiceChatGPT:
		if !m.options.ChatGPTAllowed {
			m.errorMessage = chatGPTLoginDisabledMessage
			return m, nil
		}
		attemptID, attemptCtx := m.beginAttempt()
		m.state = SignInChatGPTContinueInBrowser
		m.browserURL = ""
		m.browserNotice = ""
		m.errorMessage = ""
		oauthOptions := m.oauthOptions(true)
		return m, func() bubbletea.Msg {
			server, err := m.services.startBrowser(attemptCtx, oauthOptions)
			return browserStartedMsg{attemptID: attemptID, server: server, err: err}
		}
	case AuthChoiceDeviceCode:
		if !m.options.ChatGPTAllowed {
			m.errorMessage = chatGPTLoginDisabledMessage
			return m, nil
		}
		attemptID, attemptCtx := m.beginAttempt()
		m.state = SignInChatGPTDeviceCode
		m.deviceCode = nil
		m.errorMessage = ""
		oauthOptions := m.oauthOptions(false)
		return m, func() bubbletea.Msg {
			code, err := m.services.requestDeviceCode(attemptCtx, oauthOptions)
			return deviceCodeStartedMsg{attemptID: attemptID, code: code, err: err}
		}
	case AuthChoiceAPIKey:
		if !m.options.APIKeyAllowed {
			m.errorMessage = apiKeyLoginDisabledMessage
			return m, nil
		}
		m.state = SignInAPIKeyEntry
		m.errorMessage = ""
		if m.apiKey == "" && m.options.APIKeyFromEnv != "" {
			m.apiKey = m.options.APIKeyFromEnv
			m.apiKeyPrepopulated = true
		}
	case AuthChoiceBedrock:
		if !m.options.APIKeyAllowed || !m.options.BedrockAllowed {
			m.errorMessage = apiKeyLoginDisabledMessage
			return m, nil
		}
		if m.options.BedrockDiscover == nil {
			m.errorMessage = "Amazon Bedrock setup is unavailable in this build."
			return m, nil
		}
		m.state = SignInBedrock
		m.errorMessage = ""
		m.bedrock = newBedrockStateDiscovering()
		return m, m.discoverBedrockCmd()
	case AuthChoiceGCP:
		if !m.options.APIKeyAllowed || !m.options.GcpAllowed {
			m.errorMessage = apiKeyLoginDisabledMessage
			return m, nil
		}
		if m.options.GcpSetup == nil {
			m.errorMessage = "Google Cloud Vertex AI setup is unavailable in this build."
			return m, nil
		}
		m.state = SignInGCP
		m.errorMessage = ""
		m.gcp = newGCPState()
		return m, nil
	}
	return m, nil
}

func (m *authFlowModel) selectDisplayedOption(index int, key keymsg.KeyMsg) (bubbletea.Model, bubbletea.Cmd) {
	options := m.displayedOptions()
	if index < 0 || index >= len(options) {
		return m, nil
	}
	return m.activateChoice(options[index].Choice, key)
}

// activateChoice runs a picker selection, first arming the activation guard for
// the entries that replace the picker with a submenu or a login step. Rust
// #58427 arms the guard for "Sign in another way" and every alternative method.
func (m *authFlowModel) activateChoice(choice AuthChoice, key keymsg.KeyMsg) (bubbletea.Model, bubbletea.Cmd) {
	if choice == AuthChoiceOtherMethods || isAlternativeAuthChoice(choice) {
		m.activationGuard = newActivationKeyGuard(keyIdentity(key), m.now)
	}
	if choice == AuthChoiceOtherMethods {
		m.openOtherMethods()
		return m, nil
	}
	return m.startChoice(choice)
}

func isAlternativeAuthChoice(choice AuthChoice) bool {
	switch choice {
	case AuthChoiceAPIKey, AuthChoiceBedrock, AuthChoiceGCP:
		return true
	}
	return false
}

func (m *authFlowModel) openOtherMethods() {
	if !m.options.APIKeyAllowed {
		return
	}
	m.otherMethodsOpen = true
	m.highlighted = AuthChoiceAPIKey
	m.errorMessage = ""
}

func (m *authFlowModel) closeOtherMethods() {
	m.otherMethodsOpen = false
	m.highlighted = AuthChoiceOtherMethods
	m.errorMessage = ""
}

func (m *authFlowModel) handleBrowserStarted(message browserStartedMsg) (bubbletea.Model, bubbletea.Cmd) {
	if message.attemptID != m.activeAttemptID || m.state != SignInChatGPTContinueInBrowser {
		return m, cancelBrowserServerCmd(message.server)
	}
	if message.err != nil {
		m.failAttempt(message.err)
		return m, nil
	}
	if message.server == nil {
		m.failAttempt(errors.New("browser login did not start"))
		return m, nil
	}
	m.browserServer = message.server
	m.browserURL = strings.TrimSpace(message.server.AuthURL)
	m.browserNotice = ""
	return m, func() bubbletea.Msg {
		return loginCompletedMsg{attemptID: message.attemptID, err: <-message.server.Done}
	}
}

func (m *authFlowModel) handleDeviceCodeStarted(message deviceCodeStartedMsg) (bubbletea.Model, bubbletea.Cmd) {
	if message.attemptID != m.activeAttemptID || m.state != SignInChatGPTDeviceCode {
		return m, nil
	}
	if message.err != nil {
		m.failAttempt(message.err)
		return m, nil
	}
	if message.code == nil {
		m.failAttempt(errors.New("device code login did not return a code"))
		return m, nil
	}
	m.deviceCode = message.code
	oauthOptions := m.oauthOptions(false)
	attemptCtx := m.activeAttemptCtx
	return m, func() bubbletea.Msg {
		return loginCompletedMsg{
			attemptID: message.attemptID,
			err:       m.services.completeDeviceCode(attemptCtx, oauthOptions, message.code),
		}
	}
}

func (m *authFlowModel) handleLoginCompleted(message loginCompletedMsg) (bubbletea.Model, bubbletea.Cmd) {
	if message.attemptID != m.activeAttemptID {
		return m, nil
	}
	if message.err != nil {
		m.failAttempt(message.err)
		return m, nil
	}
	m.finishAttempt()
	m.errorMessage = ""
	m.state = SignInChatGPTSuccessMessage
	return m, nil
}

func (m *authFlowModel) beginAttempt() (uint64, context.Context) {
	if m.activeAttemptCancel != nil {
		m.activeAttemptCancel()
	}
	m.nextAttemptID++
	m.activeAttemptID = m.nextAttemptID
	attemptCtx, cancel := context.WithCancel(m.ctx)
	m.activeAttemptCtx = attemptCtx
	m.activeAttemptCancel = cancel
	m.browserServer = nil
	return m.activeAttemptID, attemptCtx
}

func (m *authFlowModel) finishAttempt() {
	if m.activeAttemptCancel != nil {
		m.activeAttemptCancel()
	}
	m.activeAttemptCtx = nil
	m.activeAttemptCancel = nil
	m.activeAttemptID = 0
	m.browserServer = nil
}

func (m *authFlowModel) failAttempt(err error) {
	m.finishAttempt()
	m.state = SignInPickMode
	m.browserURL = ""
	m.browserNotice = ""
	m.deviceCode = nil
	if err != nil && !errors.Is(err, context.Canceled) {
		m.errorMessage = err.Error()
	} else {
		m.errorMessage = ""
	}
}

func (m *authFlowModel) cancelActiveAttempt() bubbletea.Cmd {
	cancel := m.activeAttemptCancel
	server := m.browserServer
	m.activeAttemptCtx = nil
	m.activeAttemptCancel = nil
	m.activeAttemptID = 0
	m.browserServer = nil
	if cancel != nil {
		cancel()
	}
	return cancelBrowserServerCmd(server)
}

func cancelBrowserServerCmd(server *auth.BrowserLoginServer) bubbletea.Cmd {
	if server == nil {
		return nil
	}
	return func() bubbletea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Cancel(ctx)
		return nil
	}
}

func (m *authFlowModel) oauthOptions(openBrowser bool) *auth.OAuthOptions {
	return &auth.OAuthOptions{
		CodexHome:        m.options.CodexHome,
		OpenBrowser:      openBrowser,
		ForcedWorkspaces: append([]string(nil), m.options.ForcedWorkspaces...),
		StoreOptions:     m.options.StoreOptions,
		HTTPClient:       m.options.HTTPClient,
	}
}

func (m *authFlowModel) displayedOptions() []AuthOption {
	if m.otherMethodsOpen {
		return AlternativeAuthOptions(m.options.BedrockAllowed, m.options.GcpAllowed)
	}
	return AuthOptionsForPolicyWithProviders(m.options.ChatGPTAllowed, m.options.APIKeyAllowed, m.options.BedrockAllowed, m.options.GcpAllowed)
}

// authOptionsOfferProviderSetup reports whether the picker exposes the Bedrock
// or Vertex AI setup wizards. Rust swaps the paid-plan call to action for the
// neutral "Choose how you want to use Codex." header in that case
// (onboarding/auth.rs render_pick_mode).
func authOptionsOfferProviderSetup(options []AuthOption) bool {
	for _, option := range options {
		switch option.Choice {
		case AuthChoiceBedrock, AuthChoiceGCP:
			return true
		}
	}
	return false
}

func (m *authFlowModel) selectableChoices() []AuthChoice {
	options := m.displayedOptions()
	choices := make([]AuthChoice, 0, len(options))
	for _, option := range options {
		if !option.Disabled {
			choices = append(choices, option.Choice)
		}
	}
	return choices
}

func (m *authFlowModel) firstSelectableChoice() AuthChoice {
	choices := m.selectableChoices()
	if len(choices) == 0 {
		return AuthChoiceChatGPT
	}
	return choices[0]
}

func (m *authFlowModel) moveHighlight(delta int) {
	choices := m.selectableChoices()
	if len(choices) == 0 {
		return
	}
	current := 0
	for index, choice := range choices {
		if choice == m.highlighted {
			current = index
			break
		}
	}
	next := (current + delta) % len(choices)
	if next < 0 {
		next += len(choices)
	}
	m.highlighted = choices[next]
}

func (m *authFlowModel) renderPickMode() string {
	options := m.displayedOptions()
	lines := []string{
		welcomeHeaderLine,
		"  Sign in with ChatGPT to use Codex as part of your paid plan",
		"  or connect an API key for usage-based billing",
		"",
	}
	if m.otherMethodsOpen {
		lines = []string{welcomeHeaderLine, "  Sign in another way", ""}
	} else if m.options.BedrockAllowed || m.options.GcpAllowed {
		lines = []string{welcomeHeaderLine, "  Choose how you want to use Codex.", ""}
	}
	for index, option := range options {
		selected := option.Choice == m.highlighted && !option.Disabled
		prefix := "  "
		if selected {
			prefix = "> "
		}
		label := fmt.Sprintf("%s%d. %s", prefix, index+1, option.Label)
		description := "     " + option.Description
		switch {
		case selected:
			lines = append(lines, authCyanStyle.Render(label), authCyanDimStyle.Render(description))
		case option.Disabled:
			lines = append(lines, authDimStyle.Render(label), authDimStyle.Render("     ChatGPT login is disabled"))
		default:
			lines = append(lines, label, authDimStyle.Render(description))
		}
		lines = append(lines, "")
	}
	if !m.options.APIKeyAllowed {
		lines = append(lines,
			authDimStyle.Render("  API key login is disabled by this workspace. Sign in with ChatGPT to continue."),
			"",
		)
	}
	lines = append(lines, authDimStyle.Render("  Press enter to continue"))
	if m.otherMethodsOpen {
		lines = append(lines, authDimStyle.Render("  Press esc to go back"))
	}
	if m.errorMessage != "" {
		lines = append(lines, "", authErrorStyle.Render(m.errorMessage))
	}
	return strings.Join(lines, "\n")
}

func (m *authFlowModel) renderBrowserLogin() string {
	lines := []string{"  Finish signing in via your browser", ""}
	if m.browserURL == "" {
		lines = append(lines, authDimStyle.Render("  Starting browser login..."), "")
	} else {
		lines = append(lines, "  If the link doesn't open automatically, press c to copy it:")
		if m.browserNotice != "" {
			lines = append(lines, authDimStyle.Render("  "+m.browserNotice))
		}
		lines = append(lines,
			"",
			"  "+authCyanStyle.Underline(true).Render(m.browserURL),
			"",
			"  On a remote or headless machine? Press esc and choose "+authCyanStyle.Render("Sign in with Device Code")+".",
			"",
		)
	}
	lines = append(lines, authDimStyle.Render("  Press esc to cancel"))
	return strings.Join(lines, "\n")
}

func (m *authFlowModel) renderDeviceCodeLogin() string {
	banner := "  Preparing device code login"
	if m.deviceCode != nil {
		banner = "  Finish signing in via your browser"
	}
	lines := []string{banner, ""}
	if m.deviceCode == nil {
		lines = append(lines, authDimStyle.Render("  Requesting a one-time code..."), "")
	} else {
		lines = append(lines,
			"  1. Open this link in your browser and sign in",
			"",
			"  "+authCyanStyle.Underline(true).Render(strings.TrimSpace(m.deviceCode.VerificationURL)),
			"",
			"  2. Enter this one-time code after you are signed in (expires in 15 minutes)",
			"",
			"  "+authCyanStyle.Bold(true).Render(strings.TrimSpace(m.deviceCode.UserCode)),
			"",
			authDimStyle.Render("  Continue only if you started this login in Codex. If a website or another person gave you this code, cancel."),
			"",
		)
	}
	lines = append(lines, authDimStyle.Render("  Press esc to cancel"))
	return strings.Join(lines, "\n")
}

func (m *authFlowModel) renderChatGPTSuccessMessage() string {
	// Rust #49031 ("Clarify ChatGPT sign-in success copy", upstream
	// d8fc718809) drops the "Before you start" preamble and opens the success
	// screen with "You're in control" instead of "Decide how much autonomy you
	// want to grant Codex"
	// (codex-rs/tui/src/onboarding/auth.rs::render_chatgpt_success_message,
	// covered upstream by chatgpt_success_message_renders_osc8_hyperlinks).
	// Go renders the reduced variant of that screen: Rust's docs line,
	// "Codex can make mistakes", the plan line and the preferences line were
	// never part of this Go screen (see b714fb7a), so only the lines Go shares
	// with Rust carry the new copy.
	return strings.Join([]string{
		authSuccessStyle.Render("? Signed in with your ChatGPT account"),
		"",
		"  You're in control",
		authDimStyle.Render("  Review the code it writes and commands it runs"),
		"",
		authCyanStyle.Render("  Press enter to continue"),
	}, "\n")
}

func (m *authFlowModel) renderAPIKeyEntry() string {
	input := m.apiKey
	if input == "" {
		input = authDimStyle.Render("Paste or type your API key")
	}
	inputWidth := m.width - 8
	if inputWidth < 24 {
		inputWidth = 24
	}
	if inputWidth > 72 {
		inputWidth = 72
	}
	box := authInputBoxStyle.Copy().Width(inputWidth).Render(input)
	lines := []string{
		"> " + lipgloss.NewStyle().Bold(true).Render("Use your own OpenAI API key for usage-based billing"),
		"",
		// Rust #49361: credentials can live in a keyring backend, so the entry
		// prompt must not claim the key is written to auth.json. Rust
		// onboarding::auth snapshots api_key_entry / api_key_entry_narrow.
		"  Paste or type your API key below.",
		"",
	}
	if m.apiKeyPrepopulated {
		lines = append(lines,
			"  Detected OPENAI_API_KEY environment variable.",
			authDimStyle.Render("  Paste a different key if you prefer to use another account."),
			"",
		)
	}
	lines = append(lines, box, "")
	if m.savingAPIKey {
		lines = append(lines, authDimStyle.Render("  Saving API key..."))
	} else {
		lines = append(lines,
			authDimStyle.Render("  Press enter to save"),
			authDimStyle.Render("  Press esc to go back"),
		)
	}
	if m.errorMessage != "" {
		lines = append(lines, "", authErrorStyle.Render(m.errorMessage))
	}
	return strings.Join(lines, "\n")
}
