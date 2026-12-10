package main

import (
	"archive/tar"
	"compress/gzip"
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

func TestCodexDaemonVersion(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if v, err := codexDaemonVersion(home); v != "" || err != nil {
		t.Errorf("codexDaemonVersion() without a daemon = %q, %v; want \"\", nil", v, err)
	}

	current := filepath.Join(home, "packages", "app-server-daemon", "current")
	if err := os.MkdirAll(current, 0o755); err != nil {
		t.Fatal(err)
	}
	if v, err := codexDaemonVersion(home); err == nil {
		t.Errorf("codexDaemonVersion() without codex-package.json = %q, nil; want an error", v)
	}

	metadata := filepath.Join(current, "codex-package.json")
	for raw, want := range map[string]string{
		`{"layoutVersion": 1, "version": "0.175.0", "entrypoint": "bin/codex.exe"}`: "0.175.0",
		`{"layoutVersion": 1}`: "",
		`{"version": `:         "",
	} {
		if err := os.WriteFile(metadata, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		v, err := codexDaemonVersion(home)
		if want != "" && (v != want || err != nil) {
			t.Errorf("codexDaemonVersion() with %s = %q, %v; want %s", raw, v, err, want)
		}
		if want == "" && err == nil {
			t.Errorf("codexDaemonVersion() with %s = %q, nil; want an error", raw, v)
		}
	}
}

func TestInCodexPackage(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	packaged := filepath.Join(dir, "package", "bin", "codex.exe")
	legacy := filepath.Join(dir, "legacy", "codex.exe")
	for _, f := range []string{packaged, legacy, filepath.Join(dir, "package", "codex-package.json")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !inCodexPackage(packaged) {
		t.Errorf("inCodexPackage(%s) = false, want true", packaged)
	}
	if inCodexPackage(legacy) {
		t.Errorf("inCodexPackage(%s) = true, want false", legacy)
	}
	link := filepath.Join(dir, "codex.exe")
	if err := os.Symlink(packaged, link); err != nil {
		t.Logf("skipping the symlink case: %v", err)
	} else if !inCodexPackage(link) {
		t.Errorf("inCodexPackage(%s), a link to %s, = false, want true", link, packaged)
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

func TestNormalizeVersion(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":              "latest",
		"latest":        "latest",
		"0.160.1":       "0.160.1",
		"v0.160.1":      "0.160.1",
		"rust-v0.160.1": "0.160.1",
	}
	for input, want := range tests {
		if got := normalizeVersion(input); got != want {
			t.Errorf("normalizeVersion(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestValidateVersion(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"latest", "0.160.1", "0.161.0-alpha", "0.161.0-alpha.8", "0.161.0-alpha.8.1", "0.161.0-beta.2"} {
		if err := validateVersion(v); err != nil {
			t.Errorf("validateVersion(%q) = %v", v, err)
		}
	}
	for _, v := range []string{"Latest", "0.160", "0.161.0-rc.1", "0.161.0-beta.1.2", "0.160.1/../x"} {
		if err := validateVersion(v); err == nil {
			t.Errorf("validateVersion(%q) succeeded", v)
		}
	}
}

func TestSelectAssets(t *testing.T) {
	t.Parallel()

	arch := codexArches["x64"]
	digest := "sha256:" + strings.Repeat("ab", 32)
	packageAssets := []asset{
		{Name: "codex-package-x86_64-pc-windows-msvc.tar.gz", Digest: digest},
		{Name: codexChecksumAsset, Digest: digest},
		{Name: "codex-npm-win32-x64-1.2.3.tgz", Digest: digest},
	}

	sel, err := selectAssets(&codexRelease{Version: "1.2.3", Source: sourceReleases, Doc: &releaseDoc{Assets: packageAssets}}, arch)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Layout.Entrypoint != "bin/codex.exe" || sel.Checksum == nil {
		t.Fatalf("selectAssets() = %+v, want the codex package layout", sel)
	}
	if got, want := sel.Package.URL, "https://releases.openai.com/codex/releases/1.2.3/codex-package-x86_64-pc-windows-msvc.tar.gz"; got != want {
		t.Errorf("package URL = %q, want %q", got, want)
	}
	if got, want := sel.Package.FallbackURL, "https://github.com/openai/codex/releases/download/rust-v1.2.3/codex-package-x86_64-pc-windows-msvc.tar.gz"; got != want {
		t.Errorf("package fallback URL = %q, want %q", got, want)
	}

	sel, err = selectAssets(&codexRelease{Version: "1.2.3", Source: sourceGitHub, Doc: &releaseDoc{Assets: packageAssets[2:]}}, arch)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Layout.Entrypoint != "codex.exe" || sel.Checksum != nil {
		t.Fatalf("selectAssets() = %+v, want the legacy npm layout", sel)
	}
	if sel.Package.FallbackURL != "" || !strings.HasPrefix(sel.Package.URL, "https://github.com/") {
		t.Errorf("GitHub asset source = %+v, want a GitHub URL without fallback", sel.Package)
	}

	_, err = selectAssets(&codexRelease{Version: "1.2.3", Doc: &releaseDoc{Assets: []asset{{Name: codexChecksumAsset, Digest: "none"}}}}, arch)
	if err == nil {
		t.Error("selectAssets() accepted an asset without a sha256 digest")
	}
}

func TestSumsDigest(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), codexChecksumAsset)
	sums := strings.Repeat("A", 64) + "  codex-package-x86_64-pc-windows-msvc.tar.gz.sigstore\n" +
		strings.Repeat("B", 64) + "  codex-package-x86_64-pc-windows-msvc.tar.gz\r\n"
	if err := os.WriteFile(path, []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := sumsDigest(path, "codex-package-x86_64-pc-windows-msvc.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("b", 64); got != want {
		t.Errorf("sumsDigest() = %q, want %q", got, want)
	}
	if _, err := sumsDigest(path, "codex-package-aarch64-pc-windows-msvc.tar.gz"); err == nil {
		t.Error("sumsDigest() found a digest for an unlisted asset")
	}
}

func TestExtractTarGz(t *testing.T) {
	t.Parallel()

	archive := writeTarGz(t,
		"codex-package.json",
		"bin/codex.exe",
		"bin/codex-code-mode-host.exe",
		"codex-path/rg.exe",
		"codex-resources/codex-command-runner.exe",
		"codex-resources/codex-windows-sandbox-setup.exe",
		"./codex-resources/voice/bin/codex-voice-host.exe",
	)
	dir := t.TempDir()
	names, err := extractTarGz(archive, dir, codexPackageLayout.packPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bin/codex-code-mode-host.exe",
		"bin/codex.exe",
		"codex-package.json",
		"codex-path/rg.exe",
		"codex-resources/codex-command-runner.exe",
		"codex-resources/codex-windows-sandbox-setup.exe",
		"codex-resources/voice/bin/codex-voice-host.exe",
	}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("extractTarGz() = %q, want %q", names, want)
	}
	if err := codexPackageLayout.checkComplete(names); err != nil {
		t.Error(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "codex-resources", "voice", "bin", "codex-voice-host.exe"))
	if err != nil || string(raw) != "./codex-resources/voice/bin/codex-voice-host.exe" {
		t.Errorf("extracted contents = %q, %v", raw, err)
	}
}

func TestExtractTarGzLegacyNpm(t *testing.T) {
	t.Parallel()

	layout := legacyNpmLayout("x86_64-pc-windows-msvc")
	archive := writeTarGz(t,
		"package/package.json",
		"package/vendor/x86_64-pc-windows-msvc/codex/codex.exe",
		"package/vendor/x86_64-pc-windows-msvc/codex/codex-command-runner.exe",
		"package/vendor/x86_64-pc-windows-msvc/codex/codex-windows-sandbox-setup.exe",
		"package/vendor/x86_64-pc-windows-msvc/path/rg.exe",
	)
	names, err := extractTarGz(archive, t.TempDir(), layout.packPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"codex-resources/codex-command-runner.exe",
		"codex-resources/codex-windows-sandbox-setup.exe",
		"codex-resources/rg.exe",
		"codex.exe",
	}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("extractTarGz() = %q, want %q", names, want)
	}
	if err := layout.checkComplete(names); err != nil {
		t.Error(err)
	}
}

func TestExtractTarGzRejectsEscapes(t *testing.T) {
	t.Parallel()

	archive := writeTarGz(t, "../codex.exe")
	if _, err := extractTarGz(archive, t.TempDir(), codexPackageLayout.packPath); err == nil {
		t.Fatal("extractTarGz() extracted an entry outside the package")
	}
}

func TestCheckComplete(t *testing.T) {
	t.Parallel()

	err := codexPackageLayout.checkComplete([]string{"codex-package.json", "bin/codex.exe"})
	if err == nil || !strings.Contains(err.Error(), "bin/codex-code-mode-host.exe") {
		t.Errorf("checkComplete() = %v, want it to name the missing files", err)
	}
}

func TestNestedFiles(t *testing.T) {
	t.Parallel()

	got, err := nestedFiles([]string{
		"codex-resources/codex-command-runner.exe",
		"bin/codex.exe",
		"codex-package.json",
		"bin/codex-code-mode-host.exe",
	}, codexPackageLayout)
	if err != nil {
		t.Fatal(err)
	}
	want := []nestedFile{
		{RelativeFilePath: `bin\codex-code-mode-host.exe`},
		{RelativeFilePath: `bin\codex.exe`, PortableCommandAlias: "codex"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nestedFiles() = %#v, want %#v", got, want)
	}

	got, err = nestedFiles([]string{"codex-resources/rg.exe", "codex.exe"}, legacyNpmLayout("x86_64-pc-windows-msvc"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []nestedFile{{RelativeFilePath: "codex.exe", PortableCommandAlias: "codex"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("nestedFiles() legacy = %#v, want %#v", got, want)
	}
}

func TestNestedFilesRequiresAlias(t *testing.T) {
	t.Parallel()

	_, err := nestedFiles([]string{"bin/helper.exe"}, codexPackageLayout)
	if err == nil {
		t.Fatal("nestedFiles() succeeded without the entrypoint")
	}
}

func TestCodexArches(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"x64", "arm64"} {
		arch, ok := codexArches[name]
		if !ok {
			t.Fatalf("no Codex build for %s", name)
		}
		if arch.Target == "" || arch.NpmTag == "" {
			t.Errorf("%s has incomplete asset names", name)
		}
		if len(arch.Dependencies) != 2 {
			t.Errorf("%s has %d dependencies, want 2", name, len(arch.Dependencies))
		}
	}
}

// writeTarGz writes a .tar.gz whose entries each contain their own name.
func writeTarGz(t *testing.T, names ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(name)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}
