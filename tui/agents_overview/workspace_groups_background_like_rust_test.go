package agentsoverview

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitWorkspaceGroupUpdate(t *testing.T, subscription *WorkspaceGroupSubscription) {
	t.Helper()
	done := make(chan bool, 1)
	go func() { done <- subscription.Wait() }()
	select {
	case open := <-done:
		if !open {
			t.Fatal("workspace-group subscription closed before an update")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for workspace-group update")
	}
}

// TestWorkspaceGroupsResolveOffTheOpenPathLikeRust covers Rust afe555b9d3:
// saved cwd groups render immediately, then resolved identities regroup rows
// without moving selection to a different thread.
func TestWorkspaceGroupsResolveOffTheOpenPathLikeRust(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 2)
	groups := newWorkspaceGroupsWithResolver(func(cwd string) workspaceGroupResolution {
		started <- cwd
		<-release
		return workspaceGroupResolution{
			project:   projectGroup{commonDir: "shared", heading: "primary"},
			directory: cwd,
		}
	})
	subscription := groups.Subscribe()
	defer subscription.Close()

	view := New([]Row{
		{ThreadID: "primary", CWD: "primary/pkg", Group: GroupReady},
		{ThreadID: "linked", CWD: "linked/pkg", Group: GroupReady},
	}, "linked", false)
	view.SetWorkspaceGroups(groups)

	returned := make(chan struct{})
	go func() {
		view.SetWorktreesEnabled(true)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("enabling worktree grouping blocked on workspace identity")
	}
	if view.projectGroupAt(0).equal(view.projectGroupAt(1)) {
		t.Fatal("initial groups must use saved cwd values before resolution")
	}
	if got := view.SelectedThreadID(); got != "linked" {
		t.Fatalf("initial selection = %q, want linked", got)
	}

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("workspace resolver did not start")
		}
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		groups.mu.Lock()
		resolved := len(groups.byCWD) == 2
		for _, resolution := range groups.byCWD {
			resolved = resolved && resolution != nil
		}
		groups.mu.Unlock()
		if resolved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background workspace identities did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	waitWorkspaceGroupUpdate(t, subscription)
	if pending := len(subscription.updates); pending != 0 {
		t.Fatalf("workspace updates were not coalesced: %d extra notifications", pending)
	}
	view.RefreshWorkspaceGroups()
	if !view.projectGroupAt(0).equal(view.projectGroupAt(1)) {
		t.Fatalf("resolved checkouts did not regroup: %#v vs %#v", view.projectGroupAt(0), view.projectGroupAt(1))
	}
	if got := view.SelectedThreadID(); got != "linked" {
		t.Fatalf("selection after regrouping = %q, want linked", got)
	}
}

// TestWorkspaceGroupsBoundWorkersAndSkipCloudLikeRust covers the detached
// worker cap, cwd de-duplication, and the Cloud label guard.
func TestWorkspaceGroupsBoundWorkersAndSkipCloudLikeRust(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 16)
	var active atomic.Int32
	var maximum atomic.Int32
	groups := newWorkspaceGroupsWithResolver(func(cwd string) workspaceGroupResolution {
		current := active.Add(1)
		for {
			old := maximum.Load()
			if current <= old || maximum.CompareAndSwap(old, current) {
				break
			}
		}
		started <- cwd
		<-release
		active.Add(-1)
		return fallbackWorkspaceGroup(cwd)
	})
	rows := make([]Row, 0, 9)
	for index := range 6 {
		rows = append(rows, Row{ThreadID: fmt.Sprintf("local-%d", index), CWD: fmt.Sprintf("cwd-%d", index), Group: GroupReady})
	}
	rows = append(rows,
		Row{ThreadID: "duplicate", CWD: "cwd-0", Group: GroupReady},
		Row{ThreadID: "cloud", CWD: "cloud-cwd", Group: GroupReady, Cloud: true},
	)
	view := New(rows, "", false)
	view.SetWorkspaceGroups(groups)
	view.SetWorktreesEnabled(true)

	seen := map[string]bool{}
	for range 4 {
		select {
		case cwd := <-started:
			seen[cwd] = true
		case <-time.After(time.Second):
			t.Fatal("four workspace workers did not start")
		}
	}
	select {
	case cwd := <-started:
		t.Fatalf("resolver started beyond four-worker cap: %q", cwd)
	case <-time.After(75 * time.Millisecond):
	}
	if seen["cloud-cwd"] {
		t.Fatal("Cloud row started local workspace resolution")
	}
	if got := maximum.Load(); got != 4 {
		t.Fatalf("maximum concurrent resolvers = %d, want 4", got)
	}
	close(release)
}

// TestWorkspaceGroupsRetryCompletedWithoutDuplicatingPendingLikeRust covers
// reopen behavior: completed/unavailable probes retry, but a blocked probe is
// retained as in flight.
func TestWorkspaceGroupsRetryCompletedWithoutDuplicatingPendingLikeRust(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	blocked := make(chan struct{})
	groups := newWorkspaceGroupsWithResolver(func(cwd string) workspaceGroupResolution {
		mu.Lock()
		calls[cwd]++
		mu.Unlock()
		if cwd == "blocked" {
			<-blocked
		}
		return fallbackWorkspaceGroup(cwd)
	})
	subscription := groups.Subscribe()
	defer subscription.Close()
	view := New([]Row{
		{ThreadID: "done", CWD: "done", Group: GroupReady},
		{ThreadID: "blocked", CWD: "blocked", Group: GroupReady},
	}, "", false)
	view.SetWorkspaceGroups(groups)
	view.SetWorktreesEnabled(true)

	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		doneCalls, blockedCalls := calls["done"], calls["blocked"]
		mu.Unlock()
		if doneCalls == 1 && blockedCalls == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initial resolver calls = %#v", calls)
		}
		time.Sleep(time.Millisecond)
	}

	groups.RetryCompleted()
	view.RefreshWorkspaceGroups()
	deadline = time.Now().Add(time.Second)
	for {
		mu.Lock()
		doneCalls, blockedCalls := calls["done"], calls["blocked"]
		mu.Unlock()
		if doneCalls == 2 {
			if blockedCalls != 1 {
				t.Fatalf("blocked resolver duplicated on retry: %d calls", blockedCalls)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("completed resolver was not retried: %#v", calls)
		}
		time.Sleep(time.Millisecond)
	}
	close(blocked)
}
