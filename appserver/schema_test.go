package appserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"codex_go/apps"
	authpkg "codex_go/auth"
	configpkg "codex_go/config"
	"codex_go/internal/rustsrc"
	"codex_go/mcp"
	sandboxpkg "codex_go/sandbox"
	"github.com/klauspost/compress/zstd"
)

func TestGenerateJSONSchemaIncludesExperimentalMethods(t *testing.T) {
	dir := t.TempDir()
	if err := GenerateJSONSchema(&SchemaGenerateOptions{OutDir: dir, Experimental: true}); err != nil {
		t.Fatalf("GenerateJSONSchema() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ClientRequest.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	output := string(data)
	if !strings.Contains(output, `"initialize"`) || !strings.Contains(output, `"thread/realtime/start"`) {
		t.Fatalf("schema output = %q", output)
	}
}

func TestGenerateTypeScriptWritesProtocolSchema(t *testing.T) {
	dir := t.TempDir()
	if err := GenerateTypeScript(&SchemaGenerateOptions{OutDir: dir}); err != nil {
		t.Fatalf("GenerateTypeScript() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ClientRequest.ts"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	output := string(data)
	if !strings.HasPrefix(output, generatedTypeScriptHeader) ||
		!strings.Contains(output, `"initialize"`) ||
		!strings.Contains(output, `"getAuthStatus"`) {
		t.Fatalf("typescript output = %q", output)
	}
}

func TestPrecomputedExportsAreWrittenToDiskLikeRust(t *testing.T) {
	exports, err := loadPrecomputedProtocolExports(false)
	if err != nil {
		t.Fatal(err)
	}
	typescriptDir := t.TempDir()
	jsonDir := t.TempDir()
	internalJSONDir := t.TempDir()
	if err := GenerateTypeScript(&SchemaGenerateOptions{OutDir: typescriptDir}); err != nil {
		t.Fatal(err)
	}
	if err := GenerateJSONSchema(&SchemaGenerateOptions{OutDir: jsonDir}); err != nil {
		t.Fatal(err)
	}
	if err := GenerateJSONSchema(&SchemaGenerateOptions{OutDir: internalJSONDir, Internal: true}); err != nil {
		t.Fatal(err)
	}
	if got := collectGeneratedExports(t, typescriptDir); !reflect.DeepEqual(got, exports.TypeScript) {
		t.Fatalf("TypeScript export tree differs: got %d files, want %d", len(got), len(exports.TypeScript))
	}
	if got := collectGeneratedExports(t, jsonDir); !reflect.DeepEqual(got, exports.JSONSchema) {
		t.Fatalf("JSON export tree differs: got %d files, want %d", len(got), len(exports.JSONSchema))
	}
	if got := collectGeneratedExports(t, internalJSONDir); !reflect.DeepEqual(got, exports.InternalJSONSchema) {
		t.Fatalf("internal JSON export tree differs: got %d files, want %d", len(got), len(exports.InternalJSONSchema))
	}
}

func TestPrecomputedExperimentalExportsAreWrittenToDiskLikeRust(t *testing.T) {
	exports, err := loadPrecomputedProtocolExports(true)
	if err != nil {
		t.Fatal(err)
	}
	typescriptDir := t.TempDir()
	jsonDir := t.TempDir()
	if err := GenerateTypeScript(&SchemaGenerateOptions{OutDir: typescriptDir, Experimental: true}); err != nil {
		t.Fatal(err)
	}
	if err := GenerateJSONSchema(&SchemaGenerateOptions{OutDir: jsonDir, Experimental: true}); err != nil {
		t.Fatal(err)
	}
	if got := collectGeneratedExports(t, typescriptDir); !reflect.DeepEqual(got, exports.TypeScript) {
		t.Fatalf("experimental TypeScript export tree differs: got %d files, want %d", len(got), len(exports.TypeScript))
	}
	if got := collectGeneratedExports(t, jsonDir); !reflect.DeepEqual(got, exports.JSONSchema) {
		t.Fatalf("experimental JSON export tree differs: got %d files, want %d", len(got), len(exports.JSONSchema))
	}
}

func TestPrecomputedTypeScriptOptionsPreserveRustBehavior(t *testing.T) {
	options := DefaultGenerateTypeScriptOptions()
	options.GenerateIndices = false
	options.EnsureHeaders = false
	options.RunPrettier = false
	dir := t.TempDir()
	if err := GenerateTypeScriptWithOptions(dir, "", options); err != nil {
		t.Fatal(err)
	}
	files := collectGeneratedExports(t, dir)
	for path, contents := range files {
		if filepath.Base(filepath.FromSlash(path)) == "index.ts" {
			t.Fatalf("generated disabled index %s", path)
		}
		if strings.HasPrefix(contents, generatedTypeScriptHeader) {
			t.Fatalf("generated header for %s", path)
		}
	}
}

func TestPrecomputedExportPathsRejectTraversalLikeRust(t *testing.T) {
	for _, path := range []string{"", "/absolute.json", "../escape.json", "v2/../escape.json", "v2//empty.json", "./local.json"} {
		if _, err := writePrecomputedExport(t.TempDir(), path, "{}"); err == nil {
			t.Fatalf("path %q was accepted", path)
		}
	}
}

func TestPrecomputedExportArtifactsMatchTargetRustCommit(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		// Re-vendored from upstream bf832f4678 (#48109): `CodexHarnessMetadata`
		// gained `guardian_source_order_guidance`, the delivery proof for retained
		// source-order labels, on the internal protocol surface only the stable
		// export carries.
		// Re-vendored from upstream de9e78e3e7 (#48151): `thread/items/list`'s
		// cursor accepts an exclusive item anchor.
		// Re-vendored from upstream head a6baf8867c (#51611): the vendored
		// app-server protocol export pair now mirrors the Rust tree at the
		// current pin. The experimental export last changed at 1fbe15c962
		// (#51595, thread/list excluded thread ids) and the stable export at
		// a6baf8867c (#51611, EventMsg::ElicitationAbandoned).
		// Re-vendored from upstream head 4eb4a65407 (round-90 pin advance): both
		// exports were re-copied byte-for-byte from
		// app-server-protocol/schema/precomputed/ in the pinned checkout (C:\rw\codex-rs`).
		// Within the 338-commit #54590 delta the pair last changed at 592964c0cb
		// (#54420, local image inputs on completed image-generation items; the
		// preceding change was aabf13307a / #54398). Both SHA-256 values below were
		// recomputed from the re-vendored bytes and equal the Rust tree's artifacts.
		// Re-vendored from upstream head e16b631d08 (round-91 pin advance): both
		// exports were re-copied byte-for-byte from
		// app-server-protocol/schema/precomputed/. The pair last changed at
		// 0e67502123 (#54686, McpServerStatus.toolListMeta) and 6786dccbe7
		// (#53784, ThreadRealtimeStartParams.voiceSessionId).
		// Round-110 re-anchor to upstream e389b2444c: both artifacts were
		// re-copied byte-for-byte from the pinned Rust checkout.
		// Re-anchored again at eec8bde1e9 (#57420): the optional thread-item
		// timestamps changed both precomputed exports.
		// Re-vendored from upstream 6a6e2fb1f0 (#57452): both exports gained the
		// policyCapacityUnavailable protocol value.
		// Re-anchored to upstream e8e6a922c0: the exports gained the process
		// `outputDrainTimedOut` and saved-command-prefix heading schema changes.
		// Re-vendored from upstream cbe16d525c (round 1159): both artifacts were
		// copied byte-for-byte from the pinned tree's app-server-protocol schema
		// precomputed directory (#58380); the hashes below are computed from those
		// exact vendored bytes.
		// Re-anchored to upstream 67f0994b (round 1195): both vendored artifacts are
		// byte-identical to app-server-protocol/schema/precomputed/ at the current
		// pin, so the pins below are recomputed from those exact bytes.
		// Re-vendored at upstream e54a5713ca (#60391): both artifacts were
		// copied byte-for-byte from app-server-protocol/schema/precomputed/ in
		// the anchor checkout, so the pins below are recomputed from those
		// exact bytes.
		// Re-vendored at upstream a7a9d82f (#60461 and the neighbouring
		// app-server changes): both artifacts were copied byte-for-byte from
		// app-server-protocol/schema/precomputed/ in the anchor checkout, and
		// the pins below are recomputed from those exact bytes.
		// Re-vendored at upstream 9018f3a3: both artifacts were copied
		// byte-for-byte from app-server-protocol/schema/precomputed/ after the
		// attached-thread search, in-progress thread/sample, environment
		// settings and file-backed audio protocol changes.
		// Re-vendored at upstream ee344ca945 (#61473/#61480): the artifacts
		// gained realtime frame channels, observed times, turn-input receipts
		// and thread/realtime/list, and were copied byte-for-byte from the
		// anchor checkout.
		// Re-anchored to upstream 59ac39addb (round 21xx): the artifacts were
		// re-copied byte-for-byte from
		// app-server-protocol/schema/precomputed/, so the pins below are
		// recomputed from those exact bytes.
		// Re-anchored to upstream 9f2b87495b (#62132): thread/search/stream,
		// its two cancellation methods and the thread/search/partial
		// notification changed both exports, so the pins below are again
		// recomputed from the vendored bytes (byte-identical to the anchor).
		// Re-vendored at upstream e0a6d0532d (the 2026-11-23 window through
		// #63241): the exports gained ConfiguredHookFailurePolicy/onFailure
		// (#62831) and the earlier window's protocol changes, and were copied
		// byte-for-byte from app-server-protocol/schema/precomputed/ in the
		// anchor checkout; the pins below are recomputed from those exact bytes.
		// Re-anchored to the certified candidate 3f65e9f1: both vendored
		// artifacts are byte-identical to
		// app-server-protocol/schema/precomputed/ in that checkout (SHA-256 compared
		// against the Rust files themselves), so the pins below are recomputed from
		// those exact bytes. The previous a0d5b0a661 pins described an older anchor.
		// Re-vendored at upstream 39e7013b3f: both artifacts are byte-identical to
		// app-server-protocol/schema/precomputed/ in that checkout. They had stayed
		// at the 3f65e9f1 anchor while #64527 added
		// `ListMcpServerStatusParams.connectorId`, so the pins below are recomputed
		// from the re-copied bytes.
		// Re-vendored at upstream 808f3345e9 (#64735, landed here as the V3
		// multi-agent selector on the V2 runtime): the stable export changed with
		// that protocol surface while the experimental export stayed put, so the
		// stable pin below is recomputed from the re-copied bytes. Both artifacts
		// are still byte-identical to app-server-protocol/schema/precomputed/ at
		// ed33bb35af.
		// Re-vendored at the 3ce8141ab3 pin: both artifacts were copied
		// byte-for-byte from app-server-protocol/schema/precomputed/ in that
		// checkout (SHA-256 compared against the Rust files themselves), so the
		// pins below are recomputed from those exact bytes.
		// Re-vendored at upstream 44bad110a3 (#66311):
		// `inputImages[].path` became a LegacyAppPathString holding the source
		// computer's spelling, which changed both precomputed exports. The pins
		// below are recomputed from the re-copied bytes.
		// Re-vendored at upstream c4bb39d53c (#66340): the shared PlanType enum
		// gained the hc_consumption, law and finserv workspace SKUs, which changed
		// both precomputed exports. The pins below are recomputed from the
		// re-copied bytes.
		// Re-vendored at upstream ba4acf380d (#66359): `fs/createUniqueDirectory`
		// is an experimental method, so only the experimental export changed. Both
		// pins are recomputed from the re-copied bytes.
		// Re-vendored at upstream 0861c8e3c4 (#66519, the newest Rust commit landed
		// here; the artifacts are byte-identical at head 8162edc789): the
		// experimental export gained `thread/environment/attach` (#66381) and the
		// thread turn-metadata shapes (#66420, #66519), and the stable export
		// changed with the same turn-metadata work. Both pins are recomputed from
		// the re-copied bytes.
		{"stable", stablePrecomputedExports, "14d8c91dec001fdae70c239fd10f69a9d2eaa65a9eb20ef1b73e88f1fe262b5c"},
		{"experimental", experimentalPrecomputedExports, "890e46be6cc4c566cefaea9aef5d75ab4b2108a26f1f10df7d312f9da6fbdd42"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sum := sha256.Sum256(test.data)
			if got := fmt.Sprintf("%x", sum[:]); got != test.want {
				t.Fatalf("artifact SHA-256 = %s, want %s", got, test.want)
			}
		})
	}
}

func collectGeneratedExports(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(relative)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestBuildProtocolSchemaIndexesRPCSurface(t *testing.T) {
	stable := BuildProtocolSchema(false, false)
	requireProtocolMethod(t, stable.ClientRequests, string(MethodCommandExec), false)
	requireProtocolMethod(t, stable.ClientRequests, string(MethodMCPServerToolCall), false)
	requireProtocolMethod(t, stable.Notifications, string(NotificationCommandExecOutputDelta), false)
	requireProtocolMethod(t, stable.Notifications, string(NotificationServerRequestResolved), false)
	requireProtocolSignature(t, stable.ClientRequests, string(MethodCommandExec), "CommandExecParams", "CommandExecResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodAppList), "AppsListParams", "AppsListResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodAppRead), "AppsReadParams", "AppsReadResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodAppInstalled), "AppsInstalledParams", "AppsInstalledResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodConsumeAccountRateLimitResetCredit), "ConsumeAccountRateLimitResetCreditParams", "ConsumeAccountRateLimitResetCreditResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodGetWorkspaceMessages), "", "GetWorkspaceMessagesResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodConfigRequirementsRead), "", "ConfigRequirementsReadResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodExternalAgentConfigImportHistoryRecord), "ExternalAgentConfigImportHistoryRecordParams", "ExternalAgentConfigImportHistoryRecordResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodExternalAgentConfigImportHistoriesRead), "", "ExternalAgentConfigImportHistoriesReadResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodHooksList), "HooksListParams", "HooksListResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodMCPServerToolCall), "McpServerToolCallParams", "McpServerToolCallResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodThreadGoalSet), "ThreadGoalSetParams", "ThreadGoalSetResponse")
	requireProtocolSignature(t, stable.ClientRequests, string(MethodWindowsSandboxReadiness), "", "WindowsSandboxReadinessResponse")
	requireProtocolSignature(t, stable.ServerRequests, string(ServerRequestChatGPTAuthTokensRefresh), "ChatgptAuthTokensRefreshParams", "ChatgptAuthTokensRefreshResponse")
	requireProtocolSignature(t, stable.Notifications, string(NotificationAppListUpdated), "AppListUpdatedNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationCommandExecOutputDelta), "CommandExecOutputDeltaNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationConfigWarning), "ConfigWarningNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationGuardianWarning), "GuardianWarningNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationItemGuardianApprovalReviewStarted), "ItemGuardianApprovalReviewStartedNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationItemGuardianApprovalReviewCompleted), "ItemGuardianApprovalReviewCompletedNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationStrictReviewRequired), "StrictReviewRequiredNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationMCPServerStatusUpdated), "McpServerStatusUpdatedNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationModelSafetyBufferingUpdated), "ModelSafetyBufferingUpdatedNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationThreadEnvironmentConnected), "EnvironmentConnectionNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationThreadEnvironmentDisconnected), "EnvironmentConnectionNotification", "")
	requireProtocolSignature(t, stable.Notifications, string(NotificationThreadRealtimeStarted), "ThreadRealtimeStartedNotification", "")
	requireProtocolMethodAbsent(t, stable.ClientRequests, string(MethodProcessSpawn))
	requireProtocolMethodAbsent(t, stable.ClientRequests, string(MethodAccountSessionsList))
	requireProtocolMethodAbsent(t, stable.ClientRequests, string(MethodMCPServerOauthCancel))
	requireProtocolMethodAbsent(t, stable.ClientRequests, string(MethodMCPServerRefresh))
	requireProtocolMethodAbsent(t, stable.ServerRequests, "currentTime/read")
	requireProtocolMethod(t, stable.Notifications, string(NotificationProcessOutputDelta), true)
	requireProtocolMethod(t, stable.Notifications, string(NotificationThreadRealtimeStarted), true)
	requireProtocolMethod(t, stable.Notifications, string(NotificationTurnModerationMetadata), true)

	experimental := BuildProtocolSchema(true, false)
	requireProtocolSignature(t, experimental.ClientRequests, string(MethodThreadSearchOccurrences), "ThreadSearchOccurrencesParams", "ThreadSearchOccurrencesResponse")
	requireProtocolMethod(t, experimental.ClientRequests, string(MethodThreadIncrementElicitation), true)
	requireProtocolMethod(t, experimental.ClientRequests, string(MethodThreadRealtimeStart), true)
	requireProtocolMethod(t, experimental.ClientRequests, string(MethodProcessSpawn), true)
	requireProtocolMethodAbsent(t, experimental.ServerRequests, "currentTime/read")
	requireProtocolMethod(t, experimental.Notifications, string(NotificationProcessOutputDelta), true)
	requireProtocolMethod(t, experimental.Notifications, string(NotificationThreadRealtimeStarted), true)
	requireProtocolSignature(t, experimental.ClientRequests, string(MethodMemoryReset), "", "MemoryResetResponse")
	requireProtocolSignature(t, experimental.Notifications, string(NotificationProcessOutputDelta), "ProcessOutputDeltaNotification", "")

	internal := BuildProtocolSchema(false, true)
	requireProtocolMethod(t, internal.ClientRequests, string(MethodAccountSessionsList), false)
}

// forwardPortedStableMethods lists request methods Go ports ahead of the frozen
// parity baseline (parity/commits.json rustToInclusive). The stable fixture
// guards treat them as expected additions until the next re-anchor, and fail
// once the pinned Rust tree contains them so the entry can be dropped.
// forwardPortedOptionalTypeScriptParams lists optional request params Go emits
// ahead of the frozen Rust TypeScript fixture (#59819). Once the anchor fixture
// names them, drop the entry.
// Re-anchored to e54a5713ca: the anchor TypeScript fixture now carries the
// optional gatewayOAuth login/read params, so no entry is forward-ported.
var forwardPortedOptionalTypeScriptParams = map[string]string{}

// Re-anchored to a394ff9cf6: the anchor fixtures now carry
// modelProvider/default/set (#61397), so no stable method is forward-ported.
var forwardPortedStableMethods = map[string]string{}

// retiredAheadOfAnchorMethods lists Rust methods Go removed after porting a
// newer upstream commit. The frozen fixture tree still contains them, so the
// coverage guard skips them; the guard fails once the anchor drops a method so
// the entry is removed at the next re-anchor.
// Re-anchored to a394ff9cf6: the anchor tree no longer contains
// currentTime/read (#61382), so no retired method needs a guard entry.
var retiredAheadOfAnchorMethods = map[string]string{}

func TestBuildProtocolSchemaMatchesRustStableFixtures(t *testing.T) {
	root := rustAppServerProtocolSchemaRoot(t)
	stable := BuildProtocolSchema(false, false)

	requireProtocolMethodSetMatchesRustFixture(t, filepath.Join(root, "ClientRequest.json"), stable.ClientRequests)
	requireProtocolMethodSetMatchesRustFixture(t, filepath.Join(root, "ServerRequest.json"), stable.ServerRequests)
	requireProtocolMethodSetMatchesRustFixture(t, filepath.Join(root, "ServerNotification.json"), stable.Notifications)
	requireProtocolSchemaTypesHaveRustFixtures(t, root, stable.ClientRequests)
	requireProtocolSchemaTypesHaveRustFixtures(t, root, stable.ServerRequests)
	requireProtocolSchemaTypesHaveRustFixtures(t, root, stable.Notifications)
}

func TestRustProtocolMethodSurfaceIsCoveredByGoSchemas(t *testing.T) {
	root := rustAppServerProtocolRustRoot(t)
	rustMethods := rustMethodsFromCommon(t, filepath.Join(root, "app-server-protocol", "src", "protocol", "common.rs"))
	stable := BuildProtocolSchema(false, false)
	experimental := BuildProtocolSchema(true, false)

	covered := make(map[string]bool)
	for _, method := range append(append(append([]ProtocolMethod{}, stable.ClientRequests...), experimental.ClientRequests...), append(append([]ProtocolMethod{}, stable.ServerRequests...), experimental.ServerRequests...)...) {
		covered[method.Method] = true
	}
	for _, method := range append(append([]ProtocolMethod{}, stable.Notifications...), experimental.Notifications...) {
		covered[method.Method] = true
	}

	// Two Go surfaces are TypeScript-only additions: the legacy camelCase
	// client requests and the raw-response notifications. They still count as Go
	// coverage, because every method literal declared in the Rust protocol
	// definition macros has a Go surface somewhere.
	for _, method := range typeScriptLegacyClientRequestMethods() {
		covered[method.Method] = true
	}
	for _, method := range typeScriptOnlyNotificationMethods() {
		covered[method.Method] = true
	}

	var missing []string
	for _, method := range rustMethods {
		if _, retired := retiredAheadOfAnchorMethods[method]; retired {
			continue
		}
		if !covered[method] {
			missing = append(missing, method)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("Go protocol schemas do not cover Rust methods: %v", missing)
	}
	for method := range retiredAheadOfAnchorMethods {
		if !containsString(rustMethods, method) {
			t.Fatalf("retired method %q is no longer in the pinned Rust tree; drop it from retiredAheadOfAnchorMethods", method)
		}
	}
}

func TestBuildTypeScriptProtocolSchemaMatchesRustFixtures(t *testing.T) {
	root := rustAppServerProtocolTypeScriptRoot(t)
	stable := BuildTypeScriptProtocolSchema(false, false)

	requireTypeScriptMethodSetMatchesRustFixture(t, filepath.Join(root, "ClientRequest.ts"), stable.ClientRequests)
	requireTypeScriptMethodSetMatchesRustFixture(t, filepath.Join(root, "ServerRequest.ts"), stable.ServerRequests)
	requireTypeScriptMethodSetMatchesRustFixture(t, filepath.Join(root, "ServerNotification.ts"), stable.Notifications)
	requireProtocolMethod(t, stable.ClientRequests, string(MethodGetAuthStatus), false)
	requireProtocolMethod(t, stable.ClientRequests, string(MethodGetConversationSummary), false)
	requireProtocolMethod(t, stable.ClientRequests, string(MethodGitDiffToRemote), false)
	requireProtocolMethod(t, stable.Notifications, string(NotificationRawResponseItemCompleted), false)
	requireProtocolSignature(t, stable.Notifications, string(NotificationRawResponseItemCompleted), "RawResponseItemCompletedNotification", "")
	requireProtocolSignature(t, BuildTypeScriptProtocolSchema(false, false).Notifications, string(NotificationRawResponseCompleted), "RawResponseCompletedNotification", "")
}

func TestRustAppServerProtocolSchemaTreeIsCoveredByGoGenerators(t *testing.T) {
	jsonRoot := rustAppServerProtocolSchemaRoot(t)
	tsRoot := filepath.Dir(jsonRoot)
	jsonFiles := rustSchemaFixtureNames(t, jsonRoot)
	tsFiles := rustSchemaFixtureNames(t, tsRoot)

	stable := BuildProtocolSchema(false, false)
	tsStable := BuildTypeScriptProtocolSchema(false, false)

	if missing := missingSchemaFixtureCoverage(jsonFiles, stable); len(missing) > 0 {
		t.Fatalf("Go JSON schema generators do not cover Rust json fixture tree: %v", missing)
	}
	if missing := missingSchemaFixtureCoverage(tsFiles, tsStable); len(missing) > 0 {
		t.Fatalf("Go TypeScript schema generators do not cover Rust typescript fixture tree: %v", missing)
	}
}

func TestProtocolPayloadsValidateAgainstRustSchemas(t *testing.T) {
	root := rustAppServerProtocolSchemaRoot(t)
	searchToken := "search-schema"
	contextWindow := int64(128000)
	permissionProfile := "trusted"
	mcpThreadID := "thread-schema"
	mcpFailureReason := MCPServerStartupFailureReauthenticationRequired
	mcpStatusLimit := uint32(25)
	mcpResourceSize := int64(512)
	commandOutputCap := 4096
	commandTimeoutMS := int64(1000)
	commandDelta := "aGkK"
	cases := []struct {
		typeName string
		value    any
	}{
		{"FuzzyFileSearchParams", &FuzzyFileSearchParams{Query: "readme", Roots: []string{"D:/workspace"}, CancellationToken: &searchToken}},
		{"InitializeResponse", NewInitializeResponse("D:/codex-home", "codex_cli_rs/0.0.0 (windows; amd64) go")},
		{"JSONRPCResponse", OK(IntID(7), map[string]any{"ok": true})},
		{"JSONRPCError", ErrorResponse(IntID(7), JSONRPCInternalErrorCode, "boom", map[string]any{"type": "schema_error"})},
		{"JSONRPCNotification", NewNotification(NotificationConfigWarning, map[string]any{"summary": "queued", "details": nil})},
		{"JSONRPCMessage", OK(StringID("request-schema"), map[string]any{"ok": true})},
		{"JSONRPCMessage", ErrorResponse(StringID("request-schema"), JSONRPCInvalidParamsErrorCode, "invalid params", nil)},
		{"JSONRPCMessage", NewNotification(NotificationWarning, &WarningNotification{Message: "careful"})},
		{"JSONRPCMessage", &Request{ID: StringID("request-schema"), Method: MethodThreadRead, Params: json.RawMessage(`{"threadId":"thread-schema"}`)}},
		{"ThreadStartResponse", sampleRustSchemaThreadStartResponse()},
		{"ThreadReadResponse", &ThreadReadResponse{Thread: sampleRustSchemaThreadWithTurns()}},
		{"ThreadListResponse", sampleRustSchemaThreadListResponse()},
		{"ThreadLoadedListResponse", sampleRustSchemaThreadLoadedListResponse()},
		{"ThreadResumeResponse", sampleRustSchemaThreadResumeResponse()},
		{"ThreadForkResponse", sampleRustSchemaThreadForkResponse()},
		{"ThreadMetadataUpdateResponse", &ThreadMetadataUpdateResponse{Thread: sampleRustSchemaThread()}},
		{"ThreadStartedNotification", &ThreadStartedNotification{Thread: sampleRustSchemaThread()}},
		{"ThreadNameUpdatedNotification", &ThreadNameUpdatedNotification{ThreadID: "thread-schema"}},
		{"ThreadGoalUpdatedNotification", &GoalUpdatedNotification{ThreadID: "thread-schema", Goal: sampleRustSchemaGoal()}},
		{"ThreadGoalClearedNotification", &GoalClearedNotification{ThreadID: "thread-schema"}},
		{"ThreadSettingsUpdatedNotification", &SettingsUpdatedNotification{ThreadID: "thread-schema", ThreadSettings: Settings{CWD: "D:/workspace", SandboxPolicy: "read-only", ActivePermissionProfile: &permissionProfile, Model: "gpt-5", ModelProvider: "openai"}}},
		{"ThreadTokenUsageUpdatedNotification", &ThreadTokenUsageUpdatedNotification{ThreadID: "thread-schema", TurnID: "turn-schema", TokenUsage: TokenUsage{InputTokens: 10, CachedInputTokens: 2, OutputTokens: 5, ReasoningOutputTokens: 1, ModelContextWindow: &contextWindow}}},
		{"AppsReadParams", &apps.AppsReadParams{AppIDs: []string{"calendar"}, IncludeTools: true}},
		{"AppsReadResponse", &apps.AppsReadResponse{Apps: []apps.ConnectorMetadata{{ID: "calendar", Name: "Calendar", ToolSummaries: []apps.AppToolSummary{{Name: "search", Description: "Search events"}}, ToolsRequested: true}}, MissingAppIDs: []string{"missing"}}},
		{"AppsInstalledParams", &apps.AppsInstalledParams{ForceRefresh: true}},
		{"AppsInstalledResponse", &apps.AppsInstalledResponse{Apps: []apps.InstalledApp{{ID: "calendar", Enabled: true, Callable: true}}}},
		{"ThreadSearchOccurrencesParams", &ThreadSearchOccurrencesParams{ThreadID: "thread-1", SearchTerm: "needle"}},
		{"ThreadSearchOccurrencesResponse", &ThreadSearchOccurrencesResponse{Data: []ThreadSearchOccurrence{{TurnID: "turn-1", ItemID: "item-1", Snippet: "needle", SnippetMatchRange: ThreadSearchTextRange{Start: 0, End: 6}, TurnCursor: "0"}}}},
		{"EnvironmentStatusParams", &EnvironmentStatusParams{EnvironmentID: "environment-schema"}},
		{"EnvironmentStatusResponse", &EnvironmentStatusResponse{Status: EnvironmentStatusDisconnected, Error: stringPtr("connection closed")}},
		{"EnvironmentConnectionNotification", &EnvironmentConnectionNotification{ThreadID: "thread-schema", EnvironmentID: "environment-schema"}},
		{"ExternalAgentConfigDetectResponse", &configpkg.ExternalAgentConfigDetectResponse{Connectors: []configpkg.ExternalAgentDetectedConnectorCandidate{{Name: "Google Drive", SessionCount: 3, Source: configpkg.ExternalAgentConnectorSessionToolUse}}}},
		{"GetAccountResponse", &authpkg.GetAccountResponse{Account: &authpkg.Account{Type: authpkg.AccountChatGPT, PlanType: authpkg.PlanEnterpriseCBPAutomation}, RequiresOpenAIAuth: true}},
		{"RawResponseCompletedNotification", &RawResponseCompletedNotification{ThreadID: "thread-schema", TurnID: "turn-schema", ResponseID: "resp-schema", Usage: &TokenUsageBreakdown{TotalTokens: 15, InputTokens: 10, CachedInputTokens: 2, CacheWriteInputTokens: 3, OutputTokens: 5, ReasoningOutputTokens: 1}}},
		{"TurnStartedNotification", &TurnStartedNotification{ThreadID: "thread-schema", Turn: sampleRustSchemaTurn(TurnStatusInProgress)}},
		{"TurnCompletedNotification", &TurnCompletedNotification{ThreadID: "thread-schema", Turn: sampleRustSchemaTurn(TurnStatusCompleted)}},
		{"TurnCompletedNotification", &TurnCompletedNotification{ThreadID: "thread-schema", Turn: sampleRustSchemaTurnWithAllThreadItems()}},
		{"ItemStartedNotification", &ItemStartedNotification{ThreadID: "thread-schema", TurnID: "turn-schema", Item: sampleRustSchemaThreadItemPayload(sampleRustSchemaThreadItems()[5]), StartedAtMS: 1700000000000}},
		{"ItemCompletedNotification", &ItemCompletedNotification{ThreadID: "thread-schema", TurnID: "turn-schema", Item: sampleRustSchemaThreadItemPayload(sampleRustSchemaThreadItems()[7]), CompletedAtMS: 1700000000000}},
		{"WarningNotification", &WarningNotification{Message: "careful"}},
		{"DeprecationNoticeNotification", &DeprecationNoticeNotification{Summary: "legacy summary"}},
		{"ModelSafetyBufferingUpdatedNotification", &ModelSafetyBufferingUpdatedNotification{ThreadID: "thread-schema", TurnID: "turn-schema", Model: "gpt-5"}},
		{"ThreadRealtimeStartedNotification", &ThreadRealtimeStartedNotification{ThreadID: "thread-schema", Version: "v2"}},
		{"ThreadRealtimeOutputAudioDeltaNotification", &ThreadRealtimeOutputAudioDeltaNotification{ThreadID: "thread-schema", Audio: ThreadRealtimeAudioChunk{Data: "AA==", NumChannels: 1, SampleRate: 24000}}},
		{"ServerRequestResolvedNotification", &ServerRequestResolvedNotification{ThreadID: "thread-schema", RequestID: StringID("request-schema")}},
		{"McpServerStatusUpdatedNotification", &MCPServerStatusUpdatedNotification{ThreadID: &mcpThreadID, Name: "server-schema", Status: "stopped", FailureReason: &mcpFailureReason}},
		{"ListMcpServerStatusParams", &mcp.MCPListServerStatusParams{Cursor: stringPtr("cursor-schema"), Limit: &mcpStatusLimit, Detail: &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailFull}, ThreadID: &mcpThreadID}},
		{"ListMcpServerStatusResponse", &mcp.MCPListServerStatusResponse{Data: []mcp.MCPServerStatus{{
			Server: mcp.MCPServerInfo{Name: "server-schema", Version: "1.0.0", Title: stringPtr("Schema Server"), Description: stringPtr("schema fixture"), Icons: []any{map[string]any{"src": "https://example.test/icon.png"}}, WebsiteURL: stringPtr("https://example.test")},
			Tools: []mcp.MCPToolInfo{{
				Name:         "echo",
				Title:        "Echo",
				Description:  "Echo input",
				InputSchema:  map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string"}}},
				OutputSchema: map[string]any{"type": "object"},
				Annotations:  map[string]any{"readOnlyHint": true},
				Meta:         map[string]any{"origin": "schema"},
			}},
			Resources: []mcp.MCPResource{{
				URI:         "file://schema/readme.md",
				Name:        "readme",
				Title:       "Readme",
				Description: "schema resource",
				MimeType:    "text/markdown",
				Size:        &mcpResourceSize,
				Annotations: map[string]any{"audience": []any{"assistant"}},
				Icons:       []any{map[string]any{"src": "https://example.test/resource.png"}},
				Meta:        map[string]any{"cached": false},
			}},
			ResourceTemplates: []mcp.MCPResourceTemplate{{
				URITemplate: "file://schema/{name}",
				Name:        "schema-template",
				Title:       "Schema Template",
				Description: "templated schema resource",
				MimeType:    "text/plain",
				Annotations: map[string]any{"priority": 1},
			}},
			AuthStatus: mcp.MCPAuthOAuth,
			State:      mcp.MCPServerReady,
		}, {
			Name:       "empty-schema",
			AuthStatus: mcp.MCPAuthUnsupported,
		}}, NextCursor: stringPtr("cursor-next")}},
		{"McpResourceReadParams", &mcp.MCPResourceReadParams{ThreadID: &mcpThreadID, Server: "server-schema", URI: "file://schema/readme.md", Meta: map[string]any{"example/trace": "schema"}}},
		{"McpResourceReadResponse", &mcp.MCPResourceReadResponse{Contents: []mcp.MCPResourceContent{
			{URI: "file://schema/readme.md", MimeType: "text/markdown", Text: "# Schema", Meta: map[string]any{"source": "fixture"}},
			{URI: "file://schema/blob.bin", MimeType: "application/octet-stream", Blob: "AAEC", Meta: map[string]any{"binary": true}},
		}}},
		{"McpServerToolCallParams", &mcp.MCPToolCallParams{ThreadID: "thread-schema", TurnID: "turn-schema", ItemID: "item-schema", Server: "server-schema", Tool: "echo", Arguments: map[string]any{"message": "hello from schema"}, Meta: map[string]any{"calledBy": "schema-test"}}},
		{"McpServerToolCallResponse", &mcp.MCPToolCallResponse{Content: []mcp.MCPToolCallContent{{Type: "text", Text: "echo: hello from schema"}}, StructuredContent: map[string]any{"echoed": "hello from schema", "threadId": "thread-schema"}, IsError: boolPtr(false), Meta: map[string]any{"calledBy": "schema-test"}}},
		{"McpServerElicitationRequestParams", &MCPElicitationRequestParams{ThreadID: "thread-schema", TurnID: stringPtr("turn-schema"), ServerName: "server-schema", Mode: "form", Meta: map[string]any{"requestId": "elicitation-schema"}, Message: "Confirm schema action", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"confirmed": map[string]any{"type": "boolean", "title": "Confirm"}}, "required": []any{"confirmed"}}}},
		{"McpServerElicitationRequestParams", &MCPElicitationRequestParams{ThreadID: "thread-schema", TurnID: nil, ServerName: "server-schema", Mode: "url", Meta: nil, Message: "Open authorization", URL: "https://example.test/auth", ElicitationID: "elicitation-schema"}},
		{"McpServerElicitationRequestResponse", &MCPElicitationRequestResponse{Action: MCPElicitationActionAccept, Content: map[string]any{"confirmed": true}, Meta: map[string]any{"handledBy": "schema-test"}}},
		{"TerminalInteractionNotification", &TerminalInteractionNotification{ThreadID: "thread-schema", TurnID: "turn-schema", ItemID: "item-schema", ProcessID: "process-schema", Stdin: "echo hi"}},
		{"CommandExecParams", &CommandExecParams{Command: []string{"sh", "-lc", "printf hi"}, ProcessID: stringPtr("process-schema"), ThreadID: stringPtr("thread-schema"), TurnID: stringPtr("turn-schema"), ItemID: stringPtr("item-schema"), TTY: true, StreamStdin: true, StreamStdoutStderr: true, OutputBytesCap: &commandOutputCap, TimeoutMS: &commandTimeoutMS, CWD: stringPtr("D:/workspace"), Env: map[string]*string{"SCHEMA_ENV": stringPtr("1"), "UNSET_ENV": nil}, Size: &TerminalSize{Rows: 24, Cols: 80}}},
		{"CommandExecResponse", &CommandExecResponse{ExitCode: 0, Stdout: "ok\n", Stderr: ""}},
		{"CommandExecWriteParams", &CommandExecWriteParams{ProcessID: "process-schema", DeltaBase64: &commandDelta, CloseStdin: true}},
		{"CommandExecWriteResponse", &CommandExecWriteResponse{}},
		{"CommandExecTerminateParams", &CommandExecTerminateParams{ProcessID: "process-schema"}},
		{"CommandExecTerminateResponse", &CommandExecTerminateResponse{}},
		{"CommandExecResizeParams", &CommandExecResizeParams{ProcessID: "process-schema", Size: TerminalSize{Rows: 30, Cols: 120}}},
		{"CommandExecResizeResponse", &CommandExecResizeResponse{}},
		{"CommandExecOutputDeltaNotification", &CommandExecOutputDeltaNotification{ProcessID: "process-schema", Stream: StreamStdout, DeltaBase64: "b2sK", CapReached: false}},
		{"FsReadFileParams", &ReadFileParams{Path: "D:/workspace/note.txt"}},
		{"FsReadFileResponse", &ReadFileResponse{DataBase64: "aGVsbG8="}},
		{"FsWriteFileParams", &WriteFileParams{Path: "D:/workspace/note.txt", DataBase64: "aGVsbG8="}},
		{"FsWriteFileResponse", &WriteFileResponse{}},
		{"FsCreateDirectoryParams", &CreateDirectoryParams{Path: "D:/workspace/nested", Recursive: boolPtr(true)}},
		{"FsCreateDirectoryResponse", &CreateDirectoryResponse{}},
		{"FsCreateUniqueDirectoryParams", &CreateUniqueDirectoryParams{Path: "D:/workspace/nested", ResolveSymlinksThrough: stringPtr("D:/workspace"), Subdirectories: []string{"data"}}},
		{"FsCreateUniqueDirectoryResponse", &CreateUniqueDirectoryResponse{Path: "D:/workspace/nested", SubdirectoriesCreated: true}},
		{"FsGetMetadataParams", &GetMetadataParams{Path: "D:/workspace/note.txt"}},
		{"FsGetMetadataResponse", &GetMetadataResponse{IsDirectory: false, IsFile: true, IsSymlink: false, CreatedAtMS: 1700000000000, ModifiedAtMS: 1700000001000}},
		{"FsReadDirectoryParams", &ReadDirectoryParams{Path: "D:/workspace"}},
		{"FsReadDirectoryResponse", &ReadDirectoryResponse{Entries: []ReadDirectoryEntry{{FileName: "note.txt", IsDirectory: false, IsFile: true}, {FileName: "nested", IsDirectory: true, IsFile: false}}}},
		{"FsRemoveParams", &RemoveParams{Path: "D:/workspace/note.txt", Recursive: boolPtr(false), Force: boolPtr(true)}},
		{"FsRemoveResponse", &RemoveResponse{}},
		{"FsCopyParams", &CopyParams{SourcePath: "D:/workspace/note.txt", DestinationPath: "D:/workspace/copy.txt", Recursive: false}},
		{"FsCopyResponse", &CopyResponse{}},
		{"FsWatchParams", &WatchParams{WatchID: "watch-schema", Path: "D:/workspace"}},
		{"FsWatchResponse", &WatchResponse{Path: "D:/workspace"}},
		{"FsUnwatchParams", &UnwatchParams{WatchID: "watch-schema"}},
		{"FsUnwatchResponse", &UnwatchResponse{}},
		{"FsChangedNotification", &ChangedNotification{WatchID: "watch-schema", ChangedPaths: []string{"D:/workspace/note.txt"}}},
		{"WindowsSandboxReadinessResponse", &sandboxpkg.WindowsReadinessResponse{Status: sandboxpkg.WindowsReadinessNotConfigured}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.typeName, func(t *testing.T) {
			requireJSONMatchesRustSchema(t, root, tc.typeName, tc.value)
		})
	}
}

func sampleRustSchemaThreadItemPayload(item ThreadItem) ThreadItemPayload {
	data, err := json.Marshal(&item)
	if err != nil {
		panic(err)
	}
	var payload ThreadItemPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		panic(err)
	}
	return payload
}

func sampleRustSchemaTurnWithAllThreadItems() Turn {
	turn := sampleRustSchemaTurn(TurnStatusCompleted)
	turn.Items = sampleRustSchemaThreadItems()
	return turn
}

func sampleRustSchemaThreadItems() []ThreadItem {
	processID := "process-schema"
	exitCode := int64(0)
	durationMS := int64(42)
	movePath := "D:/workspace/old.txt"
	reasoningEffort := "medium"
	message := "ready"
	return []ThreadItem{
		{
			ID:   "item-user",
			Type: "userMessage",
			Data: map[string]any{
				"clientId": "client-schema",
				"content": []any{
					map[string]any{"type": "text", "text": "hello", "text_elements": []any{}},
					map[string]any{"type": "image", "url": "data:image/png;base64,AA==", "detail": "auto"},
					map[string]any{"type": "localImage", "path": "D:/workspace/image.png"},
				},
			},
		},
		{
			ID:   "item-hook",
			Type: "hookPrompt",
			Data: map[string]any{
				"fragments": []any{
					map[string]any{"text": "hook says hello", "hookRunId": "hook-run-schema"},
				},
			},
		},
		{
			ID:   "item-agent",
			Type: "agentMessage",
			Text: "answer",
			Data: map[string]any{
				"phase": "final_answer",
				"memoryCitation": map[string]any{
					"entries":   []any{map[string]any{"path": "AGENTS.md", "lineStart": float64(1), "lineEnd": float64(2), "note": "memory"}},
					"threadIds": []any{"thread-schema"},
				},
			},
		},
		{ID: "item-plan", Type: "plan", Text: "plan text"},
		{
			ID:   "item-reasoning",
			Type: "reasoning",
			Data: map[string]any{
				"summary": []any{"summary"},
				"content": []any{"private reasoning redacted"},
			},
		},
		{
			ID:   "item-command",
			Type: "commandExecution",
			Data: map[string]any{
				"command":          "rg schema",
				"cwd":              "D:/workspace",
				"processId":        processID,
				"source":           string(CommandExecutionSourceAgent),
				"status":           string(CommandExecutionCompleted),
				"commandActions":   []any{map[string]any{"type": "search", "command": "rg schema", "query": "schema", "path": "D:/workspace"}},
				"aggregatedOutput": "ok\n",
				"exitCode":         exitCode,
				"durationMs":       durationMS,
			},
		},
		{
			ID:   "item-file",
			Type: "fileChange",
			Data: map[string]any{
				"status": string(PatchApplyCompleted),
				"changes": []any{
					map[string]any{"path": "D:/workspace/new.txt", "kind": map[string]any{"type": "add"}, "diff": "+hello\n"},
					map[string]any{"path": "D:/workspace/old.txt", "kind": map[string]any{"type": "delete"}, "diff": "-old\n"},
					map[string]any{"path": "D:/workspace/move.txt", "kind": map[string]any{"type": "update", "move_path": movePath}, "diff": "@@\n"},
				},
			},
		},
		{
			ID:   "item-mcp",
			Type: "mcpToolCall",
			Data: map[string]any{
				"server":    "docs",
				"tool":      "search",
				"status":    "completed",
				"arguments": map[string]any{"query": "schema"},
				"appContext": map[string]any{
					"connectorId": "connector-schema",
					"linkId":      "link-schema",
					"resourceUri": "mcp://docs/schema",
					"appName":     "Docs",
					"templateId":  "template-schema",
					"actionName":  "search",
				},
				"pluginId":   "plugin-schema",
				"result":     map[string]any{"content": []any{map[string]any{"type": "text", "text": "result"}}, "structuredContent": map[string]any{"ok": true}, "_meta": map[string]any{"trace": "schema"}},
				"durationMs": durationMS,
			},
		},
		{
			ID:   "item-dynamic",
			Type: "dynamicToolCall",
			Data: map[string]any{
				"namespace":    "web",
				"tool":         "open",
				"arguments":    map[string]any{"url": "https://example.test"},
				"status":       "completed",
				"contentItems": []any{map[string]any{"type": "inputText", "text": "opened"}, map[string]any{"type": "inputImage", "imageUrl": "data:image/png;base64,AA=="}},
				"success":      true,
				"durationMs":   durationMS,
			},
		},
		{
			ID:   "item-collab",
			Type: "collabAgentToolCall",
			Data: map[string]any{
				"tool":              string(CollabAgentToolSpawnAgent),
				"status":            string(CollabAgentToolCallCompleted),
				"senderThreadId":    "thread-parent",
				"receiverThreadIds": []any{"thread-child"},
				"prompt":            "work on schema",
				"model":             "gpt-5",
				"reasoningEffort":   reasoningEffort,
				"agentsStates": map[string]any{
					"thread-child": map[string]any{"status": string(CollabAgentStatusCompleted), "message": message},
				},
			},
		},
		{
			ID:   "item-subagent",
			Type: "subAgentActivity",
			Data: map[string]any{"kind": "started", "agentThreadId": "thread-child", "agentPath": "agents/research"},
		},
		{ID: "item-web", Type: "webSearch", Text: "schema", Data: map[string]any{"action": map[string]any{"type": "search", "query": "schema", "queries": []any{"schema", "protocol"}}}},
		{ID: "item-image-view", Type: "imageView", Data: map[string]any{"path": "D:/workspace/image.png"}},
		{ID: "item-sleep", Type: "sleep", Data: map[string]any{"durationMs": durationMS}},
		{ID: "item-image-generation", Type: "imageGeneration", Data: map[string]any{"status": "completed", "revisedPrompt": "a sharper prompt", "result": "image-result", "transparentBackground": true, "savedPath": "D:/workspace/generated.png"}},
		{ID: "item-enter-review", Type: "enteredReviewMode", Text: "review started"},
		{ID: "item-exit-review", Type: "exitedReviewMode", Text: "review ended"},
		{ID: "item-compact", Type: "contextCompaction"},
		{
			ID:   "item-function-output",
			Type: "functionCallOutput",
			Name: "notifications",
			Data: map[string]any{
				"namespace": "slack",
				"output":    "Alice mentioned you.",
			},
		},
	}
}

func sampleRustSchemaThreadStartResponse() *ThreadStartResponse {
	return &ThreadStartResponse{
		Thread:                sampleRustSchemaThread(),
		CWD:                   "D:/workspace",
		RuntimeWorkspaceRoots: []string{},
		InstructionSources:    []string{},
		Model:                 "gpt-5",
		ModelProvider:         "openai",
	}
}

func sampleRustSchemaThreadListResponse() *ThreadListResponse {
	next := "thread-next"
	backwards := "thread-backwards"
	return &ThreadListResponse{
		Data:            []Thread{*sampleRustSchemaThreadWithTurns()},
		NextCursor:      &next,
		BackwardsCursor: &backwards,
	}
}

func sampleRustSchemaThreadLoadedListResponse() *ThreadLoadedListResponse {
	next := "thread-next"
	return &ThreadLoadedListResponse{
		Data:       []string{"thread-schema"},
		NextCursor: &next,
	}
}

func sampleRustSchemaThreadResumeResponse() *ThreadResumeResponse {
	next := "turn-next"
	backwards := "turn-backwards"
	return &ThreadResumeResponse{
		Thread: sampleRustSchemaThreadWithTurns(),
		InitialTurnsPage: &TurnsPage{
			Data:            []Turn{sampleRustSchemaTurn(TurnStatusCompleted)},
			NextCursor:      &next,
			BackwardsCursor: &backwards,
		},
		CWD:                   "D:/workspace",
		RuntimeWorkspaceRoots: []string{},
		InstructionSources:    []string{},
		Model:                 "gpt-5",
		ModelProvider:         "openai",
	}
}

func sampleRustSchemaThreadForkResponse() *ThreadForkResponse {
	return &ThreadForkResponse{
		Thread:                sampleRustSchemaThreadWithTurns(),
		CWD:                   "D:/workspace",
		RuntimeWorkspaceRoots: []string{},
		InstructionSources:    []string{},
		Model:                 "gpt-5",
		ModelProvider:         "openai",
	}
}

func sampleRustSchemaThreadWithTurns() *Thread {
	thread := *sampleRustSchemaThread()
	thread.Turns = []Turn{sampleRustSchemaTurn(TurnStatusCompleted)}
	return &thread
}

func sampleRustSchemaThread() *Thread {
	now := int64(1700000000000)
	return &Thread{
		ID:            "thread-schema",
		SessionID:     "session-schema",
		Preview:       "schema sample",
		Ephemeral:     false,
		HistoryMode:   ThreadHistoryLegacy,
		ModelProvider: "openai",
		CreatedAt:     now,
		UpdatedAt:     now,
		RecencyAt:     &now,
		Status:        IdleStatus(),
		CWD:           "D:/workspace",
		CLIVersion:    "0.0.0",
		Source:        SessionSourceAppServer,
		Turns:         []Turn{},
	}
}

func sampleRustSchemaTurn(status TurnStatus) Turn {
	now := int64(1700000000000)
	return Turn{
		ID:          "turn-schema",
		Items:       []ThreadItem{},
		ItemsView:   TurnItemsFull,
		Status:      status,
		StartedAt:   &now,
		CompletedAt: &now,
		DurationMS:  &now,
	}
}

func sampleRustSchemaGoal() Goal {
	now := int64(1700000000)
	return Goal{
		ThreadID:        "thread-schema",
		Objective:       "finish schema parity",
		Status:          GoalActive,
		TokensUsed:      12,
		TimeUsedSeconds: 3,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func boolPtr(value bool) *bool {
	return &value
}

func TestAppServerControlSocketPath(t *testing.T) {
	path := AppServerControlSocketPath("D:/codex-home")
	if !strings.Contains(path, "app-server-control") || !strings.Contains(path, "app-server-control.sock") {
		t.Fatalf("path = %q", path)
	}
}

func rustAppServerProtocolSchemaRoot(t *testing.T) string {
	t.Helper()
	candidates := []string{}
	if env := os.Getenv("CODEX_RUST_APP_SERVER_PROTOCOL_SCHEMA"); env != "" {
		candidates = append(candidates, env)
	}
	candidates = append(candidates,
		filepath.Join("..", "git", "codex", "codex-rs", "app-server-protocol", "schema", "json"),
		filepath.Join("..", "..", "git", "codex", "codex-rs", "app-server-protocol", "schema", "json"),
		filepath.Join("..", "..", "..", "codex-main", "codex-rs", "app-server-protocol", "schema", "json"),
		filepath.Join("..", "codex-main", "codex-rs", "app-server-protocol", "schema", "json"),
	)
	for _, root := range rustsrc.AnchorRoots() {
		candidates = append(candidates, filepath.Join(root, "app-server-protocol", "schema", "json"))
	}
	for _, candidate := range candidates {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(abs, "ClientRequest.json")); err == nil {
			return abs
		}
	}
	t.Skip("Rust app-server-protocol schema fixtures not found; set CODEX_RUST_APP_SERVER_PROTOCOL_SCHEMA")
	return ""
}

func rustAppServerProtocolTypeScriptRoot(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("CODEX_RUST_APP_SERVER_PROTOCOL_TYPESCRIPT"); env != "" {
		abs, err := filepath.Abs(env)
		if err == nil {
			if _, statErr := os.Stat(filepath.Join(abs, "ClientRequest.ts")); statErr == nil {
				return abs
			}
		}
	}
	jsonRoot := rustAppServerProtocolSchemaRoot(t)
	candidate := filepath.Join(filepath.Dir(jsonRoot), "typescript")
	if _, err := os.Stat(filepath.Join(candidate, "ClientRequest.ts")); err == nil {
		return candidate
	}
	t.Skip("Rust app-server-protocol TypeScript fixtures not found; set CODEX_RUST_APP_SERVER_PROTOCOL_TYPESCRIPT")
	return ""
}

func rustAppServerProtocolRustRoot(t *testing.T) string {
	t.Helper()
	candidates := []string{}
	if env := os.Getenv("CODEX_RUST_ROOT"); env != "" {
		candidates = append(candidates, env)
	}
	candidates = append(candidates,
		filepath.Join("..", "git", "codex", "codex-rs"),
		filepath.Join("..", "..", "git", "codex", "codex-rs"),
		filepath.Join("..", "..", "codex-main", "codex-rs"),
		filepath.Join("..", "..", "..", "codex-main", "codex-rs"),
	)
	candidates = append(candidates, rustsrc.AnchorRoots()...)
	for _, candidate := range candidates {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(abs, "Cargo.toml")); err == nil {
			return abs
		}
	}
	t.Skip("Rust root not found; set CODEX_RUST_ROOT")
	return ""
}

// rustMethodsFromCommon extracts every method literal declared in the Rust
// protocol definition macros of app-server-protocol's common.rs. Variants look
// like:
//
//	#[experimental("project/list")]
//	ProjectList => "project/list" {
//
// A `Foo => "some/method"` line has no other meaning in that file: at the
// pinned revision every such literal lives inside one of the four
// `*_definitions! { ... }` macro blocks (270 literals in the file, 0 of them
// outside those blocks), so matching that shape anywhere in the file is exact
// and stays fail-closed.
func rustMethodsFromCommon(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	re := regexp.MustCompile(`(?m)^[ \t]*(?:#\[experimental\("[^"]+"\)\][ \t]*)?[A-Za-z0-9_]+[ \t]*=>[ \t]*"([^"]+)"`)
	matches := re.FindAllStringSubmatch(string(data), -1)
	values := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match) == 2 {
			values = append(values, match[1])
		}
	}
	if len(values) == 0 {
		t.Fatalf("parsed no Rust protocol methods from %s", path)
	}
	sort.Strings(values)
	return dedupeSortedStrings(values)
}

// rustExperimentalClientMethodsFromCommon extracts the method literal of every
// client request variant annotated with `#[experimental("...")]` in the Rust
// protocol definition macro. Doc comments may sit between the attribute and the
// variant, so the attribute is remembered until the next variant line.
func rustExperimentalClientMethodsFromCommon(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	source := string(data)
	start := strings.Index(source, "client_request_definitions! {")
	end := strings.Index(source, "server_request_definitions! {")
	if start < 0 || end <= start {
		t.Fatalf("could not locate Rust client request definitions in %s", path)
	}
	pending := ""
	var values []string
	for _, line := range strings.Split(source[start:end], "\n") {
		trimmed := strings.TrimSpace(line)
		if match := experimentalAttribute.FindStringSubmatch(trimmed); match != nil {
			pending = match[1]
			continue
		}
		variant := clientRequestVariantLiteral.FindStringSubmatch(trimmed)
		if variant == nil {
			continue
		}
		if pending != "" {
			values = append(values, variant[1])
		}
		pending = ""
	}
	if len(values) == 0 {
		t.Fatalf("parsed 0 Rust experimental client requests from %s; this guard would silently pass", path)
	}
	sort.Strings(values)
	return dedupeSortedStrings(values)
}

var experimentalAttribute = regexp.MustCompile(`^#\[experimental\("([^"]+)"\)\]$`)

var clientRequestVariantLiteral = regexp.MustCompile(`^[A-Za-z0-9_]+\s*=>\s*"([^"]+)"`)

// TestRustExperimentalClientSurfaceIsGatedLikeRust pins the runtime half of the
// experimental gate. Rust marks these client requests `#[experimental("...")]`
// (app-server-protocol/src/protocol/common.rs) and message_processor.rs rejects
// them unless the connection enabled the experimentalApi capability. The Go
// runtime gate had drifted behind both its own schema (experimental client
// requests) and the Rust source, so a client without the capability could still
// call the seven project/* RPCs and thirteen more experimental requests. The
// assertion is two-way: capability absent => rejected, enabled => allowed.
func TestRustExperimentalClientSurfaceIsGatedLikeRust(t *testing.T) {
	root := rustAppServerProtocolRustRoot(t)
	methods := rustExperimentalClientMethodsFromCommon(t, filepath.Join(root, "app-server-protocol", "src", "protocol", "common.rs"))
	router := NewRuntimeRouter(RuntimeServices{})
	router.rememberConnectionDeliveryPolicy("gate-off", nil)
	router.rememberConnectionDeliveryPolicy("gate-on", &InitializeCapabilities{ExperimentalAPI: true})
	var missing []string
	for _, method := range methods {
		if !experimentalAPIMethod(Method(method)) {
			missing = append(missing, method)
			continue
		}
		wantReason := method + " requires experimentalApi capability"
		err := router.rejectExperimentalAPIDisabled(&Request{Method: Method(method), ConnectionID: "gate-off"})
		if err == nil || err.Error() != wantReason {
			t.Errorf("rejectExperimentalAPIDisabled(%s) without experimentalApi = %v, want %q", method, err, wantReason)
		}
		if err := router.rejectExperimentalAPIDisabled(&Request{Method: Method(method), ConnectionID: "gate-on"}); err != nil {
			t.Errorf("rejectExperimentalAPIDisabled(%s) with experimentalApi = %v, want nil", method, err)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("Rust experimental client requests missing from experimentalAPIMethod: %q", missing)
	}
}

// TestRustStableClientSurfaceIsNotGatedAsExperimental is the reverse direction
// of TestRustExperimentalClientSurfaceIsGatedLikeRust: Go must never be
// stricter than upstream. A client request that Rust declares without
// #[experimental(...)] lands in the stable ClientRequest.json fixture, so it
// must be neither rejected by experimentalAPIMethod nor flagged Experimental
// by BuildProtocolSchema(true, false).
func TestRustStableClientSurfaceIsNotGatedAsExperimental(t *testing.T) {
	schemaRoot := rustAppServerProtocolSchemaRoot(t)
	data, err := os.ReadFile(filepath.Join(schemaRoot, "ClientRequest.json"))
	if err != nil {
		t.Fatalf("ReadFile(ClientRequest.json) error = %v", err)
	}
	var schema rustProtocolUnionSchema
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("Unmarshal(ClientRequest.json) error = %v", err)
	}
	// Registered Go-only deviations (see goOnlyExperimentalAliases): they cannot be
	// derived from the Rust source, so the guard re-derives the upstream
	// #[experimental] set from common.rs and checks the registration still holds.
	rustExperimental := map[string]bool{}
	rustRoot := rustAppServerProtocolRustRoot(t)
	for _, method := range rustExperimentalClientMethodsFromCommon(t, filepath.Join(rustRoot, "app-server-protocol", "src", "protocol", "common.rs")) {
		rustExperimental[method] = true
	}
	goOnlyAliases := map[string]bool{}
	for _, alias := range goOnlyExperimentalAliases {
		goOnlyAliases[string(alias)] = true
		upstream := camelCaseMethodToSnake(string(alias))
		if !rustExperimental[upstream] {
			t.Fatalf("registered deviation %s claims upstream %s carries #[experimental], but the Rust source does not mark it", alias, upstream)
		}
		if !experimentalAPIMethod(alias) {
			t.Fatalf("registered Go-only alias %s must stay gated like its upstream experimental method", alias)
		}
	}
	// The registry loop above cannot notice a registration that is deleted: it
	// iterates the very list a deletion empties, and the camelCase spelling never
	// appears in the Rust fixture the over-gated loop below walks. Derive the Go-only
	// set from the client-request inventory the schema and the signature table
	// already maintain: a spelling upstream does not have, whose snake_case form
	// upstream marks #[experimental], is exactly a Go-only alias of an experimental
	// method, so it must be registered *and* gated at runtime.
	registered := map[string]bool{}
	for alias := range goOnlyAliases {
		registered[alias] = true
	}
	rustLiterals := map[string]bool{}
	for method := range rustExperimental {
		rustLiterals[method] = true
	}
	for _, variant := range schema.OneOf {
		if len(variant.Properties.Method.Enum) > 0 {
			rustLiterals[variant.Properties.Method.Enum[0]] = true
		}
	}
	inventory := map[string]bool{}
	for method := range protocolMethodSignatures() {
		inventory[method] = true
	}
	for _, method := range BuildProtocolSchema(true, true).ClientRequests {
		inventory[method.Method] = true
	}
	derived := 0
	var unregistered []string
	var ungated []string
	for method := range inventory {
		if rustLiterals[method] {
			continue
		}
		if !rustExperimental[camelCaseMethodToSnake(method)] {
			continue
		}
		derived++
		if !registered[method] {
			unregistered = append(unregistered, method)
		}
		if !experimentalAPIMethod(Method(method)) {
			ungated = append(ungated, method)
		}
	}
	if derived == 0 {
		t.Fatalf("derived 0 Go-only client request spellings; this guard would silently pass")
	}
	sort.Strings(unregistered)
	sort.Strings(ungated)
	if len(unregistered) > 0 || len(ungated) > 0 {
		t.Fatalf("Go-only experimental client requests must stay registered and gated: unregistered=%q ungated=%q", unregistered, ungated)
	}
	experimental := map[string]bool{}
	for _, method := range BuildProtocolSchema(true, false).ClientRequests {
		if method.Experimental {
			experimental[method.Method] = true
		}
	}
	var overGated []string
	var overFlagged []string
	for _, variant := range schema.OneOf {
		if len(variant.Properties.Method.Enum) == 0 {
			continue
		}
		method := variant.Properties.Method.Enum[0]
		if goOnlyAliases[method] {
			// A Go-only spelling never appears in the Rust fixture, so this branch is
			// defensive: if upstream ever exposes one it must still be gated.
			if !experimentalAPIMethod(Method(method)) {
				t.Errorf("Go-only alias %s must stay gated like its upstream experimental method", method)
			}
			continue
		}
		if experimentalAPIMethod(Method(method)) {
			overGated = append(overGated, method)
		}
		if experimental[method] {
			overFlagged = append(overFlagged, method)
		}
	}
	sort.Strings(overGated)
	sort.Strings(overFlagged)
	if len(overGated) > 0 || len(overFlagged) > 0 {
		t.Fatalf("Go gates Rust-stable client requests as experimental: runtime=%q schema=%q", overGated, overFlagged)
	}
}

// camelCaseMethodToSnake converts a Go-only camelCase client request spelling
// (thread/incrementElicitation) into the upstream snake_case literal
// (thread/increment_elicitation) so the guard can re-derive its Rust attribute.
func camelCaseMethodToSnake(method string) string {
	slash := strings.Index(method, "/")
	if slash < 0 {
		return method
	}
	prefix, tail := method[:slash+1], method[slash+1:]
	var b strings.Builder
	for i, r := range tail {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r - 'A' + 'a')
			continue
		}
		b.WriteRune(r)
	}
	return prefix + b.String()
}

type rustProtocolUnionSchema struct {
	OneOf []rustProtocolVariant `json:"oneOf"`
}

type rustProtocolVariant struct {
	Properties struct {
		Method struct {
			Enum []string `json:"enum"`
		} `json:"method"`
		Params *struct {
			Ref string `json:"$ref"`
		} `json:"params"`
	} `json:"properties"`
}

func requireProtocolMethodSetMatchesRustFixture(t *testing.T, path string, actual []ProtocolMethod) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	var schema rustProtocolUnionSchema
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("Unmarshal(%s) error = %v", path, err)
	}
	expected := map[string]string{}
	for _, variant := range schema.OneOf {
		if len(variant.Properties.Method.Enum) == 0 {
			continue
		}
		method := variant.Properties.Method.Enum[0]
		params := ""
		if variant.Properties.Params != nil && variant.Properties.Params.Ref != "" {
			params = filepath.Base(variant.Properties.Params.Ref)
		}
		expected[method] = params
	}
	actualByMethod := map[string]ProtocolMethod{}
	for _, method := range actual {
		actualByMethod[method.Method] = method
	}
	var diffs []string
	for method, params := range expected {
		found, ok := actualByMethod[method]
		if !ok {
			diffs = append(diffs, "missing method "+method)
			continue
		}
		if forward, ok := forwardPortedOptionalTypeScriptParams[method]; ok {
			if params == forward {
				diffs = append(diffs, "forward-ported optional params for "+method+" are now in the Rust fixture; drop it from forwardPortedOptionalTypeScriptParams")
				continue
			}
			if found.Params == forward {
				continue
			}
		}
		if found.Params != params {
			diffs = append(diffs, "method "+method+" params = "+found.Params+", want "+params)
		}
	}
	for method := range actualByMethod {
		if _, ok := expected[method]; !ok {
			if _, forwardPorted := forwardPortedStableMethods[method]; forwardPorted {
				continue
			}
			diffs = append(diffs, "extra method "+method)
		}
	}
	for method := range forwardPortedStableMethods {
		if _, ok := expected[method]; ok {
			diffs = append(diffs, "forward-ported method "+method+" is now in the Rust fixture; drop it from forwardPortedStableMethods")
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		t.Fatalf("%s differs from Rust fixture:\n%s", filepath.Base(path), strings.Join(diffs, "\n"))
	}
}

var rustTypeScriptMethodPattern = regexp.MustCompile(`\{\s*"method":\s*"([^"]+)"[^{}]*?(?:"params"|params)\??:\s*([^,\s}|]+)`)

func requireTypeScriptMethodSetMatchesRustFixture(t *testing.T, path string, actual []ProtocolMethod) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	expected := rustTypeScriptMethodParams(string(data))
	if len(expected) == 0 {
		t.Fatalf("%s did not contain TypeScript request/notification variants", path)
	}
	actualByMethod := map[string]ProtocolMethod{}
	for _, method := range actual {
		actualByMethod[method.Method] = method
	}
	var diffs []string
	for method, params := range expected {
		found, ok := actualByMethod[method]
		if !ok {
			diffs = append(diffs, "missing method "+method)
			continue
		}
		if forward, ok := forwardPortedOptionalTypeScriptParams[method]; ok {
			if params == forward {
				diffs = append(diffs, "forward-ported optional params for "+method+" are now in the Rust fixture; drop it from forwardPortedOptionalTypeScriptParams")
				continue
			}
			if found.Params == forward {
				continue
			}
		}
		if found.Params != params {
			diffs = append(diffs, "method "+method+" params = "+found.Params+", want "+params)
		}
	}
	for method := range actualByMethod {
		if _, ok := expected[method]; !ok {
			if _, forwardPorted := forwardPortedStableMethods[method]; forwardPorted {
				continue
			}
			diffs = append(diffs, "extra method "+method)
		}
	}
	for method := range forwardPortedStableMethods {
		if _, ok := expected[method]; ok {
			diffs = append(diffs, "forward-ported method "+method+" is now in the Rust fixture; drop it from forwardPortedStableMethods")
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		t.Fatalf("%s differs from Rust TypeScript fixture:\n%s", filepath.Base(path), strings.Join(diffs, "\n"))
	}
}

func rustTypeScriptMethodParams(content string) map[string]string {
	out := map[string]string{}
	for _, match := range rustTypeScriptMethodPattern.FindAllStringSubmatch(content, -1) {
		method := match[1]
		params := match[2]
		if params == "undefined" {
			params = ""
		}
		out[method] = params
	}
	return out
}

func requireProtocolSchemaTypesHaveRustFixtures(t *testing.T, root string, methods []ProtocolMethod) {
	t.Helper()
	var missing []string
	for _, method := range methods {
		// Forward-ported methods are newer than the frozen fixture tree, so
		// their types cannot exist there yet.
		if _, forwardPorted := forwardPortedStableMethods[method.Method]; forwardPorted {
			continue
		}
		for _, typeName := range []string{method.Params, method.Result} {
			if typeName == "" || rustSchemaFixtureExists(root, typeName) {
				continue
			}
			missing = append(missing, method.Method+" references missing fixture type "+typeName)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("schema references Rust fixture types that do not exist:\n%s", strings.Join(missing, "\n"))
	}
}

func rustSchemaFixtureExists(root string, typeName string) bool {
	if _, ok := rustSchemaFixturePath(root, typeName); ok {
		return true
	}
	_, _, ok := rustExperimentalSchemaFixture(root, typeName)
	return ok
}

func rustSchemaFixtureNames(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", root, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".ts") {
			names = append(names, strings.TrimSuffix(strings.TrimSuffix(name, ".json"), ".ts"))
		}
	}
	sort.Strings(names)
	return names
}

func missingSchemaFixtureCoverage(expected []string, schema *ProtocolSchema) []string {
	covered := map[string]bool{}
	for _, method := range append(append([]ProtocolMethod{}, schema.Methods...), append(append([]ProtocolMethod{}, schema.ServerRequests...), schema.Notifications...)...) {
		if method.Params != "" {
			covered[method.Params] = true
		}
		if method.Result != "" {
			covered[method.Result] = true
		}
	}
	for _, typ := range schema.Types {
		covered[typ.Name] = true
	}
	missing := []string{}
	for _, name := range expected {
		if strings.HasSuffix(name, ".schemas") || strings.HasSuffix(name, "Request") || strings.HasSuffix(name, "Response") || strings.HasSuffix(name, "Notification") || name == "RequestId" || name == "JSONRPCMessage" || name == "JSONRPCError" || name == "JSONRPCErrorError" || name == "ClientRequest" || name == "ClientNotification" || name == "ServerRequest" || name == "ServerNotification" {
			continue
		}
		if !covered[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func rustSchemaFixturePath(root string, typeName string) (string, bool) {
	for _, dir := range []string{"", "v1", "v2"} {
		path := filepath.Join(root, dir, typeName+".json")
		if _, err := os.Stat(path); err == nil {
			return path, true
		}
	}
	return "", false
}

func rustExperimentalSchemaFixture(root string, typeName string) ([]byte, string, bool) {
	path := filepath.Clean(filepath.Join(root, "..", "precomputed", "app-server-exports-experimental.json.zst"))
	compressed, err := os.ReadFile(path)
	if err != nil {
		return nil, "", false
	}
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return nil, "", false
	}
	decompressed, err := decoder.DecodeAll(compressed, nil)
	decoder.Close()
	if err != nil {
		return nil, "", false
	}
	var exports struct {
		JSONSchema map[string]string `json:"json_schema"`
	}
	if err := json.Unmarshal(decompressed, &exports); err != nil {
		return nil, "", false
	}
	for _, name := range []string{typeName + ".json", "v1/" + typeName + ".json", "v2/" + typeName + ".json"} {
		if schema, ok := exports.JSONSchema[name]; ok {
			return []byte(schema), path + ":" + name, true
		}
	}
	return nil, "", false
}

type rustJSONSchemaRequired struct {
	Required []string `json:"required"`
}

type rustJSONSchemaNode struct {
	Definitions          map[string]json.RawMessage `json:"definitions"`
	Ref                  string                     `json:"$ref"`
	Type                 json.RawMessage            `json:"type"`
	Properties           map[string]json.RawMessage `json:"properties"`
	Required             []string                   `json:"required"`
	Enum                 []json.RawMessage          `json:"enum"`
	OneOf                []json.RawMessage          `json:"oneOf"`
	AnyOf                []json.RawMessage          `json:"anyOf"`
	AllOf                []json.RawMessage          `json:"allOf"`
	Items                json.RawMessage            `json:"items"`
	AdditionalProperties json.RawMessage            `json:"additionalProperties"`
}

func requireJSONMatchesRustSchema(t *testing.T, root string, typeName string, value any) {
	t.Helper()
	schema := rustSchemaForType(t, root, typeName)
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("Marshal(%s) error = %v", typeName, err)
	}
	decoded, err := decodeRustSchemaJSONValue(data)
	if err != nil {
		t.Fatalf("decode marshaled %s object error = %v; json = %s", typeName, err, string(data))
	}
	if problems := validateRustSchemaValue(schema, schema.Raw, decoded, "$"); len(problems) > 0 {
		t.Fatalf("%s JSON does not match Rust schema:\n%s\njson = %s", typeName, strings.Join(problems, "\n"), string(data))
	}
}

type rustSchemaDocument struct {
	Raw         json.RawMessage
	Definitions map[string]json.RawMessage
}

func rustSchemaForType(t *testing.T, root string, typeName string) *rustSchemaDocument {
	t.Helper()
	path, ok := rustSchemaFixturePath(root, typeName)
	var data []byte
	var err error
	if ok {
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", path, err)
		}
	} else {
		data, path, ok = rustExperimentalSchemaFixture(root, typeName)
		if !ok {
			t.Fatalf("Rust schema fixture for %s not found under %s or the experimental precomputed exports", typeName, root)
		}
	}
	var node rustJSONSchemaNode
	if err := json.Unmarshal(data, &node); err != nil {
		t.Fatalf("Unmarshal(%s) error = %v", path, err)
	}
	return &rustSchemaDocument{
		Raw:         append(json.RawMessage(nil), data...),
		Definitions: node.Definitions,
	}
}

func rustSchemaRequiredFields(t *testing.T, root string, typeName string) []string {
	t.Helper()
	path, ok := rustSchemaFixturePath(root, typeName)
	var data []byte
	var err error
	if ok {
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", path, err)
		}
	} else {
		data, path, ok = rustExperimentalSchemaFixture(root, typeName)
		if !ok {
			t.Fatalf("Rust schema fixture for %s not found under %s or the experimental precomputed exports", typeName, root)
		}
	}
	var schema rustJSONSchemaRequired
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("Unmarshal(%s) error = %v", path, err)
	}
	return append([]string(nil), schema.Required...)
}

func validateRustSchemaValue(doc *rustSchemaDocument, raw json.RawMessage, value any, path string) []string {
	if len(raw) == 0 {
		return nil
	}
	switch strings.TrimSpace(string(raw)) {
	case "true":
		return nil
	case "false":
		return []string{fmt.Sprintf("%s: boolean schema false rejects all values", path)}
	}
	var node rustJSONSchemaNode
	if err := json.Unmarshal(raw, &node); err != nil {
		return []string{fmt.Sprintf("%s: invalid schema node: %v", path, err)}
	}
	if node.Ref != "" {
		refRaw, ok := resolveRustSchemaRef(doc, node.Ref)
		if !ok {
			return []string{fmt.Sprintf("%s: unresolved schema ref %s", path, node.Ref)}
		}
		return validateRustSchemaValue(doc, refRaw, value, path)
	}
	if len(node.AllOf) > 0 {
		var problems []string
		for _, child := range node.AllOf {
			problems = append(problems, validateRustSchemaValue(doc, child, value, path)...)
		}
		if len(problems) > 0 {
			return problems
		}
	}
	if len(node.OneOf) > 0 {
		if ok := rustSchemaAnyBranchMatches(doc, node.OneOf, value, path); !ok {
			return []string{fmt.Sprintf("%s: value does not match any oneOf branch", path)}
		}
	}
	if len(node.AnyOf) > 0 {
		if ok := rustSchemaAnyBranchMatches(doc, node.AnyOf, value, path); !ok {
			return []string{fmt.Sprintf("%s: value does not match any anyOf branch", path)}
		}
	}
	if len(node.Enum) > 0 && !rustSchemaEnumContains(node.Enum, value) {
		return []string{fmt.Sprintf("%s: value %s is not in enum", path, rustSchemaValueForMessage(value))}
	}
	types := rustSchemaTypes(node.Type)
	if len(types) > 0 {
		if !rustSchemaValueMatchesAnyType(value, types) {
			return []string{fmt.Sprintf("%s: value type %s does not match schema type %s", path, rustSchemaJSONType(value), strings.Join(types, "|"))}
		}
		if value == nil {
			return nil
		}
	}

	var problems []string
	object, isObject := value.(map[string]any)
	if len(node.Properties) > 0 || len(node.Required) > 0 {
		if !isObject {
			return []string{fmt.Sprintf("%s: value type %s does not match object properties", path, rustSchemaJSONType(value))}
		}
		for _, field := range node.Required {
			if _, ok := object[field]; !ok {
				problems = append(problems, fmt.Sprintf("%s.%s: missing required field", path, field))
			}
		}
		for field, propertySchema := range node.Properties {
			if fieldValue, ok := object[field]; ok {
				problems = append(problems, validateRustSchemaValue(doc, propertySchema, fieldValue, path+"."+field)...)
			}
		}
		problems = append(problems, validateRustSchemaAdditionalProperties(doc, node, object, path)...)
	}
	if len(node.Items) > 0 {
		array, ok := value.([]any)
		if !ok {
			return append(problems, fmt.Sprintf("%s: value type %s does not match array items", path, rustSchemaJSONType(value)))
		}
		for i, item := range array {
			problems = append(problems, validateRustSchemaValue(doc, node.Items, item, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return problems
}

func validateRustSchemaAdditionalProperties(doc *rustSchemaDocument, node rustJSONSchemaNode, object map[string]any, path string) []string {
	if len(node.AdditionalProperties) == 0 {
		return nil
	}
	var allow bool
	if err := json.Unmarshal(node.AdditionalProperties, &allow); err == nil {
		if allow {
			return nil
		}
		var problems []string
		for field := range object {
			if _, ok := node.Properties[field]; !ok {
				problems = append(problems, fmt.Sprintf("%s.%s: additional property is not allowed", path, field))
			}
		}
		sort.Strings(problems)
		return problems
	}
	var problems []string
	for field, fieldValue := range object {
		if _, ok := node.Properties[field]; ok {
			continue
		}
		problems = append(problems, validateRustSchemaValue(doc, node.AdditionalProperties, fieldValue, path+"."+field)...)
	}
	return problems
}

func rustSchemaAnyBranchMatches(doc *rustSchemaDocument, branches []json.RawMessage, value any, path string) bool {
	for _, branch := range branches {
		if len(validateRustSchemaValue(doc, branch, value, path)) == 0 {
			return true
		}
	}
	return false
}

func resolveRustSchemaRef(doc *rustSchemaDocument, ref string) (json.RawMessage, bool) {
	const prefix = "#/definitions/"
	if doc == nil || !strings.HasPrefix(ref, prefix) {
		return nil, false
	}
	name := strings.TrimPrefix(ref, prefix)
	name = strings.ReplaceAll(name, "~1", "/")
	name = strings.ReplaceAll(name, "~0", "~")
	raw, ok := doc.Definitions[name]
	return raw, ok
}

func rustSchemaTypes(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}
	}
	var multiple []string
	if err := json.Unmarshal(raw, &multiple); err == nil {
		return multiple
	}
	return nil
}

func rustSchemaValueMatchesAnyType(value any, types []string) bool {
	for _, schemaType := range types {
		if rustSchemaValueMatchesType(value, schemaType) {
			return true
		}
	}
	return false
}

func rustSchemaValueMatchesType(value any, schemaType string) bool {
	switch schemaType {
	case "null":
		return value == nil
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "integer":
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		if _, err := number.Int64(); err == nil {
			return true
		}
		value, err := number.Float64()
		return err == nil && value == float64(int64(value))
	default:
		return true
	}
}

func rustSchemaJSONType(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case json.Number:
		return "number"
	default:
		return fmt.Sprintf("%T", value)
	}
}

func rustSchemaEnumContains(values []json.RawMessage, value any) bool {
	for _, raw := range values {
		decoded, err := decodeRustSchemaJSONValue(raw)
		if err == nil && reflect.DeepEqual(decoded, value) {
			return true
		}
	}
	return false
}

func rustSchemaValueForMessage(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%v", value)
	}
	return string(data)
}

func decodeRustSchemaJSONValue(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func requireProtocolMethod(t *testing.T, methods []ProtocolMethod, method string, experimental bool) {
	t.Helper()
	found := findProtocolMethod(methods, method)
	if found == nil {
		t.Fatalf("missing protocol method %q", method)
	}
	if found.Experimental != experimental {
		t.Fatalf("protocol method %q experimental = %v, want %v", method, found.Experimental, experimental)
	}
}

func requireProtocolMethodAbsent(t *testing.T, methods []ProtocolMethod, method string) {
	t.Helper()
	if found := findProtocolMethod(methods, method); found != nil {
		t.Fatalf("protocol method %q was present", method)
	}
}

func requireProtocolSignature(t *testing.T, methods []ProtocolMethod, method string, params string, result string) {
	t.Helper()
	found := findProtocolMethod(methods, method)
	if found == nil {
		t.Fatalf("missing protocol method %q", method)
	}
	if found.Params != params || found.Result != result {
		t.Fatalf("protocol method %q signature = (%q, %q), want (%q, %q)", method, found.Params, found.Result, params, result)
	}
}

func findProtocolMethod(methods []ProtocolMethod, method string) *ProtocolMethod {
	for i := range methods {
		if methods[i].Method == method {
			return &methods[i]
		}
	}
	return nil
}

func TestFunctionCallOutputThreadItemSerializesLikeRust(t *testing.T) {
	item := ThreadItem{
		ID:   "item-fn-out",
		Type: "functionCallOutput",
		Name: "notifications",
		Data: map[string]any{
			"namespace": "slack",
			"output":    "Alice mentioned you.",
		},
	}
	data, err := json.Marshal(&item)
	if err != nil {
		t.Fatalf("marshal thread item: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal thread item: %v", err)
	}
	if decoded["type"] != "functionCallOutput" {
		t.Fatalf("type = %#v, want functionCallOutput", decoded["type"])
	}
	if decoded["name"] != "notifications" {
		t.Fatalf("name = %#v, want notifications", decoded["name"])
	}
	if decoded["namespace"] != "slack" {
		t.Fatalf("namespace = %#v, want slack", decoded["namespace"])
	}
	if decoded["output"] != "Alice mentioned you." {
		t.Fatalf("output = %#v", decoded["output"])
	}
}
