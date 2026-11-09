# agent-winget

Build and install AI coding agent CLIs as local WinGet packages, straight
from their vendors' release channels:

| Tool | Package | Source |
|---|---|---|
| `codex` | [`OpenAI.Codex`](https://github.com/microsoft/winget-pkgs/tree/master/manifests/o/OpenAI/Codex) | [openai/codex](https://github.com/openai/codex) |
| `claude` | [`Anthropic.ClaudeCode`](https://github.com/microsoft/winget-pkgs/tree/master/manifests/a/Anthropic/ClaudeCode) | [anthropics/claude-code](https://github.com/anthropics/claude-code) |

```powershell
go run ./cmd/agent-winget codex
go run ./cmd/agent-winget claude
```

Each command resolves the newest release on the tool's default channel,
generates manifests in `manifests/<letter>/<Publisher>/<Name>/<version>/`,
validates them, and installs the package. New releases install as soon as the
vendor publishes them, without waiting for
[winget-pkgs](https://github.com/microsoft/winget-pkgs) to catch up. No GitHub
token is required.

The packages use the winget-pkgs identifiers, but WinGet records a local
manifest install separately from a winget-pkgs install of the same package
(for example `Anthropic.ClaudeCode__DefaultSource` next to
`Anthropic.ClaudeCode_Microsoft.Winget.Source_8wekyb3d8bbwe`), and both
compete for the same command. If the package is already installed from
winget-pkgs, uninstall it first.

## Requirements

- Windows x64 or arm64
- Go 1.27 or newer
- WinGet with local manifests enabled:

  ```powershell
  winget settings --enable LocalManifestFiles
  ```

## Usage

```text
go run ./cmd/agent-winget <tool> [flags]
```

| Flag | Default | Description |
|---|---|---|
| `-version` | `latest` | Release version to use; `latest` is the newest on the channel |
| `-channel` | per tool | Release channel, see below |
| `-package` | `false` | Build and validate without installing |
| `-no-validate` | `false` | Skip `winget validate` |
| `-out` | `./manifests` | Manifest output root |
| `-force` | `false` | Codex: rebuild an existing archive |
| `-port` | `8797` | Codex: loopback port used during installation |

| Tool | Channels |
|---|---|
| `codex` | `stable` (default), `any` to include prereleases |
| `claude` | `latest` (default), `stable` for the slower channel |

The defaults match each vendor's official installer.

Examples:

```powershell
# Build and install the latest stable Codex release
go run ./cmd/agent-winget codex

# Install the latest Claude Code release, or the one on its stable channel
go run ./cmd/agent-winget claude
go run ./cmd/agent-winget claude -channel stable

# Build and validate without installing
go run ./cmd/agent-winget codex -package

# Include Codex prereleases
go run ./cmd/agent-winget codex -channel any

# Install a specific version
go run ./cmd/agent-winget codex -version 0.150.1
go run ./cmd/agent-winget claude -version 2.1.317
```

## How it works

### Codex

Codex is packaged the way the official
[`install.ps1`](https://chatgpt.com/codex/install.ps1) installs it:

1. Reads release metadata from `releases.openai.com`, with GitHub as fallback.
2. Downloads `codex-package-<target>.tar.gz` and verifies it against
   `codex-package_SHA256SUMS`. Releases without that package use the platform
   npm package instead. Downloads that fail or do not match are retried from
   GitHub Releases.
3. Unpacks the release in the installer's layout (`bin\`, `codex-path\`,
   `codex-resources\`), checks that `bin\codex.exe --version` reports the
   expected version, and repacks it as a zip in `dist/codex/<version>/`. The
   layout is kept whole because the app-server daemon refuses packages with
   missing files, including `codex-path\rg.exe`.
4. Generates and validates a manifest that exposes `bin\codex.exe` as `codex`.
5. Serves the archive on loopback while WinGet installs it.

Existing archives in `dist/codex/` are reused unless `-force` is set.

### Claude Code

Claude Code is resolved the way the official
[`install.ps1`](https://claude.ai/install.ps1) resolves it:

1. Reads the version from the `latest` or `stable` channel on
   `downloads.claude.ai`.
2. Reads that version's `manifest.json` for the SHA-256 of the platform's
   `claude.exe`.
3. Generates and validates a `portable` manifest that points WinGet at
   `claude.exe` on `downloads.claude.ai`, with release notes from
   [`CHANGELOG.md`](https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md).
   WinGet downloads the file and checks its SHA-256 during installation, so
   nothing is built or served locally.

The generated archives and manifests are local build artifacts and are not
published.

## Project layout

- `cmd/agent-winget/main.go` contains the command line, manifest generation and
  installation.
- `cmd/agent-winget/codex.go` and `cmd/agent-winget/claude.go` resolve and
  package each tool.
- `templates/` contains the shared version and installer manifest templates,
  and `templates/<tool>/locale.yaml.tmpl` holds each package's metadata.

To add a tool, define a `tool` with a `Build` function, add it to `tools` in
`main.go`, and add its `templates/<tool>/locale.yaml.tmpl`.

## Development

The implementation uses only the Go standard library.

```powershell
go test ./...
go vet ./...
go build ./cmd/agent-winget
```

Uninstall a package with:

```powershell
winget uninstall --id OpenAI.Codex
winget uninstall --id Anthropic.ClaudeCode
```
