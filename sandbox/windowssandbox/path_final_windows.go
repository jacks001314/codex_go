//go:build windows

package windowssandbox

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
)

// volumeNameDOS is the GetFinalPathNameByHandle flag for drive-letter paths.
const volumeNameDOS = 0

// resolveFinalPath resolves symlinks and junctions like Rust's
// `dunce::canonicalize` (path_normalization.rs canonicalize_path): the final
// DOS path behind the handle, spelled without the `\\?\` prefix. Go's
// filepath.EvalSymlinks leaves junctions alone, so the sandbox would compare
// their spelling instead of the directory they point at.
func resolveFinalPath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(
		name,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)

	size := uint32(windows.MAX_PATH)
	for {
		buffer := make([]uint16, size)
		// VOLUME_NAME_DOS asks for a drive-letter path; x/sys does not export
		// the constant.
		length, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], size, volumeNameDOS)
		if err != nil {
			return "", err
		}
		if length == 0 {
			return "", errors.New("empty final path")
		}
		if length < size {
			return stripExtendedPathPrefix(windows.UTF16ToString(buffer[:length])), nil
		}
		size = length + 1
	}
}

func stripExtendedPathPrefix(path string) string {
	if rest, ok := strings.CutPrefix(path, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(path, `\\?\`)
}
