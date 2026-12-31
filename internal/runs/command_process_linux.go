package runs

import (
	"syscall"
	"unsafe"
)

func watchCommand(pid int) (func() (bool, error), func(), error) {
	return func() (bool, error) {
		// Linux siginfo_t is 128 bytes and starts with si_signo. WNOWAIT
		// keeps the child waitable and pins its PID until Cmd.Wait.
		var info [16]uint64
		const pPID = 1
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG, 0, 0)
		if errno != 0 && errno != syscall.EINTR {
			return false, errno
		}
		return *(*int32)(unsafe.Pointer(&info)) != 0, nil
	}, func() {}, nil
}
