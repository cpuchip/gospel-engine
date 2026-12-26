// Package selfupdate implements safe in-place updates for the gospel-mcp
// client. The server bakes built binaries into its container image at
// /opt/mcp-binaries and serves them at /download/gospel-mcp-{os}-{arch}.
// On startup the client checks /api/version, compares against its own
// build-time version, and replaces itself if different.
//
// Safeguards:
//   - Mandatory SHA-256 verification before swap (refuses updates when the
//     server provides no checksum or the downloaded file does not match)
//   - Pre-swap execution check (`--version`) before touching the current binary
//   - Single-update guard (`GOSPEL_UPDATED_FROM_VERSION`) to prevent loops
//   - Previous binary kept as `<self>.prev` for rollback
//   - GOSPEL_AUTO_UPDATE=false disables updates entirely
//   - GOSPEL_AUTO_UPDATE_GATE=first-run requires the user to have used the
//     binary at least once (sentinel `<self>.first-run-ok`) before any
//     update is attempted. Default is gate=on.
package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const updatedFromEnv = "GOSPEL_UPDATED_FROM_VERSION"

type versionResp struct {
	Version  string            `json:"version"`
	API      string            `json:"api"`
	Binaries []string          `json:"binaries"`
	SHA      map[string]string `json:"sha256,omitempty"`
}

// Check is a best-effort self-update. Errors are returned for logging but
// never cause the caller to abort: the user can always run the existing
// binary.
func Check(serverURL, currentVersion string) error {
	if os.Getenv("GOSPEL_AUTO_UPDATE") == "false" {
		return nil
	}
	// Never run a second update check in the same launch after a swap.
	if os.Getenv(updatedFromEnv) != "" {
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	sentinel := exe + ".first-run-ok"

	// Drop the sentinel so the NEXT run is allowed to update.
	defer touchSentinel(sentinel)

	// First-run gate: no auto-update until the user has run the binary
	// successfully at least once.
	if os.Getenv("GOSPEL_AUTO_UPDATE_GATE") != "off" {
		if _, err := os.Stat(sentinel); err != nil {
			return nil
		}
	}

	cli := &http.Client{Timeout: 30 * time.Second}
	resp, err := cli.Get(strings.TrimRight(serverURL, "/") + "/api/version")
	if err != nil {
		return fmt.Errorf("version check: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("version endpoint returned %d", resp.StatusCode)
	}
	var v versionResp
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return fmt.Errorf("decode version: %w", err)
	}
	if v.Version == "" || v.Version == currentVersion {
		return nil
	}

	binName := fmt.Sprintf("gospel-mcp-%s-%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}

	want := strings.TrimSpace(v.SHA[binName])
	if !isValidSHA256(want) {
		return fmt.Errorf("server provided no valid sha256 for %s", binName)
	}

	dlURL := strings.TrimRight(serverURL, "/") + "/download/" + binName

	// Stage download next to the running binary, preserving .exe on Windows so
	// the pre-swap execution check can run it directly.
	stage, err := createStageFile(exe)
	if err != nil {
		return fmt.Errorf("creating stage file: %w", err)
	}
	removeStage := true
	defer func() {
		if removeStage {
			_ = os.Remove(stage)
		}
	}()

	if err := download(cli, dlURL, stage); err != nil {
		return err
	}

	got, err := sha256File(stage)
	if err != nil {
		return fmt.Errorf("hashing staged binary: %w", err)
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch (want=%s got=%s)", want, got)
	}

	if err := os.Chmod(stage, 0o755); err != nil {
		// Non-fatal on Windows.
		_ = err
	}

	if err := verifyStagedBinary(stage); err != nil {
		return fmt.Errorf("staged binary failed start check: %w", err)
	}

	fromVer := currentVersion
	if fromVer == "" {
		fromVer = "unknown"
	}
	removeStage = false
	if err := swapAndReexec(exe, stage, fromVer); err != nil {
		_ = os.Remove(stage)
		return err
	}
	return nil
}

func isValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func createStageFile(exe string) (string, error) {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	pattern := stem + ".new-*" + ext
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func download(cli *http.Client, urlStr, dest string) error {
	resp, err := cli.Get(urlStr)
	if err != nil {
		return fmt.Errorf("downloading: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download HTTP %d", resp.StatusCode)
	}
	tmp, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(tmp, resp.Body)
	closeErr := tmp.Close()
	if copyErr != nil {
		return fmt.Errorf("reading download: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("closing staged file: %w", closeErr)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return fmt.Errorf("truncated download (got %d of %d bytes)", n, resp.ContentLength)
	}
	return nil
}

// verifyStagedBinary runs the downloaded executable with --version and confirms
// it starts cleanly and reports a gospel-mcp version before it replaces exe.
func verifyStagedBinary(stage string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, stage, "--version")
	cmd.Env = append(envWithout(os.Environ(), updatedFromEnv, "GOSPEL_AUTO_UPDATE"),
		"GOSPEL_AUTO_UPDATE=false",
		updatedFromEnv+"=probe",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Run(); err != nil {
		return err
	}
	line := strings.TrimSpace(out.String())
	ver, ok := strings.CutPrefix(line, "gospel-mcp ")
	if !ok || strings.TrimSpace(ver) == "" {
		return fmt.Errorf("unexpected --version output %q", line)
	}
	return nil
}

func envWithout(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		drop := false
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func touchSentinel(path string) {
	if f, err := os.Create(path); err == nil {
		f.Close()
	}
}

// swapAndReexec is implemented per-OS in update_unix.go and update_windows.go.
