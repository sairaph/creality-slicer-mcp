//go:build linux

package slicer

// Linux support: Creality Print ships for Linux as an AppImage. The program is
// run as is (the AppImage, or the AppRun of an unpacked one), and the parts of
// the install the tools read (resources/profiles, resources/i18n and the
// version string in bin/CrealityPrint) are unpacked once per AppImage into
// <cache>/appimage/<key>, which then stands for the install folder.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/sairaph/creality-slicer-mcp/internal/domain"
)

func osPlatform() Platform {
	return Platform{
		Supported:   true,
		FileVersion: linuxFileVersion{},
		Processes:   linuxProcesses{},
		FS:          osFS{},
		Getenv:      os.Getenv,
		Locate:      locateAppImages,
		Unpack:      unpackInstall,
		AppDataRoot: linuxConfigRoot,
	}
}

// linuxConfigRoot is $XDG_CONFIG_HOME, or ~/.config: Creality Print keeps
// Creality/Creality Print/<version> there.
func linuxConfigRoot(getenv func(string) string) string {
	if v := getenv("XDG_CONFIG_HOME"); v != "" && filepath.IsAbs(v) {
		return v
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".config")
	}
	return ""
}

// locateAppImages looks for a Creality Print AppImage in the folders AppImages
// are usually kept in (the AppImageLauncher folder ~/AppImages, ~/Applications,
// ~/.local/bin, ~/Downloads, /opt).
func locateAppImages(p Platform, getenv func(string) string) []candidate {
	var dirs []string
	if h := getenv("HOME"); h != "" {
		for _, d := range []string{"AppImages", "Applications", ".local/bin", "Downloads"} {
			dirs = append(dirs, filepath.Join(h, d))
		}
	}
	dirs = append(dirs, "/opt")
	var out []candidate
	seen := map[string]bool{}
	for _, dir := range dirs {
		matches := append(p.FS.Glob(filepath.Join(dir, "*")), p.FS.Glob(filepath.Join(dir, "*", "*"))...)
		for _, path := range matches {
			name := strings.ToLower(filepath.Base(path))
			if !strings.HasSuffix(name, ".appimage") || !strings.Contains(name, "creality") || !strings.Contains(name, "print") {
				continue
			}
			if seen[path] || !p.FS.IsFile(path) {
				continue
			}
			seen[path] = true
			out = append(out, candidate{dir: filepath.Dir(path), exe: path})
		}
	}
	return out
}

// isAppImage reports whether path is a type 2 AppImage: an ELF file with the
// "AI\x02" mark at offset 8.
func isAppImage(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 11)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return bytes.Equal(head[:4], []byte("\x7fELF")) && bytes.Equal(head[8:11], []byte("AI\x02"))
}

// unpackInstall returns the folder holding resources/ for exe: the AppImage's
// unpacked cache, or for an unpacked AppImage (its AppRun, or bin/CrealityPrint)
// the folder it lives in.
func unpackInstall(exe string) (string, error) {
	if isAppImage(exe) {
		return unpackAppImage(exe)
	}
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == "bin" {
		dir = filepath.Dir(dir)
	}
	if st, err := os.Stat(filepath.Join(dir, "resources")); err != nil || !st.IsDir() {
		return "", fmt.Errorf("it is not an AppImage and %s has no resources folder", dir)
	}
	return dir, nil
}

// appImageVersionFile holds "<major>.<minor>.<patch>.<build>" in an unpacked
// cache folder.
const appImageVersionFile = "version.txt"

// appImageKey names the cache folder of one AppImage file: its path, size and
// modification time, so a replaced AppImage is unpacked again.
func appImageKey(exe string) (string, error) {
	st, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs + "\x00" + strconv.FormatInt(st.Size(), 10) + "\x00" + strconv.FormatInt(st.ModTime().UnixNano(), 10)))
	return hex.EncodeToString(sum[:8]), nil
}

func appImageCacheRoot() (string, error) {
	c, err := domain.CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(c, "appimage"), nil
}

// appImagePatterns are the parts of the AppImage the tools read.
var appImagePatterns = []string{"resources/profiles/*", "resources/i18n/*", "bin/CrealityPrint"}

// unpackTimeout bounds one --appimage-extract run.
const unpackTimeout = 3 * time.Minute

// unpackAppImage unpacks the parts of exe the tools read into
// <cache>/appimage/<key> once, under a lock so parallel servers do it once,
// and removes the caches of AppImages that were replaced.
func unpackAppImage(exe string) (string, error) {
	key, err := appImageKey(exe)
	if err != nil {
		return "", err
	}
	root, err := appImageCacheRoot()
	if err != nil {
		return "", err
	}
	dst := filepath.Join(root, key)
	if (osFS{}).IsFile(filepath.Join(dst, appImageVersionFile)) {
		return dst, nil
	}
	if testing.Testing() {
		return "", fmt.Errorf("refusing to unpack %q under test", exe)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	lock := flock.New(filepath.Join(root, ".lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*unpackTimeout)
	defer cancel()
	if ok, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil || !ok {
		return "", fmt.Errorf("the AppImage cache is locked by another server: %v", err)
	}
	defer lock.Unlock()
	if (osFS{}).IsFile(filepath.Join(dst, appImageVersionFile)) {
		return dst, nil
	}
	tmp, err := os.MkdirTemp(root, ".unpack-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for _, pattern := range appImagePatterns {
		ctx, cancel := context.WithTimeout(context.Background(), unpackTimeout)
		cmd := exec.CommandContext(ctx, exe, "--appimage-extract", pattern)
		cmd.Dir = tmp
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			return "", fmt.Errorf("unpacking %s failed: %v: %s", pattern, err, lastLine(out))
		}
	}
	src := filepath.Join(tmp, "squashfs-root")
	bin := filepath.Join(src, "bin", "CrealityPrint")
	version, err := scanProgramVersion(bin)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(src, "bin")); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(src, appImageVersionFile), []byte(version+"\n"), 0o644); err != nil {
		return "", err
	}
	_ = os.RemoveAll(dst)
	if err := os.Rename(src, dst); err != nil {
		return "", err
	}
	// Caches of AppImages that were replaced or moved are no longer read.
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() && e.Name() != key && !strings.HasPrefix(e.Name(), ".") {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
	return dst, nil
}

func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return lines[len(lines)-1]
}

// programVersionRE finds the version string the program reports in its
// G-code header, "Creality_Print V7.3.1.6378".
var programVersionRE = regexp.MustCompile(`Creality_Print V(\d+\.\d+\.\d+\.\d+)`)

// scanProgramVersion reads the program file in blocks for its version string.
func scanProgramVersion(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	const block, keep = 1 << 20, 64
	buf := make([]byte, block+keep)
	tail := 0
	for {
		n, err := f.Read(buf[tail:])
		if n > 0 {
			data := buf[:tail+n]
			if m := programVersionRE.FindSubmatch(data); m != nil {
				return string(m[1]), nil
			}
			tail = min(keep, len(data))
			copy(buf, data[len(data)-tail:])
		}
		if err == io.EOF {
			return "", fmt.Errorf("%s holds no Creality_Print version string", path)
		}
		if err != nil {
			return "", err
		}
	}
}

// linuxFileVersion reads "<major>.<minor>.<patch>.<build>": for an AppImage
// from its unpacked cache, otherwise from bin/CrealityPrint beside the program.
type linuxFileVersion struct{}

func (linuxFileVersion) FileVersion(exe string) (string, error) {
	if isAppImage(exe) {
		key, err := appImageKey(exe)
		if err != nil {
			return "", err
		}
		root, err := appImageCacheRoot()
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(filepath.Join(root, key, appImageVersionFile))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	dir, err := unpackInstall(exe)
	if err != nil {
		return "", err
	}
	return scanProgramVersion(filepath.Join(dir, "bin", "CrealityPrint"))
}

// linuxProcesses lists processes by the name in /proc/<pid>/comm. The Windows
// image name "CrealityPrint.exe" is matched as "CrealityPrint".
type linuxProcesses struct{}

func (linuxProcesses) PIDsByName(name string) ([]int, error) {
	want := strings.TrimSuffix(name, ".exe")
	if len(want) > 15 {
		want = want[:15] // the kernel keeps 15 bytes of the name
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err == nil && strings.TrimSpace(string(comm)) == want {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
