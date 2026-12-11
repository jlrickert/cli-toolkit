//go:build darwin

package broker

import "golang.org/x/sys/unix"

// Harden asks the system to keep other processes out of this one's
// memory. Call it before the credential is read.
//
// On macOS core files are turned off and the process refuses a debugger:
// one that attaches afterwards is refused by the system. The superuser,
// and a program the person has granted the right to control others, are
// not kept out by this.
func Harden() error {
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}); err != nil {
		return err
	}
	return unix.PtraceDenyAttach()
}
