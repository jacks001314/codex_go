package execserver

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

type invalidFileInputError struct {
	message string
}

func (e *invalidFileInputError) Error() string {
	return e.message
}

func (e *invalidFileInputError) Unwrap() error {
	return os.ErrInvalid
}

func validateRegularFile(path string, file *os.File, isDiskFile bool) error {
	if info, err := os.Lstat(path); err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 {
		return &invalidFileInputError{message: fmt.Sprintf("path `%s` is not a regular file", path)}
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !isDiskFile || !info.Mode().IsRegular() {
		return &invalidFileInputError{message: fmt.Sprintf("path `%s` is not a file", path)}
	}
	return nil
}

func closeFileOnError(file *os.File, err error) (*os.File, error) {
	if err == nil {
		return file, nil
	}
	_ = file.Close()
	return nil, err
}

// validateOpenedRegularFile checks only the opened file, so paths that follow a
// symlink at their final component are accepted when the target is a regular
// file (Rust #66664's `regular_file::open_sync` follows the leaf).
func validateOpenedRegularFile(path string, file *os.File, isDiskFile bool) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !isDiskFile || !info.Mode().IsRegular() {
		return &invalidFileInputError{message: fmt.Sprintf("path `%s` is not a file", path)}
	}
	return nil
}

// writeRegularFileContents mirrors Rust #66664's write paths: open without
// truncating, validate the opened file, then write. A destination that fails
// validation keeps its contents.
func writeRegularFileContents(path string, contents []byte, followSymlinks bool) error {
	var file *os.File
	var err error
	if followSymlinks {
		file, err = openRegularFileForWriteFollowingSymlinks(path)
	} else {
		file, err = openRegularFileForWrite(path)
	}
	if err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// rejectCopyFIFODestination mirrors Rust #66664's `copy_file`: an existing FIFO
// destination (including through a symlink) is rejected before opening it,
// because opening a FIFO for writing waits for a reader. A concurrent path swap
// can still race this check.
func rejectCopyFIFODestination(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeNamedPipe != 0 {
		return &invalidFileInputError{message: "cannot copy a file into a FIFO"}
	}
	return nil
}
