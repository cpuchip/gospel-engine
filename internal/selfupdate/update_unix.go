//go:build !windows

package selfupdate

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// backupCurrent preserves exe at prev without removing exe, so there is never
// a window where exe does not exist on disk.
func backupCurrent(exe, prev string) error {
	_ = os.Remove(prev)
	if err := os.Link(exe, prev); err == nil {
		return nil
	}
	// Fallback for filesystems that disallow hard links: copy to temp then rename.
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	tmp := prev + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, prev)
}

func swapAndReexec(exe, staged, fromVersion string, beforeExec func()) error {
	prev := exe + ".prev"
	if err := backupCurrent(exe, prev); err != nil {
		return fmt.Errorf("backing up current exe: %w", err)
	}
	// Single atomic POSIX rename over exe: concurrent readers never see ENOENT.
	if err := os.Rename(staged, exe); err != nil {
		return fmt.Errorf("renaming staged over exe: %w", err)
	}
	if beforeExec != nil {
		beforeExec()
	}
	args := append([]string{exe}, os.Args[1:]...)
	env := append(envWithout(os.Environ(), updatedFromEnv), updatedFromEnv+"="+fromVersion)
	if err := syscall.Exec(exe, args, env); err != nil {
		// Exec failed; restore previous binary atomically in one rename.
		_ = os.Rename(prev, exe)
		return fmt.Errorf("exec updated binary: %w", err)
	}
	return nil
}
