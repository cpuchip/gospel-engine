package selfupdate

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIsValidSHA256(t *testing.T) {
	good := strings.Repeat("a1", 32)
	if !isValidSHA256(good) {
		t.Errorf("valid 64-hex sha256 rejected")
	}
	if !isValidSHA256(strings.ToUpper(good)) {
		t.Errorf("valid uppercase 64-hex sha256 rejected")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("0", 63), strings.Repeat("0", 65)} {
		if isValidSHA256(bad) {
			t.Errorf("invalid sha256 %q accepted", bad)
		}
	}
}

func TestEnvWithout(t *testing.T) {
	in := []string{"PATH=/bin", "GOSPEL_UPDATED_FROM_VERSION=1.0", "HOME=/tmp", "GOSPEL_AUTO_UPDATE=true"}
	got := envWithout(in, updatedFromEnv, "GOSPEL_AUTO_UPDATE")
	if len(got) != 2 || got[0] != "PATH=/bin" || got[1] != "HOME=/tmp" {
		t.Errorf("envWithout = %v", got)
	}
}

func TestCreateStageFilePreservesExt(t *testing.T) {
	dir := t.TempDir()
	name := "gospel-mcp"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe := filepath.Join(dir, name)
	stage, err := createStageFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(stage)
	if filepath.Dir(stage) != dir {
		t.Errorf("stage dir = %q, want %q", filepath.Dir(stage), dir)
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(stage, ".exe") {
		t.Errorf("windows stage file %q must keep .exe suffix", stage)
	}
}

func TestCleanStaleStageFiles(t *testing.T) {
	dir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	exe := filepath.Join(dir, "gospel-mcp"+ext)
	oldStage := filepath.Join(dir, "gospel-mcp.new-old"+ext)
	freshStage := filepath.Join(dir, "gospel-mcp.new-fresh"+ext)
	other := filepath.Join(dir, "other.txt")
	for _, p := range []string{exe, oldStage, freshStage, other} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldStage, past, past); err != nil {
		t.Fatal(err)
	}

	cleanStaleStageFiles(exe, time.Hour)

	if _, err := os.Stat(oldStage); !os.IsNotExist(err) {
		t.Errorf("stale stage file was not removed")
	}
	for _, keep := range []string{exe, freshStage, other} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %s to remain, got err=%v", keep, err)
		}
	}
}

func TestSwapAndReexecRollbackOnStartFailure(t *testing.T) {
	dir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	exe := filepath.Join(dir, "gospel-mcp"+ext)
	staged := filepath.Join(dir, "gospel-mcp.new-bad"+ext)
	orig := []byte("original-working-binary-bytes")
	bad := []byte("not-a-valid-executable-format")
	if err := os.WriteFile(exe, orig, 0o755); err != nil {
		t.Fatal(err)
	}
	// Non-executable bytes: on Unix chmod 0644 (not executable) guarantees
	// syscall.Exec fails with EACCES; on Windows invalid PE fails CreateProcess.
	if err := os.WriteFile(staged, bad, 0o644); err != nil {
		t.Fatal(err)
	}

	err := swapAndReexec(exe, staged, "1.0.0", nil)
	if err == nil {
		t.Fatalf("expected swapAndReexec to fail for non-executable staged file")
	}
	got, rerr := os.ReadFile(exe)
	if rerr != nil {
		t.Fatalf("reading exe after rollback: %v", rerr)
	}
	if !bytes.Equal(got, orig) {
		t.Errorf("exe was not rolled back after failed start: got %q, want %q", got, orig)
	}
}

func TestRecentlyTriedCooldown(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "gospel-mcp")
	sumA := strings.Repeat("a", 64)
	sumB := strings.Repeat("b", 64)

	if recentlyTried(exe, sumA, triedCooldown) {
		t.Fatalf("expected false when no .update-tried exists")
	}

	recordTried(exe, sumA)
	if !recentlyTried(exe, sumA, triedCooldown) {
		t.Errorf("expected true for freshly recorded sum")
	}
	if !recentlyTried(exe, strings.ToUpper(sumA), triedCooldown) {
		t.Errorf("expected case-insensitive match for freshly recorded sum")
	}
	if recentlyTried(exe, sumB, triedCooldown) {
		t.Errorf("expected false when server advertises a different sum")
	}

	past := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(triedFilePath(exe), past, past); err != nil {
		t.Fatal(err)
	}
	if recentlyTried(exe, sumA, triedCooldown) {
		t.Errorf("expected false when .update-tried is older than 24 hours")
	}
}
