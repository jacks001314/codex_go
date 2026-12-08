package windowssandbox

import (
	"os"
	"path/filepath"
	"strings"
)

// PartitionLaunchReadRoots mirrors Rust `run_setup_refresh_inner` (#66296): the
// command that is about to start needs its working directory, its explicit read
// roots and the eligible subdirectories of a requested user profile readable
// right away, while implicit default roots stay with the background helper that
// may still be busy. readRoots must already be filtered payload roots so
// exclusions and write-root overlaps are applied before the partition.
func PartitionLaunchReadRoots(request *SandboxSetupRequest, overrides SetupRootOverrides, readRoots []string) (launch []string, deferred []string) {
	if len(readRoots) == 0 {
		return nil, nil
	}
	requested := map[string]bool{}
	if request != nil {
		if request.Permissions != nil {
			for _, root := range request.Permissions.ReadableRootsForCWD(request.CommandCWD) {
				requested[CanonicalPathKey(root)] = true
			}
		}
		requested[CanonicalPathKey(request.CommandCWD)] = true
	}
	for _, root := range overrides.ReadRoots {
		requested[CanonicalPathKey(root)] = true
	}
	// The profile itself is granted through its eligible subdirectories, so a
	// requested profile means its children are launch reads too.
	profileKey := ""
	if profile := strings.TrimSpace(os.Getenv("USERPROFILE")); profile != "" {
		key := CanonicalPathKey(profile)
		if requested[key] {
			profileKey = key
		}
	}
	for _, root := range readRoots {
		launchRoot := requested[CanonicalPathKey(root)]
		if !launchRoot && profileKey != "" && strings.TrimSpace(root) != "" &&
			CanonicalPathKey(filepath.Dir(root)) == profileKey {
			launchRoot = true
		}
		if launchRoot {
			launch = append(launch, root)
			continue
		}
		deferred = append(deferred, root)
	}
	return launch, deferred
}
