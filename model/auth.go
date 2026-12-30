package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"codex_go/agent"
	"codex_go/auth"
	"codex_go/codexapi"
	"codex_go/envutil"
)

const BedrockAPIKeyUnsupportedMessage = "Bedrock API key auth is only supported by the Amazon Bedrock model provider"
const defaultProviderAuthCommandTimeoutMS uint64 = DefaultProviderAuthTimeoutMS

type AuthHeaders struct {
	Headers                http.Header
	SignRequest            RequestSigner
	AgentIdentityTelemetry *codexapi.AgentIdentityTelemetry
	// GatewayBindings bind a prepared request to the gateway OAuth sessions
	// that supplied its headers. Logout/replacement invalidates queued work.
	GatewayBindings []auth.OAuthSessionBinding
}

type RequestSigner func(ctx context.Context, request *http.Request, body []byte) (*SignedRequest, error)

type SignedRequest struct {
	Body []byte
}

// CheckGatewayBindings rejects a prepared request whose gateway sign-in was
// removed or replaced after headers were resolved (Rust OAuthSessionBinding).
func (h *AuthHeaders) CheckGatewayBindings() error {
	if h == nil {
		return nil
	}
	for _, binding := range h.GatewayBindings {
		if !binding.IsCurrent() {
			return errors.New("Gateway sign-in changed. Please retry the request.")
		}
	}
	return nil
}

func (h *AuthHeaders) Apply(ctx context.Context, request *http.Request, body []byte) error {
	_, err := h.ApplyRequest(ctx, request, body)
	return err
}

func (h *AuthHeaders) ApplyRequest(ctx context.Context, request *http.Request, body []byte) (*SignedRequest, error) {
	if h == nil || request == nil {
		return &SignedRequest{Body: body}, nil
	}
	if err := h.CheckGatewayBindings(); err != nil {
		return nil, err
	}
	addHeaders(request.Header, h.Headers)
	if h.SignRequest != nil {
		signed, err := h.SignRequest(ctx, request, body)
		if err != nil {
			return nil, err
		}
		if signed == nil {
			signed = &SignedRequest{Body: body}
		}
		if signed.Body == nil {
			signed.Body = body
		}
		applySignedRequestBody(request, signed.Body)
		return signed, nil
	}
	return &SignedRequest{Body: body}, nil
}

func applySignedRequestBody(request *http.Request, body []byte) {
	if request == nil || body == nil {
		return
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	request.ContentLength = int64(len(body))
}

func ResolveProviderAuth(snapshot *auth.AuthDotJSON, provider ProviderInfo) (AuthHeaders, error) {
	if provider.Auth != nil {
		authInfo := *provider.Auth
		if provider.IsGCP() && provider.CredentialFile != nil {
			authInfo.Env = cloneAuthEnv(authInfo.Env)
			authInfo.Env[GCPCredentialFileEnvVar] = *provider.CredentialFile
		}
		return ResolveProviderCommandAuth(context.Background(), &authInfo)
	}
	if bearer, err := bearerTokenForProvider(provider); err != nil {
		return AuthHeaders{}, err
	} else if bearer != "" {
		return BearerAuthHeaders(bearer, "", auth.IsFedrampAPIKey(bearer)), nil
	}
	// Rust #39214: providers that do not require OpenAI auth and have no
	// configured auth must not inherit ambient authentication headers
	// (bearer token, ChatGPT-Account-ID, ...).
	if !provider.RequiresOpenAIAuth && provider.Auth == nil {
		return AuthHeaders{Headers: http.Header{}}, nil
	}
	if snapshot != nil && snapshot.Mode() == "bedrock-api-key" {
		return AuthHeaders{}, errors.New(BedrockAPIKeyUnsupportedMessage)
	}
	if snapshot == nil {
		// Rust #55607: a provider that requires Codex auth must not send a
		// request when managed authentication is unavailable (for example after
		// a logout or an account switch). The error is transient so callers can
		// retry once credentials return without treating it as a build failure.
		return AuthHeaders{}, fmt.Errorf("%w: managed authentication is unavailable", codexapi.ErrAuthTransient)
	}
	return AuthHeadersFromAuth(*snapshot)
}

func AuthHeadersFromAuth(snapshot auth.AuthDotJSON) (AuthHeaders, error) {
	switch (&snapshot).Mode() {
	case "api-key":
		// A FedRAMP issuance marker routes the request and adds the header while
		// the complete key still authenticates (Rust #57178).
		return BearerAuthHeaders(snapshot.OpenAIAPIKey, "", auth.IsFedrampAPIKey(snapshot.OpenAIAPIKey)), nil
	case "personal-access-token":
		return BearerAuthHeaders(snapshot.PersonalAccessToken, accountIDFromMap(snapshot.Tokens), fedrampFromMap(snapshot.Tokens)), nil
	case "agent-identity":
		return agentIdentityAuthHeaders(&snapshot)
	case "chatgpt", "chatgptAuthTokens":
		token := tokenFromMap(snapshot.Tokens)
		return BearerAuthHeaders(token, accountIDFromMap(snapshot.Tokens), fedrampFromMap(snapshot.Tokens)), nil
	case "bedrock-api-key":
		return AuthHeaders{}, errors.New(BedrockAPIKeyUnsupportedMessage)
	default:
		return AuthHeaders{Headers: http.Header{}}, nil
	}
}

func agentIdentityAuthHeaders(snapshot *auth.AuthDotJSON) (AuthHeaders, error) {
	record := auth.AgentIdentityRecordFromAuth(snapshot)
	if record == nil {
		return AuthHeaders{Headers: http.Header{}}, errors.New("agent identity auth does not expose a bearer token")
	}
	if record.TaskID == nil || strings.TrimSpace(*record.TaskID) == "" {
		return AuthHeaders{Headers: http.Header{}}, errors.New("agent identity auth is missing task id")
	}
	key := &agent.IdentityKey{
		AgentRuntimeID:        record.AgentRuntimeID,
		PrivateKeyPKCS8Base64: record.AgentPrivateKey,
	}
	headers := http.Header{}
	if strings.TrimSpace(record.AccountID) != "" {
		headers.Set("ChatGPT-Account-ID", strings.TrimSpace(record.AccountID))
	}
	if record.ChatGPTAccountFedRAMP {
		headers.Set("X-OpenAI-Fedramp", "true")
	}
	taskID := strings.TrimSpace(*record.TaskID)
	return AuthHeaders{
		Headers: headers,
		AgentIdentityTelemetry: &codexapi.AgentIdentityTelemetry{
			AgentID: strings.TrimSpace(record.AgentRuntimeID),
			TaskID:  taskID,
		},
		SignRequest: func(_ context.Context, request *http.Request, body []byte) (*SignedRequest, error) {
			headerValue, err := agent.AuthorizationHeaderForAgentTask(key, taskID, time.Time{})
			if err != nil {
				return nil, err
			}
			if request != nil {
				request.Header.Set("Authorization", headerValue)
			}
			return &SignedRequest{Body: body}, nil
		},
	}, nil
}

func BearerAuthHeaders(token, accountID string, fedramp bool) AuthHeaders {
	headers := http.Header{}
	if strings.TrimSpace(token) != "" {
		headers.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	if strings.TrimSpace(accountID) != "" {
		headers.Set("ChatGPT-Account-ID", strings.TrimSpace(accountID))
	}
	if fedramp {
		headers.Set("X-OpenAI-Fedramp", "true")
	}
	return AuthHeaders{Headers: headers}
}

func ResolveProviderCommandAuth(ctx context.Context, info *ProviderAuthInfo) (AuthHeaders, error) {
	if info == nil {
		return AuthHeaders{Headers: http.Header{}}, nil
	}
	command := strings.TrimSpace(info.Command)
	if command == "" {
		return AuthHeaders{}, errors.New("provider auth.command must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := providerAuthCommandTimeout(info)
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(execCtx, resolveProviderAuthProgram(command, info.CWD), info.Args...)
	if len(info.Env) > 0 {
		cmd.Env = append(os.Environ(), sortedEnvAssignments(info.Env)...)
	}
	if cwd := strings.TrimSpace(info.CWD); cwd != "" {
		cmd.Dir = cwd
	}
	// Rust #48483: the provider auth helper is piped, so it must not allocate a
	// console window when the CLI itself has no console.
	envutil.SuppressConsoleWindow(cmd)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	// Rust #69830: the helper may write credentials to stderr, so it is
	// discarded and never reaches the refresh error.
	cmd.Stderr = nil
	err := cmd.Run()
	if execCtx.Err() != nil {
		return AuthHeaders{}, providerAuthCommandContextError(ctx, execCtx, command, timeout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return AuthHeaders{}, fmt.Errorf("provider auth command `%s` exited with status %w", command, exitErr)
		}
		// Preserve the underlying error so callers can classify spawn failures
		// (for example exec.ErrNotFound for a missing gcloud).
		return AuthHeaders{}, fmt.Errorf("provider auth command `%s` failed to start: %w", command, err)
	}
	output := stdout.Bytes()
	if !utf8.Valid(output) {
		return AuthHeaders{}, fmt.Errorf("provider auth command `%s` wrote non-UTF-8 data to stdout", command)
	}
	token := tokenFromProviderAuthOutput(output)
	if token == "" {
		return AuthHeaders{}, fmt.Errorf("provider auth command `%s` produced an empty token", command)
	}
	if strings.HasPrefix(strings.ToLower(token), "bearer ") {
		token = strings.TrimSpace(token[len("bearer "):])
	}
	return BearerAuthHeaders(token, "", false), nil
}

// providerAuthCommandContextError mirrors Rust's provider auth command
// timeout: a provider timeout reports the command and its configured limit,
// while caller cancellation and caller deadlines keep their context error.
func providerAuthCommandContextError(ctx context.Context, execCtx context.Context, command string, timeout time.Duration) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return &providerAuthCommandTimeoutError{command: command, timeoutMS: timeout.Milliseconds()}
	}
	return execCtx.Err()
}

type providerAuthCommandTimeoutError struct {
	command   string
	timeoutMS int64
}

func (e *providerAuthCommandTimeoutError) Error() string {
	return fmt.Sprintf("provider auth command `%s` timed out after %d ms", e.command, e.timeoutMS)
}

func (e *providerAuthCommandTimeoutError) Unwrap() error {
	return context.DeadlineExceeded
}

func providerAuthCommandTimeout(info *ProviderAuthInfo) time.Duration {
	if info == nil || info.TimeoutMS == 0 {
		return time.Duration(defaultProviderAuthCommandTimeoutMS) * time.Millisecond
	}
	return time.Duration(info.TimeoutMS) * time.Millisecond
}

func resolveProviderAuthProgram(command string, cwd string) string {
	command = strings.TrimSpace(command)
	if command == "" || filepath.IsAbs(command) || !strings.ContainsAny(command, `/\`) {
		return command
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return filepath.Clean(command)
	}
	return filepath.Clean(filepath.Join(cwd, command))
}

func tokenFromProviderAuthOutput(output []byte) string {
	text := strings.TrimSpace(string(output))
	if text == "" {
		return ""
	}
	if token := tokenFromProviderAuthJSON(text); token != "" {
		return token
	}
	if strings.Contains(text, `\"`) {
		if token := tokenFromProviderAuthJSON(strings.ReplaceAll(text, `\"`, `"`)); token != "" {
			return token
		}
	}
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(line)
}

func tokenFromProviderAuthJSON(text string) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"authorization", "token", "access_token", "bearer_token"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func bearerTokenForProvider(provider ProviderInfo) (string, error) {
	if key, err := (&provider).APIKey(); err != nil || key != "" {
		return key, err
	}
	if strings.TrimSpace(provider.ExperimentalBearerToken) != "" {
		return strings.TrimSpace(provider.ExperimentalBearerToken), nil
	}
	return "", nil
}

func tokenFromMap(values map[string]any) string {
	for _, key := range []string{"access_token", "id_token", "token"} {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func accountIDFromMap(values map[string]any) string {
	for _, key := range []string{"account_id", "chatgpt_account_id", "accountId", "chatgptAccountId"} {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func fedrampFromMap(values map[string]any) bool {
	for _, key := range []string{"is_fedramp_account", "chatgpt_account_is_fedramp", "chatgptAccountIsFedramp", "fedramp"} {
		if value, ok := values[key].(bool); ok {
			return value
		}
	}
	return false
}

// cloneAuthEnv copies a provider auth command environment.
func cloneAuthEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for key, value := range env {
		out[key] = value
	}
	return out
}

// sortedEnvAssignments renders KEY=VALUE pairs in a stable order.
func sortedEnvAssignments(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+env[key])
	}
	return out
}
