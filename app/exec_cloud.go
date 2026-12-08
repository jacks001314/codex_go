package app

// Rust #65586: `codex exec --cloud` submits one noninteractive turn to the
// hosted Cloud backend with the saved ChatGPT login instead of a local model.
// The Cloud backend serves the same app-server protocol, so the turn reuses the
// `codex exec --remote` processors over an in-process transport.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
	"codex_go/config"
	codexexec "codex_go/exec"
	"codex_go/gitutil"
	"codex_go/prompt"
	"codex_go/sandbox"
	"codex_go/turn"

	"github.com/google/uuid"
)

// cloudExecImageBudget bounds the aggregate inline image payload of one Cloud
// submission (Rust #65586).
const cloudExecImageBudget = 4 * 1024 * 1024

// runCloudExecRequest returns (false, nil) when `--cloud` does not apply so the
// caller keeps the local or remote exec path.
func runCloudExecRequest(ctx context.Context, parsed *cli.Parsed, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	if parsed == nil {
		return false, nil
	}
	if err := validateCloudExecOptions(parsed); err != nil {
		return true, err
	}
	if !cloudExecRequested(parsed) {
		return false, nil
	}
	return true, runCloudExec(ctx, parsed, stdin, stdout, stderr)
}

func cloudExecRequested(parsed *cli.Parsed) bool {
	return parsed != nil && (parsed.Exec.Cloud || parsed.Root.Cloud)
}

func cloudExecEnvironment(parsed *cli.Parsed) string {
	if parsed == nil {
		return ""
	}
	return firstNonEmptyLocal(strings.TrimSpace(parsed.Exec.CloudEnvironment), strings.TrimSpace(parsed.Root.CloudEnvironment))
}

// validateCloudExecOptions mirrors Rust remote::validate_cloud: the Cloud backend
// owns permissions, the environment, and the model of a resumed thread, so any
// explicit local setting it cannot enforce is rejected before connecting.
func validateCloudExecOptions(parsed *cli.Parsed) error {
	if parsed == nil {
		return nil
	}
	environment := cloudExecEnvironment(parsed)
	if !cloudExecRequested(parsed) {
		if environment != "" {
			return errors.New("--env requires --cloud")
		}
		return nil
	}
	shared := parsed.Exec.Shared
	rootShared := parsed.Root.Shared
	localOnly := shared.OSS || rootShared.OSS ||
		strings.TrimSpace(shared.OSSProvider) != "" || strings.TrimSpace(rootShared.OSSProvider) != "" ||
		strings.TrimSpace(shared.Profile) != "" || strings.TrimSpace(rootShared.Profile) != "" ||
		strings.TrimSpace(shared.Sandbox) != "" ||
		shared.ApproveForMe || rootShared.ApproveForMe ||
		shared.DangerouslyBypassApprovalsAndSandbox || rootShared.DangerouslyBypassApprovalsAndSandbox ||
		shared.DangerouslyBypassHookTrust || rootShared.DangerouslyBypassHookTrust ||
		shared.Worktree || rootShared.Worktree ||
		len(shared.AddDirs) > 0 || len(rootShared.AddDirs) > 0
	if localOnly {
		return errors.New("--cloud cannot apply local provider, profile, permission, or worktree options")
	}
	overrides, err := config.ParseOverrides(append(append([]string(nil), parsed.Root.ConfigOverrides...), parsed.Exec.ConfigOverrides...))
	if err != nil {
		return err
	}
	modelOverridden := strings.TrimSpace(shared.Model) != "" || strings.TrimSpace(rootShared.Model) != ""
	for _, override := range overrides {
		switch override.Path {
		case "model":
			modelOverridden = true
		case "forced_login_method", "forced_chatgpt_workspace_id", "cli_auth_credentials_store", "features.tui_multi_backend":
		default:
			if strings.HasPrefix(override.Path, "tui.") {
				continue
			}
			return fmt.Errorf("--cloud cannot enforce the local config override %s", override.Path)
		}
	}
	if parsed.Exec.Subcommand == "resume" && (environment != "" || modelOverridden) {
		return errors.New("Cloud resume uses the thread's saved environment and model")
	}
	if strings.TrimSpace(parsed.Exec.Remote) != "" || strings.TrimSpace(parsed.Root.Remote) != "" ||
		strings.TrimSpace(parsed.Exec.RemoteAuthEnv) != "" || strings.TrimSpace(parsed.Root.RemoteAuthEnv) != "" {
		return errors.New("--cloud cannot be combined with --remote")
	}
	if parsed.Exec.Trust || parsed.Exec.Ephemeral || parsed.Exec.IgnoreRules ||
		strings.TrimSpace(parsed.Exec.ThreadSource) != "" ||
		strings.TrimSpace(parsed.Exec.CyberAccessProgram) != "" ||
		strings.TrimSpace(parsed.Exec.OutputSchema) != "" {
		return errors.New("--cloud does not support --trust, --ephemeral, --ignore-rules, --thread-source, --cyber-access-program or --output-schema")
	}
	switch parsed.Exec.Subcommand {
	case "fork", "review":
		return errors.New("Cloud does not support exec fork or review")
	}
	return nil
}

// runCloudExec mirrors Rust remote::run_cloud + run_turn for the exec host.
func runCloudExec(ctx context.Context, parsed *cli.Parsed, stdin io.Reader, stdout, stderr io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	workingDir := execProjectTrustCWD(parsed)
	loaded, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		RawOverrides:    append(append([]string(nil), parsed.Root.ConfigOverrides...), parsed.Exec.ConfigOverrides...),
		EnableFeatures:  parsed.Root.EnableFeatures,
		DisableFeatures: parsed.Root.DisableFeatures,
		CWD:             workingDir,
	})
	if err != nil {
		return err
	}
	if err := validateCloudExecConfig(loaded); err != nil {
		return err
	}
	if !parsed.Exec.SkipGitRepoCheck {
		if root, rootErr := gitutil.DiscoverGitRoot(ctx, workingDir); rootErr != nil || strings.TrimSpace(root) == "" {
			return errors.New("Not inside a trusted directory and --skip-git-repo-check was not specified.")
		}
	}
	sessionID, promptText, err := resolveCloudExecTurn(parsed, stdin, stderr)
	if err != nil {
		return err
	}
	input, err := cloudExecInputs(parsed, promptText)
	if err != nil {
		return err
	}
	// Rust #66219: a blocked remote write must keep its line intact and stay
	// interruptible, so the renderer writes through the backpressure writer.
	renderer := codexexec.NewRemoteTurnRenderer(codexexec.WrapOutputBackpressure(ctx, stdout), codexexec.WrapOutputBackpressure(ctx, stderr), parsed.Exec.JSON, parsed.Exec.Color, parsed.Exec.LastMessageFile)
	client, cloudClient, err := openCloudExecClient(ctx, codexHome, loaded)
	if err != nil {
		return err
	}
	defer client.close()
	defer cloudClient.Close()
	// Cloud environment selection travels outside the app-server wire: a named
	// saved environment, otherwise the project inferred from the working
	// directory's GitHub origin for a fresh thread.
	if sessionID == "" {
		if environment := strings.TrimSpace(cloudExecEnvironment(parsed)); environment != "" {
			cloudClient.SetEnvironmentSelection(cloudclient.SavedEnvironmentSelection(environment))
		} else if project := resolveCloudProjectFromCWD(ctx, workingDir); project != nil {
			cloudClient.SetLocalProject(project)
			cloudClient.SetEnvironmentSelection(cloudclient.ProjectEnvironmentSelection(project))
		}
	}
	model := ""
	if cloudExecSelectsModel(parsed) {
		model = firstNonEmptyLocal(
			strings.TrimSpace(parsed.Exec.Shared.Model),
			strings.TrimSpace(parsed.Root.Shared.Model),
			loadedConfigString(loaded, "model"),
		)
	}
	turnParams := turn.TurnStartParams{
		TurnTrigger:         "exec",
		ClientUserMessageID: uuid.NewString(),
		Input:               input,
	}
	return runCloudExecTurn(ctx, client, renderer, stderr, sessionID, model, turnParams)
}

// runCloudExecTurn starts or resumes the Cloud thread and streams the turn.
func runCloudExecTurn(ctx context.Context, client *remoteAppServerTUIClient, renderer *codexexec.RemoteTurnRenderer, stderr io.Writer, sessionID string, model string, turnParams turn.TurnStartParams) error {
	var thread *appserver.Thread
	approvalPolicy := sandbox.ApprovalOnRequest
	approvalsReviewer := string(config.ApprovalsReviewerUser)
	if sessionID != "" {
		var resumed appserver.ThreadResumeResponse
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadResume, appserver.ThreadResumeParams{
			ThreadID:     sessionID,
			ExcludeTurns: true,
		}, &resumed); err != nil {
			return err
		}
		thread = resumed.Thread
		approvalPolicy, approvalsReviewer = remoteExecApprovalSettings(resumed.ApprovalPolicy, resumed.ApprovalsReviewer)
	} else {
		var started appserver.ThreadStartResponse
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadStart, appserver.ThreadStartParams{
			Model: model,
		}, &started); err != nil {
			return err
		}
		thread = started.Thread
		approvalPolicy, approvalsReviewer = remoteExecApprovalSettings(started.ApprovalPolicy, started.ApprovalsReviewer)
	}
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return errors.New("app-server did not return a thread")
	}
	if strings.EqualFold(strings.TrimSpace(thread.Status.Type), "active") {
		return errors.New("remote thread already has an active turn")
	}
	if err := renderer.PrintThreadStarted(thread.ID); err != nil {
		return err
	}
	codexexec.WarnIfHumanApproval(stderr, approvalPolicy, approvalsReviewer, false)

	turnParams.ThreadID = thread.ID
	var response turn.TurnStartResponse
	if startErr := remoteSessionRequest(ctx, client, appserver.MethodTurnStart, turnParams, &response); startErr != nil {
		// Cloud reports local preflight rejections as JSON-RPC invalid params.
		// Anything else keeps the thread id and message id so the operator can
		// inspect the accepted submission before retrying.
		if cloudInvalidParamsError(startErr) {
			return startErr
		}
		return fmt.Errorf("Check Cloud thread %s (message %s) before retrying submission: %w", thread.ID, turnParams.ClientUserMessageID, startErr)
	}
	current := remoteExecTurn{
		threadID:    thread.ID,
		turnID:      strings.TrimSpace(response.Turn.ID),
		ephemeral:   thread.Ephemeral,
		historyMode: strings.TrimSpace(string(thread.HistoryMode)),
	}
	state := &remoteExecState{started: map[string]bool{}}
	mode := &remoteExecMode{cloud: true}

	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	go func() {
		if _, ok := <-interrupts; !ok {
			return
		}
		if current.turnID == "" {
			return
		}
		_, _ = client.sendRequest(ctx, appserver.MethodTurnInterrupt, turn.TurnInterruptParams{
			ThreadID: current.threadID,
			TurnID:   current.turnID,
		})
	}()

	failed, err := streamRemoteExecTurn(ctx, client, renderer, current, state, mode)
	if finishErr := renderer.Finish(); err == nil {
		err = finishErr
	}
	if err != nil {
		return err
	}
	if failed {
		return &ExitError{Code: 1, Silent: true}
	}
	return nil
}

// resolveCloudExecTurn mirrors Rust remote::prepare for the Cloud path: a fresh
// prompt, or `exec resume <UUID> [PROMPT]`.
func resolveCloudExecTurn(parsed *cli.Parsed, stdin io.Reader, stderr io.Writer) (string, string, error) {
	exec := parsed.Exec
	switch exec.Subcommand {
	case "":
		resolved, err := prompt.ResolveRootPrompt(exec.Prompt, stdin, stderr)
		return "", resolved, err
	case "resume":
		if exec.Resume.Last || exec.Resume.All {
			return "", "", errors.New("remote resume requires a thread UUID")
		}
		id := strings.TrimSpace(exec.Resume.SessionID)
		if _, err := uuid.Parse(id); err != nil {
			return "", "", errors.New("remote resume requires a thread UUID")
		}
		promptArg := exec.Resume.Prompt
		if strings.TrimSpace(promptArg) == "" {
			promptArg = exec.Prompt
		}
		resolved, err := prompt.ResolveExecPrompt(promptArg, stdin, stderr)
		return id, resolved, err
	default:
		return "", "", errors.New("--remote supports exec and exec resume")
	}
}

// cloudExecInputs snapshots the prompt and any image attachments into the typed
// input the Cloud backend accepts.
func cloudExecInputs(parsed *cli.Parsed, promptText string) ([]turn.TurnUserInput, error) {
	var inputs []turn.TurnUserInput
	imageBytes := 0
	for _, path := range append(append([]string(nil), parsed.Root.Shared.Images...), parsed.Exec.Shared.Images...) {
		url, err := portableLocalImageURL(path)
		if err != nil {
			return nil, err
		}
		imageBytes += len(url)
		if imageBytes > cloudExecImageBudget {
			return nil, errors.New("Cloud image attachments exceed 4 MiB")
		}
		inputs = append(inputs, turn.TurnUserInput{Type: "image", URL: url})
	}
	inputs = append(inputs, turn.TurnUserInput{Type: "text", Text: promptText})
	return inputs, nil
}

// cloudExecSelectsModel mirrors Rust: only an explicit model override selects the
// model of a fresh Cloud thread.
func cloudExecSelectsModel(parsed *cli.Parsed) bool {
	if parsed == nil {
		return false
	}
	if strings.TrimSpace(parsed.Exec.Shared.Model) != "" || strings.TrimSpace(parsed.Root.Shared.Model) != "" {
		return true
	}
	overrides, err := config.ParseOverrides(append(append([]string(nil), parsed.Root.ConfigOverrides...), parsed.Exec.ConfigOverrides...))
	if err != nil {
		return false
	}
	for _, override := range overrides {
		if override.Path == "model" {
			return true
		}
	}
	return false
}

// validateCloudExecConfig mirrors Rust cloud_backend::validate_cli_config: the
// hosted Cloud backend cannot enforce managed execution requirements and only
// speaks to the production ChatGPT backend.
func validateCloudExecConfig(loaded *config.Config) error {
	if loaded == nil {
		return errors.New("Failed to load the configuration for Cloud.")
	}
	if auth.IsWorkloadIdentitySelected() {
		return errors.New("Cloud is unavailable with workload identity")
	}
	if baseURL := strings.TrimSpace(loaded.ChatGPTBaseURL()); baseURL != "" && baseURL != config.DefaultChatGPTBaseURL {
		return errors.New("Cloud requires the production ChatGPT backend")
	}
	if !cloudExecRequirementsEnforceable(loaded.Requirements) {
		return errors.New("Cloud cannot enforce managed execution requirements")
	}
	return nil
}

// cloudExecRequirementsEnforceable reports whether managed requirements hold
// nothing beyond the login restrictions the Cloud client checks itself.
func cloudExecRequirementsEnforceable(requirements *config.ConfigRequirements) bool {
	if requirements == nil {
		return true
	}
	scoped := *requirements
	scoped.AllowedLoginMethods = nil
	scoped.AllowedChatGPTWorkspaces = nil
	scoped.CliAuthCredentialsStore = nil
	return reflect.DeepEqual(scoped, config.ConfigRequirements{})
}

// openCloudExecClient connects the hosted Cloud backend with the saved ChatGPT
// login. The exec path never consults CODEX_API_KEY, so an exported API key
// cannot replace or clear the stored login (Rust #65586).
func openCloudExecClient(ctx context.Context, codexHome string, loaded *config.Config) (*remoteAppServerTUIClient, *cloudbackend.Client, error) {
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	saved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Load()
	if err != nil {
		return nil, nil, err
	}
	if saved == nil {
		return nil, nil, errors.New("Sign in with ChatGPT and reopen Codex to use Cloud.")
	}
	fedramp, _ := saved.Tokens["chatgpt_account_is_fedramp"].(bool)
	if saved.Mode() != "chatgpt" || fedramp {
		return nil, nil, errors.New("This account is not supported by the cloud conversation preview.")
	}
	accessToken, _ := saved.Tokens["access_token"].(string)
	accountID := cloudTUIAuthString(saved.Tokens, "account_id", "chatgpt_account_id")
	if strings.TrimSpace(accessToken) == "" || strings.TrimSpace(accountID) == "" {
		return nil, nil, errors.New("Cloud requires a selected account.")
	}
	if expiry, ok := auth.JWTAccessTokenExpiration(accessToken); ok && !expiry.IsZero() && !time.Now().Before(expiry) {
		return nil, nil, errors.New("Your ChatGPT credential expired. Reopen Codex to reconnect.")
	}
	source, err := cloudclient.New(cloudTUIOrigin, cloudclient.Credentials{
		BearerToken: accessToken,
		AccountID:   accountID,
	})
	if err != nil {
		return nil, nil, errors.New("Could not connect to Cloud. Reopen Codex to reconnect.")
	}
	account, err := json.Marshal(auth.GetAccountResponse{
		Account:            auth.AccountFromAuth(saved),
		RequiresOpenAIAuth: true,
	})
	if err != nil {
		source.Close()
		return nil, nil, err
	}
	cloudClient := cloudbackend.ConnectWithOptions(ctx, source, account, cloudbackend.ConnectOptions{
		IdleRecovery: cloudbackend.IdleRecoveryOptions{
			LoginCurrent: cloudTUILoginChecker(accessToken, accountID),
		},
	})
	client := &remoteAppServerTUIClient{
		transport:        newCloudAppServerTransport(ctx, cloudClient),
		threadParamsMode: ThreadParamsModeCloud,
		execClient:       true,
		brokers:          newRemoteTUIBrokers(),
	}
	if err := client.initialize(ctx); err != nil {
		client.close()
		cloudClient.Close()
		return nil, nil, err
	}
	return client, cloudClient, nil
}

// cloudInvalidParamsError reports the JSON-RPC invalid-params rejection the Cloud
// backend uses for local preflight failures (Rust #65586).
func cloudInvalidParamsError(err error) bool {
	var rpcErr *remoteRPCError
	if errors.As(err, &rpcErr) {
		return rpcErr.Code == -32602
	}
	return false
}

// loadedConfigString reads one trimmed string value from the loaded config.
func loadedConfigString(loaded *config.Config, key string) string {
	if loaded == nil || loaded.Values == nil {
		return ""
	}
	return strings.TrimSpace(configStringValue(loaded.Values[key]))
}
