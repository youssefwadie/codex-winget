package main

import (
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		args        []string
		wantTool    string
		wantChannel string
		wantErr     bool
	}{
		{args: []string{"codex"}, wantTool: "codex", wantChannel: "stable"},
		{args: []string{"codex", "-channel", "any", "-package"}, wantTool: "codex", wantChannel: "any"},
		{args: []string{"claude"}, wantTool: "claude", wantChannel: "latest"},
		{args: []string{"claude", "-channel", "stable"}, wantTool: "claude", wantChannel: "stable"},
		{args: []string{"claude", "-channel", "any"}, wantErr: true},
		{args: []string{"codex", "-channel", "latest"}, wantErr: true},
		{args: []string{"gemini"}, wantErr: true},
		{args: []string{"-version", "1.2.3"}, wantErr: true},
		{args: []string{"codex", "extra"}, wantErr: true},
		{args: nil, wantErr: true},
	}
	for _, tt := range tests {
		got, o, err := parseArgs(tt.args, io.Discard)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseArgs(%q) error = %v, wantErr %v", tt.args, err, tt.wantErr)
			continue
		}
		if err == nil && (got.Name != tt.wantTool || o.Channel != tt.wantChannel) {
			t.Errorf("parseArgs(%q) = %s on %q, want %s on %q", tt.args, got.Name, o.Channel, tt.wantTool, tt.wantChannel)
		}
	}

	if _, _, err := parseArgs([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("parseArgs(-h) error = %v, want flag.ErrHelp", err)
	}
}

func TestDownload(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("curl.exe"); err != nil {
		t.Skip("curl.exe is not available")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/claude.exe":
			w.Write([]byte("installer"))
		case "/moved":
			http.Redirect(w, r, "/claude.exe", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	for _, p := range []string{"/claude.exe", "/moved"} {
		dest := filepath.Join(dir, "2.1.319", "claude.exe")
		if err := download(srv.URL+p, dest); err != nil {
			t.Fatalf("download(%s) = %v", p, err)
		}
		if raw, err := os.ReadFile(dest); err != nil || string(raw) != "installer" {
			t.Errorf("download(%s) wrote %q, %v", p, raw, err)
		}
	}
	if err := download(srv.URL+"/missing", filepath.Join(dir, "missing")); err == nil {
		t.Error("download() succeeded on a 404")
	}
}

func TestVerifySha256(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(path, []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := sha256File(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySha256(path, strings.ToLower(got)); err != nil {
		t.Errorf("verifySha256() with the file's own digest = %v", err)
	}
	if err := verifySha256(path, strings.Repeat("0", 64)); err == nil {
		t.Error("verifySha256() accepted a different digest")
	}
}

func TestVersionOutput(t *testing.T) {
	t.Parallel()

	for out, want := range map[string]string{
		"codex-cli 0.167.0\n":           "0.167.0",
		"codex-cli 0.161.0-alpha.8\r\n": "0.161.0-alpha.8",
		"2.1.319 (Claude Code)\n":       "2.1.319",
	} {
		if got := versionOutputRe.FindString(out); got != want {
			t.Errorf("version in %q = %q, want %q", out, got, want)
		}
	}
}

func TestCheckVersion(t *testing.T) {
	t.Parallel()

	curl, err := exec.LookPath("curl.exe")
	if err != nil {
		t.Skip("curl.exe is not available")
	}
	out, err := exec.Command(curl, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkVersion(curl, versionOutputRe.FindString(string(out))); err != nil {
		t.Errorf("checkVersion() with curl's own version = %v", err)
	}
	if err := checkVersion(curl, "0.0.0"); err == nil || !strings.Contains(err.Error(), "want version 0.0.0") {
		t.Errorf("checkVersion() with another version = %v, want a mismatch error", err)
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

func TestWriteManifestsCodex(t *testing.T) {
	t.Parallel()

	outDir := writeTestManifests(t, codexTool, build{
		Version:             "1.2.3",
		InstallerType:       "zip",
		NestedInstallerType: "portable",
		ReleaseDate:         "2026-08-28",
		Installer: installerEntry{
			Architecture:    "x64",
			InstallerUrl:    "http://127.0.0.1:8797/codex.zip",
			InstallerSha256: strings.Repeat("A", 64),
			NestedInstallerFiles: []nestedFile{{
				RelativeFilePath:     "codex.exe",
				PortableCommandAlias: "codex",
			}},
			Dependencies: []string{"Example.Dependency"},
		},
	})

	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.yaml"),
		"PackageIdentifier: OpenAI.Codex",
		"PackageVersion: '1.2.3'",
		"DefaultLocale: en-US",
	)
	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.installer.yaml"),
		"InstallerType: zip\nNestedInstallerType: portable\nCommands:\n- codex\n",
		"- Architecture: x64\n  NestedInstallerFiles:\n  - RelativeFilePath: 'codex.exe'\n    PortableCommandAlias: 'codex'\n  InstallerUrl: http://127.0.0.1:8797/codex.zip\n",
		"PackageIdentifier: Example.Dependency",
	)
	assertFileContains(t, filepath.Join(outDir, "OpenAI.Codex.locale.en-US.yaml"),
		"PackageLocale: en-US",
		"PackageName: 'Codex CLI'",
	)
}

func TestWriteManifestsClaude(t *testing.T) {
	t.Parallel()

	outDir := writeTestManifests(t, claudeTool, build{
		Version:       "2.1.319",
		InstallerType: "portable",
		ReleaseDate:   "2026-11-05",
		Installer: installerEntry{
			Architecture:    "x64",
			InstallerUrl:    "https://downloads.claude.ai/claude-code-releases/2.1.319/win32-x64/claude.exe",
			InstallerSha256: strings.Repeat("B", 64),
		},
		ReleaseNotes:    "- Added a\n- Fixed b",
		ReleaseNotesUrl: "https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md#21319",
	})

	assertFileContains(t, filepath.Join(outDir, "Anthropic.ClaudeCode.yaml"),
		"PackageIdentifier: Anthropic.ClaudeCode",
		"PackageVersion: '2.1.319'",
	)
	installer := filepath.Join(outDir, "Anthropic.ClaudeCode.installer.yaml")
	assertFileContains(t, installer,
		"InstallerType: portable\nCommands:\n- claude\nReleaseDate: 2026-11-05\n",
		"- Architecture: x64\n  InstallerUrl: https://downloads.claude.ai/claude-code-releases/2.1.319/win32-x64/claude.exe\n  InstallerSha256: "+strings.Repeat("B", 64)+"\nManifestType: installer\n",
	)
	assertFileLacks(t, installer, "Nested", "Dependencies")
	assertFileContains(t, filepath.Join(outDir, "Anthropic.ClaudeCode.locale.en-US.yaml"),
		"PackageName: 'Claude Code'",
		"ReleaseNotes: |-\n  - Added a\n  - Fixed b\n",
		"ReleaseNotesUrl: https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md#21319",
	)
}

func writeTestManifests(t *testing.T, tl tool, b build) string {
	t.Helper()
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	data := manifestData{
		PackageIdentifier: tl.Identifier,
		Command:           tl.Command,
		ManifestVersion:   manifestVersion,
		DefaultLocale:     defaultLocale,
		build:             b,
	}
	outDir := t.TempDir()
	if err := writeManifests(repoRoot, tl.Name, outDir, data); err != nil {
		t.Fatal(err)
	}
	return outDir
}

func assertFileContains(t *testing.T, path string, values ...string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if !strings.Contains(string(raw), value) {
			t.Errorf("%s does not contain %q:\n%s", filepath.Base(path), value, raw)
		}
	}
}

func assertFileLacks(t *testing.T, path string, values ...string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if strings.Contains(string(raw), value) {
			t.Errorf("%s contains %q:\n%s", filepath.Base(path), value, raw)
		}
	}
}
