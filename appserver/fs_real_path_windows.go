//go:build windows

package appserver

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
)

// resolveRealPath resolves every reparse point in path the way Rust's
// `fs.canonicalize` does. filepath.EvalSymlinks leaves junctions in place
// because Go's Lstat does not flag them as symlinks.
func resolveRealPath(path string) (string, error) {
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
		// A zero flag asks for the drive-letter form (VOLUME_NAME_DOS).
		length, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], size, 0)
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
