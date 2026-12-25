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
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var releaseClient = &http.Client{Timeout: 3 * time.Minute}

const maxExtractedBinaryBytes = 256 << 20

type releaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("HTTPS required: %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "dotfiles-install")
	if strings.HasPrefix(url, "https://api.github.com/") {
		if token := os.Getenv("GITHUB_TOKEN"); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else if token := os.Getenv("GH_TOKEN"); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := releaseClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("download exceeds %d bytes", limit)
	}
	return data, nil
}

func toolBins(t Tool) []string {
	bins := []string{t.Bin}
	bins = append(bins, t.ExtraBins...)
	return bins
}

func stageRelease(ctx context.Context, t Tool, dir string) (map[string]string, error) {
	fmt.Fprintln(os.Stderr, "Downloading and verifying", t.Name)
	if t.Release.URL != "" {
		return stageDirectRelease(ctx, t, dir)
	}
	endpoint := "https://api.github.com/repos/" + t.Release.Repo + "/releases/latest"
	if t.Release.Version != "" {
		endpoint = "https://api.github.com/repos/" + t.Release.Repo + "/releases/tags/" + t.Release.Version
	}
	data, err := fetch(ctx, endpoint, 4<<20)
	if err != nil {
		return nil, err
	}
	var release struct {
		Assets []releaseAsset `json:"assets"`
	}
	if err = json.Unmarshal(data, &release); err != nil {
		return nil, err
	}
	pattern := regexp.MustCompile(t.Release.Assets[runtime.GOARCH])
	var matches []releaseAsset
	for _, a := range release.Assets {
		if pattern.MatchString(a.Name) {
			matches = append(matches, a)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("%s: expected one %s asset, found %d", t.Name, runtime.GOARCH, len(matches))
	}
	asset := matches[0]
	expected := strings.TrimPrefix(asset.Digest, "sha256:")
	if !strings.HasPrefix(asset.Digest, "sha256:") {
		expected = ""
		for _, a := range release.Assets {
			lower := strings.ToLower(a.Name)
			if strings.Contains(lower, "checksum") || strings.Contains(lower, "shasum") || strings.HasSuffix(lower, "sha256sum") || strings.HasSuffix(lower, "sha256") {
				sums, e := fetch(ctx, a.URL, 4<<20)
				if e != nil {
					return nil, e
				}
				for _, line := range strings.Split(string(sums), "\n") {
					fields := strings.Fields(line)
					if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset.Name {
						expected = fields[0]
					}
				}
			}
		}
	}
	if expected == "" && t.Release.SHA256 != nil {
		expected = t.Release.SHA256[runtime.GOARCH]
	}
	if hash, e := hex.DecodeString(expected); e != nil || len(hash) != 32 {
		return nil, fmt.Errorf("%s: no SHA-256 digest/checksum for %s", t.Name, asset.Name)
	}
	data, err = fetch(ctx, asset.URL, 128<<20)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expected) {
		return nil, fmt.Errorf("%s: SHA-256 mismatch", t.Name)
	}
	if t.Release.Raw {
		dest := filepath.Join(dir, t.Bin)
		if err = os.WriteFile(dest, data, 0o755); err != nil {
			return nil, err
		}
		return map[string]string{t.Bin: dest}, nil
	}
	bins := toolBins(t)
	if strings.HasSuffix(strings.ToLower(asset.Name), ".zip") {
		archive := filepath.Join(dir, t.Name+".zip")
		if err = os.WriteFile(archive, data, 0o600); err != nil {
			return nil, err
		}
		return extractZipBinaries(archive, bins, dir)
	}
	archive := filepath.Join(dir, t.Name+".tar.gz")
	if err = os.WriteFile(archive, data, 0o600); err != nil {
		return nil, err
	}
	return extractTarBinaries(archive, bins, dir)
}

func extractBinary(archive, bin, dest string) error {
	dir := filepath.Dir(dest)
	extracted, err := extractTarBinaries(archive, []string{bin}, dir)
	if err != nil {
		return err
	}
	if extracted[bin] != dest {
		return os.Rename(extracted[bin], dest)
	}
	return nil
}

func extractTarBinaries(archive string, bins []string, dir string) (map[string]string, error) {
	want := map[string]string{}
	for _, bin := range bins {
		want[bin] = filepath.Join(dir, bin)
	}
	found := map[string]string{}
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		// Only a regular file is extracted to our chosen filename. Archive paths
		// and symlinks never control the destination.
		base := path.Base(header.Name)
		dest, ok := want[base]
		if header.Typeflag != tar.TypeReg || !ok {
			continue
		}
		if _, dup := found[base]; dup {
			continue
		}
		if header.Size > maxExtractedBinaryBytes {
			return nil, fmt.Errorf("binary %s is too large", base)
		}
		if err = writeExtractedFile(dest, tr); err != nil {
			return nil, err
		}
		found[base] = dest
	}
	for _, bin := range bins {
		if _, ok := found[bin]; !ok {
			return nil, fmt.Errorf("binary %s missing from archive", bin)
		}
	}
	return found, nil
}

func extractZipBinaries(archive string, bins []string, dir string) (map[string]string, error) {
	want := map[string]string{}
	for _, bin := range bins {
		want[bin] = filepath.Join(dir, bin)
	}
	found := map[string]string{}
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		// Only regular files are extracted; ignore directories and symlinks.
		base := path.Base(zf.Name)
		dest, ok := want[base]
		if !zf.Mode().IsRegular() || !ok {
			continue
		}
		if _, dup := found[base]; dup {
			continue
		}
		if zf.UncompressedSize64 > maxExtractedBinaryBytes {
			return nil, fmt.Errorf("binary %s is too large", base)
		}
		rc, e := zf.Open()
		if e != nil {
			return nil, e
		}
		writeErr := writeExtractedFile(dest, rc)
		closeErr := rc.Close()
		if writeErr != nil {
			return nil, writeErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		found[base] = dest
	}
	for _, bin := range bins {
		if _, ok := found[bin]; !ok {
			return nil, fmt.Errorf("binary %s missing from archive", bin)
		}
	}
	return found, nil
}

func writeExtractedFile(dest string, r io.Reader) error {
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(r, maxExtractedBinaryBytes+1))
	closeErr := out.Close()
	if err != nil {
		os.Remove(dest)
		return err
	}
	if n > maxExtractedBinaryBytes {
		os.Remove(dest)
		return fmt.Errorf("binary exceeds %d bytes", maxExtractedBinaryBytes)
	}
	return closeErr
}

// kubectl and Helm publish their release checksums outside GitHub assets.
func stageDirectRelease(ctx context.Context, t Tool, dir string) (map[string]string, error) {
	versionURL := t.Release.VersionURL
	if versionURL == "" {
		versionURL = "https://api.github.com/repos/" + t.Release.Repo + "/releases/latest"
	}
	data, err := fetch(ctx, versionURL, 4<<20)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(string(data))
	if t.Release.VersionURL == "" {
		var rel struct {
			Tag string `json:"tag_name"`
		}
		if err = json.Unmarshal(data, &rel); err != nil {
			return nil, err
		}
		version = rel.Tag
	}
	if !regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+[a-zA-Z0-9.-]*$`).MatchString(version) {
		return nil, fmt.Errorf("invalid upstream version %q", version)
	}
	replace := strings.NewReplacer("{version}", version, "{arch}", runtime.GOARCH)
	sums, err := fetch(ctx, replace.Replace(t.Release.ChecksumURL), 1<<20)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(sums))
	if len(fields) == 0 {
		return nil, fmt.Errorf("missing checksum")
	}
	expected, err := hex.DecodeString(fields[0])
	if err != nil || len(expected) != 32 {
		return nil, fmt.Errorf("invalid checksum")
	}
	data, err = fetch(ctx, replace.Replace(t.Release.URL), 128<<20)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(data)
	if !bytes.Equal(hash[:], expected) {
		return nil, fmt.Errorf("%s: SHA-256 mismatch", t.Name)
	}
	if t.Release.Raw {
		dest := filepath.Join(dir, t.Bin)
		if err = os.WriteFile(dest, data, 0o755); err != nil {
			return nil, err
		}
		return map[string]string{t.Bin: dest}, nil
	}
	archive := filepath.Join(dir, t.Name+".tar.gz")
	if err = os.WriteFile(archive, data, 0o600); err != nil {
		return nil, err
	}
	return extractTarBinaries(archive, toolBins(t), dir)
}

func fileSHA256(path string) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// syncReleaseBinary compares staged and installed binaries by SHA-256 and
// atomically replaces dest in place only when missing or different.
func syncReleaseBinary(stagedPath, dest string) (bool, error) {
	newSum, err := fileSHA256(stagedPath)
	if err != nil {
		return false, err
	}
	if info, err := os.Lstat(dest); err == nil {
		if info.IsDir() {
			return false, fmt.Errorf("binary destination is a directory: %s", dest)
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			curSum, err := fileSHA256(dest)
			if err != nil {
				return false, err
			}
			if curSum == newSum {
				return false, nil
			}
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	src, err := os.Open(stagedPath)
	if err != nil {
		return false, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".dotfiles-bin-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	_, copyErr := io.Copy(tmp, src)
	chmodErr := tmp.Chmod(0o755)
	closeErr := tmp.Close()
	if copyErr != nil || chmodErr != nil || closeErr != nil {
		os.Remove(tmpName)
		if copyErr != nil {
			return false, copyErr
		}
		if chmodErr != nil {
			return false, chmodErr
		}
		return false, closeErr
	}
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return false, err
	}
	return true, nil
}

// syncBinaryLink ensures dest is a symlink to source, replacing atomically if needed.
func syncBinaryLink(source, dest string) (bool, error) {
	if info, err := os.Lstat(dest); err == nil {
		if info.IsDir() {
			return false, fmt.Errorf("binary alias destination is a directory: %s", dest)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			curResolved, err1 := filepath.EvalSymlinks(dest)
			wantResolved, err2 := filepath.EvalSymlinks(source)
			if err1 == nil && err2 == nil && curResolved == wantResolved {
				return false, nil
			}
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".dotfiles-link-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return false, err
	}
	if err := os.Remove(tmpName); err != nil {
		return false, err
	}
	if err := os.Symlink(source, tmpName); err != nil {
		return false, err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return false, err
	}
	return true, nil
}
