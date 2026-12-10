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
downloads and verifies it into `dist/<tool>/<version>/`, generates manifests in
`manifests/<letter>/<Publisher>/<Name>/<version>/`, validates them, and
installs the package. New releases install as soon as the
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
- `curl.exe`, included with Windows 10 1803 and later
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
| `-force` | `false` | Download or rebuild an installer already in `dist/` |
| `-port` | `8797` | Loopback port WinGet installs from |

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

Every tool goes through the same steps:

1. Resolves the release the way the vendor's official installer does.
2. Downloads it with `curl.exe`, which shows the download's progress, and
   verifies its SHA-256.
3. Checks that the binary's `--version` reports the expected version, and
   keeps the installer in `dist/<tool>/<version>/`. Later runs reuse it unless
   `-force` is set.
4. Generates and validates the manifests.
5. Serves the installer on loopback while WinGet installs it.

The files in `dist/` and `manifests/` are local build artifacts and are not
published. Delete old versions from `dist/` to free space.

### Codex

Codex follows the official
[`install.ps1`](https://chatgpt.com/codex/install.ps1):

- Release metadata comes from `releases.openai.com`, with GitHub as fallback.
- The download is `codex-package-<target>.tar.gz`, verified against
  `codex-package_SHA256SUMS`. Releases without that package use the platform
  npm package instead. Downloads that fail or do not match are retried from
  GitHub Releases.
- The release is unpacked in the installer's layout (`bin\`, `codex-path\`,
  `codex-resources\`) and repacked as a zip, since WinGet cannot install a
  `.tar.gz`. The layout is kept whole because the app-server daemon refuses
  packages with missing files, including `codex-path\rg.exe`. The zip that
  winget-pkgs installs also contains the full package, adapted to its root-level
  executable layout.
- The manifest exposes `bin\codex.exe` as `codex`.
- Codex's app-server daemon runs its own copy of a CLI package, from
  `%USERPROFILE%\.codex\packages\app-server-daemon`, which WinGet upgrades
  leave behind. If that copy is another version, older or newer, the install
  runs the installed `codex app-server daemon update --from-cli`. Codex asks
  before it copies the package, and warns when restarting a running daemon
  would interrupt work in it. The copy is pinned, so Codex's own updater
  leaves it alone. Codex refuses to update from an elevated shell or without a
  terminal to ask in; agent-winget then prints the command to run.

### Claude Code

Claude Code follows the official
[`install.ps1`](https://claude.ai/install.ps1):

- The version comes from the `latest` or `stable` channel on
  `downloads.claude.ai`.
- The download is that version's `claude.exe`, verified against the SHA-256 in
  its `manifest.json`.
- The manifest installs `claude.exe` as a portable package, with release notes
  from [`CHANGELOG.md`](https://github.com/anthropics/claude-code/blob/HEAD/CHANGELOG.md).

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
