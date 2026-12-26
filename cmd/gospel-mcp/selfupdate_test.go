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
	"sync"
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

	t.Run("mismatched_binary_version_refuses_swap_across_starts", func(t *testing.T) {
		// Server advertises 2.0.0, but serves a binary whose baked-in version
		// is "dev" (e.g., VERSION set on server only). Must refuse before swap
		// on start 1, record the tried sum, and skip downloading on start 2
		// (answering in under 1 s with 0 additional fetches).
		devSrc := buildMCPBinary(t, buildDir, "dev-"+binName, "dev")
		devBytes, err := os.ReadFile(devSrc)
		if err != nil {
			t.Fatal(err)
		}
		devSum := sha256Hex(devBytes)
		var dlHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: devSum},
				})
			case "/download/" + binName:
				dlHits.Add(1)
				_, _ = w.Write(devBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		for start := 1; start <= 2; start++ {
			started := time.Now()
			gotVer, stderr, err := runInitialize(t, exe, srv.URL)
			elapsed := time.Since(started)
			if err != nil {
				t.Fatalf("start %d failed: %v\nstderr: %s", start, err, stderr)
			}
			if gotVer != "1.0.0" {
				t.Errorf("start %d: got version %q, want 1.0.0 (swapped mismatched version!)", start, gotVer)
			}
			after, _ := os.ReadFile(exe)
			if !bytes.Equal(orig, after) {
				t.Errorf("start %d: exe modified despite version mismatch", start)
			}
			if _, err := os.Stat(exe + ".prev"); err == nil {
				t.Errorf("start %d: .prev created despite version mismatch", start)
			}
			if start == 2 && elapsed >= time.Second {
				t.Errorf("start 2 took %s, want < 1s", elapsed)
			}
			assertNoStageLeftovers(t, work)
		}
		if got := dlHits.Load(); got != 1 {
			t.Errorf("expected 1 total download across 2 starts, got %d", got)
		}
	})

	t.Run("slow_download_caps_at_8s_and_second_start_skips", func(t *testing.T) {
		// Download trickles for 12 s while the caller gives up at 10 s (Codex
		// default). Start 1 must time out inside the 8 s cap, log the manual
		// download URL, and still answer 1.0.0; start 2 must answer 1.0.0 in
		// under 1 s with 0 additional fetches.
		var dlHits atomic.Int32
		stop := make(chan struct{})
		defer close(stop)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: newSum},
				})
			case "/download/" + binName:
				dlHits.Add(1)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(newBytes)))
				fl, _ := w.(http.Flusher)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(newBytes[:1024])
				if fl != nil {
					fl.Flush()
				}
				select {
				case <-time.After(12 * time.Second):
					_, _ = w.Write(newBytes[1024:])
				case <-r.Context().Done():
				case <-stop:
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)

		gotVer1, stderr1, err := runInitialize(t, exe, srv.URL)
		if err != nil {
			t.Fatalf("start 1 failed (timed out caller at 10s?): %v\nstderr: %s", err, stderr1)
		}
		if gotVer1 != "1.0.0" {
			t.Errorf("start 1: got version %q, want 1.0.0", gotVer1)
		}
		wantURL := srv.URL + "/download/" + binName
		if !strings.Contains(stderr1, wantURL) {
			t.Errorf("start 1 stderr missing manual download URL %q\nstderr: %s", wantURL, stderr1)
		}
		if got := dlHits.Load(); got != 1 {
			t.Errorf("after start 1: expected 1 download, got %d", got)
		}

		started := time.Now()
		gotVer2, stderr2, err := runInitialize(t, exe, srv.URL)
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("start 2 failed: %v\nstderr: %s", err, stderr2)
		}
		if gotVer2 != "1.0.0" {
			t.Errorf("start 2: got version %q, want 1.0.0", gotVer2)
		}
		if elapsed >= time.Second {
			t.Errorf("start 2 took %s, want < 1s", elapsed)
		}
		if got := dlHits.Load(); got != 1 {
			t.Errorf("expected 0 fetches on start 2 (1 total), got %d total", got)
		}
		assertNoStageLeftovers(t, work)
	})

	t.Run("killed_mid_download_second_start_skips", func(t *testing.T) {
		// Even if a caller kills the process mid-download before the 8 s cap,
		// <exe>.update-tried was written BEFORE downloading so start 2 skips
		// immediately in under 1 s with 0 fetches.
		var dlHits atomic.Int32
		dlStarted := make(chan struct{}, 4)
		stop := make(chan struct{})
		defer close(stop)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "2.0.0", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: newSum},
				})
			case "/download/" + binName:
				dlHits.Add(1)
				select {
				case dlStarted <- struct{}{}:
				default:
				}
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(newBytes)))
				fl, _ := w.(http.Flusher)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(newBytes[:1024])
				if fl != nil {
					fl.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-stop:
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)

		// Start 1: kill the child as soon as the download request arrives.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, exe)
		cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n")
		for _, e := range os.Environ() {
			if strings.HasPrefix(e, "GOSPEL_") {
				continue
			}
			cmd.Env = append(cmd.Env, e)
		}
		cmd.Env = append(cmd.Env,
			"GOSPEL_ENGINE_URL="+srv.URL,
			"GOSPEL_AUTO_UPDATE=true",
			"GOSPEL_AUTO_UPDATE_GATE=off",
		)
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatalf("start 1 exec: %v", err)
		}
		select {
		case <-dlStarted:
		case <-ctx.Done():
			cancel()
			t.Fatalf("start 1 never began downloading")
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cancel()

		started := time.Now()
		gotVer2, stderr2, err := runInitialize(t, exe, srv.URL)
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("start 2 failed: %v\nstderr: %s", err, stderr2)
		}
		if gotVer2 != "1.0.0" {
			t.Errorf("start 2: got version %q, want 1.0.0", gotVer2)
		}
		if elapsed >= time.Second {
			t.Errorf("start 2 took %s, want < 1s", elapsed)
		}
		if got := dlHits.Load(); got != 1 {
			t.Errorf("expected 0 fetches on start 2 (1 total), got %d total", got)
		}
	})

	t.Run("new_sha_on_server_tried_immediately", func(t *testing.T) {
		// A fresh .update-tried mark for an older sha256 must NOT block an
		// immediate update when the server advertises a different sha256.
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
		httpSrv := httptest.NewServer(apiSrv.Router())
		defer httpSrv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)
		otherSum := strings.Repeat("a", 64)
		if otherSum == newSum {
			otherSum = strings.Repeat("b", 64)
		}
		if err := os.WriteFile(exe+".update-tried", []byte(otherSum+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		gotVer, stderr, err := runInitialize(t, exe, httpSrv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "2.0.0" {
			t.Errorf("got version %q, want 2.0.0 (new sha256 should not be blocked by old mark)", gotVer)
		}
	})

	t.Run("stale_tried_mark_over_24h_retries", func(t *testing.T) {
		// An .update-tried mark for the same sha256 older than 24 h must be
		// retried and succeed.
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
		httpSrv := httptest.NewServer(apiSrv.Router())
		defer httpSrv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)
		mark := exe + ".update-tried"
		if err := os.WriteFile(mark, []byte(newSum+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(mark, past, past); err != nil {
			t.Fatal(err)
		}

		gotVer, stderr, err := runInitialize(t, exe, httpSrv.URL)
		if err != nil {
			t.Fatalf("run failed: %v\nstderr: %s", err, stderr)
		}
		if gotVer != "2.0.0" {
			t.Errorf("got version %q, want 2.0.0 (stale mark >24h should retry)", gotVer)
		}
	})

	t.Run("same_sha_on_disk_skips_download", func(t *testing.T) {
		// Even if server version differs from currentVersion, if the binary on
		// disk ALREADY has the exact sha256 advertised by the server, skip the
		// download completely (0 downloads, no swap).
		var dlHits atomic.Int32
		oldBytes, err := os.ReadFile(oldSrc)
		if err != nil {
			t.Fatal(err)
		}
		oldSum := sha256Hex(oldBytes)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version": "9.9.9", "api": "v1", "binaries": []string{binName},
					"sha256": map[string]string{binName: oldSum},
				})
			case "/download/" + binName:
				dlHits.Add(1)
				_, _ = w.Write(oldBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)

		for start := 1; start <= 2; start++ {
			gotVer, stderr, err := runInitialize(t, exe, srv.URL)
			if err != nil {
				t.Fatalf("start %d failed: %v\nstderr: %s", start, err, stderr)
			}
			if gotVer != "1.0.0" {
				t.Errorf("start %d: got version %q, want 1.0.0", start, gotVer)
			}
		}
		if dlHits.Load() != 0 {
			t.Errorf("expected 0 downloads when exe sha256 already matches server, got %d", dlHits.Load())
		}
	})

	t.Run("hanging_version_endpoint_times_out_quickly", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-block:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		copyFile(t, oldSrc, exe)

		started := time.Now()
		gotVer, stderr, err := runInitialize(t, exe, srv.URL)
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("run failed after %s: %v\nstderr: %s", elapsed, err, stderr)
		}
		if gotVer != "1.0.0" {
			t.Errorf("got version %q, want 1.0.0", gotVer)
		}
		if elapsed > 8*time.Second {
			t.Errorf("hanging /api/version blocked startup for %s, want <= 8s", elapsed)
		}
	})

	t.Run("concurrent_starts_keep_original_prev", func(t *testing.T) {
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
		httpSrv := httptest.NewServer(apiSrv.Router())
		defer httpSrv.Close()

		work := t.TempDir()
		exe := filepath.Join(work, binName)
		orig := copyFile(t, oldSrc, exe)

		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ver, stderr, err := runInitialize(t, exe, httpSrv.URL)
				if err != nil {
					errs <- fmt.Errorf("run err: %v (%s)", err, stderr)
					return
				}
				if ver != "1.0.0" && ver != "2.0.0" {
					errs <- fmt.Errorf("unexpected version %q", ver)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		after, _ := os.ReadFile(exe)
		if !bytes.Equal(after, newBytes) {
			t.Errorf("exe on disk was not updated to 2.0.0")
		}
		prev, err := os.ReadFile(exe + ".prev")
		if err != nil || !bytes.Equal(prev, orig) {
			t.Errorf("exe.prev was overwritten (does not match original 1.0.0, err=%v)", err)
		}
		if _, err := os.Stat(exe + ".update.lock"); err == nil {
			t.Errorf("leftover .update.lock file")
		}
		assertNoStageLeftovers(t, work)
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
