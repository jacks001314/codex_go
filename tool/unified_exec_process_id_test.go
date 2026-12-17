package tool

import "testing"

func TestUnifiedExecClearingDoesNotReuseAnOutstandingProcessID(t *testing.T) {
	manager := NewUnifiedExecManagerWithOptions(16, 0)
	pending, err := manager.allocateProcessID()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := manager.allocateProcessID()
	if err != nil || current <= pending {
		t.Fatalf("allocation after clearing = %d, %v; outstanding ID was %d", current, err, pending)
	}
	process := &unifiedExecProcess{id: current}
	manager.processes[current] = process
	manager.releaseProcessID(pending)
	if got, err := manager.process(current); err != nil || got != process {
		t.Fatalf("late cleanup removed the later process: %v, %v", got, err)
	}
}
