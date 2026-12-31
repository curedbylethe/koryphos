package runs

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const commandExecutableFlags = 0x200000 // Linux O_PATH opens without read access.

func setCommandExecutable(cmd *exec.Cmd, program *os.File, info os.FileInfo) error {
	alias, err := os.Stat(fmt.Sprintf("/proc/self/fd/%d", program.Fd()))
	if err != nil || !os.SameFile(info, alias) {
		return fmt.Errorf("cannot verify the authorized program's file descriptor")
	}
	// ExtraFiles keeps the descriptor open across exec so a shebang
	// interpreter can also open the script by this path.
	cmd.Path = fmt.Sprintf("/proc/self/fd/%d", 3+len(cmd.ExtraFiles))
	cmd.ExtraFiles = append(cmd.ExtraFiles, program)
	return nil
}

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
