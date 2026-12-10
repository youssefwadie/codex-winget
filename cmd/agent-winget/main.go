// Command agent-winget builds WinGet packages for AI coding agent CLIs from
// their vendors' release channels and installs them locally.
//
// Each tool resolves, downloads and verifies releases the way its vendor's
// official Windows installer does:
//
//   - codex:  https://chatgpt.com/codex/install.ps1
//   - claude: https://claude.ai/install.ps1
package main

import (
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
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"
)

const (
	repoMarker            = "go.mod"
	manifestVersion       = "1.12.0"
	defaultLocale         = "en-US"
	releaseNotesMaxLength = 9800
)

// A tool is a CLI that agent-winget packages.
type tool struct {
	Name       string // subcommand, and the templates/<Name>/ directory
	Title      string
	Identifier string // WinGet PackageIdentifier
	Command    string // command WinGet puts on PATH
	// Channels lists the accepted -channel values. The first is the default.
	Channels []string
	Build    func(buildRequest) (*build, error)
	// AfterInstall, if set, runs once WinGet has installed version. Its
	// errors are warnings: the package is installed either way.
	AfterInstall func(version string) error
}

var tools = []tool{codexTool, claudeTool}

func findTool(name string) (tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return tool{}, false
}

type buildRequest struct {
	RepoRoot string
	DistRoot string // dist/<tool>; each version goes in its own directory
	Version  string // as given on the command line
	Channel  string
	Arch     string // WinGet architecture: x64 or arm64
	Force    bool   // download or rebuild an installer already in DistRoot
}

// build is a resolved release and the installer WinGet installs it from.
type build struct {
	Version             string
	InstallerType       string
	NestedInstallerType string
	Installer           installerEntry
	// File is the verified installer in DistRoot. run serves it on loopback
	// while WinGet installs it, and sets Installer.InstallerUrl to match.
	File string

	ReleaseDate     string
	ReleaseNotes    string
	ReleaseNotesUrl string
}

// manifestData is what the manifest templates render.
type manifestData struct {
	PackageIdentifier string
	Command           string
	ManifestVersion   string
	DefaultLocale     string
	build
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

type options struct {
	Version    string
	Channel    string
	OutRoot    string
	PkgOnly    bool
	NoValidate bool
	Force      bool
	Port       int
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

func main() {
	t, opts, err := parseArgs(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		os.Exit(2)
	}
	if err := run(t, opts); err != nil {
		fmt.Fprintf(os.Stderr, "\nerror: %v\n", err)
		os.Exit(1)
	}
}

// parseArgs parses "<tool> [flags]". It reports usage errors to out itself.
func parseArgs(args []string, out io.Writer) (tool, options, error) {
	var o options
	fs := flag.NewFlagSet("agent-winget", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&o.Version, "version", "latest", "release version to build, or 'latest' for the newest on the channel")
	fs.StringVar(&o.Channel, "channel", "", "release channel (default: the tool's default channel)")
	fs.StringVar(&o.OutRoot, "out", "", "manifest output root (default <repo>/manifests)")
	fs.BoolVar(&o.PkgOnly, "package", false, "build and validate the package without installing it")
	fs.BoolVar(&o.NoValidate, "no-validate", false, "skip 'winget validate'")
	fs.BoolVar(&o.Force, "force", false, "download or rebuild the installer even if this version is already in dist/")
	fs.IntVar(&o.Port, "port", 8797, "loopback port WinGet downloads the installer from")
	fs.Usage = func() { usage(fs) }

	fail := func(format string, a ...any) (tool, options, error) {
		err := fmt.Errorf(format, a...)
		fmt.Fprintf(out, "error: %v\n\n", err)
		fs.Usage()
		return tool{}, options{}, err
	}

	if len(args) == 0 {
		return fail("no tool given")
	}
	switch args[0] {
	case "-h", "-help", "--help", "help":
		fs.Usage()
		return tool{}, options{}, flag.ErrHelp
	}
	t, ok := findTool(args[0])
	if !ok {
		return fail("unknown tool %q", args[0])
	}
	if err := fs.Parse(args[1:]); err != nil {
		return tool{}, options{}, err
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	if o.Channel == "" {
		o.Channel = t.Channels[0]
	} else if !slices.Contains(t.Channels, o.Channel) {
		return fail("%s has no %q channel; use one of: %s", t.Name, o.Channel, strings.Join(t.Channels, ", "))
	}
	return t, o, nil
}

func usage(fs *flag.FlagSet) {
	w := fs.Output()
	fmt.Fprint(w, `agent-winget - build WinGet packages for AI coding agent CLIs and install them locally

usage:
  agent-winget <tool> [flags]

tools:
`)
	for _, t := range tools {
		channels := append([]string{t.Channels[0] + " (default)"}, t.Channels[1:]...)
		fmt.Fprintf(w, "  %-8s %s (%s); channels: %s\n", t.Name, t.Title, t.Identifier, strings.Join(channels, ", "))
	}
	fmt.Fprint(w, `
examples:
  agent-winget codex                    build the latest stable Codex release and install it
  agent-winget codex -channel any       use the newest Codex release, prereleases included
  agent-winget claude                   install the latest Claude Code release
  agent-winget claude -channel stable   install Claude Code from its stable channel
  agent-winget claude -package          generate and validate the manifests, without installing
  agent-winget codex -version 0.149.0   pin a specific version

flags:
`)
	fs.PrintDefaults()
}

func run(t tool, o options) error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	if o.OutRoot == "" {
		o.OutRoot = filepath.Join(repoRoot, "manifests")
	}

	step(t.Identifier)

	arch, ok := hostArch()
	if !ok {
		return fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}

	b, err := t.Build(buildRequest{
		RepoRoot: repoRoot,
		DistRoot: filepath.Join(repoRoot, "dist", t.Name),
		Version:  o.Version,
		Channel:  o.Channel,
		Arch:     arch,
		Force:    o.Force,
	})
	if err != nil {
		return err
	}
	b.Installer.InstallerUrl = fmt.Sprintf("http://127.0.0.1:%d/%s", o.Port, filepath.Base(b.File))

	outDir := manifestDir(o.OutRoot, t.Identifier, b.Version)
	data := manifestData{
		PackageIdentifier: t.Identifier,
		Command:           t.Command,
		ManifestVersion:   manifestVersion,
		DefaultLocale:     defaultLocale,
		build:             *b,
	}
	step("Writing manifests to %s", rel(repoRoot, outDir))
	if err := writeManifests(repoRoot, t.Name, outDir, data); err != nil {
		return err
	}

	if !o.NoValidate {
		step("Validating")
		if err := runCmd("winget", "validate", "--manifest", outDir); err != nil {
			return fmt.Errorf("validation failed: %w", err)
		}
	}

	if o.PkgOnly {
		fmt.Printf("\nBuilt, not installed. Install it with:\n  go run ./cmd/agent-winget %s -version %s\n", t.Name, b.Version)
		return nil
	}

	stop, err := serveLoopback(filepath.Dir(b.File), o.Port)
	if err != nil {
		return err
	}
	defer stop()

	step("Installing from %s", b.Installer.InstallerUrl)
	if err := runCmd("winget", "install", "--manifest", outDir,
		"--accept-package-agreements", "--accept-source-agreements"); err != nil {
		return fmt.Errorf("install failed: %w", err)
	}
	step("Installed %s %s", t.Identifier, b.Version)
	if t.AfterInstall != nil {
		if err := t.AfterInstall(b.Version); err != nil {
			fmt.Fprintf(os.Stderr, "\nwarning: %v\n", err)
		}
	}
	return nil
}

// writeManifests renders the shared version and installer manifests and the
// tool's own locale manifest, which holds its package metadata.
func writeManifests(repoRoot, toolName, outDir string, data manifestData) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	id := data.PackageIdentifier
	files := []struct{ tmpl, name string }{
		{"version.yaml.tmpl", id + ".yaml"},
		{"installer.yaml.tmpl", id + ".installer.yaml"},
		{filepath.Join(toolName, "locale.yaml.tmpl"), id + ".locale." + data.DefaultLocale + ".yaml"},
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

func hostArch() (string, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return "x64", true
	case "arm64":
		return "arm64", true
	}
	return "", false
}

var hexDigestRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func httpGet(url, accept string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "agent-winget")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("GET %s: %s: %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

func getJSON(url string, v any) error {
	resp, err := httpGet(url, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

func getText(url string) (string, error) {
	resp, err := httpGet(url, "text/plain")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return string(body), err
}

// download saves url to dest with curl.exe, which ships with Windows and
// shows the download's progress.
func download(url, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	cmd := exec.Command("curl.exe", "--fail", "--location", "--progress-bar",
		// Give up on a connection or transfer that stalls instead of hanging.
		"--connect-timeout", "30", "--speed-limit", "1", "--speed-time", "60",
		"--output", dest, url)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("downloading %s: curl %w", url, err)
	}
	return nil
}

// verifySha256 checks the file at path against the hex digest want.
func verifySha256(path, want string) error {
	got, err := sha256File(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("%s: sha256 mismatch: got %s, want %s", filepath.Base(path), got, strings.ToUpper(want))
	}
	if fi, err := os.Stat(path); err == nil {
		info("%-46s %6.1f MiB  sha256 verified", filepath.Base(path), mib(fi.Size()))
	}
	return nil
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

// versionOutputRe matches the first version in --version output, which is
// "codex-cli 0.167.0" for Codex and "2.1.319 (Claude Code)" for Claude Code.
var versionOutputRe = regexp.MustCompile(`[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?`)

// checkVersion checks that exe --version reports version want.
func checkVersion(exe, want string) error {
	name := filepath.Base(exe)
	out, err := exec.Command(exe, "--version").Output()
	if err != nil {
		return fmt.Errorf("%s --version: %w", name, err)
	}
	if got := versionOutputRe.FindString(string(out)); got != want {
		return fmt.Errorf("%s --version printed %q, want version %s", name, strings.TrimSpace(string(out)), want)
	}
	info("%s reports %s", name, want)
	return nil
}

func isoDate(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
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

func mib(n int64) float64 { return float64(n) / (1 << 20) }
