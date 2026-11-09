package main

// Claude Code release resolution and verification follow the official
// installer at https://claude.ai/install.ps1: a channel names the version,
// and <version>/manifest.json lists each platform binary's sha256.

import (
	"fmt"
	"regexp"
	"strings"
)

var claudeTool = tool{
	Name:       "claude",
	Title:      "Claude Code",
	Identifier: "Anthropic.ClaudeCode",
	Command:    "claude",
	Channels:   []string{"latest", "stable"},
	Build:      buildClaude,
}

const (
	claudeReleasesURL  = "https://downloads.claude.ai/claude-code-releases"
	claudeChangelogURL = "https://raw.githubusercontent.com/anthropics/claude-code/HEAD/CHANGELOG.md"
)

// claudeManifest is <version>/manifest.json.
type claudeManifest struct {
	Version   string `json:"version"`
	BuildDate string `json:"buildDate"`
	Platforms map[string]struct {
		Checksum string `json:"checksum"`
		Size     int64  `json:"size"`
	} `json:"platforms"`
}

var claudeVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)

// buildClaude points WinGet at the release's claude.exe, which it installs as
// a portable package and checks against the manifest's sha256.
func buildClaude(req buildRequest) (*build, error) {
	version, err := resolveClaudeVersion(req.Version, req.Channel)
	if err != nil {
		return nil, err
	}

	var m claudeManifest
	if err := getJSON(fmt.Sprintf("%s/%s/manifest.json", claudeReleasesURL, version), &m); err != nil {
		return nil, fmt.Errorf("fetching the Claude Code %s release manifest: %w", version, err)
	}
	if m.Version != version {
		return nil, fmt.Errorf("release manifest is for %s, not %s", m.Version, version)
	}
	platform := "win32-" + req.Arch
	p, ok := m.Platforms[platform]
	if !ok || !hexDigestRe.MatchString(p.Checksum) {
		return nil, fmt.Errorf("the Claude Code %s release manifest lists no sha256 for %s", version, platform)
	}
	url := fmt.Sprintf("%s/%s/%s/claude.exe", claudeReleasesURL, version, platform)
	info("%s  %.1f MB  sha256 %s...", url, float64(p.Size)/(1<<20), strings.ToUpper(p.Checksum[:16]))

	notes, err := claudeReleaseNotes(version)
	if err != nil {
		info("release notes unavailable (%v); continuing without them", err)
	}
	return &build{
		Version:       version,
		InstallerType: "portable",
		Installer: installerEntry{
			Architecture:    req.Arch,
			InstallerUrl:    url,
			InstallerSha256: strings.ToUpper(p.Checksum),
		},
		ReleaseDate:     isoDate(m.BuildDate),
		ReleaseNotes:    notes,
		ReleaseNotesUrl: "https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md#" + strings.ReplaceAll(version, ".", ""),
	}, nil
}

// resolveClaudeVersion returns the pinned version, or for "latest" the version
// the channel currently points at.
func resolveClaudeVersion(want, channel string) (string, error) {
	version := strings.TrimPrefix(want, "v")
	if version != "" && version != "latest" {
		if !claudeVersionRe.MatchString(version) {
			return "", fmt.Errorf("invalid Claude Code version %q: expected latest or x.y.z[-suffix]", want)
		}
		info("version %s", version)
		return version, nil
	}

	body, err := getText(claudeReleasesURL + "/" + channel)
	if err != nil {
		return "", fmt.Errorf("reading the Claude Code %s channel: %w", channel, err)
	}
	version = strings.TrimSpace(body)
	if !claudeVersionRe.MatchString(version) {
		return "", fmt.Errorf("the Claude Code %s channel returned %q, not a version (downloads.claude.ai may be unreachable or unavailable in your region)", channel, truncate(version, 80))
	}
	info("version %s from the %s channel", version, channel)
	return version, nil
}

func claudeReleaseNotes(version string) (string, error) {
	changelog, err := getText(claudeChangelogURL)
	if err != nil {
		return "", err
	}
	notes, ok := changelogSection(changelog, version)
	if !ok {
		return "", fmt.Errorf("CHANGELOG.md has no entry for %s", version)
	}
	return cleanNotes(notes, releaseNotesMaxLength), nil
}

// changelogSection returns the body under the "## <version>" heading.
func changelogSection(changelog, version string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(changelog, "\r\n", "\n"), "\n")
	start := -1
	for i, l := range lines {
		heading, ok := strings.CutPrefix(l, "## ")
		if !ok {
			continue
		}
		if start >= 0 {
			return strings.Join(lines[start:i], "\n"), true
		}
		if strings.TrimSpace(heading) == version {
			start = i + 1
		}
	}
	if start < 0 {
		return "", false
	}
	return strings.Join(lines[start:], "\n"), true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
