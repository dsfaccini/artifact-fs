package execfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func cloneFile(src, dst string) error {
	cloneSrc := src
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(src)
		if err != nil {
			return err
		}
		info, err = os.Lstat(resolved)
		if err != nil {
			return err
		}
		cloneSrc = resolved
	}
	if !info.Mode().IsRegular() {
		return errors.ErrUnsupported
	}
	return unix.Clonefile(cloneSrc, dst, unix.CLONE_NOFOLLOW)
}
