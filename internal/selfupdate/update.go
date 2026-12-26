// Package selfupdate implements safe in-place updates for the gospel-mcp
// client. The server bakes built binaries into its container image at
// /opt/mcp-binaries and serves them at /download/gospel-mcp-{os}-{arch}.
// On startup the client checks /api/version, compares against its own
// build-time version, and replaces itself if different.
//
// Trust model: the SHA-256 checksum comes from the same server as the binary.
// It protects against a truncated, corrupted, or wrong download (such as a
// proxy HTML error page), not against someone who controls the server.
//
// Safeguards:
//   - Bounded timeouts: 4s for /api/version, 8s overall cap for the entire
//     update (download + startup check) so callers with a 10s startup limit
//     are not stalled on a slow line
//   - Once-per-24-hour per-checksum cooldown (<self>.update-tried, written
//     before downloading) so a slow line, killed download, or server mismatch
//     is not retried on every start
//   - Mandatory SHA-256 verification before swap (refuses updates when the
//     server provides no checksum or the downloaded file does not match)
//   - Disk checksum check before download and right before swap so identical
//     binaries are never re-downloaded and concurrent starts keep .prev intact
//   - Pre-swap execution check (`--version` must exit 0 and report the exact
//     version the server advertised) before touching the current binary
//   - Single-update guard (`GOSPEL_UPDATED_FROM_VERSION`) to prevent loops
//   - Previous binary kept as `<self>.prev` for rollback
//   - Stale `.new-*` leftovers older than 1 hour cleaned up automatically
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

const (
	updatedFromEnv      = "GOSPEL_UPDATED_FROM_VERSION"
	overallTimeout      = 8 * time.Second
	versionCheckTimeout = 4 * time.Second
	staleStageMaxAge    = time.Hour
	triedCooldown       = 24 * time.Hour
)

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

	// Clean up stale stage leftovers from prior killed runs.
	cleanStaleStageFiles(exe, staleStageMaxAge)

	// First-run gate: no auto-update until the user has run the binary
	// successfully at least once.
	if os.Getenv("GOSPEL_AUTO_UPDATE_GATE") != "off" {
		if _, err := os.Stat(sentinel); err != nil {
			return nil
		}
	}

	overallCtx, overallCancel := context.WithTimeout(context.Background(), overallTimeout)
	defer overallCancel()

	cli := &http.Client{}
	verCtx, verCancel := context.WithTimeout(overallCtx, versionCheckTimeout)
	req, err := http.NewRequestWithContext(verCtx, http.MethodGet, strings.TrimRight(serverURL, "/")+"/api/version", nil)
	if err != nil {
		verCancel()
		return fmt.Errorf("version request: %w", err)
	}
	resp, err := cli.Do(req)
	if err != nil {
		verCancel()
		return fmt.Errorf("version check: %w", err)
	}
	var v versionResp
	statusCode := resp.StatusCode
	if statusCode == http.StatusOK {
		err = json.NewDecoder(resp.Body).Decode(&v)
	}
	resp.Body.Close()
	verCancel()
	if statusCode != http.StatusOK {
		return fmt.Errorf("version endpoint returned %d", statusCode)
	}
	if err != nil {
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

	// If the binary currently on disk already matches the server's checksum,
	// there is nothing to download or swap (prevents cross-start loops and
	// unnecessary overwrites of .prev).
	if curSum, err := sha256File(exe); err == nil && strings.EqualFold(curSum, want) {
		return nil
	}

	// Try each advertised checksum at most once per 24 hours so a slow line or
	// server/binary mismatch does not stall every subsequent start.
	if recentlyTried(exe, want, triedCooldown) {
		return nil
	}

	dlURL := strings.TrimRight(serverURL, "/") + "/download/" + binName

	// Record the attempt BEFORE downloading so even if the caller kills this
	// process mid-download, the next start skips immediately.
	recordTried(exe, want)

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

	if err := download(overallCtx, cli, dlURL, stage); err != nil {
		return fmt.Errorf("%w (update manually from %s)", err, dlURL)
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

	if err := verifyStagedBinary(overallCtx, stage, v.Version); err != nil {
		return fmt.Errorf("staged binary failed start check: %w (update manually from %s)", err, dlURL)
	}

	// Acquire an exclusive lock file around the final disk check + swap so
	// concurrent starts can never race and overwrite .prev with the new binary.
	unlock, locked, err := acquireSwapLock(exe, 2*time.Minute)
	if err != nil {
		return fmt.Errorf("swap lock: %w", err)
	}
	if !locked {
		return nil // a sibling process is swapping right now
	}
	unlocked := false
	release := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer release()

	// Re-check disk under the lock: if a sibling finished the same update
	// while we were downloading, keep its swap and original .prev.
	if curSum, err := sha256File(exe); err == nil && strings.EqualFold(curSum, want) {
		return nil
	}

	fromVer := currentVersion
	if fromVer == "" {
		fromVer = "unknown"
	}
	removeStage = false
	if err := swapAndReexec(exe, stage, fromVer, release); err != nil {
		_ = os.Remove(stage)
		return err
	}
	return nil
}

// acquireSwapLock atomically creates <exe>.update.lock using O_CREATE|O_EXCL.
// Returns locked=false if another process currently holds a fresh lock.
func acquireSwapLock(exe string, staleAfter time.Duration) (unlock func(), locked bool, err error) {
	lockPath := exe + ".update.lock"
	tryCreate := func() (bool, error) {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				return false, nil
			}
			return false, err
		}
		_ = f.Close()
		return true, nil
	}
	ok, err := tryCreate()
	if err != nil {
		return nil, false, err
	}
	if !ok {
		if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > staleAfter {
			_ = os.Remove(lockPath)
			ok, err = tryCreate()
			if err != nil {
				return nil, false, err
			}
		}
	}
	if !ok {
		return nil, false, nil
	}
	return func() { _ = os.Remove(lockPath) }, true, nil
}

func triedFilePath(exe string) string {
	return exe + ".update-tried"
}

func recentlyTried(exe, want string, maxAge time.Duration) bool {
	path := triedFilePath(exe)
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if time.Since(info.ModTime()) >= maxAge {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(data)), want)
}

func recordTried(exe, want string) {
	_ = os.WriteFile(triedFilePath(exe), []byte(strings.ToLower(want)+"\n"), 0o600)
}

func isValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func stageGlobPattern(exe string) string {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return filepath.Join(dir, stem+".new-*"+ext)
}

func cleanStaleStageFiles(exe string, maxAge time.Duration) {
	matches, err := filepath.Glob(stageGlobPattern(exe))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(m)
		}
	}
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

func download(ctx context.Context, cli *http.Client, urlStr, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return fmt.Errorf("download request: %w", err)
	}
	resp, err := cli.Do(req)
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
// it starts cleanly and reports the exact version advertised by the server.
func verifyStagedBinary(ctx context.Context, stage, wantVersion string) error {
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
	ver = strings.TrimSpace(ver)
	if !ok || ver == "" {
		return fmt.Errorf("unexpected --version output %q", line)
	}
	if wantVersion != "" && ver != wantVersion {
		return fmt.Errorf("version mismatch (server=%q binary=%q)", wantVersion, ver)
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
