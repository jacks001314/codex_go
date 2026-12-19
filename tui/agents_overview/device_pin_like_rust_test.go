package agentsoverview

import (
	"os"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

func TestDevicePinStoreRoundTripAndScopes(t *testing.T) {
	home := t.TempDir()
	store := NewDevicePinStore(home, "user-a", "workspace-a")
	if ids, err := store.ReadDevicePinIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("empty store = %#v, %v", ids, err)
	}
	if err := store.SetDevicePin("task-1", true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDevicePin("task-2", true); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.ReadDevicePinIDs(); err != nil || len(ids) != 2 || ids[0] != "task-1" || ids[1] != "task-2" {
		t.Fatalf("ids = %#v, %v", ids, err)
	}
	other := NewDevicePinStore(home, "user-b", "workspace-a")
	if ids, err := other.ReadDevicePinIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("other viewer leaked ids: %#v %v", ids, err)
	}
	if err := store.SetDevicePin("task-1", false); err != nil {
		t.Fatal(err)
	}
	if ids, _ := store.ReadDevicePinIDs(); len(ids) != 1 || ids[0] != "task-2" {
		t.Fatalf("after unpin = %#v", ids)
	}
}

func TestDevicePinsPrecedeSharedAndRemainAvailableWithoutShared(t *testing.T) {
	view := New([]Row{{ThreadID: "cloud-1", Source: "chatgpt", Originator: "codex_cloud", Cloud: true}, {ThreadID: "local", Source: "cli"}}, "", false)
	view.ClearPinnedThreads()
	view.SetDevicePinnedThreads([]string{"cloud-1"})
	if !view.CanToggleSelectedPin() || view.DevicePinScope("cloud-1") != PinScopeDevice {
		t.Fatalf("device pin state = %#v", view.DevicePinScope("cloud-1"))
	}
	if label := view.SelectedPinHintLabel(); label != "Pin/unpin on this device" {
		t.Fatalf("device hint = %q", label)
	}
	view.SetPinnedThreads([]string{"cloud-1"})
	if scope := view.DevicePinScope("cloud-1"); scope != PinScopeSharedAndDevice {
		t.Fatalf("scope = %q, want shared+device", scope)
	}
	if label := view.SelectedPinHintLabel(); label != "Pin/unpin" {
		t.Fatalf("shared+device hint = %q", label)
	}
}

func TestSharedSectionsWinForNewCloudPinsAndDeviceCleanupRetries(t *testing.T) {
	view := New([]Row{{ThreadID: "cloud-1", Source: "chatgpt", Originator: "codex_cloud", Cloud: true}}, "", false)
	view.SetPinnedThreads(nil)
	view.SetDevicePinnedThreads(nil)
	id, pinned, scope, ok := view.TogglePinTargetSelected()
	if !ok || id != "cloud-1" || !pinned || scope != PinScopeShared {
		t.Fatalf("new pin = (%q,%v,%q,%v), want shared pin", id, pinned, scope, ok)
	}
	view.SetPinPending(false)
	view.SetPinnedThreads([]string{"cloud-1"})
	view.SetDevicePinnedThreads([]string{"cloud-1"})
	id, pinned, scope, ok = view.TogglePinTargetSelected()
	if !ok || id != "cloud-1" || pinned || scope != PinScopeSharedAndDevice {
		t.Fatalf("combined unpin = (%q,%v,%q,%v)", id, pinned, scope, ok)
	}
}


func TestFailedFirstSharedListDoesNotAuthorizeNewDevicePin(t *testing.T) {
	view := New([]Row{{ThreadID: "cloud-1", Originator: "codex_cloud"}}, "", false)
	view.SetDevicePinnedThreads(nil)
	if view.DevicePinScope("cloud-1") != "" || view.CanToggleSelectedPin() {
		t.Fatalf("unknown shared state authorized device pin: scope=%q can=%v", view.DevicePinScope("cloud-1"), view.CanToggleSelectedPin())
	}
	view.SetSharedPinsDisabled()
	if scope := view.DevicePinScope("cloud-1"); scope != PinScopeDevice || !view.CanToggleSelectedPin() {
		t.Fatalf("known disabled shared state scope=%q can=%v", scope, view.CanToggleSelectedPin())
	}
}

func TestExistingDeviceOnlyPinRemainsDeviceTargetWhenSharedIsListed(t *testing.T) {
	view := New([]Row{{ThreadID: "cloud-1", Originator: "codex_cloud"}}, "", false)
	view.SetPinnedThreads([]string{"other"})
	view.SetDevicePinnedThreads([]string{"cloud-1"})
	if scope := view.DevicePinScope("cloud-1"); scope != PinScopeDevice {
		t.Fatalf("scope = %q, want device", scope)
	}
	id, pinned, scope, ok := view.TogglePinTargetSelected()
	if !ok || id != "cloud-1" || pinned || scope != PinScopeDevice {
		t.Fatalf("toggle = (%q,%v,%q,%v), want device unpin", id, pinned, scope, ok)
	}
}

func TestDevicePinVisibleOnlyForCloudRootAndArchivedRowStaysHidden(t *testing.T) {
	view := New([]Row{
		{ThreadID: "cloud-1", Originator: "codex_cloud", Cloud: false},
		{ThreadID: "local", Source: "cli"},
		{ThreadID: "archived", Originator: "codex_cloud", Archived: true},
	}, "", false)
	view.SetDevicePinnedThreads([]string{"cloud-1", "local", "archived"})
	if !view.IsDevicePinVisible("cloud-1") || view.IsDevicePinVisible("local") || view.IsDevicePinVisible("archived") {
		t.Fatalf("visibility cloud=%v local=%v archived=%v", view.IsDevicePinVisible("cloud-1"), view.IsDevicePinVisible("local"), view.IsDevicePinVisible("archived"))
	}
	view.ApplyDevicePinChange("cloud-1", false)
	if view.IsDevicePinned("cloud-1") {
		t.Fatal("unpin did not remove saved device pin")
	}
}


func TestDevicePinStoreRejectsLockWithoutChangingFile(t *testing.T) {
	home := t.TempDir()
	store := NewDevicePinStore(home, "user-a", "workspace-a")
	if err := store.SetDevicePin("task-1", true); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(strings.TrimSuffix(store.Path, ".json") + ".lock")
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("lock = %v, %v", locked, err)
	}
	defer func() { _ = lock.Unlock() }()
	if err := store.SetDevicePin("task-2", true); err == nil {
		t.Fatal("locked device pin store accepted a write")
	}
	ids, err := store.ReadDevicePinIDs()
	if err != nil || len(ids) != 1 || ids[0] != "task-1" {
		t.Fatalf("locked write changed ids: %#v, %v", ids, err)
	}
	raw, err := os.ReadFile(store.Path)
	if err != nil || string(raw) != `["task-1"]` {
		t.Fatalf("locked write changed file: %q, %v", raw, err)
	}
}
