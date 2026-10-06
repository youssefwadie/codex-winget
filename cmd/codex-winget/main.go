// Command codex-winget builds and locally installs a WinGet package for Codex.
//
// Release resolution, asset selection, download verification and the package
// layout follow the official installer at https://chatgpt.com/codex/install.ps1.
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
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
	releasesBaseURL       = "https://releases.openai.com/codex"
	checksumAsset         = "codex-package_SHA256SUMS"
	releaseNotesMaxLength = 9800
)

type ArchSpec struct {
	Architecture string
	Target       string
	NpmTag       string
	Dependencies []string
}

func (a ArchSpec) packageAsset() string {
	return "codex-package-" + a.Target + ".tar.gz"
}

func (a ArchSpec) npmAsset(version string) string {
	return "codex-npm-" + a.NpmTag + "-" + version + ".tgz"
}

func (a ArchSpec) archiveName() string {
	return "codex-package-" + a.Target + ".zip"
}

// packageLayout is one of the release layouts install.ps1 installs.
type packageLayout struct {
	Name       string
	Entrypoint string
	Required   []string
	// Files maps archive entries to package paths. When nil, entries keep
	// their own paths.
	Files map[string]string
}

// codexPackageLayout is the layout of codex-package-<target>.tar.gz. Codex
// finds codex-package.json and codex-resources/ from bin/codex.exe, even when
// it is launched through the WinGet command alias. The app-server daemon
// refuses packages that lack any of the required files.
var codexPackageLayout = packageLayout{
	Name:       "codex package",
	Entrypoint: "bin/codex.exe",
	Required: []string{
		"codex-package.json",
		"bin/codex.exe",
		"bin/codex-code-mode-host.exe",
		"codex-path/rg.exe",
		"codex-resources/codex-command-runner.exe",
		"codex-resources/codex-windows-sandbox-setup.exe",
	},
}

// legacyNpmLayout is the layout install.ps1 builds from
// codex-npm-<tag>-<version>.tgz for releases without a codex package.
func legacyNpmLayout(target string) packageLayout {
	vendor := "package/vendor/" + target + "/"
	return packageLayout{
		Name:       "legacy npm package",
		Entrypoint: "codex.exe",
		Required: []string{
			"codex.exe",
			"codex-resources/codex-command-runner.exe",
			"codex-resources/codex-windows-sandbox-setup.exe",
			"codex-resources/rg.exe",
		},
		Files: map[string]string{
			vendor + "codex/codex.exe":                       "codex.exe",
			vendor + "codex/codex-command-runner.exe":        "codex-resources/codex-command-runner.exe",
			vendor + "codex/codex-windows-sandbox-setup.exe": "codex-resources/codex-windows-sandbox-setup.exe",
			vendor + "path/rg.exe":                           "codex-resources/rg.exe",
		},
	}
}

func (l packageLayout) packPath(entry string) (string, bool) {
	if l.Files == nil {
		return entry, true
	}
	p, ok := l.Files[entry]
	return p, ok
}

func (l packageLayout) checkComplete(names []string) error {
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[n] = true
	}
	var missing []string
	for _, r := range l.Required {
		if !have[r] {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s is missing %s", l.Name, strings.Join(missing, ", "))
	}
	return nil
}

type releaseDoc struct {
	TagName     string  `json:"tag_name"`
	PublishedAt string  `json:"published_at"`
	Body        string  `json:"body"`
	Assets      []asset `json:"assets"`
}

type asset struct {
	Name               string `json:"name"`
	Digest             string `json:"digest"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func (r *releaseDoc) findAsset(name string) (*asset, bool) {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i], true
		}
	}
	return nil, false
}

const (
	sourceReleases = "releases.openai.com"
	sourceGitHub   = "GitHub"
)

type codexRelease struct {
	Version string
	Source  string
	Doc     *releaseDoc
}

func (r *codexRelease) tag() string { return tagPrefix + r.Version }

type assetSource struct {
	Name        string
	URL         string
	FallbackURL string
	Sha256      string
}

// asset reports where to download name from and its expected digest. Assets
// listed by releases.openai.com fall back to GitHub Releases.
func (r *codexRelease) asset(name string) (assetSource, bool, error) {
	a, ok := r.Doc.findAsset(name)
	if !ok {
		return assetSource{}, false, nil
	}
	m := digestRe.FindStringSubmatch(a.Digest)
	if m == nil {
		return assetSource{}, false, fmt.Errorf("asset %q has no usable sha256 digest (got %q)", name, a.Digest)
	}
	src := assetSource{Name: name, URL: a.BrowserDownloadURL, Sha256: strings.ToLower(m[1])}
	github := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", githubOwner, githubRepo, r.tag(), name)
	switch {
	case r.Source == sourceReleases:
		src.URL = fmt.Sprintf("%s/releases/%s/%s", releasesBaseURL, r.Version, name)
		src.FallbackURL = github
	case src.URL == "":
		src.URL = github
	}
	return src, true, nil
}

type assetSelection struct {
	Layout   packageLayout
	Package  assetSource
	Checksum *assetSource
}

// selectAssets prefers the codex package and its checksum file, and falls
// back to the platform npm package.
func selectAssets(release *codexRelease, arch ArchSpec) (*assetSelection, error) {
	pkg, hasPkg, err := release.asset(arch.packageAsset())
	if err != nil {
		return nil, err
	}
	sums, hasSums, err := release.asset(checksumAsset)
	if err != nil {
		return nil, err
	}
	if hasPkg && hasSums {
		return &assetSelection{Layout: codexPackageLayout, Package: pkg, Checksum: &sums}, nil
	}

	npm, ok, err := release.asset(arch.npmAsset(release.Version))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no Codex package or platform npm assets found for Codex %s", release.Version)
	}
	return &assetSelection{Layout: legacyNpmLayout(arch.Target), Package: npm}, nil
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

	arch, ok := hostArch()
	if !ok {
		return fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}

	release, err := resolveRelease(version, channel, arch)
	if err != nil {
		return err
	}
	info("version %s (tag %s) from %s", release.Version, release.tag(), release.Source)

	pkg, err := buildPackage(repoRoot, arch, release, force)
	if err != nil {
		return err
	}
	pkg.URL = fmt.Sprintf("http://127.0.0.1:%d/%s", port, arch.archiveName())

	outDir := manifestDir(outRoot, packageIdentifier, release.Version)
	if err := generate(repoRoot, arch, release, outDir, pkg); err != nil {
		return err
	}

	if !noValidate {
		step("Validating")
		if err := runCmd("winget", "validate", "--manifest", outDir); err != nil {
			return fmt.Errorf("validation failed: %w", err)
		}
	}

	if pkgOnly {
		fmt.Printf("\nBuilt, not installed. Install it with:\n  go run ./cmd/codex-winget -version %s\n", release.Version)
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
	step("Installed %s %s", packageIdentifier, release.Version)
	return nil
}

func generate(repoRoot string, arch ArchSpec, release *codexRelease, outDir string, pkg localPackage) error {
	notes := release
	var err error
	if release.Source != sourceGitHub {
		notes, err = releaseFromGitHub(release.Version)
	}
	releaseDate, releaseNotes := "", ""
	if err != nil {
		info("release date and notes unavailable (%v); continuing without them", err)
	} else {
		releaseDate = isoDate(notes.Doc.PublishedAt)
		releaseNotes = cleanNotes(notes.Doc.Body, releaseNotesMaxLength)
	}

	data := manifestData{
		PackageIdentifier: packageIdentifier,
		PackageVersion:    release.Version,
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
		ReleaseNotesUrl: fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", githubOwner, githubRepo, release.tag()),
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

var releaseVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-alpha(?:\.[0-9]+){0,2}|-beta(?:\.[0-9]+)?)?$`)

func normalizeVersion(v string) string {
	if v == "" || v == "latest" {
		return "latest"
	}
	if s, ok := strings.CutPrefix(v, "rust-v"); ok {
		return s
	}
	return strings.TrimPrefix(v, "v")
}

func validateVersion(v string) error {
	if v != "latest" && !releaseVersionRe.MatchString(v) {
		return fmt.Errorf("invalid Codex release version %q: expected latest or x.y.z[-alpha[.N[.M]]|-beta[.N]]", v)
	}
	return nil
}

// resolveRelease reads release metadata from releases.openai.com and falls
// back to the GitHub API when that is unavailable or lacks usable assets.
func resolveRelease(want, channel string, arch ArchSpec) (*codexRelease, error) {
	version := normalizeVersion(want)
	if err := validateVersion(version); err != nil {
		return nil, err
	}
	if version == "latest" && channel == "any" {
		v, err := newestGitHubVersion()
		if err != nil {
			return nil, err
		}
		version = v
	}

	release, err := releaseFromReleases(version, arch)
	if err != nil {
		info("releases.openai.com is unavailable (%v); falling back to GitHub Releases", err)
		if release, err = releaseFromGitHub(version); err != nil {
			return nil, err
		}
	}
	if version == "latest" {
		if err := checkStable(release.Version); err != nil {
			return nil, err
		}
	}
	return release, nil
}

func releaseFromReleases(version string, arch ArchSpec) (*codexRelease, error) {
	url := releasesBaseURL + "/channels/latest"
	if version != "latest" {
		url = fmt.Sprintf("%s/releases/%s/release.json", releasesBaseURL, version)
	}
	var doc releaseDoc
	if err := getJSON(url, &doc); err != nil {
		return nil, err
	}
	resolved, err := releaseVersion(&doc)
	if err != nil {
		return nil, err
	}
	if version != "latest" && resolved != version {
		return nil, fmt.Errorf("release metadata is for %s, not %s", resolved, version)
	}
	release := &codexRelease{Version: resolved, Source: sourceReleases, Doc: &doc}
	if _, err := selectAssets(release, arch); err != nil {
		return nil, err
	}
	return release, nil
}

func releaseFromGitHub(version string) (*codexRelease, error) {
	url := githubAPI("releases/latest")
	if version != "latest" {
		url = githubAPI("releases/tags/" + tagPrefix + version)
	}
	var doc releaseDoc
	if err := getJSON(url, &doc); err != nil {
		return nil, fmt.Errorf("fetching GitHub release metadata for Codex %s (the GitHub API may be unavailable or rate limited): %w", version, err)
	}
	resolved := version
	if version == "latest" {
		var err error
		if resolved, err = releaseVersion(&doc); err != nil {
			return nil, err
		}
	}
	return &codexRelease{Version: resolved, Source: sourceGitHub, Doc: &doc}, nil
}

func releaseVersion(doc *releaseDoc) (string, error) {
	v, err := versionFromTag(doc.TagName)
	if err != nil {
		return "", err
	}
	return v, validateVersion(v)
}

func newestGitHubVersion() (string, error) {
	var docs []releaseDoc
	if err := getJSON(githubAPI("releases?per_page=100"), &docs); err != nil {
		return "", fmt.Errorf("listing releases: %w", err)
	}
	versions := make([]string, 0, len(docs))
	for _, d := range docs {
		if v, err := releaseVersion(&d); err == nil {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		return "", errors.New("no releases matched the configured tag pattern")
	}
	sort.Slice(versions, func(i, j int) bool { return compareVersions(versions[i], versions[j]) < 0 })
	return versions[len(versions)-1], nil
}

func githubAPI(p string) string {
	return fmt.Sprintf("https://api.github.com/repos/%s/%s/%s", githubOwner, githubRepo, p)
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

var downloadClient = &http.Client{Timeout: 300 * time.Second}

var (
	digestRe    = regexp.MustCompile(`^sha256:([0-9a-fA-F]{64})$`)
	hexDigestRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

type localPackage struct {
	Path   string
	URL    string
	Sha256 string
	Nested []nestedFile
}

func buildPackage(repoRoot string, arch ArchSpec, release *codexRelease, force bool) (localPackage, error) {
	sel, err := selectAssets(release, arch)
	if err != nil {
		return localPackage{}, err
	}
	distDir := filepath.Join(repoRoot, "dist", release.Version)
	dest := filepath.Join(distDir, arch.archiveName())

	var pkg localPackage
	reused := false
	if !force {
		pkg, reused = existingPackage(dest, sel.Layout)
	}
	if reused {
		step("Reusing the archive in %s", rel(repoRoot, distDir))
	} else {
		step("Building the %s archive from %s", arch.Architecture, sel.Package.Name)
		if pkg, err = assemble(release, sel, dest); err != nil {
			return localPackage{}, err
		}
	}
	info("%s  sha256 %s  %d nested files", rel(repoRoot, pkg.Path), pkg.Sha256[:16]+"...", len(pkg.Nested))
	return pkg, nil
}

func existingPackage(path string, layout packageLayout) (localPackage, bool) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return localPackage{}, false
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if !f.FileInfo().IsDir() {
			names = append(names, f.Name)
		}
	}
	zr.Close()

	if layout.checkComplete(names) != nil {
		return localPackage{}, false
	}
	nested, err := nestedFiles(names, layout)
	if err != nil {
		return localPackage{}, false
	}
	sum, err := sha256File(path)
	if err != nil {
		return localPackage{}, false
	}
	return localPackage{Path: path, Sha256: sum, Nested: nested}, true
}

// assemble downloads and verifies the selected release archive, unpacks it in
// the layout install.ps1 installs, checks the entrypoint's version, and
// repacks it as the zip WinGet installs.
func assemble(release *codexRelease, sel *assetSelection, dest string) (localPackage, error) {
	tmp, err := os.MkdirTemp("", "codex-winget-*")
	if err != nil {
		return localPackage{}, err
	}
	defer os.RemoveAll(tmp)

	want := sel.Package.Sha256
	if sel.Checksum != nil {
		sums := filepath.Join(tmp, checksumAsset)
		listsPackage := func(p string) error {
			_, err := sumsDigest(p, sel.Package.Name)
			return err
		}
		if err := fetchVerified(release, *sel.Checksum, sel.Checksum.Sha256, sums, listsPackage); err != nil {
			return localPackage{}, err
		}
		if want, err = sumsDigest(sums, sel.Package.Name); err != nil {
			return localPackage{}, err
		}
	}
	archive := filepath.Join(tmp, sel.Package.Name)
	if err := fetchVerified(release, sel.Package, want, archive, nil); err != nil {
		return localPackage{}, err
	}

	staging := filepath.Join(tmp, "package")
	names, err := extractTarGz(archive, staging, sel.Layout.packPath)
	if err != nil {
		return localPackage{}, fmt.Errorf("%s: %w", sel.Package.Name, err)
	}
	if err := sel.Layout.checkComplete(names); err != nil {
		return localPackage{}, fmt.Errorf("%s: %w", sel.Package.Name, err)
	}
	entrypoint := filepath.Join(staging, filepath.FromSlash(sel.Layout.Entrypoint))
	got, err := binaryVersion(entrypoint)
	if err != nil {
		return localPackage{}, fmt.Errorf("%s --version: %w", sel.Layout.Entrypoint, err)
	}
	if got != release.Version {
		return localPackage{}, fmt.Errorf("%s reports version %s, want %s", sel.Layout.Entrypoint, got, release.Version)
	}
	info("%s layout verified, %s reports %s", sel.Layout.Name, sel.Layout.Entrypoint, got)

	if err := writeZip(staging, names, dest); err != nil {
		return localPackage{}, err
	}
	sum, err := sha256File(dest)
	if err != nil {
		return localPackage{}, err
	}
	nested, err := nestedFiles(names, sel.Layout)
	if err != nil {
		return localPackage{}, err
	}
	return localPackage{Path: dest, Sha256: sum, Nested: nested}, nil
}

// fetchVerified downloads src to dest and checks it against want. As in
// install.ps1, a failed releases.openai.com download is retried from GitHub,
// and a GitHub copy that does not match is checked against GitHub's digest.
func fetchVerified(release *codexRelease, src assetSource, want, dest string, check func(string) error) error {
	verify := func(want string) error {
		got, err := sha256File(dest)
		if err != nil {
			return err
		}
		if !strings.EqualFold(got, want) {
			return fmt.Errorf("%s: sha256 mismatch: got %s, want %s", src.Name, strings.ToLower(got), want)
		}
		if check != nil {
			if err := check(dest); err != nil {
				return err
			}
		}
		if fi, err := os.Stat(dest); err == nil {
			info("%-46s %6.1f MB  sha256 verified", src.Name, float64(fi.Size())/(1<<20))
		}
		return nil
	}

	err := download(src.URL, dest)
	if err == nil {
		err = verify(want)
	}
	if err == nil || src.FallbackURL == "" {
		return err
	}
	info("could not download or verify %s (%v); retrying from GitHub Releases", src.URL, err)
	if err := download(src.FallbackURL, dest); err != nil {
		return err
	}
	if err := verify(want); err == nil {
		return nil
	}
	github, err := releaseFromGitHub(release.Version)
	if err != nil {
		return err
	}
	ghSrc, ok, err := github.asset(src.Name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("asset %q not found in the GitHub release", src.Name)
	}
	return verify(ghSrc.Sha256)
}

func download(url, dest string) error {
	resp, err := downloadClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned %s", url, resp.Status)
	}
	return writeFile(dest, resp.Body)
}

// sumsDigest returns the digest a codex-package_SHA256SUMS file lists for asset.
func sumsDigest(path, asset string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == asset && hexDigestRe.MatchString(fields[0]) {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("%s lists no sha256 digest for %s", checksumAsset, asset)
}

// extractTarGz writes the regular files of a .tar.gz archive into dir, at the
// paths packPath maps them to, and returns those paths sorted.
func extractTarGz(archive, dir string, packPath func(string) (string, bool)) ([]string, error) {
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
	seen := make(map[string]bool)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if !h.FileInfo().Mode().IsRegular() {
			continue
		}
		name, ok := packPath(path.Clean(h.Name))
		if !ok {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("refusing to extract %q outside the package", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := writeFile(dst, tr); err != nil {
			return nil, err
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func writeFile(dst string, r io.Reader) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, r)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// writeZip packs the named files under dir into dest, replacing it only once
// the new archive is complete.
func writeZip(dir string, names []string, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)

	zw := zip.NewWriter(out)
	for _, name := range names {
		if err := addZipFile(zw, dir, name); err != nil {
			out.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

func addZipFile(zw *zip.Writer, dir, name string) error {
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	header, err := zip.FileInfoHeader(fi)
	if err != nil {
		return err
	}
	header.Name = name
	header.Method = zip.Deflate
	w, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

var versionOutputRe = regexp.MustCompile(`([0-9][0-9A-Za-z.+-]*)$`)

func binaryVersion(exe string) (string, error) {
	out, err := exec.Command(exe, "--version").Output()
	if err != nil {
		return "", err
	}
	m := versionOutputRe.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		return "", fmt.Errorf("unrecognized output %q", strings.TrimSpace(string(out)))
	}
	return m[1], nil
}

// nestedFiles exposes the files next to the entrypoint, the directory
// install.ps1 puts on PATH, and aliases the entrypoint as codex.
func nestedFiles(names []string, layout packageLayout) ([]nestedFile, error) {
	sort.Strings(names)
	dir := path.Dir(layout.Entrypoint)
	nested := make([]nestedFile, 0, 2)
	aliased := false
	for _, n := range names {
		if path.Dir(n) != dir {
			continue
		}
		nf := nestedFile{RelativeFilePath: strings.ReplaceAll(n, "/", `\`)}
		if n == layout.Entrypoint {
			nf.PortableCommandAlias = "codex"
			aliased = true
		}
		nested = append(nested, nf)
	}
	if !aliased {
		return nil, fmt.Errorf("entrypoint %q not found in the %s", layout.Entrypoint, layout.Name)
	}
	return nested, nil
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
			NpmTag:       "win32-x64",
			Dependencies: []string{"BurntSushi.ripgrep.MSVC", "Microsoft.VCRedist.2015+.x64"},
		}, true
	case "arm64":
		return ArchSpec{
			Architecture: "arm64",
			Target:       "aarch64-pc-windows-msvc",
			NpmTag:       "win32-arm64",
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
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			return fmt.Errorf("GET %s: %s", url, resp.Status)
		}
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
