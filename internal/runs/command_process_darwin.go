package runs

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const commandExecutableFlags = syscall.O_EVTONLY | syscall.O_NONBLOCK

func setCommandExecutable(cmd *exec.Cmd, _ *os.File, info os.FileInfo) error {
	path, err := volumePath(info)
	if err != nil {
		return err
	}
	cmd.Path = path
	return nil
}

func watchCommand(pid int) (func() (bool, error), func(), error) {
	fd, err := syscall.Kqueue()
	if err != nil {
		return nil, nil, err
	}
	syscall.CloseOnExec(fd)
	change := syscall.Kevent_t{Ident: uint64(pid), Filter: syscall.EVFILT_PROC,
		Flags: syscall.EV_ADD | syscall.EV_ONESHOT, Fflags: syscall.NOTE_EXIT}
	_, err = syscall.Kevent(fd, []syscall.Kevent_t{change}, nil, nil)
	if errors.Is(err, syscall.ESRCH) {
		syscall.Close(fd)
		// The leader has already exited and has not been reaped.
		return func() (bool, error) { return true, nil }, func() {}, nil
	}
	if err != nil {
		syscall.Close(fd)
		return nil, nil, err
	}
	return func() (bool, error) {
		var event [1]syscall.Kevent_t
		n, err := syscall.Kevent(fd, nil, event[:], &syscall.Timespec{})
		if errors.Is(err, syscall.EINTR) {
			return false, nil
		}
		if err == nil && n == 1 && event[0].Flags&syscall.EV_ERROR != 0 {
			err = syscall.Errno(event[0].Data)
		}
		return n == 1, err
	}, func() { syscall.Close(fd) }, nil
}
