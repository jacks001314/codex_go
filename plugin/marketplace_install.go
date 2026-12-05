package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"codex_go/envutil"
)

const InstalledMarketplacesDir = ".tmp/marketplaces"
const InstalledMarketplacePluginsDir = "plugins"

// marketplaceInstallStateFilename keeps activated marketplace revision state
// out of config.toml (Rust #39595).
const marketplaceInstallStateFilename = ".codex-marketplace-install.json"

type marketplaceInstallState struct {
	LastUpdated  string `json:"last_updated"`
	LastRevision string `json:"last_revision"`
}

func installedMarketplaceRevision(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(root, marketplaceInstallStateFilename))
	if err != nil {
		return ""
	}
	var state marketplaceInstallState
	if err := json.Unmarshal(data, &state); err != nil {
		return ""
	}
	return strings.TrimSpace(state.LastRevision)
}

func writeMarketplaceInstallState(root string, revision string) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	state := marketplaceInstallState{
		LastUpdated:  time.Now().UTC().Format(time.RFC3339),
		LastRevision: strings.TrimSpace(revision),
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, marketplaceInstallStateFilename), data, 0o600)
}

type MarketplaceMaterializer interface {
	MaterializeMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error
}

type MarketplacePluginMaterializer interface {
	MaterializeMarketplacePlugin(source *ParsedMarketplaceSource, destination string) error
}

type MarketplaceUpgrader interface {
	UpgradeMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error
}

type MarketplaceRevisionResolver interface {
	MarketplaceRevision(source *ParsedMarketplaceSource) (string, error)
}

type MarketplaceMaterializerFunc func(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error

func (f MarketplaceMaterializerFunc) MaterializeMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error {
	return f(source, sparsePaths, destination)
}

type MarketplacePluginMaterializerFunc func(source *ParsedMarketplaceSource, destination string) error

func (f MarketplacePluginMaterializerFunc) MaterializeMarketplacePlugin(source *ParsedMarketplaceSource, destination string) error {
	return f(source, destination)
}

type GitMarketplaceMaterializer struct {
	// Automatic isolates background marketplace/plugin git operations from
	// repository-scoped or command-scoped Git configuration (Rust #39520).
	Automatic bool
	CodexHome string
}

type GitMarketplaceRevisionResolver struct {
	// Automatic isolates background marketplace/plugin git operations from
	// repository-scoped or command-scoped Git configuration (Rust #39520).
	Automatic bool
	CodexHome string
}

type MarketplaceRevisionResolverFunc func(source *ParsedMarketplaceSource) (string, error)

func (f MarketplaceRevisionResolverFunc) MarketplaceRevision(source *ParsedMarketplaceSource) (string, error) {
	return f(source)
}

func defaultMarketplaceInstallRoot() string {
	return filepath.Join(InstalledMarketplacesDir)
}

func (m *GitMarketplaceMaterializer) MaterializeMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error {
	return materializeGitMarketplace(source, sparsePaths, destination, false, m != nil && m.Automatic, m.trustedHome())
}

func (m *GitMarketplaceMaterializer) MaterializeMarketplacePlugin(source *ParsedMarketplaceSource, destination string) error {
	return materializeGitMarketplace(source, nil, destination, false, m != nil && m.Automatic, m.trustedHome())
}

func (m *GitMarketplaceMaterializer) UpgradeMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string) error {
	return materializeGitMarketplace(source, sparsePaths, destination, true, m != nil && m.Automatic, m.trustedHome())
}

func (m *GitMarketplaceMaterializer) trustedHome() string {
	if m == nil {
		return ""
	}
	return m.CodexHome
}

func materializeGitMarketplace(source *ParsedMarketplaceSource, sparsePaths []string, destination string, replaceExisting bool, automatic bool, codexHome string) error {
	if source == nil || source.Kind != MarketplaceSourceGit {
		return nil
	}
	if strings.TrimSpace(destination) == "" {
		return fmt.Errorf("%w: marketplace install destination is required", ErrInvalidPluginRequest)
	}
	if info, err := os.Stat(destination); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%w: marketplace install destination exists and is not a directory", ErrInvalidPluginRequest)
		}
		if !replaceExisting {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat marketplace install destination %s: %w", destination, err)
	}

	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("failed to create marketplace install directory %s: %w", parent, err)
	}
	// Remove abandoned staging directories from earlier operations, then keep
	// the owner lock for validation, installation and rollback (Rust #55689).
	cleanupMarketplaceStaging(parent, time.Now())
	referenceDestination := ""
	if replaceExisting {
		referenceDestination = destination
	}
	staged, err := stageGitMarketplaceClone(parent, referenceDestination, "marketplace directory", source, sparsePaths, automatic, codexHome)
	if err != nil {
		return err
	}
	defer staged.Close()
	stagedRoot := staged.Path()
	if _, err := os.Stat(destination); err == nil {
		if !replaceExisting {
			return fmt.Errorf("%w: marketplace install destination already exists", ErrInvalidPluginRequest)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat marketplace install destination %s: %w", destination, err)
	}
	if replaceExisting {
		if err := replaceMarketplaceDestination(stagedRoot, destination); err != nil {
			return err
		}
		return nil
	}
	if err := os.Rename(stagedRoot, destination); err != nil {
		return fmt.Errorf("failed to install marketplace at %s: %w", destination, err)
	}
	return nil
}

func removeMaterializedMarketplacePlugins(installRoot string, marketplaceName string) error {
	installRoot = strings.TrimSpace(installRoot)
	marketplaceName = strings.TrimSpace(marketplaceName)
	if installRoot == "" || marketplaceName == "" {
		return nil
	}
	root := filepath.Join(installRoot, InstalledMarketplacePluginsDir, sanitize(marketplaceName))
	return os.RemoveAll(root)
}

func replaceMarketplaceDestination(stagedRoot string, destination string) error {
	backup := destination + ".old"
	if _, err := os.Stat(destination); err == nil {
		_ = os.RemoveAll(backup)
		if err := os.Rename(destination, backup); err != nil {
			return fmt.Errorf("failed to move existing marketplace at %s: %w", destination, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat marketplace install destination %s: %w", destination, err)
	}
	if err := os.Rename(stagedRoot, destination); err != nil {
		if _, backupErr := os.Stat(backup); backupErr == nil {
			_ = os.Rename(backup, destination)
		}
		return fmt.Errorf("failed to install marketplace at %s: %w", destination, err)
	}
	_ = os.RemoveAll(backup)
	return nil
}

func (r *GitMarketplaceRevisionResolver) MarketplaceRevision(source *ParsedMarketplaceSource) (string, error) {
	if source == nil || source.Kind != MarketplaceSourceGit {
		return "", nil
	}
	ref := "HEAD"
	if source.RefName != nil && strings.TrimSpace(*source.RefName) != "" {
		ref = strings.TrimSpace(*source.RefName)
	}
	codexHome := ""
	if r != nil {
		codexHome = r.CodexHome
	}
	output, err := runMarketplaceGitOutputEnvWithHome(nil, r != nil && r.Automatic, codexHome, nil, "ls-remote", source.URL, ref)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(output)
	if len(fields) == 0 {
		return "", fmt.Errorf("git ls-remote returned no revision for %s", source.Display())
	}
	return fields[0], nil
}

// stageGitMarketplaceClone clones the marketplace into a fresh staging
// directory. When the destination is an installed checkout, the clone borrows
// its objects so already-fetched commits are not downloaded again (Rust
// #60528); a failed reference clone restarts in a new staging directory and
// falls back to a plain clone, exactly like an unsupported Git version.
func stageGitMarketplaceClone(installRoot string, destination string, description string, source *ParsedMarketplaceSource, sparsePaths []string, automatic bool, codexHome string) (*MarketplaceStagingDir, error) {
	staged, err := newMarketplaceStagingDir(installRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary %s in %s: %w", description, installRoot, err)
	}
	if strings.TrimSpace(destination) != "" {
		if reference, ok := resolveMarketplaceCloneReference(destination, automatic); ok && marketplaceGitSupportsAlternateRefs(automatic) {
			if err := cloneGitMarketplaceSource(source.URL, source.RefName, sparsePaths, staged.Path(), &reference, automatic, codexHome); err == nil {
				return staged, nil
			}
			staged.Close()
			staged, err = newMarketplaceStagingDir(installRoot)
			if err != nil {
				return nil, fmt.Errorf("failed to create temporary %s in %s: %w", description, installRoot, err)
			}
		}
	}
	if err := cloneGitMarketplaceSource(source.URL, source.RefName, sparsePaths, staged.Path(), nil, automatic, codexHome); err != nil {
		staged.Close()
		return nil, err
	}
	return staged, nil
}

// marketplaceHaveRevisionEnv carries the installed commit Git should use for
// alternate-ref negotiation (Rust #60528 CODEX_MARKETPLACE_HAVE).
const marketplaceHaveRevisionEnv = "CODEX_MARKETPLACE_HAVE"

// marketplaceAlternateRefsCommand keeps Git from advertising private local
// branch revisions from the reference repository; the trailing `:` consumes the
// repository path Git appends.
const marketplaceAlternateRefsCommand = `core.alternateRefsCommand=echo "$CODEX_MARKETPLACE_HAVE" && :`

// marketplaceCloneReference is the installed checkout an upgrade borrows
// objects from.
type marketplaceCloneReference struct {
	gitDir   string
	revision string
}

// resolveMarketplaceCloneReference resolves the installed checkout's object
// directory and recorded commit, or reports false when the destination is not a
// Git checkout.
func resolveMarketplaceCloneReference(destination string, automatic bool) (marketplaceCloneReference, bool) {
	info, err := os.Stat(destination)
	if err != nil || !info.IsDir() {
		return marketplaceCloneReference{}, false
	}
	gitDir := filepath.Join(destination, ".git")
	if gitDirInfo, err := os.Stat(gitDir); err != nil || !gitDirInfo.IsDir() {
		return marketplaceCloneReference{}, false
	}
	output, err := runMarketplaceGitOutput(&destination, automatic, "rev-parse", "HEAD")
	if err != nil {
		return marketplaceCloneReference{}, false
	}
	revision := strings.TrimSpace(output)
	if revision == "" {
		return marketplaceCloneReference{}, false
	}
	return marketplaceCloneReference{gitDir: gitDir, revision: revision}, true
}

// marketplaceGitSupportsAlternateRefs reports whether Git is 2.20 or newer;
// older releases silently ignore the alternate-refs command.
func marketplaceGitSupportsAlternateRefs(automatic bool) bool {
	output, err := runMarketplaceGitOutput(nil, automatic, "--version")
	if err != nil {
		return false
	}
	major, minor, ok := parseMarketplaceGitRelease(output)
	return ok && (major > 2 || (major == 2 && minor >= 20))
}

// parseMarketplaceGitRelease extracts the release from `git --version`,
// ignoring Apple or Windows build suffixes. An unrecognized version disables
// reference cloning.
func parseMarketplaceGitRelease(output string) (int, int, bool) {
	output = strings.TrimSpace(output)
	const prefix = "git version "
	if !strings.HasPrefix(output, prefix) {
		return 0, 0, false
	}
	fields := strings.Fields(strings.TrimPrefix(output, prefix))
	if len(fields) == 0 {
		return 0, 0, false
	}
	parts := strings.SplitN(fields[0], ".", 3)
	if len(parts) < 3 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	patch := parts[2]
	if index := strings.Index(patch, ".windows."); index >= 0 {
		patch = patch[:index]
	}
	if _, err := strconv.Atoi(patch); err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func cloneGitMarketplaceSource(url string, refName *string, sparsePaths []string, destination string, reference *marketplaceCloneReference, automatic bool, codexHome string) error {
	args := make([]string, 0, 12)
	var extraEnv []string
	if reference != nil {
		extraEnv = []string{marketplaceHaveRevisionEnv + "=" + reference.revision}
		args = append(args, "-c", marketplaceAlternateRefsCommand, "clone", "--reference", reference.gitDir, "--dissociate")
	} else {
		args = append(args, "clone")
	}
	if len(sparsePaths) == 0 {
		args = append(args, "--", url, destination)
		if _, err := runMarketplaceGitOutputEnvWithHome(nil, automatic, codexHome, extraEnv, args...); err != nil {
			return err
		}
		if refName != nil && strings.TrimSpace(*refName) != "" {
			if err := runMarketplaceGit(&destination, automatic, "checkout", strings.TrimSpace(*refName)); err != nil {
				return err
			}
		}
		return nil
	}
	args = append(args, "--filter=blob:none", "--no-checkout", "--", url, destination)
	if _, err := runMarketplaceGitOutputEnvWithHome(nil, automatic, codexHome, extraEnv, args...); err != nil {
		return err
	}
	args = append([]string{"sparse-checkout", "set"}, sparsePaths...)
	if err := runMarketplaceGit(&destination, automatic, args...); err != nil {
		return err
	}
	checkoutRef := "HEAD"
	if refName != nil && strings.TrimSpace(*refName) != "" {
		checkoutRef = strings.TrimSpace(*refName)
	}
	return runMarketplaceGit(&destination, automatic, "checkout", checkoutRef)
}

func runMarketplaceGit(cwd *string, automatic bool, args ...string) error {
	_, err := runMarketplaceGitOutput(cwd, automatic, args...)
	return err
}

func runMarketplaceGitOutput(cwd *string, automatic bool, args ...string) (string, error) {
	return runMarketplaceGitOutputEnv(cwd, automatic, nil, args...)
}

// runMarketplaceGitOutputEnv runs Git with caller-supplied environment entries
// in addition to the trusted or ambient environment.
func runMarketplaceGitOutputEnv(cwd *string, automatic bool, extraEnv []string, args ...string) (string, error) {
	return runMarketplaceGitOutputEnvWithHome(cwd, automatic, "", extraEnv, args...)
}

func runMarketplaceGitOutputEnvWithHome(cwd *string, automatic bool, codexHome string, extraEnv []string, args ...string) (string, error) {
	commandArgs := pluginGitCommandArgs(args)
	command := exec.Command("git", commandArgs...)
	if automatic {
		// Rust #42324: resolve the Git executable from trusted installation
		// directories and give it a trusted PATH so a workspace-controlled PATH
		// cannot inject the main executable or its transports/credential helpers.
		gitBinary, ok := envutil.TrustedExecutable("git")
		if !ok {
			return "", errors.New("no Git executable found in trusted installation directories")
		}
		env, ok := isolatedPluginGitEnv()
		if !ok {
			return "", errors.New("failed to construct a trusted Git PATH")
		}
		command = exec.Command(gitBinary, commandArgs...)
		command.Env = env
	} else {
		command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	}
	if len(extraEnv) > 0 {
		command.Env = append(command.Env, extraEnv...)
	}
	if cwd != nil {
		command.Dir = *cwd
	}
	if automatic && cwd == nil && !(len(args) == 1 && args[0] == "--version") {
		if strings.TrimSpace(codexHome) == "" {
			return "", errors.New("Codex home is required for automatic Git repository operations")
		}
		guard, err := configureTrustedGitRepository(command, codexHome)
		if err != nil {
			return "", err
		}
		defer guard.Close()
	}
	// Rust #48483: marketplace git is piped, so it must not allocate a console
	// window when the CLI itself has no console.
	envutil.SuppressConsoleWindow(command)
	output, err := command.CombinedOutput()
	if err == nil {
		return string(output), nil
	}
	return "", fmt.Errorf("git %s failed: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
}

// pluginGitCommandArgs applies settings that every plugin Git process must
// receive. Plugin staging roots can make nested checkout paths exceed MAX_PATH,
// so Windows invocations override repository and user configuration (#65786).
func pluginGitCommandArgs(args []string) []string {
	if runtime.GOOS != "windows" {
		return args
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, "-c", "core.longpaths=true")
	return append(out, args...)
}

// isolatedPluginGitEnv returns an environment for automatic plugin git
// operations with repository-scoped Git configuration variables removed and
// global/system config pointed at an empty trusted file so ambient config
// cannot redirect remotes or invoke helpers (Rust #39520). The PATH is rebuilt
// from trusted installation directories and Git transport override variables
// are dropped (Rust #42324); ok is false when no trusted directories exist.
func isolatedPluginGitEnv() ([]string, bool) {
	trustedPath, ok := envutil.TrustedSystemPath()
	if !ok {
		return nil, false
	}

	var env []string
	for _, pair := range os.Environ() {
		name := pair
		if idx := strings.IndexByte(pair, '='); idx >= 0 {
			name = pair[:idx]
		}
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		switch {
		case name == "GIT_ALTERNATE_OBJECT_DIRECTORIES", name == "GIT_CEILING_DIRECTORIES",
			name == "GIT_COMMON_DIR", name == "GIT_CONFIG", name == "GIT_DIR",
			name == "GIT_DISCOVERY_ACROSS_FILESYSTEM", name == "GIT_GRAFT_FILE",
			name == "GIT_IMPLICIT_WORK_TREE", name == "GIT_INDEX_FILE", name == "GIT_NAMESPACE",
			name == "GIT_OBJECT_DIRECTORY", name == "GIT_PREFIX", name == "GIT_REPLACE_REF_BASE",
			name == "GIT_SHALLOW_FILE", name == "GIT_WORK_TREE", name == "GIT_OPTIONAL_LOCKS":
			continue
		case name == "GIT_CONFIG_COUNT", name == "GIT_CONFIG_PARAMETERS",
			name == "GIT_CONFIG_SYSTEM", name == "GIT_CONFIG_GLOBAL",
			name == "GIT_EXEC_PATH", name == "GIT_TEMPLATE_DIR", name == "DEVELOPER_DIR",
			strings.EqualFold(name, "PATH"),
			strings.HasPrefix(name, "GIT_CONFIG_KEY_"), strings.HasPrefix(name, "GIT_CONFIG_VALUE_"):
			continue
		default:
			env = append(env, pair)
		}
	}
	return append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"PATH="+trustedPath,
		"NoDefaultCurrentDirectoryInExePath=1",
	), true
}
