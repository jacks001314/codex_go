package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/cloudclient"
	"codex_go/session"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	codextea "codex_go/tui/tea"
	"codex_go/worktree"
)

// interactiveRemoteAgentsOverviewRefresh lists loaded root sessions from the
// shared app server (Rust refresh_agents_overview_threads). Each call opens a
// short-lived client like the other interactiveRemote handlers.
func interactiveRemoteAgentsOverviewRefresh(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewRefreshFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(currentThreadID string) ([]agentsoverview.Row, error) {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return nil, err
		}
		defer client.close()
		return newRemoteAgentsDashboardSource(client, "").List(ctx)
	}
}

// interactiveRemoteAgentsOverviewSearch asks the app server for task history
// matching the command center query (Rust #60286). It pages thread/list by
// searchTerm so tasks outside the recent window remain discoverable.
func interactiveRemoteAgentsOverviewSearch(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewSearchFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(query string, order agentsoverview.SearchSort) ([]agentsoverview.Row, error) {
		query = strings.TrimSpace(query)
		if query == "" {
			return nil, nil
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return nil, err
		}
		defer client.close()
		const (
			pageLimit  = 100
			maxMatches = 200
			maxPages   = 10
		)
		threads := make([]*appserver.Thread, 0, pageLimit)
		archivedThreads := map[string]bool{}
		receipts := make(map[string]agentsOverviewReadReceipt)
		for _, archived := range []bool{false, true} {
			var cursor *string
			for page := 0; page < maxPages && len(threads) < maxMatches; page++ {
				limit := pageLimit
				params := appserver.ThreadListParams{
					Limit:          &limit,
					Archived:       &archived,
					ModelProviders: []string{},
					UseStateDBOnly: !archived,
					SearchTerm:     &query,
					// Rust #63208 orders history search by the command center's
					// selected sort so recent creations stay reachable.
					SortKey:       agentsOverviewSearchSortKey(order),
					SortDirection: appserver.SortDesc,
				}
				if cursor != nil {
					params.Cursor = cursor
				}
				response, err := client.discoverThreads(ctx, params)
				if err != nil {
					return nil, err
				}
				for id, receipt := range agentsOverviewReadReceiptsFromThreadList(response.ReadStates) {
					receipts[id] = receipt
				}
				for index := range response.Data {
					thread := &response.Data[index]
					if thread.Ephemeral || (thread.ParentThreadID != nil && strings.TrimSpace(*thread.ParentThreadID) != "") {
						continue
					}
					threads = append(threads, thread)
					if archived {
						archivedThreads[strings.TrimSpace(thread.ID)] = true
					}
					if len(threads) >= maxMatches {
						break
					}
				}
				if response.NextCursor == nil || strings.TrimSpace(*response.NextCursor) == "" {
					break
				}
				next := strings.TrimSpace(*response.NextCursor)
				cursor = &next
			}
		}
		rows := agentsOverviewRowsFromThreadsWithReadReceipts(threads, "", receipts)
		for index := range rows {
			rows[index].Archived = archivedThreads[strings.TrimSpace(rows[index].ThreadID)]
		}
		sortAgentsOverviewSearchRows(rows, order)
		return rows, nil
	}
}

// agentsOverviewSearchSortKey maps the command center ordering to the
// app-server list sort (Rust #63208 HistorySort::sort_key).
func agentsOverviewSearchSortKey(sort agentsoverview.SearchSort) appserver.SortKey {
	if sort == agentsoverview.SearchSortCreated {
		return appserver.SortCreatedAt
	}
	return appserver.SortUpdatedAt
}

// sortAgentsOverviewSearchRows keeps merged pages in the selected order even
// when the backend paginates independently.
func sortAgentsOverviewSearchRows(rows []agentsoverview.Row, order agentsoverview.SearchSort) {
	sort.SliceStable(rows, func(i int, j int) bool {
		if rows[i].Archived != rows[j].Archived {
			return !rows[i].Archived
		}
		return order.Timestamp(rows[i]) > order.Timestamp(rows[j])
	})
}

// interactiveRemoteAgentsOverviewNewSession starts a blank session in the
// selected checkout without sending a turn, and returns the snapshot the
// dashboard attaches to (Rust #45255 new_agents_overview_session). The started
// session has no rollout, so the TUI reuses this snapshot until its first turn.
func interactiveRemoteAgentsOverviewNewSession(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, state *codextui.State) codextea.AgentsOverviewNewSessionFunc {
	return func(cwd string) (codextea.AgentThreadSwitchResponse, error) {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
		if err != nil {
			return codextea.AgentThreadSwitchResponse{}, err
		}
		defer client.close()
		defaultsCWD := agentsOverviewDefaultsCWD(threadParamsModeForEndpoint(endpoint), root, state)
		source := newRemoteAgentsDashboardSource(client, defaultsCWD)
		source.approveForMe = root != nil && root.Shared.ApproveForMe
		started, err := source.StartSession(ctx, cwd)
		if err != nil {
			return codextea.AgentThreadSwitchResponse{}, err
		}
		return remoteTUIAgentSwitchResponseForStartedSession(started), nil
	}
}

// agentsOverviewDefaultsCWD mirrors Rust agents_overview.rs defaults_cwd
// (#57267): a dashboard-created task without a selected checkout starts in the
// --cd override for a remote or server-owned workspace, then the displayed
// thread's directory. An embedded session leaves the directory to its own app
// server, which already runs with the launch configuration.
func agentsOverviewDefaultsCWD(mode ThreadParamsMode, root *cli.RootOptions, state *codextui.State) string {
	if mode == ThreadParamsModeEmbedded {
		return ""
	}
	if root != nil {
		if cwd := strings.TrimSpace(root.Shared.CWD); cwd != "" {
			return cwd
		}
	}
	if state != nil {
		if cwd := strings.TrimSpace(state.CWD); cwd != "" {
			return cwd
		}
	}
	return "."
}

// interactiveRemoteAgentsOverviewNewWorktree creates a managed worktree from
// the selected project's default branch and starts a blank session inside it
// (Rust #45276 new_agents_overview_worktree). A failed start removes the new
// checkout when it is clean, otherwise the error names the retained path.
func interactiveRemoteAgentsOverviewNewWorktree(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions) codextea.AgentsOverviewNewWorktreeFunc {
	return func(cwd string) (codextea.AgentThreadSwitchResponse, error) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" {
			return codextea.AgentThreadSwitchResponse{}, errors.New("a worktree session needs a source checkout")
		}
		if !interactiveRemoteEndpointIsLocal(endpoint) {
			return codextea.AgentThreadSwitchResponse{}, errors.New("managed worktrees require a local workspace")
		}
		settings, ok := interactiveWorktreeSettings(root)
		if !ok {
			return codextea.AgentThreadSwitchResponse{}, errors.New("managed worktrees require local worktree support")
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
		if err != nil {
			return codextea.AgentThreadSwitchResponse{}, err
		}
		defer client.close()
		// Rust requires a trusted source project before creating its worktree.
		// Managed worktrees are local-only, so the lookup uses the local host.
		if status, statusErr := remoteProjectTrustStatus(ctx, client, cwd, remoteTrustHostLocal); statusErr == nil && status == TrustStatusUntrusted {
			return codextea.AgentThreadSwitchResponse{}, errors.New("the source project is not trusted")
		}
		manager := worktree.NewWorktreeManager(settings)
		base, err := worktree.DefaultWorktreeBase(cwd)
		if err != nil {
			return codextea.AgentThreadSwitchResponse{}, err
		}
		checkout, err := manager.Create(cwd, base)
		if err != nil {
			return codextea.AgentThreadSwitchResponse{}, err
		}
		started, err := newRemoteAgentsDashboardSource(client, "").StartSession(ctx, checkout.CWD)
		if err != nil {
			// Rust reports the start failure with its "Failed to start session: "
			// prefix before the retained-worktree cleanup.
			return codextea.AgentThreadSwitchResponse{}, retainedWorktreeSessionError(manager, checkout, fmt.Errorf("Failed to start session: %w", err))
		}
		// Rust rejects a session the server did not actually place in the new
		// checkout: the worktree would otherwise stay unattached.
		if started != nil && strings.TrimSpace(started.CWD) != "" && !worktree.PathsEqual(started.CWD, checkout.CWD) {
			return codextea.AgentThreadSwitchResponse{}, retainedWorktreeSessionError(manager, checkout, errors.New("The server did not apply the worktree directory."))
		}
		threadID := ""
		if started != nil && started.Thread != nil {
			threadID = strings.TrimSpace(started.Thread.ID)
		}
		if threadID == "" {
			return codextea.AgentThreadSwitchResponse{}, retainedWorktreeSessionError(manager, checkout, errors.New("the server returned no thread id"))
		}
		if err := manager.BindThread(checkout.Root, threadID); err != nil {
			return codextea.AgentThreadSwitchResponse{}, retainedWorktreeSessionError(manager, checkout, err)
		}
		return remoteTUIAgentSwitchResponseForStartedSession(started), nil
	}
}

// retainedWorktreeSessionError abandons a worktree whose session never started:
// a clean checkout is removed, and a checkout that cannot be removed is
// reported by path (Rust #45276's retained-worktree error).
func retainedWorktreeSessionError(manager *worktree.WorktreeManager, checkout worktree.ManagedWorktree, cause error) error {
	reason := strings.TrimSpace(cause.Error())
	if reason == "" {
		reason = "the worktree session could not be started"
	}
	// Rust's PendingWorktree drop removes only a clean checkout, so a checkout
	// with local changes is retained and reported by path.
	if removeErr := manager.RemoveManaged(checkout.SourceCWD, checkout.Root); removeErr == nil {
		return errors.New(reason)
	}
	return fmt.Errorf("%s A checkout was retained at %s; remove it with `git worktree remove <checkout-path>` from the source repository if it is no longer needed.", reason, checkout.Root)
}

func interactiveRemoteAgentsOverviewStop(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewStopFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string) error {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		return newRemoteAgentsDashboardSource(client, "").Stop(ctx, threadID)
	}
}

func interactiveRemoteAgentsOverviewRename(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewRenameFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string, name string) error {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		return newRemoteAgentsDashboardSource(client, "").Rename(ctx, threadID, name)
	}
}

func interactiveRemoteAgentsOverviewArchive(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewArchiveFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string) error {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		return newRemoteAgentsDashboardSource(client, "").Archive(ctx, threadID)
	}
}

// interactiveRemoteUnarchiveThreadHandler unarchives the displayed conversation
// from the TUI's archived read-only view (Rust #61486). It uses a short-lived
// client like the other interactiveRemote handlers so the notification stream
// keeps owning the live attachment.
func interactiveRemoteUnarchiveThreadHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) func(threadID string) error {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("unarchive requires a thread id")
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		var response appserver.ThreadUnarchiveResponse
		return remoteSessionRequest(ctx, client, appserver.MethodThreadUnarchive, appserver.ThreadUnarchiveParams{ThreadID: threadID}, &response)
	}
}

func interactiveRemoteAgentsOverviewDelete(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewDeleteFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string) error {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		return newRemoteAgentsDashboardSource(client, "").Delete(ctx, threadID)
	}
}

// interactiveRemoteAgentsOverviewAcknowledgeThreadRead acknowledges the
// receipt revision observed while a conversation is focused (Rust #58263
// acknowledge_read). It uses a short-lived connection so viewing a task never
// competes with the interactive notification stream.
func interactiveRemoteAgentsOverviewAcknowledgeThreadRead(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.ThreadReadAcknowledgeFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID, expectedRevision string) {
		threadID = strings.TrimSpace(threadID)
		expectedRevision = strings.TrimSpace(expectedRevision)
		if threadID == "" || expectedRevision == "" {
			return
		}
		go func() {
			client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
			if err != nil {
				slog.Warn("could not connect to acknowledge viewed conversation", "thread_id", threadID, "error", err)
				return
			}
			defer client.close()
			if err := remoteAcknowledgeThreadRead(ctx, client, threadID, expectedRevision); err != nil {
				slog.Warn("could not acknowledge viewed conversation", "thread_id", threadID, "error", err)
			}
		}()
	}
}

// remoteAcknowledgeThreadRead mirrors AppServerSession::acknowledge_read:
// retry once on the server's transient codes, and treat a receipt conflict as
// success because the server reported the newer state.
func remoteAcknowledgeThreadRead(ctx context.Context, client *remoteAppServerTUIClient, threadID, expectedRevision string) error {
	_, err := remoteAcknowledgeThreadReadResponse(ctx, client, threadID, expectedRevision)
	return err
}

// remoteAcknowledgeThreadReadResponse is remoteAcknowledgeThreadRead with the
// server's resulting read state, which the resume picker renders from
// (Rust #58264 BackgroundEvent::Acknowledged).
func remoteAcknowledgeThreadReadResponse(ctx context.Context, client *remoteAppServerTUIClient, threadID, expectedRevision string) (appserver.ThreadReadStateUpdateResponse, error) {
	params := appserver.ThreadReadStateUpdateParams{
		ThreadID:         strings.TrimSpace(threadID),
		Operation:        appserver.ThreadReadStateOperation{Type: "read"},
		ExpectedRevision: strings.TrimSpace(expectedRevision),
	}
	var response appserver.ThreadReadStateUpdateResponse
	send := func() error {
		return remoteSessionRequest(ctx, client, appserver.MethodThreadReadStateUpdate, params, &response)
	}
	err := send()
	if remoteReadStateTransientError(err) {
		select {
		case <-ctx.Done():
			return appserver.ThreadReadStateUpdateResponse{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		err = send()
	}
	if err == nil {
		return response, nil
	}
	if state, conflict := remoteReadStateConflict(err); conflict {
		return appserver.ThreadReadStateUpdateResponse{ReadState: state}, nil
	}
	return appserver.ThreadReadStateUpdateResponse{}, err
}

func remoteReadStateTransientError(err error) bool {
	var rpc *remoteRPCError
	if !errors.As(err, &rpc) {
		return false
	}
	return rpc.Code == -32603 || rpc.Code == -32001
}

func remoteReadStateConflict(err error) (appserver.ThreadReadState, bool) {
	var rpc *remoteRPCError
	if !errors.As(err, &rpc) || rpc.Data == nil || rpc.Data["reason"] != "readStateConflict" {
		return appserver.ThreadReadState{}, false
	}
	encoded, marshalErr := json.Marshal(rpc.Data["readState"])
	if marshalErr != nil {
		return appserver.ThreadReadState{}, false
	}
	var state appserver.ThreadReadState
	if unmarshalErr := json.Unmarshal(encoded, &state); unmarshalErr != nil {
		return appserver.ThreadReadState{}, false
	}
	return state, true
}

// interactiveRemoteAgentsOverviewUsage reads the selected task's usage
// estimate through the app server's thread-scoped account/usage/read (Rust
// #44970 fetch_thread_usage -> ThreadUsageOutcome).
func interactiveRemoteAgentsOverviewUsage(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewUsageReaderFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string) (codextea.AgentsOverviewUsageResult, error) {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return codextea.AgentsOverviewUsageResult{}, errors.New("dashboard usage requires a thread id")
		}
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClientWithRoot(reqCtx, endpoint, launchRoot)
		if err != nil {
			return codextea.AgentsOverviewUsageResult{}, err
		}
		defer client.close()
		scoped := threadID
		var response auth.GetAccountTokenUsageResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodGetAccountTokenUsage, auth.GetAccountTokenUsageParams{ThreadID: &scoped}, &response); err != nil {
			return codextea.AgentsOverviewUsageResult{}, err
		}
		if response.ThreadUsage == nil {
			return codextea.AgentsOverviewUsageResult{Outcome: codextea.AgentsOverviewUsageDisabled}, nil
		}
		return codextea.AgentsOverviewUsageResult{
			Outcome: codextea.AgentsOverviewUsageAvailable,
			Usage:   agentsOverviewThreadUsageFromAuth(response.ThreadUsage),
		}, nil
	}
}

// agentsOverviewThreadUsageFromAuth maps the app-server's thread usage into the
// dashboard shape, summing only complete non-negative breakdown groups (Rust
// agents_overview_usage::usage_lines try_fold).
func agentsOverviewThreadUsageFromAuth(usage *auth.ThreadUsage) codextea.AgentsOverviewThreadUsage {
	out := codextea.AgentsOverviewThreadUsage{}
	if usage == nil {
		return out
	}
	out.ThreadID = strings.TrimSpace(usage.ThreadID)
	out.EstimatedCreditsMicros = usage.EstimatedUsageCreditsMicros
	if usage.EstimatedUsageUSDMicros != nil {
		usd := *usage.EstimatedUsageUSDMicros
		out.EstimatedUSDMicros = &usd
	}
	if usage.NativeUsageUSDMicros != nil {
		usd := *usage.NativeUsageUSDMicros
		out.NativeUSDMicros = &usd
	}
	out.HasGroups = len(usage.Groups) > 0
	if len(usage.Groups) == 0 {
		return out
	}
	input, inputOK := int64(0), true
	output, outputOK := int64(0), true
	for _, group := range usage.Groups {
		if group.InputTokens == nil || *group.InputTokens < 0 {
			inputOK = false
		} else {
			input = saturatingAddInt64(input, *group.InputTokens)
		}
		if group.OutputTokens == nil || *group.OutputTokens < 0 {
			outputOK = false
		} else {
			output = saturatingAddInt64(output, *group.OutputTokens)
		}
	}
	if inputOK {
		out.GroupInputTokens = &input
	}
	if outputOK {
		out.GroupOutputTokens = &output
	}
	return out
}

func saturatingAddInt64(a int64, b int64) int64 {
	sum := a + b
	if sum < a {
		return math.MaxInt64
	}
	return sum
}

// ---------------------------------------------------------------------------
// Shared task pinning (Rust #51500, "Add shared task pinning to the agent
// command center"). The dashboard core owns the pin order and the shortcut; the
// host owns the shared thread section, reached through thread/list filtered by
// the pinned section and thread/section/move.
// ---------------------------------------------------------------------------

// agentsOverviewPinRequestFunc issues one app-server JSON-RPC call for shared
// task pinning and reports the JSON-RPC error code alongside the error, so the
// caller can recognise a server without shared thread sections. It is the app
// layer's equivalent of the app server request handle Rust passes to
// list_pinned_threads / toggle_agents_overview_pin; the codextea.Options
// callbacks below are its only consumers.
type agentsOverviewPinRequestFunc func(method string, params any, result any) (rpcCode int, err error)

// agentsOverviewPinRequestOnClient issues one pin request on an app-server
// client the caller already holds. Rust #51500 hands list_pinned_threads and
// toggle_agents_overview_pin the request handle the dashboard refresh already
// uses; the command center's own listing goes through this adapter so the pins
// and the rows come from one connection.
func agentsOverviewPinRequestOnClient(ctx context.Context, client *remoteAppServerTUIClient) agentsOverviewPinRequestFunc {
	originators := discoveryOriginatorsForClient(client)
	return func(method string, params any, result any) (int, error) {
		if client == nil {
			return 0, errors.New("app-server client is unavailable")
		}
		// Rust #65164: shared-section discovery on the hosted backend carries
		// the same originator allowlist as the rest of the overview listing.
		if list, ok := params.(appserver.ThreadListParams); ok && len(originators) > 0 && len(list.Originators) == 0 {
			list.Originators = append([]string(nil), originators...)
			params = list
		}
		id, err := client.sendRequest(ctx, appserver.Method(method), params)
		if err != nil {
			return agentsOverviewPinRPCErrorCode(err), err
		}
		if err := client.waitResponse(ctx, id, result); err != nil {
			return agentsOverviewPinRPCErrorCode(err), err
		}
		return 0, nil
	}
}

// interactiveRemoteAgentsOverviewPinRequest binds a pin request to the remote
// app server. Each call opens a short-lived client like the other
// interactiveRemote handlers.
func interactiveRemoteAgentsOverviewPinRequest(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) agentsOverviewPinRequestFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(method string, params any, result any) (int, error) {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return 0, err
		}
		defer client.close()
		return agentsOverviewPinRequestOnClient(ctx, client)(method, params, result)
	}
}

// agentsOverviewPinRPCErrorCode reports the JSON-RPC code of a failed request
// (0 when the failure was not a JSON-RPC error, e.g. a transport failure).
func agentsOverviewPinRPCErrorCode(err error) int {
	var rpcErr *remoteRPCError
	if errors.As(err, &rpcErr) && rpcErr != nil {
		return rpcErr.Code
	}
	return 0
}

// agentsOverviewPinUnsupportedCode reports whether a server rejected shared
// thread sections. Rust's list_pinned_threads treats -32602..-32600 as "this
// server has no shared sections" and disables pinning instead of failing.
func agentsOverviewPinUnsupportedCode(code int) bool {
	return code <= -32600 && code >= -32602
}

// agentsOverviewPinPageSize mirrors Rust list_pinned_threads' page size.
const agentsOverviewPinPageSize = 100

// agentsOverviewPinnedSectionID is the shared "Pinned" section id
// (Rust PINNED_THREAD_SECTION_ID, Go session.PinnedThreadSectionID).
func agentsOverviewPinnedSectionID() *string {
	section := session.PinnedThreadSectionID
	return &section
}

// listAgentsOverviewPinnedThreads lists the shared pinned section in section
// order (Rust #51500 list_pinned_threads). The listing walks the pinned section
// for the default interactive sources and then for exec and app-server sources,
// so pinned tasks outside the recent-task window are discovered too, and reports
// supported=false when the server has no shared thread sections. The threads are
// returned whole because the command center seeds them into its rows as well as
// ranking them (Rust agents_overview_threads.rs).
func listAgentsOverviewPinnedThreads(request agentsOverviewPinRequestFunc) ([]appserver.Thread, bool, error) {
	if request == nil {
		return nil, false, nil
	}
	pinned := make([]appserver.Thread, 0, agentsOverviewPinPageSize)
	for _, kinds := range [][]appserver.ThreadSourceKind{
		// nil mirrors Rust's empty source-kind pass: the app server then
		// applies its default interactive sources (Atlas/ChatGPT included).
		nil,
		{appserver.ThreadSourceKindExec, appserver.ThreadSourceKindAppServer},
	} {
		var cursor *string
		for {
			limit := agentsOverviewPinPageSize
			archived := false
			params := appserver.ThreadListParams{
				Limit:          &limit,
				SortKey:        appserver.SortSectionPosition,
				Archived:       &archived,
				SourceKinds:    kinds,
				ModelProviders: []string{},
				UseStateDBOnly: true,
				// sectionId must be present (possibly null) for the server to
				// treat this as a section query.
				SectionID: appserver.OptionalString{Set: true, Value: agentsOverviewPinnedSectionID()},
			}
			if cursor != nil {
				params.Cursor = cursor
			}
			var response appserver.ThreadListResponse
			code, err := request(string(appserver.MethodThreadList), params, &response)
			if err != nil {
				if agentsOverviewPinUnsupportedCode(code) {
					return nil, false, nil
				}
				return nil, false, err
			}
			for i := range response.Data {
				thread := response.Data[i]
				if !agentsOverviewThreadPinnable(&thread) {
					continue
				}
				pinned = append(pinned, thread)
			}
			if response.NextCursor == nil || strings.TrimSpace(*response.NextCursor) == "" {
				break
			}
			next := strings.TrimSpace(*response.NextCursor)
			cursor = &next
		}
	}
	return pinned, true, nil
}

// interactiveRemoteAgentsOverviewPinnedThreads adapts the shared pinned-section
// listing to the command center's pin callback (Rust #51500
// agents_overview.pinned_thread_ids).
func interactiveRemoteAgentsOverviewPinnedThreads(request agentsOverviewPinRequestFunc) codextea.AgentsOverviewPinnedThreadsFunc {
	return func() ([]string, bool, error) {
		threads, supported, err := listAgentsOverviewPinnedThreads(request)
		if err != nil || !supported {
			return nil, supported, err
		}
		pinned := make([]string, 0, len(threads))
		for i := range threads {
			if id := strings.TrimSpace(threads[i].ID); id != "" {
				pinned = append(pinned, id)
			}
		}
		return pinned, true, nil
	}
}

// agentsOverviewThreadPinnable mirrors Rust list_pinned_threads' filter: a root,
// non-ephemeral task (Rust is_overview_thread) whose thread source can carry a
// shared pin (Rust supports_shared_pinning).
func agentsOverviewThreadPinnable(thread *appserver.Thread) bool {
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return false
	}
	if thread.Ephemeral {
		return false
	}
	if thread.ParentThreadID != nil && strings.TrimSpace(*thread.ParentThreadID) != "" {
		return false
	}
	return agentsoverview.SupportsSharedPinning(agentsOverviewRowSource(string(thread.Source)))
}

// interactiveRemoteAgentsOverviewTogglePin pins or unpins one task in the shared
// pinned section (Rust #51500 toggle_agents_overview_pin -> thread/section/move
// with PINNED_THREAD_SECTION_ID; unpinning clears the section).
func interactiveRemoteAgentsOverviewTogglePin(request agentsOverviewPinRequestFunc) codextea.AgentsOverviewTogglePinFunc {
	return func(threadID string, pinned bool) error {
		if request == nil {
			return errors.New("shared task pinning is unavailable in this runtime")
		}
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("pinning a task requires a thread id")
		}
		params := appserver.ThreadSectionMoveParams{
			ThreadID: threadID,
			// Set with a nil value clears the section, which is how Rust
			// unpins (section_id: None).
			SectionID: appserver.OptionalString{Set: true},
		}
		if pinned {
			params.SectionID.Value = agentsOverviewPinnedSectionID()
		}
		if _, err := request(string(appserver.MethodThreadSectionMove), params, nil); err != nil {
			return err
		}
		return nil
	}
}

// agentsOverviewDevicePinStore derives the device-local Cloud pin store from
// the current ChatGPT user and workspace. Missing identities disable the store
// rather than mixing pins between accounts.
func agentsOverviewDevicePinStore(endpoint *appserverdaemon.RemoteAppServerEndpoint) (agentsoverview.DevicePinStore, bool) {
	if endpoint == nil || endpoint.Kind != appserverdaemon.RemoteEndpointCloud {
		return agentsoverview.DevicePinStore{}, false
	}
	home := auth.DefaultCodexHome()
	snapshotValue, err := auth.NewStore(home).Load()
	if err != nil || snapshotValue == nil {
		return agentsoverview.DevicePinStore{}, false
	}
	workspace := strings.TrimSpace(auth.AccountIDFromAuthForRestrictions(snapshotValue))
	user := strings.TrimSpace(auth.ChatGPTUserIDFromAuth(snapshotValue))
	if workspace == "" || user == "" {
		return agentsoverview.DevicePinStore{}, false
	}
	return agentsoverview.NewDevicePinStore(home, user, workspace), true
}

func interactiveRemoteAgentsOverviewDiscoverDevicePins(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.AgentsOverviewDiscoverDevicePinsFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadIDs []string) ([]agentsoverview.Row, []string, error) {
		if endpoint == nil || endpoint.Kind != appserverdaemon.RemoteEndpointCloud || len(threadIDs) == 0 {
			return nil, nil, nil
		}
		discoverCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		client, err := openRemoteSessionClientWithRoot(discoverCtx, endpoint, launchRoot)
		if err != nil {
			return nil, nil, err
		}
		defer client.close()
		type result struct {
			index int
			row   agentsoverview.Row
			gone  bool
			err   error
		}
		results := make([]result, len(threadIDs))
		jobs := make(chan int, len(threadIDs))
		for index := range threadIDs {
			jobs <- index
		}
		close(jobs)
		out := make(chan result, len(threadIDs))
		workers := min(8, len(threadIDs))
		for worker := 0; worker < workers; worker++ {
			go func() {
				for index := range jobs {
					threadID := strings.TrimSpace(threadIDs[index])
					item := result{index: index}
					if threadID == "" || discoverCtx.Err() != nil {
						item.err = discoverCtx.Err()
						out <- item
						continue
					}
					thread, unread, err := client.discoverCloudThread(discoverCtx, threadID)
					if err != nil {
						if errors.Is(err, cloudclient.ErrCloudThreadUnavailable) {
							item.gone = true
						} else {
							item.err = err
						}
						out <- item
						continue
					}
					if strings.TrimSpace(thread.ID) == "" {
						item.gone = true
						out <- item
						continue
					}
					receipts := map[string]agentsOverviewReadReceipt{}
					if unread {
						receipts[threadID] = agentsOverviewReadReceipt{Unread: true}
					}
					rows := agentsOverviewRowsFromThreadsWithReadReceipts([]*appserver.Thread{&thread}, "", receipts)
					if len(rows) > 0 {
						item.row = rows[0]
					}
					out <- item
				}
			}()
		}
		for index := 0; index < len(threadIDs); index++ {
			item := <-out
			results[item.index] = item
		}
		rows := make([]agentsoverview.Row, 0, len(threadIDs))
		var unavailable []string
		var firstErr error
		for index, item := range results {
			if item.row.ThreadID != "" {
				rows = append(rows, item.row)
			} else if item.gone {
				unavailable = append(unavailable, strings.TrimSpace(threadIDs[index]))
			} else if firstErr == nil && item.err != nil {
				firstErr = item.err
			}
		}
		return rows, unavailable, firstErr
	}
}

func agentsOverviewDevicePinOptions(endpoint *appserverdaemon.RemoteAppServerEndpoint) (codextea.AgentsOverviewDevicePinsFunc, codextea.AgentsOverviewDevicePinToggleFunc) {
	store, ok := agentsOverviewDevicePinStore(endpoint)
	if !ok {
		return nil, nil
	}
	return func() ([]string, error) { return store.ReadDevicePinIDs() },
		func(threadID string, pinned bool) error { return store.SetDevicePin(threadID, pinned) }
}
