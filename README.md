# codex-winget

Builds a WinGet package for the **OpenAI Codex CLI** from its GitHub releases and
installs it locally.

It exists because [winget-pkgs upstream](https://github.com/microsoft/winget-pkgs/tree/master/manifests/o/OpenAI/Codex) lags badly — it sits at **0.146.1** while
[`openai/codex`](https://github.com/openai/codex/releases) stable is **0.150.1**.

```
go run ./cmd/codex-winget
```

That resolves the latest stable release, assembles the package under
`dist/<version>/`, writes the manifest that describes it under
`manifests/o/OpenAI/Codex/<version>/`, validates it, and installs. No GitHub token.

`-package` stops after building and validating.

## Scope

This is deliberately Codex-specific. It handles exactly one installer shape: a
**zip of portable exes**. An MSI, an Inno installer, or a single-exe portable would
each need different templates — this is not a general winget packaging tool and
doesn't pretend to be.

It builds for the architecture it is running on. The archive is a local build
artifact, and you can only install the one your machine runs.

## The package is assembled, not adopted

`codex.exe` expects some of its helpers to sit next to it. From
`codex-rs/install-context/src/lib.rs`, when the install is not one of the layouts the
official installer produces, it resolves them against the directory of the running
executable:

```rust
current_exe.parent().join("codex-code-mode-host.exe")   // if is_file() → use it
```

A winget portable install is exactly that case. `codex-<target>.exe.zip` bundles two
of those helpers under the unsuffixed names the resolver wants —
`codex-command-runner.exe` and `codex-windows-sandbox-setup.exe` — but not
`codex-code-mode-host.exe`, which ships as its own release asset. Installing that
archive as it ships would leave a file Codex looks for missing.

A winget package installs exactly one archive and places only the files inside it,
so this cannot be expressed in a manifest. The archive is built instead:

| | |
|---|---|
| Downloads | the installer asset and each `bundledAssets` entry, each checked against its release `sha256:` digest |
| Merges | entries are copied in their already-compressed form — ~104 MB is never recompressed |
| Renames | `codex-code-mode-host-<target>.exe` → `codex-code-mode-host.exe`, the name the resolver looks for |
| Writes | `dist/<version>/`, and nothing is published |
| Serves | loopback HTTP while winget downloads — the schema pins `InstallerUrl` to `^([Hh][Tt][Tt][Pp][Ss]?)://.+$` and rejects a file path |

The result is one package winget owns completely. All four binaries are
`NestedInstallerFiles`, so `winget uninstall` takes away the package directory, the
command aliases, and the ARP entry, leaving nothing behind.

If `codex-code-mode-host.exe` is ever added to `codex-<target>.exe.zip`, deleting the
`bundledAssets` block from `codex.json` reverts this: the nested file list is read off
the archive, so the binary would be picked up on its own.

Nothing is broken today either way. `code_mode` is `Stage::UnderDevelopment` with
`default_enabled: false` in 0.150.1; `code_mode_host` is `Stage::Stable` and default
true, but only selects the transport once `code_mode` is on.

## The manifest describes the archive

There is one manifest and it is generated from the finished file — the nested file
list is read out of the archive and `InstallerSha256` is hashed off it, rather than
predicted from release metadata. Nothing describes a package that isn't the one being
installed.

Repacking is deterministic: entry order and headers come from the source archives, so
rebuilding a version reproduces the same bytes and the same hash.

```
$ go run ./cmd/codex-winget -package -force
    dist\0.150.1\codex-x86_64-pc-windows-msvc.exe.zip  sha256 064B3A0238461511...  4 files
```

winget checks that hash independently on every install and reports
**"Successfully verified installer hash"**.

## Why not komac or wingetcreate

Both were tried against this package first. Both are blocked:

| Tool | Result |
|---|---|
| **komac** | Demands a valid GitHub PAT **even for `--dry-run`**. No token, no manifests. |
| **wingetcreate** | Runs tokenless, but validates *every* `NestedInstallerFiles` entry against the *first* archive it downloads. Codex has different nested files per architecture, so it looks for `codex-aarch64-...exe` inside the x64 zip and fails: *"Nested installer not found in zip archive. Please use the interactive mode."* Passing `'<url>|arm64'` does not help. |

Neither could produce this package anyway. Both describe an archive that already
exists; here the archive is built first and then described.

## Layout

```
codex.json                            # asset names, dependencies, locale metadata — edit this
templates/*.yaml.tmpl                 # the manifest shape — edit this
cmd/codex-winget/main.go              # the tool
manifests/o/OpenAI/Codex/<version>/   # the manifest for the built archive
dist/<version>/                       # the archive itself (gitignored)
```

`codex.json` holds everything that varies: the repo, `tagPattern` (`rust-v{version}`,
since upstream tags and winget versions differ), per-arch asset names, the
`aliasEntryPattern` that decides which nested exe gets `PortableCommandAlias: codex`,
dependencies, `bundledAssets`, and the locale block.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-version` | `latest` | A specific version, or `latest` |
| `-channel` | `stable` | `any` also considers prereleases |
| `-package` | off | Build and validate without installing |
| `-force` | off | Rebuild the archive even if this version was already built |
| `-no-validate` | off | Skip `winget validate` |
| `-port` | `8797` | Loopback port winget downloads the archive from |
| `-out` | `./manifests` | Manifest output root |

```bash
go run ./cmd/codex-winget                     # latest stable -> 0.150.1, installed
go run ./cmd/codex-winget -package            # build and validate only
go run ./cmd/codex-winget -channel any        # newest of any kind -> 0.151.0-alpha.8
go run ./cmd/codex-winget -version 0.149.0    # pin
```

Re-running is safe. A version already built in `dist/` is reused rather than
downloaded again — first build of a version moves ~127 MB, later runs a few seconds —
and installing over the same version reinstalls cleanly.

Versions are compared properly rather than trusting API order — GitHub lists releases
by creation date, which had 0.150.1 ahead of the newer 0.151.0-alpha.8.

## Relationship to the official installer

Metadata handling is modelled on `chatgpt.com/codex/install.ps1`: it prefers
`releases.openai.com/codex` and falls back to the GitHub API, reads SHA-256 from the
asset's `sha256:` digest, and normalizes `rust-v0.150.1` to `0.150.1` — all the same
as the official script.

The install path deliberately differs. The official script unpacks
`codex-package-<target>.tar.gz` into `~/.codex/packages/standalone`, manages junctions
and PATH itself, and vendors `rg.exe`. Here winget owns installation, so this builds
on the `.exe.zip` assets (winget supports `zip` + nested portable, not `tar.gz`) and
declares ripgrep as a `BurntSushi.ripgrep.MSVC` dependency. `install.ps1` never touches
the `.exe.zip` assets, which is why their missing code-mode host is this project's
problem and not its own.

`Test-PackageContentsAreComplete` in `install.ps1` is the authoritative list of what an
official install lays down. Each line has an equivalent here:

| Official (`~/.codex/packages/standalone/releases/<ver>-<target>/`) | Here (winget package directory) |
|---|---|
| `bin/codex.exe` | `codex-<target>.exe`, aliased to `codex` |
| `bin/codex-code-mode-host.exe` | `codex-code-mode-host.exe`, merged in from its own asset |
| `codex-resources/codex-command-runner.exe` | flat sibling — the resolver checks the executable's own directory |
| `codex-resources/codex-windows-sandbox-setup.exe` | flat sibling, same |
| `codex-path/rg.exe` | `BurntSushi.ripgrep.MSVC` dependency — with no package layout, `rg_command()` returns bare `rg.exe` and finds it on PATH |
| `codex-package.json` | absent, and only read by `package_manifest()` for version metadata |

Leaving out `codex-package.json` is what keeps the flat layout working.
`CodexPackageLayout::from_exe` only recognises a package when the executable's parent
directory is named `bin` or `codex-resources` **and** a sibling `codex-package.json`
exists. Neither holds for a winget package directory, so the install is
`InstallMethod::Other` and every helper resolves against the executable's own
directory — exactly what winget produces.

**Worth knowing:** the official installer detects npm- and bun-managed Codex installs,
but not winget-managed ones. If you run `install.ps1` later it will not see this
install, and you'll end up with two Codex binaries with PATH order deciding which
runs. Pick one mechanism; `winget uninstall OpenAI.Codex` backs this one out cleanly.

## Requirements

- Go 1.27+ (stdlib only, no dependencies)
- winget with `LocalManifestFiles` enabled:
  ```
  winget settings --enable LocalManifestFiles
  ```
