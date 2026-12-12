package snapshot

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func clone(source, dest string) (err error) {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = errors.Join(unix.IoctlFileClone(int(out.Fd()), int(src.Fd())), out.Close())
	if err != nil {
		if removeErr := os.Remove(dest); removeErr != nil {
			return removeErr
		}
	}
	return err
}
