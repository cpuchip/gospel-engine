//go:build windows

package selfupdate

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// Windows cannot overwrite a running .exe, so move it aside as .prev, rename
// the staged one into place, and run the replacement as a child process with
// stdio attached. Waiting on the child keeps stdio MCP hosts connected until
// the replacement exits.
func swapAndReexec(exe, staged, fromVersion string, beforeExec func()) error {
	prev := exe + ".prev"
	_ = os.Remove(prev)
	if err := os.Rename(exe, prev); err != nil {
		return fmt.Errorf("renaming current exe to .prev: %w", err)
	}
	if err := os.Rename(staged, exe); err != nil {
		_ = os.Rename(prev, exe)
		return fmt.Errorf("renaming staged into place: %w", err)
	}
	if beforeExec != nil {
		beforeExec()
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(envWithout(os.Environ(), updatedFromEnv), updatedFromEnv+"="+fromVersion)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(exe)
		_ = os.Rename(prev, exe)
		return fmt.Errorf("starting updated binary: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}
		os.Exit(1)
	}
	os.Exit(0)
	return nil
}
