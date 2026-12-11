//go:build windows

package broker

import (
	"fmt"
	"os"
)

// private checks only that dir is a directory. On Windows who may reach
// it is set by its access control list, which a directory under the
// user's profile inherits closed to other users: keep the socket there.
func private(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("broker: %s is not a directory", dir)
	}
	return nil
}
