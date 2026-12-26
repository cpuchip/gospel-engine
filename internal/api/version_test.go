package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/cpuchip/gospel-engine/internal/config"
)

func TestHandleVersionIncludesSHA256OfServedFiles(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"gospel-mcp-linux-amd64":       []byte("fake-linux-binary-v1"),
		"gospel-mcp-windows-amd64.exe": []byte("fake-windows-binary-v1"),
	}
	wantSHA := map[string]string{}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		wantSHA[name] = hex.EncodeToString(sum[:])
	}
	// Non-matching file and a subdirectory must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "README.txt"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "gospel-mcp-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Cfg: &config.Config{
			Version:         "test-v1",
			MCPBinariesPath: dir,
		},
	}
	r := srv.Router()

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/version: status %d: %s", rec.Code, rec.Body.String())
	}

	var got struct {
		Version  string            `json:"version"`
		API      string            `json:"api"`
		Binaries []string          `json:"binaries"`
		SHA256   map[string]string `json:"sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /api/version: %v", err)
	}
	if got.Version != "test-v1" || got.API != "v1" {
		t.Errorf("version/api = %q/%q", got.Version, got.API)
	}
	if len(got.Binaries) != 2 {
		t.Fatalf("binaries = %v, want 2 files", got.Binaries)
	}
	if len(got.SHA256) != 2 {
		t.Fatalf("sha256 map = %v, want 2 entries", got.SHA256)
	}
	for name, want := range wantSHA {
		if got.SHA256[name] != want {
			t.Errorf("sha256[%s] = %q, want %q", name, got.SHA256[name], want)
		}
		// Confirm /download/{name} serves the exact bytes hashed by /api/version.
		dl := httptest.NewRecorder()
		r.ServeHTTP(dl, httptest.NewRequest(http.MethodGet, "/download/"+name, nil))
		if dl.Code != http.StatusOK {
			t.Fatalf("/download/%s: status %d", name, dl.Code)
		}
		dlSum := sha256.Sum256(dl.Body.Bytes())
		if hex.EncodeToString(dlSum[:]) != got.SHA256[name] {
			t.Errorf("/download/%s sha256 mismatch with /api/version", name)
		}
	}

	// Updating a file on disk must reflect its new checksum on the next call.
	updated := []byte("fake-linux-binary-v2-longer")
	if err := os.WriteFile(filepath.Join(dir, "gospel-mcp-linux-amd64"), updated, 0o644); err != nil {
		t.Fatal(err)
	}
	wantUpdated := sha256.Sum256(updated)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	var got2 struct {
		SHA256 map[string]string `json:"sha256"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &got2)
	if got2.SHA256["gospel-mcp-linux-amd64"] != hex.EncodeToString(wantUpdated[:]) {
		t.Errorf("stale sha256 after file change: got %q", got2.SHA256["gospel-mcp-linux-amd64"])
	}
}
