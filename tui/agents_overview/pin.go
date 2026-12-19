package agentsoverview

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"

	"codex_go/utils"
)

// Shared task pinning for the agent command center (Rust #51500, "Add shared
// task pinning to the agent command center"). Pinned tasks render first in
// their own "Pinned" group, keep the shared section order, and stay subject to
// the dashboard's filters — Rust's search and status filters, of which the Go
// dashboard implements search and hide (the status filter, TASK_FILTERS, has no
// Go counterpart). The host owns the shared thread
// section (Go: appserver/session's PinnedThreadSectionID, reached through
// thread/list + thread/section/move); the core view only owns the pin order and
// the shortcut semantics.

// PinnedGroupHeading is the group header pinned tasks render under (Rust
// agent_center/rows.rs).
const PinnedGroupHeading = "Pinned"

// SupportsSharedPinning reports whether a task's thread source can carry a
// shared pin (Rust agents_overview_discovery::supports_shared_pinning). An empty
// source means the host did not report one, which the dashboard treats as
// unknown and non-pinnable.
func SupportsSharedPinning(source string) bool {
	switch strings.TrimSpace(source) {
	case "cli", "vscode", "exec", "appServer":
		return true
	// Rust also accepts the custom sources "atlas" and "chatgpt".
	case "atlas", "chatgpt":
		return true
	default:
		return false
	}
}

// SetPinnedThreads records the shared pinned-section tasks in section order
// (Rust #51500 list_pinned_threads) and enables pinning. An empty list is still
// "supported": the server answered, it just has no pinned tasks.
func (v *View) SetPinnedThreads(threadIDs []string) {
	if v == nil {
		return
	}
	ranks := make(map[string]int, len(threadIDs))
	for rank, threadID := range threadIDs {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			continue
		}
		if _, ok := ranks[threadID]; ok {
			continue
		}
		ranks[threadID] = rank
	}
	v.pinRanks = ranks
	v.sharedPinsUnsupported = false
	v.fitSelection()
}

// ClearPinnedThreads disables shared pinning, which the Rust dashboard does when
// the server does not support shared thread sections.
func (v *View) ClearPinnedThreads() {
	if v == nil {
		return
	}
	v.pinRanks = nil
	v.sharedPinsUnsupported = true
	v.pinPending = false
	v.fitSelection()
}

// PinsSupported reports whether the dashboard learned the shared pinned section
// (Rust pinned_thread_ranks.is_some()).
func (v *View) PinsSupported() bool {
	return v != nil && v.pinRanks != nil
}

// IsPinned reports whether a thread is in the shared pinned section.
func (v *View) IsPinned(threadID string) bool {
	if v == nil || v.pinRanks == nil {
		return false
	}
	_, ok := v.pinRanks[strings.TrimSpace(threadID)]
	return ok
}

// SupportsCloudPinning mirrors Rust supports_pinning(row, cloud=true): a
// visible, non-subagent Cloud root whose originator belongs to the Cloud
// discovery allowlist.
func SupportsCloudPinning(row Row) bool {
	if row.IsSubagent {
		return false
	}
	switch strings.TrimSpace(row.Originator) {
	case "codex_cloud", "codex_work_cca":
		return true
	default:
		return false
	}
}

// SupportsPinning reports whether the row can carry either kind of pin. Cloud
// rows use their originator, while local rows use the shared-pinning sources.
func SupportsPinning(row Row) bool {
	if row.IsSubagent {
		return false
	}
	return SupportsCloudPinning(row) || SupportsSharedPinning(row.Source)
}

// SetDevicePinnedThreads records ordered device-local pins. Unlike shared pins,
// this path is available when the server has no shared thread sections.
func (v *View) SetDevicePinnedThreads(threadIDs []string) {
	if v == nil {
		return
	}
	ranks := make(map[string]int, len(threadIDs))
	for rank, id := range threadIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			if _, exists := ranks[id]; !exists {
				ranks[id] = rank
			}
		}
	}
	v.devicePinRanks = ranks
	v.devicePinsLoaded = true
	v.fitSelection()
}

func (v *View) devicePinSaved(threadID string) bool {
	if v == nil || v.devicePinRanks == nil {
		return false
	}
	_, ok := v.devicePinRanks[strings.TrimSpace(threadID)]
	return ok
}

// IsDevicePinned reports whether one task is saved in the device-local pin
// list. Display code uses IsDevicePinVisible so a saved id outside the current
// backend listing is not shown as a row owned by that backend.
func (v *View) IsDevicePinned(threadID string) bool {
	return v.devicePinSaved(threadID)
}

// IsDevicePinVisible reports whether a saved device pin belongs to a visible,
// non-archived Cloud root in this dashboard. The display-only Cloud label is
// deliberately not used: it can be cleared by a disconnect while ownership and
// the saved device pin remain.
func (v *View) IsDevicePinVisible(threadID string) bool {
	if !v.devicePinSaved(threadID) {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	for i := range v.Rows {
		row := v.Rows[i]
		if strings.TrimSpace(row.ThreadID) == threadID {
			return !row.Archived && SupportsCloudPinning(row)
		}
	}
	return false
}

// ApplyDevicePinChange updates local device pins after a successful write.
func (v *View) ApplyDevicePinChange(threadID string, pinned bool) {
	if v == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	if v.devicePinRanks == nil {
		v.devicePinRanks = map[string]int{}
	}
	if pinned {
		if _, ok := v.devicePinRanks[threadID]; !ok {
			v.devicePinRanks[threadID] = len(v.devicePinRanks)
		}
	} else {
		delete(v.devicePinRanks, threadID)
	}
	v.devicePinsLoaded = true
}

// DevicePinScope returns the target for a task using Rust OverviewPins::target.
// Shared sections win for a new Cloud pin. An existing device-only pin stays a
// device target even while shared sections are available.
func (v *View) DevicePinScope(threadID string) PinScope {
	if v == nil {
		return ""
	}
	threadID = strings.TrimSpace(threadID)
	saved := v.devicePinSaved(threadID)
	if v.pinRanks != nil {
		if !saved {
			return PinScopeShared
		}
		if v.IsPinned(threadID) {
			return PinScopeSharedAndDevice
		}
		return PinScopeDevice
	}
	if v.devicePinRanks != nil && (saved || v.sharedPinsUnsupported) {
		return PinScopeDevice
	}
	return ""
}

// SetSharedPinsDisabled marks the shared section unavailable after a server
// has answered that it cannot list sections. A failed first lookup leaves the
// shared state unknown, so it does not authorize creating a new device pin.
func (v *View) SetSharedPinsDisabled() {
	if v == nil {
		return
	}
	v.pinRanks = nil
	v.sharedPinsUnsupported = true
	v.fitSelection()
}

func (v *View) isPinnedForDisplay(threadID string) bool {
	return v.IsPinned(threadID) || v.IsDevicePinVisible(threadID)
}

// PinnedThreads returns the pinned thread ids in shared-section order.
func (v *View) PinnedThreads() []string {
	if v == nil || len(v.pinRanks) == 0 {
		return nil
	}
	ordered := make([]string, len(v.pinRanks))
	for threadID, rank := range v.pinRanks {
		if rank >= 0 && rank < len(ordered) {
			ordered[rank] = threadID
		}
	}
	return ordered
}

// SetPinPending records whether a pin/unpin request is in flight (Rust
// pin_action_pending). Duplicate pin actions are suppressed while it is set.
func (v *View) SetPinPending(pending bool) {
	if v == nil {
		return
	}
	v.pinPending = pending
}

// PinPending reports whether a pin/unpin request is in flight.
func (v *View) PinPending() bool {
	return v != nil && v.pinPending
}

// ApplyPinChange updates the local pin order after a successful pin/unpin
// (Rust #51500 complete_agents_overview_pin: the shared section is refreshed
// afterwards, this keeps the dashboard correct in the meantime).
func (v *View) ApplyPinChange(threadID string, pinned bool) {
	if v == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	if pinned {
		if v.pinRanks == nil {
			v.pinRanks = map[string]int{}
		}
		if _, ok := v.pinRanks[threadID]; !ok {
			v.pinRanks[threadID] = len(v.pinRanks)
		}
		return
	}
	delete(v.pinRanks, threadID)
}

// CanToggleSelectedPin reports whether the pin shortcut can act on the selected
// task right now (Rust AgentsOverviewView::can_toggle_selected_pin): no pin
// change is pending, a target exists, and the task supports that storage scope.
func (v *View) CanToggleSelectedPin() bool {
	if v == nil || v.pinPending {
		return false
	}
	row := v.SelectedRow()
	if row == nil || row.Archived {
		return false
	}
	target := v.DevicePinScope(row.ThreadID)
	if target == "" || !SupportsPinning(*row) {
		return false
	}
	if target != PinScopeShared && !SupportsCloudPinning(*row) {
		return false
	}
	return true
}

// TogglePinSelected reports the pin change the dashboard should request for the
// selected task: its thread id and the new pinned state (Rust #51500 keymap
// action agents.toggle_pin, default `p`). ok is false when the pin shortcut is
// not available, including while another pin change is pending, which is how the
// dashboard suppresses duplicate actions.
func (v *View) TogglePinSelected() (threadID string, pinned bool, ok bool) {
	threadID, pinned, _, ok = v.TogglePinTargetSelected()
	return threadID, pinned, ok
}

// TogglePinTargetSelected returns the selected task, its next state and the
// required shared/device target. Shared sections win for a new Cloud pin while
// an existing device-only pin continues to target the local store.
func (v *View) TogglePinTargetSelected() (threadID string, pinned bool, target PinScope, ok bool) {
	if v == nil || !v.CanToggleSelectedPin() {
		return "", false, "", false
	}
	row := v.SelectedRow()
	threadID = strings.TrimSpace(row.ThreadID)
	target = v.DevicePinScope(threadID)
	if threadID == "" || target == "" {
		return "", false, "", false
	}
	switch target {
	case PinScopeDevice:
		pinned = !v.devicePinSaved(threadID)
	case PinScopeShared:
		pinned = !v.IsPinned(threadID)
	case PinScopeSharedAndDevice:
		pinned = false
	}
	v.pinPending = true
	return threadID, pinned, target, true
}

// SelectedPinHintLabel mirrors Rust's scope-specific shortcut wording.
func (v *View) SelectedPinHintLabel() string {
	if v == nil {
		return "Pin/unpin"
	}
	row := v.SelectedRow()
	if row != nil && v.DevicePinScope(row.ThreadID) == PinScopeDevice {
		return "Pin/unpin on this device"
	}
	return "Pin/unpin"
}

// sortPinnedBySectionPosition orders pinned row indices by the shared-section
// rank followed by the visible device-only order (Rust #68029).
func (v *View) sortPinnedBySectionPosition(indices []int) {
	if v == nil || len(indices) < 2 {
		return
	}
	rank := func(index int) int {
		id := strings.TrimSpace(v.Rows[index].ThreadID)
		if position, ok := v.pinRanks[id]; ok {
			return position
		}
		if position, ok := v.devicePinRanks[id]; ok {
			return len(v.pinRanks) + position
		}
		return len(v.pinRanks) + len(v.devicePinRanks)
	}
	for i := 1; i < len(indices); i++ {
		value := indices[i]
		j := i - 1
		for j >= 0 && rank(value) < rank(indices[j]) {
			indices[j+1] = indices[j]
			j--
		}
		indices[j+1] = value
	}
}

// PinScope identifies where a pin is stored. Shared pins take precedence over
// device pins when both exist.
type PinScope string

const (
	PinScopeShared          PinScope = "shared"
	PinScopeDevice          PinScope = "device"
	PinScopeSharedAndDevice PinScope = "shared_and_device"
)

// DevicePinStore stores ordered Cloud task ids per user/workspace identity.
// The file is deliberately local to one machine and is never uploaded.
type DevicePinStore struct {
	Path string
}

// NewDevicePinStore derives the stable device pin file for one Cloud viewer.
// Rust serializes the (user_id, workspace_id) tuple as a JSON string array
// before hashing it, so the filename must not use an ad-hoc separator.
func NewDevicePinStore(codexHome, userID, workspaceID string) DevicePinStore {
	viewer, _ := json.Marshal([2]string{userID, workspaceID})
	key := sha256.Sum256(viewer)
	return DevicePinStore{Path: filepath.Join(codexHome, "cloud-pins-"+hex.EncodeToString(key[:])+".json")}
}

// ReadDevicePinIDs reads the ordered device-local pin ids. A missing file is
// an empty list; invalid JSON is an error so callers do not overwrite bad data.
func (s DevicePinStore) ReadDevicePinIDs() ([]string, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, errors.New("cannot read the device pin list")
	}
	return normalizePinIDs(ids), nil
}

// SetDevicePin writes one ordered device-local pin id under the non-blocking
// sidecar lock and replaces the JSON file atomically (Rust #68029).
func (s DevicePinStore) SetDevicePin(threadID string, pinned bool) error {
	if strings.TrimSpace(s.Path) == "" {
		return errors.New("device pin store path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	lock := flock.New(strings.TrimSuffix(s.Path, filepath.Ext(s.Path)) + ".lock")
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("device pin list is busy")
	}
	defer func() { _ = lock.Unlock() }()
	ids, err := s.ReadDevicePinIDs()
	if err != nil {
		return err
	}
	ids = updatePinIDs(ids, threadID, pinned)
	resp, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return utils.WriteAtomically(s.Path, string(resp))
}

func normalizePinIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func updatePinIDs(ids []string, threadID string, pinned bool) []string {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return normalizePinIDs(ids)
	}
	out := make([]string, 0, len(ids)+1)
	remove := !pinned
	seen := false
	for _, id := range normalizePinIDs(ids) {
		if id == threadID {
			if remove {
				continue
			}
			if seen {
				continue
			}
			seen = true
		}
		out = append(out, id)
	}
	if pinned && !seen {
		out = append(out, threadID)
	}
	return out
}
