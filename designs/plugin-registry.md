# A plugin registry for the Infracost CLI

**Status:** draft
**Date:** 2026-12-15
**Author:** Christopher Haar (@haarchri)

## Background

The Infracost CLI is plugin-based. Parsers and providers are separate
binaries the CLI discovers in its plugin directory and talks to over gRPC.
Any binary dropped into that directory gets loaded, which is the extension
point this design builds on: the CLI already runs third-party plugins, it
just gives nobody a reasonable way to install one.

First-party plugins install themselves. The CLI downloads them from
`releases.infracost.io`, verifies a sha256, and keeps them updated. A
third-party plugin gets none of that. I maintain
[infracost-parser-crossplane](https://github.com/upbound/infracost-parser-crossplane),
a parser that prices pre-rendered Crossplane manifests, and today its
install instructions are:

```sh
go install github.com/upbound/infracost-parser-crossplane@latest
PLUGIN_DIR="$(infracost plugin list | awk '/^Path:/ {print $2}')"
cp "$(go env GOPATH)/bin/infracost-parser-crossplane" "$PLUGIN_DIR/"
```

That is a non-starter in most enterprises. Developer machines and CI runners
often have no Go toolchain, and security policy forbids compiling and running
unreviewed source from the internet. The people most likely to want a
Crossplane cost parser — platform teams at large companies — are the people
who can't run `go install`.

[infracost/cli#211](https://github.com/infracost/cli/issues/211) asks for
`plugin install`/`uninstall` subcommands backed by "a central registry of
plugins": a GitHub repo of manifests the community extends via pull request,
with "some kind of big warning and confirmation flow" when the plugin isn't
official. kubectl's [krew](https://krew.sigs.k8s.io/) proved this shape works
— a git repo of YAML manifests pointing at checksummed release archives, no
server component, hundreds of community plugins.

That registry now exists at
[haarchri/infracost-plugins](https://github.com/haarchri/infracost-plugins),
and this document is its design.

## Goals

- `infracost plugin install <name>` installs a prebuilt, checksum-verified
  plugin binary. No Go toolchain, no manual copying.
- The full lifecycle works: install, uninstall, update, and list, with
  registry-installed plugins clearly marked.
- Enterprises can mirror the registry and its artifacts internally and switch
  the CLI over with one environment variable.
- Community plugins are reviewed before listing, and installing one shows a
  warning plus confirmation.

It's not a goal to audit plugin code — review vouches that a manifest is
well-formed and points at what it claims, the same promise krew makes. Nor
are `plugin search`, author-side manifest linting, or artifact signatures
(cosign) part of this design; they layer on later without changing the
manifest format.

## Proposal

### What the user runs

```sh
$ infracost plugin install crossplane

┌─────────────────────────────────────────────────────────────────────┐
│   WARNING: community plugin                                         │
│                                                                     │
│   crossplane is maintained by haarchri, not by Infracost.           │
│   Registry entries are reviewed, but the plugin binary runs         │
│   with your user's permissions and can read any file your           │
│   scans can.                                                        │
│                                                                     │
│   Source:   https://github.com/upbound/infracost-parser-crossplane │
│   Version:  v0.2.0 (parser)                                         │
└─────────────────────────────────────────────────────────────────────┘

? Install crossplane v0.2.0? › Yes
✔ Downloaded crossplane v0.2.0

✔ Installed parser plugin crossplane v0.2.0
→ Run `infracost plugin list` to see it, or `infracost scan` to use it
```

`--yes` skips the prompt for CI; a non-interactive session without `--yes`
fails with a message saying so. `install crossplane@v0.2.0` pins a version,
which `plugin update` then holds. `plugin uninstall crossplane` removes the
binary, and `plugin list` marks where each plugin came from:

```
Parsers:
  infracost/terraform      v1.0.0
  infracost/crossplane     v0.2.0   (registry)
  infracost-parser-mine    unknown  (manual)
```

### The registry

One YAML manifest per plugin, in the registry repo under `plugins/<key>.yaml`,
fetched as a raw file over plain HTTPS — no GitHub API, so corporate proxies
and mirrors see ordinary file requests:

```
https://raw.githubusercontent.com/haarchri/infracost-plugins/main/plugins/crossplane.yaml
```

The manifest always describes the latest release, krew's model:

```yaml
apiVersion: plugins.infracost.io/v1
kind: Plugin
name: crossplane                 # the install key; must match the filename
type: parser                     # parser | provider
shortDescription: Cost-scan pre-rendered Crossplane manifests
homepage: https://github.com/upbound/infracost-parser-crossplane
maintainers: [haarchri]
official: false
version: v0.2.0
platforms:
  - os: linux
    arch: amd64
    uri: https://github.com/upbound/infracost-parser-crossplane/releases/download/v0.2.0/infracost-parser-crossplane_v0.2.0_linux_amd64.tar.gz
    sha256: 9f2a6c…                      # placeholder; plugins/crossplane.yaml carries the released checksums
  # darwin/amd64, darwin/arm64, linux/arm64, windows/amd64 omitted for brevity
# Optional: enables `install crossplane@<other-version>`.
# Placeholders: {version} {os} {arch} {ext} — ext is tar.gz, or zip on windows.
versionedURITemplate: https://github.com/upbound/infracost-parser-crossplane/releases/download/{version}/infracost-parser-crossplane_{version}_{os}_{arch}.{ext}
```

The binary name is derived from type and key, not declared in the manifest:
`infracost-<type>-<name>`, plus `.exe` on Windows. A manifest named `evil` therefore can't claim
`infracost-parser-terraform`, and keys that resolve to a built-in plugin's
binary are refused outright. Keys are lowercase slugs (`[a-z0-9-]`), checked
before they touch a URL or filename.

### What install does

The CLI reuses the download path first-party plugins already go
through — same sha256 verification, same archive extraction, same atomic
rename, same Windows in-use-binary handling. On top of that, registry
installs add one check I think earns its keep: after extraction the CLI
spawns the binary once and calls `GetPluginInfo`. A binary that doesn't
speak the plugin protocol, or reports a different type than the manifest
declares, never lands in the plugin directory.

Each install writes a receipt, `<pluginDir>/receipts/<key>.json`:

```json
{
  "apiVersion": "v1",
  "key": "crossplane",
  "type": "parser",
  "binary": "infracost-parser-crossplane",
  "version": "v0.2.0",
  "pinned": false,
  "official": false,
  "registryURL": "https://raw.githubusercontent.com/haarchri/infracost-plugins/main",
  "uri": "https://github.com/upbound/infracost-parser-crossplane/releases/download/v0.2.0/infracost-parser-crossplane_v0.2.0_darwin_arm64.tar.gz",
  "sha256": "9f2a6c…",
  "installedAt": "2026-12-15T10:42:11Z"
}
```

Receipts are what make the lifecycle work. `update` re-resolves each receipt
against the registry and reinstalls when the manifest version moved past the
installed one, holding `pinned` installs. `uninstall` removes binary and
receipt together. `list` uses them to label sources. A binary *without* a
receipt keeps today's behavior — loaded, never managed — so nobody's dev
build gets touched, and `install`/`uninstall` refuse to overwrite or remove
one. Receipts live in a subdirectory because plugin discovery skips
directories: they can never be dialed as plugin candidates.

### Trust model

Installs verify at one of two strengths:

- **Latest version:** the sha256 is pinned in the reviewed manifest here.
  The artifact host can't substitute a binary without the install failing.
- **Explicit `@version`:** the artifact verifies against the `.sha256`
  sidecar published next to it. The checksum shares a host with the
  artifact, so this protects against corruption and drifting mirrors, not a
  compromised host. That's the trust model first-party plugins already use
  for every install, so I accept it for the rare pinned-version case.

Registry CI re-downloads every `uri` in a PR and verifies its sha256, so a
manifest can't merge pointing at an artifact that doesn't match what review
approved. `official: true` is reserved for plugins hosted under
`github.com/infracost/`; the bootstrap registry's CI rejects it, and everything
non-official gets the warning box above.

### Enterprise mirrors

A mirror is a webserver exposing `plugins/*.yaml` and copies of the
archives, with the manifest `uri` fields rewritten to the internal host:

```sh
export INFRACOST_CLI_PLUGIN_REGISTRY_URL=https://artifacts.corp.example/infracost-plugins
```

Because manifests pin checksums, a mirror that alters an artifact breaks
loudly rather than silently.

### Publishing a plugin

A plugin author needs three things:

1. A binary named `infracost-parser-<key>` or `infracost-provider-<key>`
   that speaks the plugin protocol and reports its release tag as the
   version (`"dev"` is reserved for local builds and disables auto-update).
2. Per-platform release archives with `.sha256` sidecars:
   `<binary>_<version>_<os>_<arch>.tar.gz` (binary at the archive root,
   no `.exe`) and `…_windows_<arch>.zip` (with `.exe`). goreleaser produces
   exactly this layout:

   ```yaml
   archives:
     - formats: [tar.gz]
       name_template: "{{ .ProjectName }}_v{{ .Version }}_{{ .Os }}_{{ .Arch }}"
       format_overrides:
         - goos: windows
           formats: [zip]
   checksum:
     split: true          # one .sha256 sidecar per artifact
     algorithm: sha256
   ```

3. A PR adding `plugins/<key>.yaml` with the checksums from the release.
   New releases are a PR bumping `version`, URIs and checksums.

## Migration to the infracost org

This registry runs under @haarchri; the intended home is
`github.com/infracost/plugins`. Moving it is seeding the new repo from the
bootstrap one, adding the CI gate that allows `official: true` only for
`github.com/infracost/`-hosted artifacts, and flipping the CLI's default
registry URL — a one-string change. Manifests, receipts and mirrors carry
over untouched, because nothing outside that default encodes the registry's
location.

## Alternatives considered

**Keep `go install` (status quo).** Zero infrastructure and always builds
the latest source. It excludes every environment without a Go toolchain,
offers no checksum or review step, and leaves the user to find the plugin
directory by parsing CLI output. The enterprise users this parser targets
can't use it at all.

**Install straight from GitHub releases** (`plugin install
upbound/infracost-parser-crossplane`). No registry to govern, and authors
publish nothing beyond their release. But there's no review step, no place
to hang the official/community distinction issue #211 asks for, no
discoverability, and the checksum can only come from the same host as the
artifact — the weaker of the two verification strengths, for every install.
The registry keeps the GitHub release as the artifact store and adds the
reviewed checksum pinning on top.

**Per-repo install scripts** (`curl … | sh` in each plugin's README). Works
today with no CLI changes, which is its whole appeal. Every author reinvents
platform detection and verification, quality varies, piping curl to sh is
what enterprise policy exists to prevent, and the CLI never learns
the plugin exists — no update, no uninstall, no list.

**A versioned manifest tree** (one manifest per plugin *per version*, so
`@version` installs get manifest-pinned checksums too). Strictly stronger
verification. It costs a registry PR per release per plugin and a directory
scheme the CLI must traverse; krew gets by without it. The URI template plus
sidecar checksum covers the pinned-version case at the same strength
first-party plugins use, which I judge sufficient until signatures make the
question moot.
