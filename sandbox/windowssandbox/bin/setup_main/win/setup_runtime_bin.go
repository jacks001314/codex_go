package win

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"codex_go/sandbox/windowssandbox"
)

const RuntimeReadExecuteMask = 0x001200a9 | 0x00120089
const RuntimeInheritance = 0x1 | 0x2

func SetupRuntimeBin(sandboxGroupSID string) error {
	var refreshErrors []string
	return EnsureCodexAppRuntimePathsReadable(sandboxGroupSID, &refreshErrors, io.Discard)
}

func EnsureCodexAppRuntimePathsReadable(sandboxGroupSID string, refreshErrors *[]string, log io.Writer) error {
	localAppData := LocalAppDataRoot()
	// Mirrors Rust setup_runtime_bin.rs runtime_paths (#38064): the local
	// Codex application root is granted as a whole so the read/execute ACL
	// inherits across its contents, while the managed primary runtime (outside
	// LocalAppData) is handled separately.
	for _, runtimePath := range runtimePaths(localAppData, os.Getenv("USERPROFILE")) {
		if !runtimeDirEligible(runtimePath) {
			continue
		}
		req := windowssandbox.ACLRequest{Path: runtimePath, SID: sandboxGroupSID, Mask: RuntimeReadExecuteMask}
		hasAccess, err := windowssandbox.PathMaskAllows(req, true)
		if err != nil {
			if windowssandbox.IsUnsupported(err) {
				appendRefreshError(refreshErrors, fmt.Sprintf("runtime ACL setup unsupported off Windows: %v", err))
				logLine(log, fmt.Sprintf("runtime ACL setup unsupported off Windows: %v; continuing", err))
				return nil
			}
			appendRefreshError(refreshErrors, fmt.Sprintf("runtime read/execute mask check failed on %s for sandbox_group: %v", runtimePath, err))
			logLine(log, fmt.Sprintf("runtime read/execute mask check failed on %s for sandbox_group: %v; continuing", runtimePath, err))
			hasAccess = false
		}
		if hasAccess {
			continue
		}
		logLine(log, fmt.Sprintf("granting read/execute ACE to %s for sandbox users", runtimePath))
		if err := windowssandbox.EnsureAllowMaskACEsWithInheritance(req, RuntimeInheritance); err != nil {
			appendRefreshError(refreshErrors, fmt.Sprintf("grant read/execute ACE failed on %s for sandbox_group: %v", runtimePath, err))
			logLine(log, fmt.Sprintf("grant read/execute ACE failed on %s for sandbox_group: %v", runtimePath, err))
		}
	}
	if strings.TrimSpace(localAppData) != "" {
		runtimeRoot := filepath.Join(localAppData, "OpenAI", "Codex", "runtimes")
		// Rust #66462: a slow success reports how many paths were checked and how
		// many needed a repair, which tells an already-correct tree apart from one
		// whose ACLs were rewritten.
		started := time.Now()
		checked, repaired, err := ensureRuntimeTreeReadable(runtimeRoot, sandboxGroupSID)
		elapsedMS := time.Since(started).Milliseconds()
		if err != nil {
			message := fmt.Sprintf("runtime read/execute validation failed: %v", err)
			appendRefreshError(refreshErrors, message)
			logLine(log, message)
		} else if elapsedMS >= slowRuntimeACLCheckMS {
			logLine(log, fmt.Sprintf("runtime_acl elapsed_ms=%d checked=%d repaired=%d", elapsedMS, checked, repaired))
		}
	}
	return nil
}

// slowRuntimeACLCheckMS mirrors Rust's 500 ms threshold for reporting a
// successful runtime ACL validation.
const slowRuntimeACLCheckMS = 500

// ensureRuntimeTreeReadable repairs the runtime tree and reports how many paths
// it visited and how many needed a repair (Rust `ensure_runtime_tree_readable`).
func ensureRuntimeTreeReadable(root string, sandboxGroupSID string) (int, int, error) {
	if !runtimeDirEligible(root) {
		return 0, 0, nil
	}
	checked, repaired := 0, 0
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if isReparsePoint(info) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		inheritance := uint32(0)
		if info.IsDir() {
			inheritance = RuntimeInheritance
		}
		// A readable parent does not prove that existing runtime children inherited
		// its ACL, so every visited path is checked.
		checked++
		req := windowssandbox.ACLRequest{Path: path, SID: sandboxGroupSID, Mask: RuntimeReadExecuteMask}
		changed, err := windowssandbox.GrantReadExecuteACEs(req, inheritance)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		// Only revalidate after an update. An unchanged path may be blocked by a
		// deny ACE on purpose, and complaining about it would fail the whole
		// repair (Rust `ensure_runtime_tree_readable`).
		if !changed {
			return nil
		}
		repaired++
		allowed, err := windowssandbox.PathMaskAllows(req, true)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !allowed {
			return fmt.Errorf("runtime read/execute access still missing on %s", path)
		}
		return nil
	})
	if err != nil {
		return checked, repaired, err
	}
	return checked, repaired, nil
}

// runtimePaths mirrors Rust runtime_paths: the Codex app root under
// LocalAppData, then the managed primary runtime under the user profile cache.
func runtimePaths(localAppData string, userProfile string) []string {
	var runtimePaths []string
	if strings.TrimSpace(localAppData) != "" {
		runtimePaths = append(runtimePaths, filepath.Join(localAppData, "OpenAI", "Codex"))
	}
	if strings.TrimSpace(userProfile) != "" {
		runtimePaths = append(runtimePaths, filepath.Join(userProfile, ".cache", "codex-runtimes"))
	}
	return runtimePaths
}

// runtimeDirEligible mirrors Rust's symlink_metadata guard: only real
// directories (no reparse points) are inspected or updated. Missing paths,
// files, and directory junctions/symlinks are skipped.
func runtimeDirEligible(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || isReparsePoint(info) {
		return false
	}
	return true
}

func LocalAppDataRoot() string {
	if value := os.Getenv("LOCALAPPDATA"); value != "" {
		return value
	}
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		return filepath.Join(profile, "AppData", "Local")
	}
	return ""
}

func appendRefreshError(refreshErrors *[]string, message string) {
	if refreshErrors != nil {
		*refreshErrors = append(*refreshErrors, message)
	}
}

func logLine(log io.Writer, line string) {
	if log == nil {
		return
	}
	_, _ = fmt.Fprintln(log, line)
}
