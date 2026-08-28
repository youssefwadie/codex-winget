# codex-winget

Build and install an OpenAI Codex CLI release as a local WinGet package.

```powershell
go run ./cmd/codex-winget
```

The command resolves the latest stable release, builds the package in
`dist/<version>/`, generates manifests in
`manifests/o/OpenAI/Codex/<version>/`, validates them, and installs the package.
No GitHub token is required.

## Requirements

- Windows x64 or arm64
- Go 1.27 or newer
- WinGet with local manifests enabled:

  ```powershell
  winget settings --enable LocalManifestFiles
  ```

## Usage

```text
go run ./cmd/codex-winget [flags]
```

| Flag | Default | Description |
|---|---|---|
| `-version` | `latest` | Release version to use |
| `-channel` | `stable` | Use `any` to include prereleases |
| `-package` | `false` | Build and validate without installing |
| `-force` | `false` | Rebuild an existing package |
| `-no-validate` | `false` | Skip `winget validate` |
| `-port` | `8797` | Loopback port used during installation |
| `-out` | `./manifests` | Manifest output root |

Examples:

```powershell
# Build and install the latest stable release
go run ./cmd/codex-winget

# Build and validate without installing
go run ./cmd/codex-winget -package

# Include prereleases
go run ./cmd/codex-winget -channel any

# Install a specific version
go run ./cmd/codex-winget -version 0.150.1
```

Existing packages in `dist/` are reused unless `-force` is set.

## How it works

1. Reads release metadata from `releases.openai.com`, with GitHub as fallback.
2. Downloads the assets for the current architecture and verifies their SHA-256
   digests.
3. Combines the required executables into one archive.
4. Generates and validates a manifest from that archive.
5. Serves the archive on loopback while WinGet installs it.

The generated archive and manifests are local build artifacts and are not
published.

## Project layout

- `templates/` contains the WinGet manifest templates and package metadata.
- `cmd/codex-winget/main.go` contains the application.

## Development

The implementation uses only the Go standard library.

```powershell
go test ./...
go vet ./...
go build ./cmd/codex-winget
```

Uninstall the package with:

```powershell
winget uninstall --id OpenAI.Codex
```
