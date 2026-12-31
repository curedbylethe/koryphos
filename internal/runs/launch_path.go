package runs

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
)

// volumePath names an open file or directory independently of its pathname.
// The caller must keep the file open through launch to prevent inode reuse.
func volumePath(info os.FileInfo) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return "", fmt.Errorf("cannot identify %q by its volume and inode", info.Name())
	}
	path := fmt.Sprintf("/.vol/%d/%d", uint32(stat.Dev), stat.Ino)
	if alias, err := os.Stat(path); err != nil || !os.SameFile(info, alias) {
		return "", fmt.Errorf("cannot verify volume path for %q", info.Name())
	}
	return path, nil
}

// PinWorkerDirectory opens the checkout and resolves an identity-based cwd
// usable by the separate cmux process.
func PinWorkerDirectory(tree string) (*os.File, string, error) {
	if runtime.GOOS != "darwin" {
		return nil, "", fmt.Errorf("pinned worker directories are unavailable on %s", runtime.GOOS)
	}
	dir, err := os.OpenFile(tree, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, "", err
	}
	info, err := dir.Stat()
	if err == nil {
		var path string
		path, err = volumePath(info)
		if err == nil {
			return dir, path, nil
		}
	}
	dir.Close()
	return nil, "", err
}

// VerifyWorkerDirectory checks the reserved identity and its recorded pathname
// immediately before the launcher hands the pinned directory to cmux.
func (task *Task) VerifyWorkerDirectory(dir *os.File) error {
	info, err := dir.Stat()
	if err == nil {
		identity, err := directoryIdentity(task.Tree, info)
		if err == nil && identity == task.TreeIdentity {
			current, err := identifyWorktree(task.Tree)
			if err == nil && current == identity {
				return nil
			}
		}
	}
	return fmt.Errorf("reserved worktree directory changed before launch")
}
