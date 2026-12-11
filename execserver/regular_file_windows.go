//go:build windows

package execserver

import (
	"os"

	"golang.org/x/sys/windows"
)

func openRegularFileForRead(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		// Rust #39200: FILE_FLAG_OPEN_REPARSE_POINT avoids following a reparse
		// point at the final path component for sensitive reads.
		windows.FILE_ATTRIBUTE_NORMAL|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, os.ErrInvalid
	}
	isDiskFile, typeErr := windows.GetFileType(windows.Handle(file.Fd()))
	if typeErr != nil {
		return closeFileOnError(file, typeErr)
	}
	return closeFileOnError(file, validateRegularFile(path, file, isDiskFile == windows.FILE_TYPE_DISK))
}

// openRegularFileForWrite implements Rust #50177's `fs/open` replacement mode:
// create a missing file or truncate an existing one for positional writes. Like
// the read variant, FILE_FLAG_OPEN_REPARSE_POINT keeps a reparse point at the
// final path component from redirecting the write.
func openRegularFileForWrite(path string) (*os.File, error) {
	return openRegularFileForWriteMode(path, false)
}

// openRegularFileForWriteFollowingSymlinks is the reparse-point-following
// replacement open Rust #66664 routes `fs/writeFile` through.
func openRegularFileForWriteFollowingSymlinks(path string) (*os.File, error) {
	return openRegularFileForWriteMode(path, true)
}

func openRegularFileForWriteMode(path string, followSymlinks bool) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.FILE_ATTRIBUTE_NORMAL | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_IDENTIFICATION)
	if !followSymlinks {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	// Rust #66664 keeps `create(true)` (CREATE_ALWAYS truncates before the
	// opened file is validated) and truncates only after that check.
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_ALWAYS,
		flags,
		0,
	)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, os.ErrInvalid
	}
	isDiskFile, typeErr := windows.GetFileType(windows.Handle(file.Fd()))
	if typeErr != nil {
		return closeFileOnError(file, typeErr)
	}
	isRegularDiskFile := isDiskFile == windows.FILE_TYPE_DISK
	var validateErr error
	if followSymlinks {
		validateErr = validateOpenedRegularFile(path, file, isRegularDiskFile)
	} else {
		validateErr = validateRegularFile(path, file, isRegularDiskFile)
	}
	if validateErr != nil {
		return closeFileOnError(file, validateErr)
	}
	return closeFileOnError(file, file.Truncate(0))
}
