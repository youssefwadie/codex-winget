package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestVersionFromTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tag     string
		want    string
		wantErr bool
	}{
		{name: "codex tag", tag: "rust-v0.150.1", want: "0.150.1"},
		{name: "empty version", tag: "rust-v", wantErr: true},
		{name: "nonmatching tag", tag: "v0.150.1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := versionFromTag(tt.tag)
			if (err != nil) != tt.wantErr {
				t.Fatalf("versionFromTag() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("versionFromTag() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		a, b string
		want int
	}{
		{a: "0.150.1", b: "0.150.0", want: 1},
		{a: "0.150.1", b: "0.150.1", want: 0},
		{a: "0.151.0-alpha.8", b: "0.150.1", want: 1},
		{a: "0.151.0-alpha.8", b: "0.151.0", want: -1},
		{a: "0.151.0-alpha.10", b: "0.151.0-alpha.8", want: 1},
		{a: "1.2", b: "1.2.0", want: 0},
	}

	for _, tt := range tests {
		if got := compareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestNestedFiles(t *testing.T) {
	t.Parallel()

	arch := ArchSpec{
		Target: "x86_64-pc-windows-msvc",
	}
	got, err := nestedFiles([]string{
		"codex-windows-sandbox-setup.exe",
		"codex-x86_64-pc-windows-msvc.exe",
		"codex-code-mode-host.exe",
	}, arch)
	if err != nil {
		t.Fatal(err)
	}
	want := []nestedFile{
		{RelativeFilePath: "codex-code-mode-host.exe"},
		{RelativeFilePath: "codex-windows-sandbox-setup.exe"},
		{RelativeFilePath: "codex-x86_64-pc-windows-msvc.exe", PortableCommandAlias: "codex"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nestedFiles() = %#v, want %#v", got, want)
	}
}

func TestNestedFilesRequiresAlias(t *testing.T) {
	t.Parallel()

	_, err := nestedFiles([]string{"helper.exe"}, ArchSpec{Target: "x86_64-pc-windows-msvc"})
	if err == nil {
		t.Fatal("nestedFiles() succeeded without an alias match")
	}
}

func TestYAMLScalar(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"codex":        "'codex'",
		"OpenAI, Inc.": "'OpenAI, Inc.'",
		"true":         "'true'",
		"a: b":         "'a: b'",
		"it's":         "'it''s'",
		"":             "''",
	}
	for input, want := range tests {
		if got := yamlScalar(input); got != want {
			t.Errorf("yamlScalar(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCleanNotes(t *testing.T) {
	t.Parallel()

	if got, want := cleanNotes("one  \r\n\ttwo\r\n", 0), "one\n    two"; got != want {
		t.Errorf("cleanNotes() = %q, want %q", got, want)
	}
	if got, want := cleanNotes("first line\nsecond line\nthird line", 23), "first line\nsecond line\n\n(release notes truncated)"; got != want {
		t.Errorf("cleanNotes() truncated = %q, want %q", got, want)
	}
}

func TestManifestDir(t *testing.T) {
	t.Parallel()

	got := manifestDir("manifests", "OpenAI.Codex", "0.150.1")
	want := filepath.Join("manifests", "o", "OpenAI", "Codex", "0.150.1")
	if got != want {
		t.Errorf("manifestDir() = %q, want %q", got, want)
	}
}

func TestWriteManifests(t *testing.T) {
	t.Parallel()

	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	data := manifestData{
		PackageIdentifier: packageIdentifier,
		PackageVersion:    "1.2.3",
		ManifestVersion:   manifestVersion,
		DefaultLocale:     defaultLocale,
		ReleaseDate:       "2026-08-28",
		Installers: []installerEntry{{
			Architecture:    "x64",
			InstallerUrl:    "http://127.0.0.1:8797/codex.zip",
			InstallerSha256: strings.Repeat("A", 64),
			NestedInstallerFiles: []nestedFile{{
				RelativeFilePath:     "codex.exe",
				PortableCommandAlias: "codex",
			}},
			Dependencies: []string{"Example.Dependency"},
		}},
	}
	outDir := t.TempDir()
	if err := writeManifests(repoRoot, outDir, data); err != nil {
		t.Fatal(err)
	}

	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.yaml"),
		"PackageIdentifier: OpenAI.Codex",
		"PackageVersion: '1.2.3'",
		"DefaultLocale: en-US",
	)
	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.installer.yaml"),
		"InstallerType: zip",
		"NestedInstallerType: portable",
		"PortableCommandAlias: 'codex'",
		"PackageIdentifier: Example.Dependency",
	)
	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.locale.en-US.yaml"),
		"PackageLocale: en-US",
		"PackageName: 'Codex CLI'",
	)
}

func TestHostArchitecture(t *testing.T) {
	t.Parallel()

	arch, ok := hostArch()
	if !ok {
		t.Skip("test host architecture is unsupported")
	}
	if arch.installerAsset() == "" || arch.installerEntry() == "" || arch.codeModeAsset() == "" {
		t.Fatal("host architecture has incomplete asset names")
	}
	if len(arch.Dependencies) != 2 {
		t.Errorf("host architecture has %d dependencies, want 2", len(arch.Dependencies))
	}
}

func assertFileContains(t *testing.T, path string, values ...string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if !strings.Contains(string(raw), value) {
			t.Errorf("%s does not contain %q", filepath.Base(path), value)
		}
	}
}
