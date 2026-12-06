//go:build linux

package slicer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// unpacked lays out an unpacked Creality Print AppImage and returns its root.
func unpacked(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "squashfs-root")
	writeFile(t, filepath.Join(root, "AppRun"), "#!/bin/sh\n")
	writeFile(t, filepath.Join(root, "bin", "CrealityPrint"), "\x7fELF...junk...Creality_Print V7.3.1.6378 Release...")
	writeFile(t, filepath.Join(root, "resources", "profiles", "Creality.json"), `{"name":"Creality","version":"26.11.03.15"}`)
	return root
}

func TestLinuxLocateAppImages(t *testing.T) {
	home := t.TempDir()
	want := []string{
		filepath.Join(home, "AppImages", "crealityprint.appimage"),
		filepath.Join(home, "Applications", "creality", "CrealityPrint-V7.3.1-x86_64.AppImage"),
	}
	for _, p := range want {
		writeFile(t, p, "x")
	}
	writeFile(t, filepath.Join(home, "AppImages", "OrcaSlicer.AppImage"), "x")
	writeFile(t, filepath.Join(home, "AppImages", "crealityprint.desktop"), "x")
	got := locateAppImages(Platform{FS: osFS{}}, func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	})
	var exes []string
	for _, c := range got {
		exes = append(exes, c.exe)
	}
	if strings.Join(exes, "|") != strings.Join(want, "|") {
		t.Errorf("got %v, want %v", exes, want)
	}
}

func TestLinuxUnpackedInstallAndVersion(t *testing.T) {
	root := unpacked(t)
	for _, exe := range []string{filepath.Join(root, "AppRun"), filepath.Join(root, "bin", "CrealityPrint")} {
		dir, err := unpackInstall(exe)
		if err != nil || dir != root {
			t.Errorf("unpackInstall(%s) = %q, %v; want %q", exe, dir, err, root)
		}
		v, err := linuxFileVersion{}.FileVersion(exe)
		if err != nil || v != "7.3.1.6378" {
			t.Errorf("FileVersion(%s) = %q, %v", exe, v, err)
		}
	}
}

func TestLinuxUnpackRefusesOtherPrograms(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "tool")
	writeFile(t, exe, "#!/bin/sh\n")
	if _, err := unpackInstall(exe); err == nil {
		t.Error("a program without resources was accepted")
	}
}

func TestLinuxAppImageNotUnpackedUnderTest(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "crealityprint.appimage")
	writeFile(t, exe, "\x7fELF\x02\x01\x01\x00AI\x02rest")
	if !isAppImage(exe) {
		t.Fatal("AppImage mark not recognised")
	}
	if _, err := unpackInstall(exe); err == nil || !strings.Contains(err.Error(), "under test") {
		t.Errorf("err = %v, want a refusal under test", err)
	}
}

func TestScanProgramVersionAcrossBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CrealityPrint")
	marker := "Creality_Print V7.3.2.7001"
	writeFile(t, path, strings.Repeat("x", (1<<20)-10)+marker+"tail")
	if v, err := scanProgramVersion(path); err != nil || v != "7.3.2.7001" {
		t.Errorf("got %q, %v", v, err)
	}
	writeFile(t, path, "no version here")
	if _, err := scanProgramVersion(path); err == nil {
		t.Error("a file without a version string was accepted")
	}
}

func TestLinuxDetectUnpackedInstall(t *testing.T) {
	root := unpacked(t)
	config := t.TempDir()
	data := filepath.Join(config, "Creality", "Creality Print", "7.3")
	writeFile(t, filepath.Join(data, "system", "Creality.json"), `{"name":"Creality","version":"26.10.01.01"}`)
	p := osPlatform()
	p.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return config
		}
		return ""
	}
	in, err := Detect(context.Background(), Options{Cmd: filepath.Join(root, "AppRun"), Platform: &p})
	if err != nil {
		t.Fatal(err)
	}
	if !in.Found || !in.Supported || in.Version != "7.3.1" || in.Build != "6378" || in.Dialect != "v73" ||
		in.Dir != root || in.DataDir != data || in.ProfileVersion != "26.11.03.15" {
		t.Errorf("%+v", in)
	}
}
