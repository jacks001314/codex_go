//go:build !windows

package plugin

import (
	"os"

	"golang.org/x/sys/unix"
)

// openRegularFileRead opens a receipt for reading without following a final
// symlink and rejects FIFOs and other non-regular files. O_NONBLOCK keeps a
// FIFO from blocking the open; the handle check rejects it either way.
func openRegularFileRead(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: unix.EINVAL}
	}
	return file, nil
}
