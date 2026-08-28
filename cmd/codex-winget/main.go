// Command codex-winget builds and locally installs a WinGet package for Codex.
package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"
)

const (
	repoMarker            = "go.mod"
	packageIdentifier     = "OpenAI.Codex"
	manifestVersion       = "1.12.0"
	defaultLocale         = "en-US"
	githubOwner           = "openai"
	githubRepo            = "codex"
	tagPrefix             = "rust-v"
	metadataLatestURL     = "https://releases.openai.com/codex/channels/latest"
	metadataVersionURL    = "https://releases.openai.com/codex/releases/%s/release.json"
	releaseNotesMaxLength = 9800
)

type ArchSpec struct {
	Architecture string
	Target       string
	Dependencies []string
}

func (a ArchSpec) installerAsset() string {
	return "codex-" + a.Target + ".exe.zip"
}

func (a ArchSpec) installerEntry() string {
	return strings.TrimSuffix(a.installerAsset(), ".zip")
}

func (a ArchSpec) codeModeAsset() string {
	return "codex-code-mode-host-" + a.Target + ".exe.zip"
}

type archiveSource struct {
	Asset  string
	Entry  string
	PackAs string
}

type releaseDoc struct {
	TagName     string  `json:"tag_name"`
	PublishedAt string  `json:"published_at"`
	Body        string  `json:"body"`
	Assets      []asset `json:"assets"`
}

type asset struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

func (r *releaseDoc) findAsset(name string) (*asset, bool) {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i], true
		}
	}
	return nil, false
}

type manifestData struct {
	PackageIdentifier string
	PackageVersion    string
	ManifestVersion   string
	DefaultLocale     string

	ReleaseDate     string
	Installers      []installerEntry
	ReleaseNotes    string
	ReleaseNotesUrl string
}

type installerEntry struct {
	Architecture         string
	InstallerUrl         string
	InstallerSha256      string
	NestedInstallerFiles []nestedFile
	Dependencies         []string
}

type nestedFile struct {
	RelativeFilePath     string
	PortableCommandAlias string
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

func main() {
	var (
		version    = flag.String("version", "latest", "Codex version to build, or 'latest'")
		channel    = flag.String("channel", "stable", "'stable' skips prereleases; 'any' takes the newest release of any kind")
		outRoot    = flag.String("out", "", "manifest output root (default <repo>/manifests)")
		pkgOnly    = flag.Bool("package", false, "build and validate the package without installing it")
		noValidate = flag.Bool("no-validate", false, "skip 'winget validate'")
		port       = flag.Int("port", 8797, "loopback port winget downloads the archive from")
		force      = flag.Bool("force", false, "rebuild the archive even if this version was already built")
	)
	flag.Usage = usage
	flag.Parse()

	if err := run(*version, *channel, *outRoot, *pkgOnly, *noValidate, *force, *port); err != nil {
		fmt.Fprintf(os.Stderr, "\nerror: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(flag.CommandLine.Output(), `codex-winget - build a WinGet package for the OpenAI Codex CLI and install it locally

usage:
  codex-winget [flags]

  codex-winget                       build the latest stable release and install it
  codex-winget -package              build and validate it, without installing
  codex-winget -channel any          use the newest release, prereleases included
  codex-winget -version 0.149.0      pin a specific version

flags:
`)
	flag.PrintDefaults()
}

func run(version, channel, outRoot string, pkgOnly, noValidate, force bool, port int) error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	if outRoot == "" {
		outRoot = filepath.Join(repoRoot, "manifests")
	}

	step(packageIdentifier)

	resolved, err := resolveVersion(version, channel)
	if err != nil {
		return err
	}
	tag := tagPrefix + resolved
	info("version %s (tag %s)", resolved, tag)

	arch, ok := hostArch()
	if !ok {
		return fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}

	pkg, err := buildPackage(repoRoot, arch, resolved, tag, force)
	if err != nil {
		return err
	}
	pkg.URL = fmt.Sprintf("http://127.0.0.1:%d/%s", port, arch.installerAsset())

	outDir := manifestDir(outRoot, packageIdentifier, resolved)
	if err := generate(repoRoot, arch, resolved, tag, outDir, pkg); err != nil {
		return err
	}

	if !noValidate {
		step("Validating")
		if err := runCmd("winget", "validate", "--manifest", outDir); err != nil {
			return fmt.Errorf("validation failed: %w", err)
		}
	}

	if pkgOnly {
		fmt.Printf("\nBuilt, not installed. Install it with:\n  go run ./cmd/codex-winget -version %s\n", resolved)
		return nil
	}

	stop, err := serveLoopback(filepath.Dir(pkg.Path), port)
	if err != nil {
		return err
	}
	defer stop()

	step("Installing from %s", pkg.URL)
	if err := runCmd("winget", "install", "--manifest", outDir,
		"--accept-package-agreements", "--accept-source-agreements"); err != nil {
		return fmt.Errorf("install failed: %w", err)
	}
	step("Installed %s %s", packageIdentifier, resolved)
	return nil
}

func generate(repoRoot string, arch ArchSpec, resolved, tag, outDir string, pkg localPackage) error {
	releaseDate, releaseNotes := "", ""
	if ghRelease, ghErr := fetchGitHubRelease(tag); ghErr != nil {
		info("release date and notes unavailable (%v); continuing without them", ghErr)
	} else {
		releaseDate = isoDate(ghRelease.PublishedAt)
		releaseNotes = cleanNotes(ghRelease.Body, releaseNotesMaxLength)
	}

	data := manifestData{
		PackageIdentifier: packageIdentifier,
		PackageVersion:    resolved,
		ManifestVersion:   manifestVersion,
		DefaultLocale:     defaultLocale,
		ReleaseDate:       releaseDate,
		Installers: []installerEntry{{
			Architecture:         arch.Architecture,
			InstallerUrl:         pkg.URL,
			InstallerSha256:      pkg.Sha256,
			NestedInstallerFiles: pkg.Nested,
			Dependencies:         arch.Dependencies,
		}},
		ReleaseNotes:    releaseNotes,
		ReleaseNotesUrl: fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", githubOwner, githubRepo, tag),
	}

	step("Writing manifests to %s", rel(repoRoot, outDir))
	return writeManifests(repoRoot, outDir, data)
}

func writeManifests(repoRoot, outDir string, data manifestData) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	files := []struct{ tmpl, name string }{
		{"version.yaml.tmpl", packageIdentifier + ".yaml"},
		{"installer.yaml.tmpl", packageIdentifier + ".installer.yaml"},
		{"locale.yaml.tmpl", packageIdentifier + ".locale." + defaultLocale + ".yaml"},
	}
	for _, f := range files {
		out, err := render(filepath.Join(repoRoot, "templates", f.tmpl), data)
		if err != nil {
			return fmt.Errorf("%s: %w", f.tmpl, err)
		}
		if err := os.WriteFile(filepath.Join(outDir, f.name), []byte(out), 0o644); err != nil {
			return err
		}
		info("%s (%d bytes)", f.name, len(out))
	}
	return nil
}

func resolveVersion(want, channel string) (string, error) {
	if want != "" && want != "latest" {
		return strings.TrimPrefix(strings.TrimPrefix(want, "rust-v"), "v"), nil
	}

	stableOnly := channel != "any"

	if stableOnly {
		var doc releaseDoc
		if err := getJSON(metadataLatestURL, &doc); err == nil && doc.TagName != "" {
			if v, err := versionFromTag(doc.TagName); err == nil {
				return v, checkStable(v)
			}
		}
		info("vendor metadata unavailable; falling back to the GitHub API")
	}

	if stableOnly {
		var doc releaseDoc
		url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", githubOwner, githubRepo)
		if err := getJSON(url, &doc); err != nil {
			return "", fmt.Errorf("resolving latest stable release: %w", err)
		}
		v, err := versionFromTag(doc.TagName)
		if err != nil {
			return "", err
		}
		return v, checkStable(v)
	}

	var docs []releaseDoc
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=100", githubOwner, githubRepo)
	if err := getJSON(url, &docs); err != nil {
		return "", fmt.Errorf("listing releases: %w", err)
	}
	versions := make([]string, 0, len(docs))
	for _, d := range docs {
		if v, err := versionFromTag(d.TagName); err == nil {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		return "", errors.New("no releases matched the configured tag pattern")
	}
	sort.Slice(versions, func(i, j int) bool { return compareVersions(versions[i], versions[j]) < 0 })
	return versions[len(versions)-1], nil
}

var stableVersionRe = regexp.MustCompile(`^[0-9]+[.][0-9]+[.][0-9]+$`)

func checkStable(v string) error {
	if !stableVersionRe.MatchString(v) {
		return fmt.Errorf("resolved %q is not a stable version; pass -channel any to accept prereleases", v)
	}
	return nil
}

func versionFromTag(tag string) (string, error) {
	version, ok := strings.CutPrefix(tag, tagPrefix)
	if !ok || version == "" {
		return "", fmt.Errorf("tag %q does not start with %q", tag, tagPrefix)
	}
	return version, nil
}

var numRe = regexp.MustCompile(`^[0-9]+$`)

func compareVersions(a, b string) int {
	aCore, aPre, _ := strings.Cut(a, "-")
	bCore, bPre, _ := strings.Cut(b, "-")
	for i := 0; i < 3; i++ {
		if c := sign(nthNum(aCore, i) - nthNum(bCore, i)); c != 0 {
			return c
		}
	}
	switch {
	case aPre == "" && bPre == "":
		return 0
	case aPre == "":
		return 1
	case bPre == "":
		return -1
	}
	ap, bp := strings.Split(aPre, "."), strings.Split(bPre, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] == bp[i] {
			continue
		}
		if numRe.MatchString(ap[i]) && numRe.MatchString(bp[i]) {
			ai, _ := strconv.Atoi(ap[i])
			bi, _ := strconv.Atoi(bp[i])
			return sign(ai - bi)
		}
		return strings.Compare(ap[i], bp[i])
	}
	return sign(len(ap) - len(bp))
}

func nthNum(v string, i int) int {
	parts := strings.Split(v, ".")
	if i >= len(parts) {
		return 0
	}
	n, _ := strconv.Atoi(parts[i])
	return n
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func fetchReleaseMetadata(version, tag string) (*releaseDoc, error) {
	var doc releaseDoc
	if err := getJSON(fmt.Sprintf(metadataVersionURL, version), &doc); err == nil && len(doc.Assets) > 0 {
		info("metadata from releases.openai.com (%d assets)", len(doc.Assets))
		return &doc, nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", githubOwner, githubRepo, tag)
	if err := getJSON(url, &doc); err != nil {
		return nil, fmt.Errorf("fetching release metadata for %s: %w", tag, err)
	}
	info("metadata from the GitHub API (%d assets)", len(doc.Assets))
	return &doc, nil
}

func fetchGitHubRelease(tag string) (*releaseDoc, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", githubOwner, githubRepo, tag)
	var doc releaseDoc
	if err := getJSON(url, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

var downloadClient = &http.Client{Timeout: 300 * time.Second}

var digestRe = regexp.MustCompile(`^sha256:([0-9a-fA-F]{64})$`)

type localPackage struct {
	Path   string
	URL    string
	Sha256 string
	Nested []nestedFile
}

func buildPackage(repoRoot string, arch ArchSpec, version, tag string, force bool) (localPackage, error) {
	distDir := filepath.Join(repoRoot, "dist", version)
	dest := filepath.Join(distDir, arch.installerAsset())

	pkg, err := existingPackage(dest, arch, force)
	if err != nil {
		return localPackage{}, err
	}
	if pkg.Path == "" {
		meta, err := fetchReleaseMetadata(version, tag)
		if err != nil {
			return localPackage{}, err
		}
		step("Building the %s archive", arch.Architecture)
		if pkg, err = repack(arch, tag, meta, distDir); err != nil {
			return localPackage{}, err
		}
	} else {
		step("Reusing the archive in %s", rel(repoRoot, distDir))
	}
	info("%s  sha256 %s  %d files", rel(repoRoot, pkg.Path), pkg.Sha256[:16]+"...", len(pkg.Nested))
	return pkg, nil
}

func existingPackage(path string, arch ArchSpec, force bool) (localPackage, error) {
	if force {
		return localPackage{}, nil
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return localPackage{}, nil
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if !f.FileInfo().IsDir() {
			names = append(names, f.Name)
		}
	}
	zr.Close()

	nested, err := nestedFiles(names, arch)
	if err != nil {
		return localPackage{}, nil
	}
	sum, err := sha256File(path)
	if err != nil {
		return localPackage{}, err
	}
	return localPackage{Path: path, Sha256: sum, Nested: nested}, nil
}

func repack(arch ArchSpec, tag string, meta *releaseDoc, destDir string) (localPackage, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return localPackage{}, err
	}

	sources := []archiveSource{
		{Asset: arch.installerAsset()},
		{
			Asset:  arch.codeModeAsset(),
			Entry:  strings.TrimSuffix(arch.codeModeAsset(), ".zip"),
			PackAs: "codex-code-mode-host.exe",
		},
	}
	archives := make([]*zip.ReadCloser, 0, len(sources))
	defer func() {
		for _, a := range archives {
			a.Close()
		}
	}()

	dest := filepath.Join(destDir, arch.installerAsset())
	out, err := os.Create(dest)
	if err != nil {
		return localPackage{}, err
	}
	defer out.Close()
	zw := zip.NewWriter(out)

	names := make([]string, 0, 8)
	for _, src := range sources {
		local, err := fetchAsset(src.Asset, tag, meta)
		if err != nil {
			return localPackage{}, err
		}
		defer os.Remove(local)

		zr, err := zip.OpenReader(local)
		if err != nil {
			return localPackage{}, fmt.Errorf("%s: %w", src.Asset, err)
		}
		archives = append(archives, zr)

		added, err := copyEntries(zw, zr, src)
		if err != nil {
			return localPackage{}, fmt.Errorf("%s: %w", src.Asset, err)
		}
		names = append(names, added...)
	}
	if err := zw.Close(); err != nil {
		return localPackage{}, err
	}
	if err := out.Close(); err != nil {
		return localPackage{}, err
	}

	sum, err := sha256File(dest)
	if err != nil {
		return localPackage{}, err
	}
	nested, err := nestedFiles(names, arch)
	if err != nil {
		return localPackage{}, err
	}
	return localPackage{Path: dest, Sha256: sum, Nested: nested}, nil
}

func copyEntries(zw *zip.Writer, zr *zip.ReadCloser, src archiveSource) ([]string, error) {
	if src.Entry == "" {
		names := make([]string, 0, len(zr.File))
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if err := zw.Copy(f); err != nil {
				return nil, err
			}
			names = append(names, f.Name)
		}
		if len(names) == 0 {
			return nil, errors.New("archive contains no files")
		}
		return names, nil
	}

	for _, f := range zr.File {
		if f.FileInfo().IsDir() || path.Base(f.Name) != src.Entry {
			continue
		}
		header := f.FileHeader
		header.Name = src.PackAs
		dst, err := zw.CreateRaw(&header)
		if err != nil {
			return nil, err
		}
		raw, err := f.OpenRaw()
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(dst, raw); err != nil {
			return nil, err
		}
		return []string{src.PackAs}, nil
	}
	return nil, fmt.Errorf("no entry matched %q", src.Entry)
}

func nestedFiles(names []string, arch ArchSpec) ([]nestedFile, error) {
	sort.Strings(names)
	nested := make([]nestedFile, 0, len(names))
	aliased := false
	for _, n := range names {
		nf := nestedFile{RelativeFilePath: n}
		if n == arch.installerEntry() {
			nf.PortableCommandAlias = "codex"
			aliased = true
		}
		nested = append(nested, nf)
	}
	if !aliased {
		return nil, fmt.Errorf("installer entry %q not found (entries: %s)",
			arch.installerEntry(), strings.Join(names, ", "))
	}
	return nested, nil
}

func fetchAsset(name, tag string, meta *releaseDoc) (string, error) {
	a, ok := meta.findAsset(name)
	if !ok {
		return "", fmt.Errorf("asset %q not found in the release", name)
	}
	m := digestRe.FindStringSubmatch(a.Digest)
	if m == nil {
		return "", fmt.Errorf("asset %q has no usable sha256 digest (got %q)", name, a.Digest)
	}
	want := strings.ToUpper(m[1])
	url := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", githubOwner, githubRepo, tag, name)

	resp, err := downloadClient.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s returned %s", url, resp.Status)
	}

	f, err := os.CreateTemp("", "codex-winget-*.zip")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	if got := strings.ToUpper(hex.EncodeToString(h.Sum(nil))); got != want {
		os.Remove(f.Name())
		return "", fmt.Errorf("%s: sha256 mismatch: got %s, release metadata says %s", name, got, want)
	}
	info("%-46s %6.1f MB  sha256 verified", name, float64(n)/(1<<20))
	return f.Name(), nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

func serveLoopback(dir string, port int) (func(), error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("serving %s: %w (pass -port to pick another)", dir, err)
	}
	srv := &http.Server{Handler: http.FileServer(http.Dir(dir))}
	go srv.Serve(ln)
	return func() { srv.Close() }, nil
}

func hostArch() (ArchSpec, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return ArchSpec{
			Architecture: "x64",
			Target:       "x86_64-pc-windows-msvc",
			Dependencies: []string{"BurntSushi.ripgrep.MSVC", "Microsoft.VCRedist.2015+.x64"},
		}, true
	case "arm64":
		return ArchSpec{
			Architecture: "arm64",
			Target:       "aarch64-pc-windows-msvc",
			Dependencies: []string{"BurntSushi.ripgrep.MSVC", "Microsoft.VCRedist.2015+.arm64"},
		}, true
	}
	return ArchSpec{}, false
}

func render(tmplPath string, data manifestData) (string, error) {
	raw, err := os.ReadFile(tmplPath)
	if err != nil {
		return "", err
	}
	t, err := template.New(filepath.Base(tmplPath)).Funcs(template.FuncMap{
		"y":      yamlScalar,
		"indent": indent,
	}).Parse(string(raw))
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if err := t.Execute(&sb, data); err != nil {
		return "", err
	}
	out := strings.ReplaceAll(sb.String(), "\r\n", "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out, nil
}

func yamlScalar(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func indent(n int, s string) string {
	pad := strings.Repeat(" ", n)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
}

func cleanNotes(body string, max int) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\t", "    ")
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	out := strings.Trim(strings.Join(lines, "\n"), "\n")
	if max <= 0 || len(out) <= max {
		return out
	}
	out = out[:max]
	if i := strings.LastIndex(out, "\n"); i > 0 {
		out = out[:i]
	}
	return strings.TrimRight(out, "\n") + "\n\n(release notes truncated)"
}

func manifestDir(root, identifier, version string) string {
	parts := strings.Split(identifier, ".")
	segs := []string{root, strings.ToLower(identifier[:1])}
	segs = append(segs, parts...)
	segs = append(segs, version)
	return filepath.Join(segs...)
}

func getJSON(url string, v any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "codex-winget")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("GET %s: %s: %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func isoDate(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}

func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func findRepoRoot() (string, error) {
	if exe, err := os.Executable(); err == nil {
		if root, ok := ascendTo(filepath.Dir(exe)); ok {
			return root, nil
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root, ok := ascendTo(wd); ok {
		return root, nil
	}
	return "", fmt.Errorf("could not locate the repo root (no %s found in any parent)", repoMarker)
}

func ascendTo(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, repoMarker)); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func rel(root, path string) string {
	if r, err := filepath.Rel(root, path); err == nil {
		return r
	}
	return path
}

func step(format string, a ...any) { fmt.Printf("==> "+format+"\n", a...) }
func info(format string, a ...any) { fmt.Printf("    "+format+"\n", a...) }
