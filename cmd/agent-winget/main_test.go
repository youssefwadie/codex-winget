package main

import (
	"errors"
	"flag"
	"io"
	"os"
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

	data := manifestData{
		PackageIdentifier:   codexTool.Identifier,
		PackageVersion:      "1.2.3",
		ManifestVersion:     manifestVersion,
		DefaultLocale:       defaultLocale,
		InstallerType:       "zip",
		NestedInstallerType: "portable",
		Command:             codexTool.Command,
		ReleaseDate:         "2026-08-28",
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
	outDir := writeTestManifests(t, codexTool, data)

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

	data := manifestData{
		PackageIdentifier: claudeTool.Identifier,
		PackageVersion:    "2.1.319",
		ManifestVersion:   manifestVersion,
		DefaultLocale:     defaultLocale,
		InstallerType:     "portable",
		Command:           claudeTool.Command,
		ReleaseDate:       "2026-11-05",
		Installers: []installerEntry{{
			Architecture:    "x64",
			InstallerUrl:    "https://downloads.claude.ai/claude-code-releases/2.1.319/win32-x64/claude.exe",
			InstallerSha256: strings.Repeat("B", 64),
		}},
		ReleaseNotes:    "- Added a\n- Fixed b",
		ReleaseNotesUrl: "https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md#21319",
	}
	outDir := writeTestManifests(t, claudeTool, data)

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

func writeTestManifests(t *testing.T, tl tool, data manifestData) string {
	t.Helper()
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatal(err)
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
