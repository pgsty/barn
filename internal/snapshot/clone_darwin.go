package snapshot

import "golang.org/x/sys/unix"

func clone(source, dest string) error { return unix.Clonefile(source, dest, unix.CLONE_NOFOLLOW) }
