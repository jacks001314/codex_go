package app

import (
	"strings"
	"testing"

	"codex_go/appserverdaemon"
)

func TestRequireCurrentDaemonVersionRejectsStaleManagedPackage(t *testing.T) {
	managed := "1.1.3"
	running := "1.1.4"
	err := requireCurrentDaemonVersion(&appserverdaemon.LifecycleOutput{
		ManagedCodexVersion: &managed,
		AppServerVersion:    &running,
	}, "1.1.4")
	if err == nil || !strings.Contains(err.Error(), "daemon update --from-cli --yes") {
		t.Fatalf("version mismatch error = %v", err)
	}
}

func TestRequireCurrentDaemonVersionRejectsStaleRunningServer(t *testing.T) {
	managed := "1.1.4"
	running := "1.1.3"
	err := requireCurrentDaemonVersion(&appserverdaemon.LifecycleOutput{
		ManagedCodexVersion: &managed,
		AppServerVersion:    &running,
	}, "1.1.4")
	if err == nil || !strings.Contains(err.Error(), "running app server version 1.1.3") {
		t.Fatalf("version mismatch error = %v", err)
	}
}

func TestRequireCurrentDaemonVersionAcceptsExactRelease(t *testing.T) {
	managed := "1.1.4"
	running := "1.1.4"
	if err := requireCurrentDaemonVersion(&appserverdaemon.LifecycleOutput{
		ManagedCodexVersion: &managed,
		AppServerVersion:    &running,
	}, "1.1.4"); err != nil {
		t.Fatalf("exact daemon version error = %v", err)
	}
}
