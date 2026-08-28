// Command codex-winget builds a WinGet package for the OpenAI Codex CLI from its
// GitHub releases and installs it locally.
//
// It exists because winget-pkgs upstream lags well behind openai/codex releases.
//
// The package is assembled rather than taken as it ships. A winget package
// installs one archive and places only the files inside it, while the Codex
// release spreads binaries that have to land in one directory across several
// assets, so the installer asset and everything in bundledAssets are merged into
// a single archive under dist/. The manifest under manifests/ describes that
// archive and nothing else: its nested file list and InstallerSha256 are read
// back off the finished file, so what is described is what is installed.
//
// Nothing is published. The archive is served on loopback while winget fetches
// it, because the manifest schema will not accept a file path for InstallerUrl.
//
// The values that change (asset names, dependencies, locale metadata) live in
// codex.json, and the manifest shape lives in templates/. This handles exactly
// one installer shape: a zip of portable exes.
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

const definitionFile = "codex.json"

// ---------------------------------------------------------------- config

type Config struct {
	PackageIdentifier string    `json:"packageIdentifier"`
	ManifestVersion   string    `json:"manifestVersion"`
	DefaultLocale     string    `json:"defaultLocale"`
	Source            Source    `json:"source"`
	Installer         Installer `json:"installer"`
	Locale            Locale    `json:"locale"`
}

type Source struct {
	Owner                string `json:"owner"`
	Repo                 string `json:"repo"`
	TagPattern           string `json:"tagPattern"`
	DownloadURLPattern   string `json:"downloadUrlPattern"`
	MetadataLatestURL    string `json:"metadataLatestUrl"`
	MetadataVersionURL   string `json:"metadataVersionUrl"`
	StableVersionPattern string `json:"stableVersionPattern"`
}

type Installer struct {
	InstallerType       string     `json:"installerType"`
	NestedInstallerType string     `json:"nestedInstallerType"`
	Commands            []string   `json:"commands"`
	Architectures       []ArchSpec `json:"architectures"`
}

type ArchSpec struct {
	Architecture         string         `json:"architecture"`
	Asset                string         `json:"asset"`
	PortableCommandAlias string         `json:"portableCommandAlias"`
	AliasEntryPattern    string         `json:"aliasEntryPattern"`
	Dependencies         []string       `json:"dependencies"`
	BundledAssets        []BundledAsset `json:"bundledAssets"`
}

// A BundledAsset is a release asset whose contents belong in the package but
// which the installer asset does not carry. Its matching entry is merged into
// the archive under PackAs, the name the program looking for it expects.
type BundledAsset struct {
	Asset        string `json:"asset"`
	EntryPattern string `json:"entryPattern"`
	PackAs       string `json:"packAs"`
	Note         string `json:"note"`
}

// Field names deliberately match the winget manifest keys so the templates can
// use the same spelling the schema does.
type Locale struct {
	Publisher             string   `json:"publisher"`
	PublisherUrl          string   `json:"publisherUrl"`
	PublisherSupportUrl   string   `json:"publisherSupportUrl"`
	Author                string   `json:"author"`
	PackageName           string   `json:"packageName"`
	PackageUrl            string   `json:"packageUrl"`
	License               string   `json:"license"`
	LicenseUrl            string   `json:"licenseUrl"`
	Copyright             string   `json:"copyright"`
	CopyrightUrl          string   `json:"copyrightUrl"`
	ShortDescription      string   `json:"shortDescription"`
	Moniker               string   `json:"moniker"`
	Tags                  []string `json:"tags"`
	IncludeReleaseNotes   bool     `json:"includeReleaseNotes"`
	ReleaseNotesMaxLength int      `json:"releaseNotesMaxLength"`
}

// ------------------------------------------------------- release metadata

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

// ---------------------------------------------------------- template data

type manifestData struct {
	PackageIdentifier string
	PackageVersion    string
	ManifestVersion   string
	DefaultLocale     string
	PackageLocale     string

	InstallerType       string
	NestedInstallerType string
	Commands            []string
	ReleaseDate         string
	Installers          []installerEntry

	Locale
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

// ------------------------------------------------------------------ main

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

	cfg, err := loadConfig(filepath.Join(repoRoot, definitionFile))
	if err != nil {
		return err
	}
	step("%s (definition: %s)", cfg.PackageIdentifier, definitionFile)

	resolved, err := resolveVersion(cfg, version, channel)
	if err != nil {
		return err
	}
	tag := expand(cfg.Source.TagPattern, map[string]string{"version": resolved})
	info("version %s (tag %s)", resolved, tag)

	arch, ok := hostArch(cfg)
	if !ok {
		return fmt.Errorf("no architecture in %s matches %s", definitionFile, runtime.GOARCH)
	}

	// The archive is built before the manifest because the manifest describes
	// it: the nested file list and InstallerSha256 are read back off the
	// finished file rather than predicted.
	pkg, err := buildPackage(repoRoot, cfg, arch, resolved, tag, force)
	if err != nil {
		return err
	}
	pkg.URL = fmt.Sprintf("http://127.0.0.1:%d/%s", port, arch.Asset)

	outDir := manifestDir(outRoot, cfg.PackageIdentifier, resolved)
	if err := generate(repoRoot, cfg, arch, resolved, tag, outDir, pkg, port); err != nil {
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

	// InstallerUrl has to be http(s) — the schema will not accept a file path —
	// so the archive is served on loopback for as long as winget is fetching it.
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
	step("Installed %s %s", cfg.PackageIdentifier, resolved)
	return nil
}

func generate(repoRoot string, cfg *Config, arch ArchSpec, resolved, tag, outDir string, pkg localPackage, port int) error {
	// Release date and notes are best-effort: the anonymous GitHub API allows
	// 60 requests/hour, so being rate-limited must not fail the build.
	releaseDate, releaseNotes := "", ""
	if ghRelease, ghErr := fetchGitHubRelease(cfg, tag); ghErr != nil {
		info("release date and notes unavailable (%v); continuing without them", ghErr)
	} else {
		releaseDate = isoDate(ghRelease.PublishedAt)
		if cfg.Locale.IncludeReleaseNotes {
			releaseNotes = cleanNotes(ghRelease.Body, cfg.Locale.ReleaseNotesMaxLength)
		}
	}

	data := manifestData{
		PackageIdentifier:   cfg.PackageIdentifier,
		PackageVersion:      resolved,
		ManifestVersion:     cfg.ManifestVersion,
		DefaultLocale:       cfg.DefaultLocale,
		PackageLocale:       cfg.DefaultLocale,
		InstallerType:       cfg.Installer.InstallerType,
		NestedInstallerType: cfg.Installer.NestedInstallerType,
		Commands:            cfg.Installer.Commands,
		ReleaseDate:         releaseDate,
		Installers: []installerEntry{{
			Architecture:         arch.Architecture,
			InstallerUrl:         pkg.URL,
			InstallerSha256:      pkg.Sha256,
			NestedInstallerFiles: pkg.Nested,
			Dependencies:         arch.Dependencies,
		}},
		Locale:          cfg.Locale,
		ReleaseNotes:    releaseNotes,
		ReleaseNotesUrl: fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", cfg.Source.Owner, cfg.Source.Repo, tag),
	}

	step("Writing manifests to %s", rel(repoRoot, outDir))
	return writeManifests(repoRoot, cfg, outDir, data)
}

func writeManifests(repoRoot string, cfg *Config, outDir string, data manifestData) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	files := []struct{ tmpl, name string }{
		{"version.yaml.tmpl", cfg.PackageIdentifier + ".yaml"},
		{"installer.yaml.tmpl", cfg.PackageIdentifier + ".installer.yaml"},
		{"locale.yaml.tmpl", cfg.PackageIdentifier + ".locale." + cfg.DefaultLocale + ".yaml"},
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

// ------------------------------------------------------- version resolution

func resolveVersion(cfg *Config, want, channel string) (string, error) {
	if want != "" && want != "latest" {
		return strings.TrimPrefix(strings.TrimPrefix(want, "rust-v"), "v"), nil
	}

	stableOnly := channel != "any"

	// Preferred: releases.openai.com. No rate limit, and it only ever points at
	// a stable release. This is the order the official install.ps1 uses too.
	if stableOnly && cfg.Source.MetadataLatestURL != "" {
		var doc releaseDoc
		if err := getJSON(cfg.Source.MetadataLatestURL, &doc); err == nil && doc.TagName != "" {
			if v, err := versionFromTag(cfg.Source.TagPattern, doc.TagName); err == nil {
				return v, checkStable(cfg, v)
			}
		}
		info("vendor metadata unavailable; falling back to the GitHub API")
	}

	if stableOnly {
		var doc releaseDoc
		url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", cfg.Source.Owner, cfg.Source.Repo)
		if err := getJSON(url, &doc); err != nil {
			return "", fmt.Errorf("resolving latest stable release: %w", err)
		}
		v, err := versionFromTag(cfg.Source.TagPattern, doc.TagName)
		if err != nil {
			return "", err
		}
		return v, checkStable(cfg, v)
	}

	// channel=any: GitHub lists releases by creation date, which is not the same
	// as version order, so compare versions explicitly.
	var docs []releaseDoc
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=100", cfg.Source.Owner, cfg.Source.Repo)
	if err := getJSON(url, &docs); err != nil {
		return "", fmt.Errorf("listing releases: %w", err)
	}
	versions := make([]string, 0, len(docs))
	for _, d := range docs {
		if v, err := versionFromTag(cfg.Source.TagPattern, d.TagName); err == nil {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		return "", errors.New("no releases matched the configured tag pattern")
	}
	sort.Slice(versions, func(i, j int) bool { return compareVersions(versions[i], versions[j]) < 0 })
	return versions[len(versions)-1], nil
}

// checkStable guards against a "latest" lookup quietly returning a prerelease.
func checkStable(cfg *Config, v string) error {
	if cfg.Source.StableVersionPattern == "" {
		return nil
	}
	re, err := regexp.Compile(cfg.Source.StableVersionPattern)
	if err != nil {
		return fmt.Errorf("bad stableVersionPattern: %w", err)
	}
	if !re.MatchString(v) {
		return fmt.Errorf("resolved %q is not a stable version; pass -channel any to accept prereleases", v)
	}
	return nil
}

// versionFromTag turns "rust-v0.150.1" into "0.150.1" using the configured
// tagPattern, so the mapping stays in the config rather than in code.
func versionFromTag(pattern, tag string) (string, error) {
	idx := strings.Index(pattern, "{version}")
	if idx < 0 {
		return "", errors.New("tagPattern must contain {version}")
	}
	re := regexp.MustCompile("^" + regexp.QuoteMeta(pattern[:idx]) + "(.+)" + regexp.QuoteMeta(pattern[idx+len("{version}"):]) + "$")
	m := re.FindStringSubmatch(tag)
	if m == nil {
		return "", fmt.Errorf("tag %q does not match pattern %q", tag, pattern)
	}
	return m[1], nil
}

var numRe = regexp.MustCompile(`^[0-9]+$`)

// compareVersions orders x.y.z releases, treating any prerelease suffix as
// lower than the matching final release.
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

// ------------------------------------------------------------- metadata

func fetchReleaseMetadata(cfg *Config, version, tag string) (*releaseDoc, error) {
	if cfg.Source.MetadataVersionURL != "" {
		url := expand(cfg.Source.MetadataVersionURL, map[string]string{"version": version})
		var doc releaseDoc
		if err := getJSON(url, &doc); err == nil && len(doc.Assets) > 0 {
			info("metadata from releases.openai.com (%d assets)", len(doc.Assets))
			return &doc, nil
		}
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", cfg.Source.Owner, cfg.Source.Repo, tag)
	var doc releaseDoc
	if err := getJSON(url, &doc); err != nil {
		return nil, fmt.Errorf("fetching release metadata for %s: %w", tag, err)
	}
	info("metadata from the GitHub API (%d assets)", len(doc.Assets))
	return &doc, nil
}

func fetchGitHubRelease(cfg *Config, tag string) (*releaseDoc, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", cfg.Source.Owner, cfg.Source.Repo, tag)
	var doc releaseDoc
	if err := getJSON(url, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// ------------------------------------------------------------ packaging

// The package installed here is built locally and never published.
//
// A winget package installs exactly one archive per architecture and places
// only the files inside it, and the Codex release splits binaries that have to
// end up in one directory: codex-<target>.exe.zip carries codex.exe alongside
// codex-command-runner.exe and codex-windows-sandbox-setup.exe, while
// codex-code-mode-host.exe ships as its own asset even though codex resolves it
// next to its own executable (codex-rs/install-context). Merging them is what
// lets one winget package own every file, so uninstall takes all of them away.
//
// Each source asset is checked against the sha256 in the release metadata. The
// merged archive is this tool's own output, so its InstallerSha256 is read back
// off the finished file.
var downloadClient = &http.Client{Timeout: 300 * time.Second}

var digestRe = regexp.MustCompile(`^sha256:([0-9a-fA-F]{64})$`)

type localPackage struct {
	Path   string
	URL    string
	Sha256 string
	Nested []nestedFile
}

// buildPackage produces the archive the manifest describes, reusing the one a
// previous run left in dist when it is still intact.
func buildPackage(repoRoot string, cfg *Config, arch ArchSpec, version, tag string, force bool) (localPackage, error) {
	distDir := filepath.Join(repoRoot, "dist", version)
	dest := filepath.Join(distDir, arch.Asset)

	pkg, err := existingPackage(dest, arch, force)
	if err != nil {
		return localPackage{}, err
	}
	if pkg.Path == "" {
		meta, err := fetchReleaseMetadata(cfg, version, tag)
		if err != nil {
			return localPackage{}, err
		}
		step("Building the %s archive", arch.Architecture)
		if pkg, err = repack(cfg, arch, tag, meta, distDir); err != nil {
			return localPackage{}, err
		}
	} else {
		step("Reusing the archive in %s", rel(repoRoot, distDir))
	}
	info("%s  sha256 %s  %d files", rel(repoRoot, pkg.Path), pkg.Sha256[:16]+"...", len(pkg.Nested))
	return pkg, nil
}

// existingPackage returns the archive a previous run left in dist so that
// reinstalling a version does not download it again. It reports an empty
// localPackage when there is nothing usable to reuse. Being this tool's own
// output, the archive has no upstream digest to check against; it is re-read
// and re-hashed rather than trusted.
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

// repack writes a single archive holding the installer asset's entries plus the
// bundled assets, each renamed to the name codex expects to find. Entries are
// copied in their already-compressed form, so this never recompresses ~100MB.
func repack(cfg *Config, arch ArchSpec, tag string, meta *releaseDoc, destDir string) (localPackage, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return localPackage{}, err
	}

	// The installer asset first, keeping its entry names, then each bundled
	// asset renamed on the way in.
	sources := append([]BundledAsset{{Asset: arch.Asset}}, arch.BundledAssets...)
	archives := make([]*zip.ReadCloser, 0, len(sources))
	defer func() {
		for _, a := range archives {
			a.Close()
		}
	}()

	dest := filepath.Join(destDir, arch.Asset)
	out, err := os.Create(dest)
	if err != nil {
		return localPackage{}, err
	}
	defer out.Close()
	zw := zip.NewWriter(out)

	names := make([]string, 0, 8)
	for _, src := range sources {
		local, err := fetchAsset(cfg, src.Asset, tag, meta)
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

// copyEntries copies entries from one source archive into the package being
// built. A source with no EntryPattern contributes every file under its own
// name; one with a pattern contributes just the matching entry, renamed.
func copyEntries(zw *zip.Writer, zr *zip.ReadCloser, src BundledAsset) ([]string, error) {
	if src.EntryPattern == "" {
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

	re, err := regexp.Compile(src.EntryPattern)
	if err != nil {
		return nil, fmt.Errorf("bad entryPattern: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !re.MatchString(path.Base(f.Name)) {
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
	return nil, fmt.Errorf("no entry matched %q", src.EntryPattern)
}

func nestedFiles(names []string, arch ArchSpec) ([]nestedFile, error) {
	aliasRe, err := regexp.Compile(arch.AliasEntryPattern)
	if err != nil {
		return nil, fmt.Errorf("bad aliasEntryPattern: %w", err)
	}
	sort.Strings(names)
	nested := make([]nestedFile, 0, len(names))
	aliased := false
	for _, n := range names {
		nf := nestedFile{RelativeFilePath: n}
		if aliasRe.MatchString(n) {
			nf.PortableCommandAlias = arch.PortableCommandAlias
			aliased = true
		}
		nested = append(nested, nf)
	}
	if !aliased {
		return nil, fmt.Errorf("no entry matched aliasEntryPattern %q (entries: %s)",
			arch.AliasEntryPattern, strings.Join(names, ", "))
	}
	return nested, nil
}

// fetchAsset downloads a release asset to a temp file and checks it against the
// digest in the release metadata, the same value the published manifest's
// InstallerSha256 carries. The caller removes the file.
func fetchAsset(cfg *Config, name, tag string, meta *releaseDoc) (string, error) {
	a, ok := meta.findAsset(name)
	if !ok {
		return "", fmt.Errorf("asset %q not found in the release", name)
	}
	m := digestRe.FindStringSubmatch(a.Digest)
	if m == nil {
		return "", fmt.Errorf("asset %q has no usable sha256 digest (got %q)", name, a.Digest)
	}
	want := strings.ToUpper(m[1])
	url := expand(cfg.Source.DownloadURLPattern, map[string]string{
		"owner": cfg.Source.Owner, "repo": cfg.Source.Repo, "tag": tag, "asset": name,
	})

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

// serveLoopback serves dir on a loopback port for as long as the returned stop
// function has not been called. The port is fixed rather than kernel-assigned so
// that the InstallerUrl written into the manifest stays the same on every run.
func serveLoopback(dir string, port int) (func(), error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("serving %s: %w (pass -port to pick another)", dir, err)
	}
	srv := &http.Server{Handler: http.FileServer(http.Dir(dir))}
	go srv.Serve(ln)
	return func() { srv.Close() }, nil
}

// hostArch picks the ArchSpec for the machine doing the installing, the only
// one a local install needs.
func hostArch(cfg *Config) (ArchSpec, bool) {
	want := map[string]string{"amd64": "x64", "arm64": "arm64", "386": "x86"}[runtime.GOARCH]
	for _, a := range cfg.Installer.Architectures {
		if a.Architecture == want {
			return a, true
		}
	}
	return ArchSpec{}, false
}

// -------------------------------------------------------------- rendering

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

// yamlScalar emits a plain scalar where that is unambiguous and a single-quoted
// one otherwise, so values like "OpenAI, Inc." stay readable.
func yamlScalar(s string) string {
	if s == "" {
		return "''"
	}
	needsQuote := strings.ContainsAny(s, "\n\"'#") ||
		strings.Contains(s, ": ") ||
		strings.HasSuffix(s, ":") ||
		strings.TrimSpace(s) != s ||
		strings.ContainsAny(s[:1], "-?:,[]{}&*!|>%@`")
	switch strings.ToLower(s) {
	case "true", "false", "yes", "no", "on", "off", "null", "~":
		needsQuote = true
	}
	if !needsQuote {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func indent(n int, s string) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n")
}

// cleanNotes makes a GitHub release body safe for a YAML block scalar and keeps
// it inside the schema's length limit.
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

// ----------------------------------------------------------------- utils

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", definitionFile, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", definitionFile, err)
	}
	if cfg.PackageIdentifier == "" {
		return nil, errors.New("packageIdentifier is required")
	}
	if len(cfg.Installer.Architectures) == 0 {
		return nil, errors.New("at least one installer.architectures entry is required")
	}
	return &cfg, nil
}

// manifestDir mirrors the winget-pkgs layout: manifests/<first letter>/<Publisher>/<Package>/<version>.
func manifestDir(root, identifier, version string) string {
	parts := strings.Split(identifier, ".")
	segs := []string{root, strings.ToLower(identifier[:1])}
	segs = append(segs, parts...)
	segs = append(segs, version)
	return filepath.Join(segs...)
}

func expand(pattern string, vars map[string]string) string {
	out := pattern
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return out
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
	return "", fmt.Errorf("could not locate the repo root (no %s found in any parent)", definitionFile)
}

func ascendTo(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, definitionFile)); err == nil {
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
