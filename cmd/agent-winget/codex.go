package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// codexTool packages Codex the way the official installer at
// https://chatgpt.com/codex/install.ps1 installs it: release resolution, asset
// selection, download verification and the package layout all follow it.
var codexTool = tool{
	Name:         "codex",
	Title:        "OpenAI Codex CLI",
	Identifier:   "OpenAI.Codex",
	Command:      codexCommand,
	Channels:     []string{"stable", "any"},
	Build:        buildCodex,
	AfterInstall: refreshCodexDaemon,
}

const (
	codexCommand       = "codex"
	codexRepo          = "openai/codex"
	codexTagPrefix     = "rust-v"
	codexReleasesURL   = "https://releases.openai.com/codex"
	codexChecksumAsset = "codex-package_SHA256SUMS"
)

type codexArch struct {
	Target       string
	NpmTag       string
	Dependencies []string
}

var codexArches = map[string]codexArch{
	"x64": {
		Target:       "x86_64-pc-windows-msvc",
		NpmTag:       "win32-x64",
		Dependencies: []string{"BurntSushi.ripgrep.MSVC", "Microsoft.VCRedist.2015+.x64"},
	},
	"arm64": {
		Target:       "aarch64-pc-windows-msvc",
		NpmTag:       "win32-arm64",
		Dependencies: []string{"BurntSushi.ripgrep.MSVC", "Microsoft.VCRedist.2015+.arm64"},
	},
}

func (a codexArch) packageAsset() string {
	return "codex-package-" + a.Target + ".tar.gz"
}

func (a codexArch) npmAsset(version string) string {
	return "codex-npm-" + a.NpmTag + "-" + version + ".tgz"
}

func (a codexArch) archiveName() string {
	return "codex-package-" + a.Target + ".zip"
}

// buildCodex repacks a Codex release as a zip that installs its whole package
// layout and exposes the entrypoint as codex.
func buildCodex(req buildRequest) (*build, error) {
	arch, ok := codexArches[req.Arch]
	if !ok {
		return nil, fmt.Errorf("no Codex build for %s", req.Arch)
	}
	release, err := resolveRelease(req.Version, req.Channel, arch)
	if err != nil {
		return nil, err
	}
	info("version %s (tag %s) from %s", release.Version, release.tag(), release.Source)

	pkg, err := buildPackage(req, arch, release)
	if err != nil {
		return nil, err
	}

	date, notes, err := codexReleaseNotes(release)
	if err != nil {
		info("release date and notes unavailable (%v); continuing without them", err)
	}
	return &build{
		Version:             release.Version,
		InstallerType:       "zip",
		NestedInstallerType: "portable",
		Installer: installerEntry{
			Architecture:         req.Arch,
			InstallerSha256:      pkg.Sha256,
			NestedInstallerFiles: pkg.Nested,
			Dependencies:         arch.Dependencies,
		},
		File:            pkg.Path,
		ReleaseDate:     date,
		ReleaseNotes:    notes,
		ReleaseNotesUrl: fmt.Sprintf("https://github.com/%s/releases/tag/%s", codexRepo, release.tag()),
	}, nil
}

// refreshCodexDaemon makes Codex's app-server daemon run the version just
// installed, older or newer, so that it matches the CLI. The daemon runs its
// own copy of a CLI package from CODEX_HOME, which WinGet upgrades leave
// behind. Without a daemon there is nothing to do: Codex copies the installed
// package when it first starts one.
func refreshCodexDaemon(version string) error {
	home, err := codexHome()
	if err != nil {
		return err
	}
	running, err := codexDaemonVersion(home)
	if err != nil {
		return fmt.Errorf("left the Codex app-server daemon alone, since its version is unknown: %w", err)
	}
	if running == "" || running == version {
		return nil
	}
	codex, hasPackage, err := installedCodex(version)
	if err != nil {
		return fmt.Errorf("the Codex app-server daemon still runs %s: %w", running, err)
	}
	if !hasPackage {
		info("Codex %s has no package for the app-server daemon to copy; the daemon keeps %s", version, running)
		return nil
	}
	step("Updating the Codex app-server daemon from %s to %s", running, version)
	// --from-cli copies the package of the codex that runs it. Without --yes,
	// Codex asks first, and warns when restarting the daemon would interrupt
	// work in it.
	cmd := exec.Command(codex, "app-server", "daemon", "update", "--from-cli")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the Codex app-server daemon still runs %s (%v); update it with:\n  & %q app-server daemon update --from-cli", running, err, codex)
	}
	return nil
}

// installedCodex returns the codex.exe that WinGet linked for version, in the
// user or machine Links directory, and whether it belongs to a Codex package.
// Releases installed from the platform npm package have none.
func installedCodex(version string) (exe string, hasPackage bool, err error) {
	var links []string
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		links = append(links, filepath.Join(dir, "Microsoft", "WinGet", "Links"))
	}
	if dir := os.Getenv("ProgramFiles"); dir != "" {
		links = append(links, filepath.Join(dir, "WinGet", "Links"))
	}
	for _, dir := range links {
		link := filepath.Join(dir, codexCommand+".exe")
		if _, err := os.Stat(link); err != nil || checkVersion(link, version) != nil {
			continue
		}
		return link, inCodexPackage(link), nil
	}
	return "", false, fmt.Errorf("found no codex.exe %s in %s", version, strings.Join(links, " or "))
}

// inCodexPackage reports whether exe, or the file it links to, is the
// bin\codex.exe of a Codex package.
func inCodexPackage(exe string) bool {
	target, err := filepath.EvalSymlinks(exe)
	if err != nil || filepath.Base(filepath.Dir(target)) != "bin" {
		return false
	}
	_, err = os.Stat(filepath.Join(filepath.Dir(filepath.Dir(target)), "codex-package.json"))
	return err == nil
}

// codexHome is Codex's state directory.
func codexHome() (string, error) {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

// codexDaemonVersion returns the version of the package Codex's app-server
// daemon runs, or "" when the daemon has no package.
func codexDaemonVersion(codexHome string) (string, error) {
	current := filepath.Join(codexHome, "packages", "app-server-daemon", "current")
	if _, err := os.Lstat(current); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	metadata := filepath.Join(current, "codex-package.json")
	raw, err := os.ReadFile(metadata)
	if err != nil {
		return "", err
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return "", fmt.Errorf("%s: %w", metadata, err)
	}
	if pkg.Version == "" {
		return "", fmt.Errorf("%s names no version", metadata)
	}
	return pkg.Version, nil
}

// codexReleaseNotes returns the release date and notes from GitHub Releases,
// which unlike releases.openai.com publishes both.
func codexReleaseNotes(release *codexRelease) (date, notes string, err error) {
	if release.Source != sourceGitHub {
		if release, err = releaseFromGitHub(release.Version); err != nil {
			return "", "", err
		}
	}
	return isoDate(release.Doc.PublishedAt), cleanNotes(release.Doc.Body, releaseNotesMaxLength), nil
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

func (r *codexRelease) tag() string { return codexTagPrefix + r.Version }

type assetSource struct {
	Name        string
	URL         string
	FallbackURL string
	Sha256      string
}

var digestRe = regexp.MustCompile(`^sha256:([0-9a-fA-F]{64})$`)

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
	github := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", codexRepo, r.tag(), name)
	switch {
	case r.Source == sourceReleases:
		src.URL = fmt.Sprintf("%s/releases/%s/%s", codexReleasesURL, r.Version, name)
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
func selectAssets(release *codexRelease, arch codexArch) (*assetSelection, error) {
	pkg, hasPkg, err := release.asset(arch.packageAsset())
	if err != nil {
		return nil, err
	}
	sums, hasSums, err := release.asset(codexChecksumAsset)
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

var releaseVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-alpha(?:\.[0-9]+){0,2}|-beta(?:\.[0-9]+)?)?$`)

func normalizeVersion(v string) string {
	if v == "" || v == "latest" {
		return "latest"
	}
	if s, ok := strings.CutPrefix(v, codexTagPrefix); ok {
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
func resolveRelease(want, channel string, arch codexArch) (*codexRelease, error) {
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

func releaseFromReleases(version string, arch codexArch) (*codexRelease, error) {
	url := codexReleasesURL + "/channels/latest"
	if version != "latest" {
		url = fmt.Sprintf("%s/releases/%s/release.json", codexReleasesURL, version)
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
		url = githubAPI("releases/tags/" + codexTagPrefix + version)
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
	return fmt.Sprintf("https://api.github.com/repos/%s/%s", codexRepo, p)
}

var stableVersionRe = regexp.MustCompile(`^[0-9]+[.][0-9]+[.][0-9]+$`)

func checkStable(v string) error {
	if !stableVersionRe.MatchString(v) {
		return fmt.Errorf("resolved %q is not a stable version; pass -channel any to accept prereleases", v)
	}
	return nil
}

func versionFromTag(tag string) (string, error) {
	version, ok := strings.CutPrefix(tag, codexTagPrefix)
	if !ok || version == "" {
		return "", fmt.Errorf("tag %q does not start with %q", tag, codexTagPrefix)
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

type localPackage struct {
	Path   string
	Sha256 string
	Nested []nestedFile
}

func buildPackage(req buildRequest, arch codexArch, release *codexRelease) (localPackage, error) {
	sel, err := selectAssets(release, arch)
	if err != nil {
		return localPackage{}, err
	}
	dest := filepath.Join(req.DistRoot, release.Version, arch.archiveName())

	var pkg localPackage
	reused := false
	if !req.Force {
		pkg, reused = existingPackage(dest, sel.Layout)
	}
	if reused {
		step("Reusing %s", rel(req.RepoRoot, dest))
	} else {
		step("Building %s from %s", arch.archiveName(), sel.Package.Name)
		if pkg, err = assemble(release, sel, dest); err != nil {
			return localPackage{}, err
		}
	}
	info("%s  sha256 %s  %d nested files", rel(req.RepoRoot, pkg.Path), pkg.Sha256[:16]+"...", len(pkg.Nested))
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
	tmp, err := os.MkdirTemp("", "agent-winget-*")
	if err != nil {
		return localPackage{}, err
	}
	defer os.RemoveAll(tmp)

	want := sel.Package.Sha256
	if sel.Checksum != nil {
		sums := filepath.Join(tmp, codexChecksumAsset)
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
	info("%s layout verified", sel.Layout.Name)
	if err := checkVersion(filepath.Join(staging, filepath.FromSlash(sel.Layout.Entrypoint)), release.Version); err != nil {
		return localPackage{}, err
	}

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
		if err := verifySha256(dest, want); err != nil {
			return err
		}
		if check != nil {
			return check(dest)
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
	return "", fmt.Errorf("%s lists no sha256 digest for %s", codexChecksumAsset, asset)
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
			nf.PortableCommandAlias = codexCommand
			aliased = true
		}
		nested = append(nested, nf)
	}
	if !aliased {
		return nil, fmt.Errorf("entrypoint %q not found in the %s", layout.Entrypoint, layout.Name)
	}
	return nested, nil
}
