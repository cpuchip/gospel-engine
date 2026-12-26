package selfupdate

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
