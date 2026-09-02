# WingetMirror

Mirror the [winget](https://github.com/microsoft/winget-cli) package catalog into an
offline/air-gapped environment. Two Go programs share a plain-filesystem data
directory — no database required:

```
                ONLINE                                 │            OFFLINE
                                                       │
 microsoft/winget-pkgs ──► winget-scraper ──► data/ ── │ ──► winget-server ──► winget clients
 (manifests on GitHub)     downloads YAML +    │  (copy by  (winget REST      (stock Windows,
 vendor download URLs      installer payloads  │   disk/USB) source API,       configured by
                           SHA256-verified     │            HTTPS)             Setup-WingetClient.ps1)
```

- **`cmd/winget-scraper`** — pulls package manifests from
  [microsoft/winget-pkgs](https://github.com/microsoft/winget-pkgs) (the repository
  backing Microsoft's official `winget` source) and downloads every referenced
  installer payload, verifying each against the SHA256 declared in its manifest.
- **`cmd/winget-server`** — serves that data directory as a
  [winget REST source](https://github.com/microsoft/winget-cli-restsource)
  (API versions 1.0.0 – 1.10.0) that a stock `winget` client can consume. Installer
  URLs inside manifests are rewritten on the fly to point back at the mirror, so
  clients never need internet access. SHA256 hashes are untouched — payloads are
  byte-identical to the originals, and the client still verifies them.
- **`scripts/Setup-WingetClient.ps1`** — one-shot client configuration: trusts the
  server's TLS certificate, optionally removes the default online sources, and adds
  the mirror as a `Microsoft.Rest` source.

## Data layout (the "database")

```
data/
├── manifests/<PackageIdentifier>/<version>/*.yaml   original winget YAML manifests
├── installers/<sha256>/<filename>                   installer payloads, keyed by hash
├── tls/server.crt, server.key                       auto-generated server certificate
└── cache/winget-pkgs-master.zip                     (optional) cached repo zipball
```

The directory is fully portable: scrape on a connected machine, copy it across the
air gap, serve it on the offline side.

## Quick start

### 1. Mirror some packages (internet-connected machine)

```
go build ./...

# Small package lists straight off the GitHub API
# (unauthenticated = 60 requests/hour; pass -github-token for more):
winget-scraper -data ./data -packages 7zip.7zip,Git.Git,Microsoft.PowerToys

# Or from a list file:
winget-scraper -data ./data -packages-file packages.example.txt

# Bigger runs: download the winget-pkgs zipball once (several hundred MB)
# and scrape from it with no API rate limits:
winget-scraper -data ./data -fetch-repo -packages-file packages.txt

# Full catalog mirror (manifests only — the full installer set is terabytes):
winget-scraper -data ./data -fetch-repo -all -skip-installers
```

Useful flags: `-versions N` (latest N versions per package, default 1, `0` = all),
`-concurrency`, `-skip-installers`, `-repo <dir|zip>` (existing clone/zipball).

The `-fetch-repo` zipball is downloaded once and then reused — it is a frozen
snapshot, so packages and versions published after the fetch are invisible to
`-repo`/`-fetch-repo` runs until you refresh it. Two ways to refresh:

- `-refresh-repo` — delete the cached zip and pull a current snapshot now.
- `-refresh-repo-days N` — re-download automatically whenever the cached zip
  is more than N days old (its file modification time, i.e. when it finished
  downloading). Ideal for scheduled runs: `-fetch-repo -refresh-repo-days 7`
  keeps the snapshot at most a week stale with no manual step; within the
  window the cached zip is reused.

Either way the re-download is charged against that run's `-max-download`
budget.

### Continual scraping / download tracking

The scraper is designed to be re-run on a schedule; every layer is incremental
and the filesystem itself is the source of truth for what has been downloaded:

- **Installer payloads** are content-addressed (`installers/<sha256>/`): a payload
  whose hash directory already exists is never downloaded again, and a payload
  never lands there unless its SHA256 verified — interrupted downloads leave
  nothing behind and are retried on the next run.
- **Versions** already present under `manifests/<id>/<version>/` are served from
  disk without touching the source, so a steady-state re-run costs one version
  listing per package (one GitHub API call) and only fetches genuinely new
  versions. Old versions are never deleted — the mirror only grows; prune
  directories manually if needed. Pass `-refresh` occasionally to pick up
  in-place manifest fixes made to existing versions in winget-pkgs.
- **`data/scrape-log.jsonl`** is a durable append-only history across runs — one
  JSON line per event (`run_start`, `manifests_mirrored`, `installer_downloaded`
  with sha/size/url, `error`, `run_end` with counters) for auditing what was
  downloaded and when.
- **`winget-scraper -data ./data -status`** audits the mirror without touching
  the network: it cross-checks every manifest's installers against the payload
  store and the ledger, prints per-version `ok` / `pruned (in ledger)` /
  `MISSING n payload(s)`, and exits non-zero only if something is genuinely
  missing — handy as a scheduled-task health check and before copying the data
  directory across an air gap. A plain re-run of the scraper fetches whatever
  it reports missing.

### Freeing disk space after a transfer (the ledger)

On the online box you often want to delete payloads once they've been carried
across the air gap — without the next scheduled scrape re-downloading them.
That record is the **ledger** (`data/ledger.jsonl`):

```
winget-scraper -data ./data -packages-file packages.txt   # 1. scrape
robocopy .\data \\usb\data /E                             # 2. transfer everything
winget-scraper -data ./data -prune-payloads               # 3. record + delete payloads
winget-scraper -data ./data -packages-file packages.txt   # 4. later runs: only NEW
                                                          #    versions/payloads download
```

`-prune-payloads` appends one JSON line per payload (sha256, filename, size,
package, version, timestamp) to the ledger — fsynced *before* the file is
deleted, so a crash can never lose the record — then removes it from
`installers/`. Subsequent runs skip anything in the ledger, so after step 4 the
`installers/` directory contains **only the delta since the last prune**: copy
it across, prune again, repeat. Manifests are kept (they're kilobytes, and they
drive the incremental version detection); only payloads are pruned.

To deliberately re-download ledgered payloads (e.g. to rebuild a lost mirror),
pass `-ignore-ledger`, or delete `data/ledger.jsonl`.

### Blacklist

Block packages from ever being mirrored with a YAML config
(see [blacklist.example.yaml](blacklist.example.yaml)): pass
`-blacklist <file>`, or place it at `<data>/blacklist.yaml` to have it picked
up automatically. A package is blocked when **any** rule matches:

| Rule | Meaning |
|---|---|
| `blockedScripts` | Unicode script names (e.g. `Han`): blocks packages whose identifier or default-locale PackageName/Publisher/Moniker contains such characters. Only the *default* locale is checked — western packages shipping translated zh-CN locale files are unaffected. |
| `publishers` | Matches the identifier's first segment (spaces ignored) or consecutive whole words of the Publisher field — `Epic Games` blocks `EpicGames.*` and publisher "Epic Games, Inc.", while `EA` can never match "TEAm". |
| `packages` | Exact PackageIdentifiers, for cases where a publisher-wide block is too broad (`Amazon.Games` vs. Amazon's non-game software). |
| `patterns` | Case-insensitive regexes against the PackageIdentifier. |

Identifier-based rules are applied before any network traffic; the remaining
rules are applied after the manifests are parsed, before anything is written
or downloaded. Blocked packages are logged with the matching reason and
recorded as `blacklisted` events in `scrape-log.jsonl`. The example file ships
a Han-script rule plus a verified list of the video-game publishers present in
winget-pkgs (Steam, Epic, EA, Ubisoft, Battle.net, Riot, GOG, Rockstar, …).

The blacklist only stops future mirroring — packages mirrored before a rule
was added stay in the data directory until removed by hand (delete
`manifests/<id>/`; payloads referenced by nothing can be pruned or deleted).

### Disk space cap per run (`-max-download`)

When the scrape host has limited disk (e.g. a 1 TB staging box), cap how much a
single run may download with `-max-download` — **default `1TB`**, accepting
`KB/MB/GB/TB` (decimal), `KiB/MiB/GiB/TiB` (binary) or `0` for unlimited:

```
winget-scraper -data ./data -packages-file packages.txt -max-download 500GB
```

The cap is a hard limit on bytes kept on disk in one run, enforced three ways:
payloads are skipped outright once the budget is spent; a payload whose
`Content-Length` exceeds the remaining budget is skipped before any bytes are
transferred; and downloads without a declared length are cut off mid-stream
(and their partial file deleted) the moment they cross the limit. Concurrent
downloads share one budget, so parallelism cannot overshoot it. When
`-fetch-repo` downloads the winget-pkgs zipball, its size is charged against
the same budget.

Payloads that don't fit are **deferred, not failed**: the run still exits 0,
logs `N payload(s) deferred`, and records the count in `scrape-log.jsonl`
(`installers_deferred`). Their manifests are still mirrored, so `-status`
lists them as `MISSING` and the next run — typically after a
transfer-and-`-prune-payloads` cycle has freed the space — downloads exactly
the deferred payloads and nothing else. This makes the steady-state loop on a
space-limited host:

```
scrape (fills up to the cap) → transfer → prune → scrape again (next slice) → …
```

repeating until `-status` reports nothing missing.

### 2. Serve it (offline machine)

```
winget-server -data ./data -listen :8443
```

On first start the server generates a self-signed certificate at
`data/tls/server.crt` (winget refuses non-HTTPS REST sources). Bring your own cert
with `-tls-cert`/`-tls-key`, or add extra SANs to the generated one with
`-tls-hosts mirror.corp.local,10.0.0.5`. Other flags: `-source-id`,
`-external-url` (base URL for rewritten installer links when behind a proxy),
`-reindex` (rescan interval for newly copied data, default 5m),
`-http` (plain HTTP for curl testing only).

### 3. Configure clients (each Windows box, admin PowerShell)

```powershell
.\scripts\Setup-WingetClient.ps1 -ServerUrl https://mirror.corp.local:8443 `
    -TrustServerCertificate -RemoveDefaultSources
```

- `-TrustServerCertificate` fetches the server's cert over the wire and installs it
  into `LocalMachine\Root` — required for the self-signed default. Skip it if you
  serve with an enterprise-CA cert that clients already trust.
- `-RemoveDefaultSources` deletes the built-in `winget`/`msstore` sources so the box
  stops reaching for the internet.

Or manually: `winget source add --name WingetMirror --arg https://mirror.corp.local:8443/api --type Microsoft.Rest`

Then, on the client:

```
winget search --source WingetMirror ripgrep
winget install --source WingetMirror --id BurntSushi.ripgrep.MSVC
```

To undo everything the setup script did (remove the source, remove the trusted
certificate, re-add the default online sources):

```powershell
.\scripts\Remove-WingetClient.ps1 -ServerUrl https://mirror.corp.local:8443 `
    -RemoveTrustedCertificate -RestoreDefaultSources
```

`-ServerUrl` is only used to identify the certificate by connecting to the
server; if the mirror is already gone, omit it — the script then matches the
auto-generated certificate by its `CN=WingetMirror` subject (or pass
`-CertificateThumbprint` explicitly).

## REST API implemented

Per the [winget-cli-restsource OpenAPI spec](https://github.com/microsoft/winget-cli-restsource/tree/main/documentation):

| Endpoint | Notes |
|---|---|
| `GET /api/information` | source identifier + supported API versions |
| `POST /api/manifestSearch` | Query/Inclusions/Filters over PackageIdentifier, PackageName, Moniker, Command, Tag, PackageFamilyName, ProductCode, UpgradeCode, NormalizedPackageNameAndPublisher, HasInstallerType, Market; `204` on no results |
| `GET /api/packageManifests/{id}` | full merged manifest, `?Version=`/`?Channel=` filters, installer URLs rewritten to this server |
| `GET /installers/{sha256}/{file}` | mirrored installer payloads (range requests supported) |

Match types `Exact`, `CaseInsensitive` and `StartsWith` are exact-precision;
`Substring`/`Wildcard`/`Fuzzy`/`FuzzySubstring` are served as case-insensitive
substring matches (a superset — winget filters client-side as needed).

## Troubleshooting

- **`winget source add` fails with a certificate error** — the client doesn't trust
  the server cert. Re-run the setup script with `-TrustServerCertificate`, and make
  sure the hostname in `-ServerUrl` is covered by the cert's SANs (`-tls-hosts`).
- **Source added but searches find nothing** — check the server log; if it loaded
  0 packages the data directory path is wrong or empty. The `/` status page shows
  live counts.
- **Group policy** — on managed machines, `Enable Additional Windows App Sources`
  must not be disabled (`winget --info` shows active policies).
- **Installs fail with hash mismatch** — the mirrored payload is stale relative to
  the manifests; re-run the scraper (it re-downloads anything missing or partial).
- **GitHub API rate limit** during scraping — pass `-github-token` (a fine-grained
  token with public repo read access) or switch to `-fetch-repo`.
- **`unexpected EOF` / connection reset while scraping** — a transient network
  failure (vendor CDN closed the connection mid-download). The scraper retries
  these automatically with backoff (`-retries`, default 2 extra attempts); a
  payload that still fails is picked up again on the next run. Integrity is
  never at risk: files only enter the store after their SHA256 verifies.
- **`HTTP 404` downloading an installer** — the manifest in winget-pkgs points
  at a URL the vendor has deleted (common for older versions; those packages
  fail on the real winget source too). Not retried — the version stays
  incomplete (`-status` shows `MISSING`) until the community updates the
  manifest; mirror a newer version or drop the package.
- **`not found in winget-pkgs`** — package identifiers are case-sensitive
  (`Microsoft.PowerToys`, not `microsoft.powertoys`).

## Development

```
go build ./...   # builds cmd/winget-scraper and cmd/winget-server
go test ./...
```

No external services are needed for the server; point `-data` at any directory that
follows the layout above.
