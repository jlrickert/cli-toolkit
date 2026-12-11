//go:build linux

package broker

import "golang.org/x/sys/unix"

// Harden asks the system to keep other processes out of this one's
// memory. Call it before the credential is read.
//
// On Linux the process is made not dumpable: it leaves no core file, its
// /proc/PID/mem belongs to the superuser, and another process of the same
// user cannot attach to it as a debugger. The superuser still can.
func Harden() error {
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}); err != nil {
		return err
	}
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
