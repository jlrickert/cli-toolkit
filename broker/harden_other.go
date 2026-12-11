//go:build !linux && !darwin

package broker

import "errors"

// Harden asks the system to keep other processes out of this one's
// memory. On this system it does nothing and returns
// [errors.ErrUnsupported]: another process of the same user can read the
// broker's memory.
func Harden() error {
	return errors.ErrUnsupported
}
