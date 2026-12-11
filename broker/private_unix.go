//go:build !windows

package broker

import (
	"fmt"
	"os"
	"syscall"
)

// private reports whether dir is the user's own directory, closed to
// everyone else.
func private(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("broker: %s is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("broker: %s belongs to another user", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("broker: %s is open to other users (mode %04o). Keep the socket in a directory of mode 0700", dir, info.Mode().Perm())
	}
	return nil
}
