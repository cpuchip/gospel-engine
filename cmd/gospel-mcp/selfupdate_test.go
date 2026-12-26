package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/api"
	"github.com/cpuchip/gospel-engine/internal/config"
)

func platformBinName() string {
	name := fmt.Sprintf("gospel-mcp-%s-%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func buildMCPBinary(t *testing.T, dir, name, ver string) string {
	t.Helper()
	out := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+ver, "-o", out, ".")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gospel-mcp (%s): %v\n%s", ver, err, string(b))
	}
	return out
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func copyFile(t *testing.T, src, dst string) []byte {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return data
}

func runInitialize(t *testing.T, exe, serverURL string) (serverVer string, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	// Strip any inherited GOSPEL_UPDATED_FROM_VERSION / GOSPEL_AUTO_UPDATE.
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GOSPEL_") {
			continue
		}
		cmd.Env = append(cmd.Env, e)
	}
	cmd.Env = append(cmd.Env,
		"GOSPEL_ENGINE_URL="+serverURL,
		"GOSPEL_AUTO_UPDATE=true",
		"GOSPEL_AUTO_UPDATE_GATE=off",
	)
	err = cmd.Run()
	if err != nil {
		return "", errBuf.String(), err
	}
	var resp struct {
		Result struct {
			ServerInfo struct {
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if uerr := json.Unmarshal(bytes.TrimSpace(outBuf.Bytes()), &resp); uerr != nil {
		return "", errBuf.String(), fmt.Errorf("parse stdout %q: %w", outBuf.String(), uerr)
	}
	return resp.Result.ServerInfo.Version, errBuf.String(), nil
}

func assertNoStageLeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".new-") {
			t.Errorf("leftover stage file in %s: %s", dir, e.Name())
		}
	}
}

func TestSelfUpdateVerification(t *testing.T) {
	buildDir := t.TempDir()
	binName := platformBinName()
	oldSrc := buildMCPBinary(t, buildDir, "old-"+binName, "1.0.0")
	newSrc := buildMCPBinary(t, buildDir, "new-"+binName, "2.0.0")
	newBytes, err := os.ReadFile(newSrc)
	if err != nil {
		t.Fatal(err)
	}
	newSum := sha256Hex(newBytes)

	// Build a real executable that fails on startup (exits 1) so even with a
	// matching SHA-256 it must be rejected by the pre-swap start check.
	badSrcDir := t.TempDir()
	badMain := filepath.Join(badSrcDir, "main.go")
	if err := os.WriteFile(badMain, []byte("package main\nimport \"os\"\nfunc main(){ os.Exit(2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badExe := filepath.Join(buildDir, "bad-"+binName)
	if b, err := exec.Command("go", "build", "-o", badExe, badMain).CombinedOutput(); err != nil {
		t.Fatalf("build bad exe: %v\n%s", err, string(b))
	}
	badBytes, err := os.ReadFile(badExe)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no_sum_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
				})
			case "/download/" + binName:
				_, _ = w.Write(newBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0 (swapped without checksum!)\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("binary on disk was modified despite missing checksum")
		}
		assertNoStageLeftovers(t, work)
	})

	t.Run("malformed_sum_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: "not-a-valid-sha256"},
				})
			case "/download/" + binName:
				_, _ = w.Write(newBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("binary on disk was modified despite malformed checksum")
		}
		assertNoStageLeftovers(t, work)
	})

	t.Run("wrong_sum_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: strings.Repeat("0", 64)},
				})
			case "/download/" + binName:
				_, _ = w.Write(newBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("binary on disk was modified despite wrong checksum")
		}
	})

	t.Run("html_200_refuses_swap", func(t *testing.T) {
		htmlBody := []byte("<html><body>502 Bad Gateway</body></html>")
		// Even if a broken proxy/server somehow served a matching hash for HTML,
		// the start check must also refuse it.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: sha256Hex(htmlBody)},
				})
			case "/download/" + binName:
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write(htmlBody)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("HTML page was swapped onto disk!")
		}
	})

	t.Run("cut_file_with_content_length_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: newSum},
				})
			case "/download/" + binName:
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "no hijack", 500)
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(newBytes))
				_, _ = buf.Write(newBytes[:len(newBytes)/2])
				_ = buf.Flush()
				_ = conn.Close()
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("truncated file with Content-Length was swapped onto disk")
		}
	})

	t.Run("cut_file_without_content_length_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: newSum},
				})
			case "/download/" + binName:
				// Chunked response that ends cleanly after half the bytes (no Content-Length).
				fl, _ := w.(http.Flusher)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(newBytes[:len(newBytes)/2])
				if fl != nil {
					fl.Flush()
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("truncated chunked file was swapped onto disk")
		}
	})

	t.Run("unstartable_binary_with_valid_sum_refuses_swap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: sha256Hex(badBytes)},
				})
			case "/download/" + binName:
				_, _ = w.Write(badBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0\nstderr: %s", gotVer, stderr)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(orig, after) {
			t.Errorf("crashing binary was swapped onto disk!")
		}
		assertNoStageLeftovers(t, work)
	})

	t.Run("differing_versions_one_download_no_loop", func(t *testing.T) {
		var versionHits, dlHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				if versionHits.Add(1) > 3 {
					http.Error(w, "update loop detected", http.StatusTooManyRequests)
					return
				}
				// Server says 9.9.9, but served binary has baked-in version 2.0.0.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "9.9.9", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: newSum},
				})
			case "/download/" + binName:
				dlHits.Add(1)
				_, _ = w.Write(newBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "2.0.0" {
			t.Errorf("got version %q, want 2.0.0\nstderr: %s", gotVer, stderr)
		}
		if dlHits.Load() != 1 || versionHits.Load() != 1 {
			t.Errorf("expected exactly 1 version check and 1 download (no loop), got version=%d dl=%d", versionHits.Load(), dlHits.Load())
		}
	})

	t.Run("good_update_via_real_api_server", func(t *testing.T) {
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, binName), newBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		apiSrv := &api.Server{
			Cfg: &config.Config{
				Version:         "2.0.0",
				MCPBinariesPath: binDir,
			},
		}
		var verHits, dlHits atomic.Int32
		inner := apiSrv.Router()
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/version" {
				verHits.Add(1)
			}
			if strings.HasPrefix(r.URL.Path, "/download/") {
				dlHits.Add(1)
			}
			inner.ServeHTTP(w, r)
		}))
		defer httpSrv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		gotVer, stderr, err := runInitialize(t, exe, httpSrv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "2.0.0" {
			t.Errorf("got version %q, want 2.0.0\nstderr: %s", gotVer, stderr)
		}
		if verHits.Load() != 1 || dlHits.Load() != 1 {
			t.Errorf("expected 1 version check and 1 download, got version=%d dl=%d", verHits.Load(), dlHits.Load())
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(after, newBytes) {
			t.Errorf("exe on disk was not replaced with 2.0.0")
		}
		prev, err := os.ReadFile(exe + ".prev")
		if err != nil || !bytes.Equal(prev, orig) {
			t.Errorf("exe.prev does not match original 1.0.0 binary (err=%v)", err)
		}
		assertNoStageLeftovers(t, work)
	})
}
