package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func Copy(ctx context.Context, source, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stamp, err := Stat(source)
	if err != nil {
		return err
	}
	err = clone(source, dest)
	if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EINVAL) {
		err = sparse(ctx, source, dest, stamp.Length)
	}
	if err != nil {
		return fmt.Errorf("copy %s: %w", source, err)
	}
	return Sync(dest)
}

func Sync(path string) error {
	if _, err := Stat(path); err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func sparse(ctx context.Context, src, dst string, size int64) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if err = out.Truncate(size); err != nil {
		return err
	}
	buf := make([]byte, 512<<10)
	zeros := make([]byte, len(buf))
	extents := true
	for pos := int64(0); pos < size; {
		if err = ctx.Err(); err != nil {
			return err
		}
		end := size
		if extents {
			data, e := unix.Seek(int(in.Fd()), pos, unix.SEEK_DATA)
			if errors.Is(e, syscall.ENXIO) {
				break
			}
			if errors.Is(e, syscall.EINVAL) || errors.Is(e, syscall.ENOTSUP) {
				extents = false
			} else if e != nil {
				return e
			} else {
				pos = data
				end, err = unix.Seek(int(in.Fd()), pos, unix.SEEK_HOLE)
				if err != nil {
					return err
				}
				if end <= pos || end > size {
					return io.ErrUnexpectedEOF
				}
			}
		}
		for pos < end {
			if err = ctx.Err(); err != nil {
				return err
			}
			block := buf[:min(int64(len(buf)), end-pos)]
			if _, err = in.ReadAt(block, pos); err != nil {
				return err
			}
			if extents || !bytes.Equal(block, zeros[:len(block)]) {
				if _, err = out.WriteAt(block, pos); err != nil {
					return err
				}
			}
			pos += int64(len(block))
		}
	}
	return nil
}
