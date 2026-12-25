import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

# add golang.org/x/sys/windows import
replace_once(
    'sandbox/mxc/prepare_windows.go',
    '\t"codex_go/sandbox"\n',
    '\t"golang.org/x/sys/windows"\n'
    '\n'
    '\t"codex_go/sandbox"\n',
)

old_expand = '''func expandVolumeRootPaths(paths []string, volumeRoots []string) map[string]string {
	volumes := pathSet{}
	for _, volume := range volumeRoots {
		volumes.add(volume)
	}
	expanded := map[string]string{}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		key := windowssandbox.CanonicalPathKey(path)
		if key != "" {
			expanded[key] = filepath.Clean(path)
		}
	}
	for _, path := range paths {
		if volumes.has(path) {
			entries, err := os.ReadDir(path)
			if err == nil {
				for _, entry := range entries {
					child := filepath.Join(path, entry.Name())
					// Rust #57515: directory entries carry the file type, so
					// only symbolic links need a resolution probe. Broken or
					// self-referential links would prevent PSEC startup.
					if entry.Type()&os.ModeSymlink != 0 {
						if _, statErr := os.Stat(child); statErr != nil {
							continue
						}
					}
					add(child)
				}
			}
		}
		add(path)
	}
	return expanded
}
'''

new_expand = '''// inaccessibleVolume mirrors Rust #44289/#70390 inaccessible_volume: Windows
// assigns drive letters even when the media has no readable filesystem, so
// permission-denied, missing, disconnected, empty, or locked BitLocker volumes
// must not prevent commands on available volumes.
func inaccessibleVolume(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case windows.ERROR_BAD_NETPATH,
		windows.ERROR_CONNECTION_UNAVAIL,
		windows.ERROR_DEVICE_NOT_CONNECTED,
		windows.ERROR_NOT_READY,
		windows.ERROR_NO_MEDIA_IN_DRIVE,
		windows.ERROR_UNRECOGNIZED_VOLUME,
		windows.ERROR_NETWORK_UNREACHABLE,
		windows.ERROR_HOST_UNREACHABLE,
		windows.WSAENETUNREACH,
		windows.WSAEHOSTUNREACH,
		// Rust #70390 FVE_E_LOCKED_VOLUME: Windows lists a locked BitLocker
		// drive even though its contents cannot be read.
		windowsErrnoLockedVolume:
		return true
	}
	return false
}

// windowsErrnoLockedVolume is FVE_E_LOCKED_VOLUME (0x80310000).
const windowsErrnoLockedVolume = syscall.Errno(0x80310000)

// pruneUnavailableVolumeRoots mirrors Rust #44289
// prune_unavailable_volume_roots: drop volume roots that cannot be listed so a
// disconnected or locked drive does not block commands on available volumes.
// An unlistable root can still expose known children, so permission-denied
// roots keep their restrictions and alias comparison.
func pruneUnavailableVolumeRoots(paths *pathSet, volumeRoots []string) {
	if paths == nil || len(paths.paths) == 0 {
		return
	}
	volumes := pathSet{}
	for _, volume := range volumeRoots {
		volumes.add(volume)
	}
	for key, path := range paths.paths {
		if !volumes.has(path) && filepath.Dir(path) != path {
			continue
		}
		if _, err := os.ReadDir(path); err != nil {
			if errors.Is(err, os.ErrPermission) || !inaccessibleVolume(err) {
				continue
			}
			delete(paths.paths, key)
		}
	}
}

func expandVolumeRootPaths(paths []string, volumeRoots []string) (map[string]string, error) {
	volumes := pathSet{}
	for _, volume := range volumeRoots {
		volumes.add(volume)
	}
	expanded := map[string]string{}
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		key := windowssandbox.CanonicalPathKey(path)
		if key != "" {
			expanded[key] = filepath.Clean(path)
		}
	}
	for _, path := range paths {
		if volumes.has(path) {
			entries, err := os.ReadDir(path)
			if err == nil {
				for _, entry := range entries {
					child := filepath.Join(path, entry.Name())
					// Rust #57515: directory entries carry the file type, so
					// only symbolic links need a resolution probe. Broken or
					// self-referential links would prevent PSEC startup.
					if entry.Type()&os.ModeSymlink != 0 {
						if _, statErr := os.Stat(child); statErr != nil {
							continue
						}
					}
					add(child)
				}
			} else if inaccessibleVolume(err) {
				// Rust #44289: a disconnected or locked volume keeps no grant.
				continue
			} else {
				return nil, fmt.Errorf("enumerate MXC volume %s: %w", path, err)
			}
		}
		add(path)
	}
	return expanded, nil
}
'''
replace_once('sandbox/mxc/prepare_windows.go', old_expand, new_expand)
print("patched expand")
