package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractBinaryIgnoresArchivePathsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "tool.tgz")
	f, _ := os.Create(archive)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, h := range []*tar.Header{
		{Name: "tool", Typeflag: tar.TypeSymlink, Linkname: "/tmp/unsafe"},
		{Name: "../../tool", Mode: 0o755, Size: 4, Typeflag: tar.TypeReg},
		{Name: "nested/extra", Mode: 0o755, Size: 5, Typeflag: tar.TypeReg},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if h.Size == 4 {
				tw.Write([]byte("test"))
			} else {
				tw.Write([]byte("extra"))
			}
		}
	}
	tw.Close()
	gz.Close()
	f.Close()
	dest := filepath.Join(dir, "binary")
	if err := extractBinary(archive, "tool", dest); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(dest)
	if string(data) != "test" {
		t.Fatal(string(data))
	}
	multiDir := t.TempDir()
	extracted, err := extractTarBinaries(archive, []string{"tool", "extra"}, multiDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(extracted) != 2 {
		t.Fatal(extracted)
	}
	if got, _ := os.ReadFile(extracted["extra"]); string(got) != "extra" {
		t.Fatal(string(got))
	}
	if err := extractBinary(archive, "missing", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing binary accepted")
	}
}

func TestExtractZipBinariesIgnoresArchivePathsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "bun.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	// Add a symlink entry named "bun" that must be ignored.
	sym := &zip.FileHeader{Name: "bun"}
	sym.SetMode(os.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(sym)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("/tmp/unsafe"))
	// Add a regular file under a nested path.
	reg := &zip.FileHeader{Name: "bun-linux-x64/bun", Method: zip.Deflate}
	reg.SetMode(0o755)
	w, err = zw.CreateHeader(reg)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("bun-bin"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	extracted, err := extractZipBinaries(archive, []string{"bun"}, outDir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(extracted["bun"])
	if err != nil || string(data) != "bun-bin" {
		t.Fatalf("unexpected zip extract: %q %v", string(data), err)
	}
	if _, err := extractZipBinaries(archive, []string{"missing"}, t.TempDir()); err == nil {
		t.Fatal("missing zip binary accepted")
	}
}

func makeTarGzBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		content := files[name]
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		content := files[name]
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func TestSyncReleaseBinaryIdempotenceAndAtomicReplace(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "staged-tool")
	dest := filepath.Join(dir, "bin", "tool")

	if err := os.WriteFile(staged, []byte("binary-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	changed, err := syncReleaseBinary(staged, dest)
	if err != nil || !changed {
		t.Fatalf("first install: changed=%v err=%v", changed, err)
	}
	// Backdate dest mtime to prove identical hash never rewrites the file.
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(dest, past, past); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	changed, err = syncReleaseBinary(staged, dest)
	if err != nil || changed {
		t.Fatalf("idempotent sync: changed=%v err=%v", changed, err)
	}
	infoAfter, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(infoBefore, infoAfter) || !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatal("identical binary was overwritten")
	}

	// Now stage a different binary and verify atomic replacement without backups.
	if err := os.WriteFile(staged, []byte("binary-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	changed, err = syncReleaseBinary(staged, dest)
	if err != nil || !changed {
		t.Fatalf("upgrade sync: changed=%v err=%v", changed, err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "binary-v2" {
		t.Fatalf("unexpected upgraded content: %q %v", string(got), err)
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "tool" {
		t.Fatalf("unexpected leftover files in binDir: %v", entries)
	}
}

func TestReleaseUpgradeLifecycle(t *testing.T) {
	if manager, _ := detectManager(); manager != "apt" {
		t.Skip("apt host required for apply integration test")
	}

	var currentVersion atomic.Value
	currentVersion.Store("v1")
	var requests atomic.Int64

	arch := runtime.GOARCH
	uvAsset := "uv-linux-" + arch + ".tar.gz"
	bunAsset := "bun-linux-" + arch + ".zip"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		ver := currentVersion.Load().(string)
		uvTar := makeTarGzBytes(t, map[string][]byte{
			"pkg/uv":  []byte("uv-" + ver),
			"pkg/uvx": []byte("uvx-" + ver),
		})
		uvSum := sha256.Sum256(uvTar)
		bunZip := makeZipBytes(t, map[string][]byte{
			"bun-pkg/bun": []byte("bun-" + ver),
		})
		bunSum := sha256.Sum256(bunZip)

		switch r.URL.Path {
		case "/repos/test/uv/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"assets": []releaseAsset{{
					Name:   uvAsset,
					URL:    "https://downloads.test/uv/" + ver,
					Digest: "sha256:" + hex.EncodeToString(uvSum[:]),
				}},
			})
		case "/uv/" + ver:
			_, _ = w.Write(uvTar)
		case "/repos/test/bun/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"assets": []releaseAsset{{
					Name:   bunAsset,
					URL:    "https://downloads.test/bun/" + ver,
					Digest: "sha256:" + hex.EncodeToString(bunSum[:]),
				}},
			})
		case "/bun/" + ver:
			_, _ = w.Write(bunZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	targetURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	oldClient := releaseClient
	releaseClient = &http.Client{
		Timeout: 30 * time.Second,
		Transport: &rewriteTransport{
			base:   srv.Client().Transport,
			target: targetURL,
		},
	}
	t.Cleanup(func() { releaseClient = oldClient })

	// Isolate PATH with fake dpkg-query (reports git installed) and trap apt-get.
	fakePath := t.TempDir()
	t.Setenv("PATH", fakePath)
	if err := os.WriteFile(filepath.Join(fakePath, "dpkg-query"), []byte("#!/bin/sh\nprintf installed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	aptMarker := filepath.Join(fakePath, "apt-ran")
	if err := os.WriteFile(filepath.Join(fakePath, "apt-get"), []byte("#!/bin/sh\ntouch "+aptMarker+"\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	tools := []Tool{
		{
			Name:      "uv",
			Bin:       "uv",
			ExtraBins: []string{"uvx"},
			Release: &Release{
				Repo:   "test/uv",
				Assets: map[string]string{arch: `^uv-linux-` + arch + `\.tar\.gz$`},
			},
		},
		{
			Name:       "bun",
			Bin:        "bun",
			BinAliases: []string{"bunx"},
			Release: &Release{
				Repo:   "test/bun",
				Assets: map[string]string{arch: `^bun-linux-` + arch + `\.zip$`},
			},
		},
		{
			Name:     "git",
			Bin:      "git",
			Packages: map[string][]string{"apt": {"git"}},
		},
		{
			Name:     "terraform",
			Bin:      "terraform",
			External: true,
		},
	}

	actionStatus := func(r Result, kind, name string) string {
		for _, a := range r.Actions {
			if a.Kind == kind && a.Name == name {
				return a.Status
			}
		}
		return ""
	}

	// 1. Initial install (v1).
	p := defaultProfile()
	p.Configs = false
	o := Options{Target: filepath.Dir(binDir), BinDir: binDir}
	r := Result{}
	if err := apply(context.Background(), tools, p, o, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Changed {
		t.Fatal("initial install must report changed")
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "uv")); string(got) != "uv-v1" {
		t.Fatalf("uv=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "uvx")); string(got) != "uvx-v1" {
		t.Fatalf("uvx=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "bun")); string(got) != "bun-v1" {
		t.Fatalf("bun=%q", got)
	}
	if info, err := os.Lstat(filepath.Join(binDir, "bunx")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("bunx symlink missing: %v", err)
	}

	// 2. Upstream publishes v2, but Upgrade=false -> must skip without network calls.
	currentVersion.Store("v2")
	requests.Store(0)
	r = Result{}
	if err := apply(context.Background(), tools, p, o, &r); err != nil {
		t.Fatal(err)
	}
	if r.Changed || requests.Load() != 0 {
		t.Fatalf("expected skip without upgrade: changed=%v requests=%d", r.Changed, requests.Load())
	}
	if s := actionStatus(r, "binary", "uv"); s != "ok" {
		t.Fatalf("uv status=%q", s)
	}

	// 3. DryRun + Upgrade=true -> no network, no writes, reports planned (upgrade).
	p.Upgrade = true
	o.DryRun = true
	requests.Store(0)
	r = Result{}
	if err := apply(context.Background(), tools, p, o, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Changed || requests.Load() != 0 {
		t.Fatalf("dry-run upgrade: changed=%v requests=%d", r.Changed, requests.Load())
	}
	if s := actionStatus(r, "binary", "uv"); s != "planned (upgrade)" {
		t.Fatalf("dry-run uv status=%q", s)
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "uv")); string(got) != "uv-v1" {
		t.Fatalf("dry-run modified uv: %q", got)
	}

	// 4. Real upgrade (v1 -> v2) replaces binaries atomically; packages/external untouched.
	o.DryRun = false
	requests.Store(0)
	r = Result{}
	if err := apply(context.Background(), tools, p, o, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Changed || requests.Load() == 0 {
		t.Fatalf("upgrade failed: changed=%v requests=%d", r.Changed, requests.Load())
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "uv")); string(got) != "uv-v2" {
		t.Fatalf("upgraded uv=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "uvx")); string(got) != "uvx-v2" {
		t.Fatalf("upgraded uvx=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(binDir, "bun")); string(got) != "bun-v2" {
		t.Fatalf("upgraded bun=%q", got)
	}
	if s := actionStatus(r, "binary", "uv"); s != "changed" {
		t.Fatalf("upgrade uv status=%q", s)
	}
	if s := actionStatus(r, "package", "git"); s != "ok" {
		t.Fatalf("package git should remain ok, got %q", s)
	}
	if s := actionStatus(r, "external", "terraform"); s != "unmanaged" {
		t.Fatalf("external terraform status=%q", s)
	}
	if _, err := os.Stat(aptMarker); !os.IsNotExist(err) {
		t.Fatal("apt-get must never run for --upgrade")
	}

	// 5. Re-run with Upgrade=true on identical v2 -> idempotent, no overwrite, changed=false.
	past := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	for _, b := range []string{"uv", "uvx", "bun"} {
		if err := os.Chtimes(filepath.Join(binDir, b), past, past); err != nil {
			t.Fatal(err)
		}
	}
	uvBefore, _ := os.Stat(filepath.Join(binDir, "uv"))
	r = Result{}
	if err := apply(context.Background(), tools, p, o, &r); err != nil {
		t.Fatal(err)
	}
	if r.Changed {
		t.Fatalf("idempotent upgrade reported changed: %+v", r.Actions)
	}
	if s := actionStatus(r, "binary", "uv"); s != "ok (up to date)" {
		t.Fatalf("up-to-date uv status=%q", s)
	}
	if s := actionStatus(r, "binary", "bun"); s != "ok (up to date)" {
		t.Fatalf("up-to-date bun status=%q", s)
	}
	uvAfter, _ := os.Stat(filepath.Join(binDir, "uv"))
	if !os.SameFile(uvBefore, uvAfter) || !uvBefore.ModTime().Equal(uvAfter.ModTime()) {
		t.Fatal("up-to-date binary was overwritten")
	}

	// Ensure no backup files were created in binDir.
	entries, _ := os.ReadDir(binDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".dotfiles-") {
			t.Fatalf("unexpected temp/backup file in binDir: %s", e.Name())
		}
	}
}
