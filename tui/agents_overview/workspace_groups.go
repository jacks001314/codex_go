package agentsoverview

import (
	"path/filepath"
	"sync"

	"codex_go/gitutil"
)

const maxWorkspaceGroupWorkers = 4

type workspaceGroupResolution struct {
	project   projectGroup
	directory string
}

type workspaceGroupResolver func(cwd string) workspaceGroupResolution

// WorkspaceGroups retains the local project and canonical-directory identity
// cache across Command Center refreshes and opens. Filesystem and Git probes
// run only in the detached workers owned by this state (Rust afe555b9d3).
type WorkspaceGroups struct {
	mu sync.Mutex

	// A nil value means the cwd is queued or in flight. A non-nil value is a
	// completed probe, including a probe that kept the saved-path fallback.
	byCWD map[string]*workspaceGroupResolution
	queue []string

	workers       int
	resolve       workspaceGroupResolver
	subscriptions map[*WorkspaceGroupSubscription]chan struct{}
}

// WorkspaceGroupSubscription is one cancellable waiter for background group
// updates. A host keeps one while its Command Center is open.
type WorkspaceGroupSubscription struct {
	groups  *WorkspaceGroups
	done    chan struct{}
	updates chan struct{}
	once    sync.Once
}

// NewWorkspaceGroups creates retained background workspace-group state.
func NewWorkspaceGroups() *WorkspaceGroups {
	return newWorkspaceGroupsWithResolver(resolveWorkspaceGroup)
}

func newWorkspaceGroupsWithResolver(resolve workspaceGroupResolver) *WorkspaceGroups {
	if resolve == nil {
		resolve = resolveWorkspaceGroup
	}
	return &WorkspaceGroups{
		byCWD:         map[string]*workspaceGroupResolution{},
		resolve:       resolve,
		subscriptions: map[*WorkspaceGroupSubscription]chan struct{}{},
	}
}

func fallbackWorkspaceGroup(cwd string) workspaceGroupResolution {
	return workspaceGroupResolution{
		project:   projectGroup{commonDir: cwd, heading: cwd},
		directory: directoryGroupKey(cwd, false),
	}
}

func resolveWorkspaceGroup(cwd string) workspaceGroupResolution {
	resolution := fallbackWorkspaceGroup(cwd)
	if identity, ok := gitutil.RepositoryIdentityForCWD(cwd); ok {
		resolution.project = projectGroup{
			commonDir:   identity.CommonDir,
			relativeCWD: identity.RelativeCWD,
			heading:     filepath.Join(identity.PrimaryRoot, identity.RelativeCWD),
		}
	}
	resolution.directory = directoryGroupKey(cwd, true)
	return resolution
}

// Subscribe creates a cancellable waiter for update notifications.
func (g *WorkspaceGroups) Subscribe() *WorkspaceGroupSubscription {
	if g == nil {
		return nil
	}
	subscription := &WorkspaceGroupSubscription{
		groups:  g,
		done:    make(chan struct{}),
		updates: make(chan struct{}, 1),
	}
	g.mu.Lock()
	g.subscriptions[subscription] = subscription.updates
	g.mu.Unlock()
	return subscription
}

// Wait blocks until a resolved identity may change the rendered grouping or
// the subscription is closed. It returns false only after Close.
func (s *WorkspaceGroupSubscription) Wait() bool {
	if s == nil || s.groups == nil {
		return false
	}
	select {
	case <-s.updates:
		return true
	case <-s.done:
		return false
	}
}

// Close cancels a pending Wait. It does not stop detached filesystem probes.
func (s *WorkspaceGroupSubscription) Close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.groups.mu.Lock()
		delete(s.groups.subscriptions, s)
		s.groups.mu.Unlock()
		close(s.done)
	})
}

// RetryCompleted forgets finished probes so the next snapshot retries them.
// Nil entries are queued or in flight and remain retained, preventing a reopen
// from duplicating a blocked mount lookup (Rust refresh_workspace_groups).
func (g *WorkspaceGroups) RetryCompleted() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for cwd, resolution := range g.byCWD {
		if resolution != nil {
			delete(g.byCWD, cwd)
		}
	}
}

func (g *WorkspaceGroups) snapshot(rows []Row, worktreesEnabled bool) ([]projectGroup, []string) {
	projects := make([]projectGroup, len(rows))
	directories := make([]string, len(rows))
	if g == nil {
		for index := range rows {
			fallback := fallbackWorkspaceGroup(rows[index].CWD)
			projects[index] = fallback.project
			directories[index] = fallback.directory
		}
		return projects, directories
	}

	g.mu.Lock()
	for index := range rows {
		row := rows[index]
		fallback := fallbackWorkspaceGroup(row.CWD)
		projects[index] = fallback.project
		directories[index] = fallback.directory
		if !worktreesEnabled || row.Cloud {
			continue
		}
		resolved, exists := g.byCWD[row.CWD]
		if !exists {
			g.byCWD[row.CWD] = nil
			g.queue = append(g.queue, row.CWD)
			continue
		}
		if resolved != nil {
			projects[index] = resolved.project
			directories[index] = resolved.directory
		}
	}
	for len(g.queue) > 0 && g.workers < maxWorkspaceGroupWorkers {
		g.workers++
		go g.runWorker()
	}
	g.mu.Unlock()
	return projects, directories
}

func (g *WorkspaceGroups) runWorker() {
	for {
		g.mu.Lock()
		if len(g.queue) == 0 {
			g.workers--
			g.mu.Unlock()
			return
		}
		cwd := g.queue[0]
		g.queue = g.queue[1:]
		g.mu.Unlock()

		resolved := g.resolve(cwd)
		fallback := fallbackWorkspaceGroup(cwd)
		changed := !resolved.project.equal(fallback.project) || resolved.directory != fallback.directory

		g.mu.Lock()
		copy := resolved
		g.byCWD[cwd] = &copy
		if changed {
			for _, updates := range g.subscriptions {
				select {
				case updates <- struct{}{}:
				default:
				}
			}
		}
		g.mu.Unlock()
	}
}
