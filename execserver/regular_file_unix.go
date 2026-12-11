//go:build !windows

package execserver

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func openRegularFileForRead(path string) (*os.File, error) {
	// Rust #39200: O_NOFOLLOW prevents a symlink at the final path component
	// from redirecting sensitive reads.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		// Rust's regular_file::read_sensitive_file_to_string opens with
		// O_NOFOLLOW and reports the refusal as InvalidInput, so the reader sees
		// the same "not a regular file" rejection instead of a raw ELOOP.
		if errors.Is(err, unix.ELOOP) {
			return nil, &invalidFileInputError{message: fmt.Sprintf("path `%s` is not a regular file", path)}
		}
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, os.ErrInvalid
	}
	return closeFileOnError(file, validateRegularFile(path, file, true))
}

// openRegularFileForWrite implements Rust #50177's `fs/open` replacement mode:
// create a missing file or truncate an existing one for positional writes.
// O_NOFOLLOW keeps a symlink at the final path component from redirecting the
// write, and O_NONBLOCK mirrors the read variant's FIFO protection.
// Rust #66664 truncates only after the opened file is validated, so a writable
// destination whose metadata cannot be read keeps its contents.
func openRegularFileForWrite(path string) (*os.File, error) {
	return openRegularFileForWriteMode(path, false)
}

// openRegularFileForWriteFollowingSymlinks is the symlink-following replacement
// open Rust #66664 routes `fs/writeFile` through.
func openRegularFileForWriteFollowingSymlinks(path string) (*os.File, error) {
	return openRegularFileForWriteMode(path, true)
}

func openRegularFileForWriteMode(path string, followSymlinks bool) (*os.File, error) {
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_NONBLOCK | unix.O_CLOEXEC
	if !followSymlinks {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0o666)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, os.ErrInvalid
	}
	if followSymlinks {
		if err := validateOpenedRegularFile(path, file, true); err != nil {
			return closeFileOnError(file, err)
		}
	} else if err := validateRegularFile(path, file, true); err != nil {
		return closeFileOnError(file, err)
	}
	return closeFileOnError(file, file.Truncate(0))
}
