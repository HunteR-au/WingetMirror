# Manual test plan: scraper → server → client setup

End-to-end walkthrough on a single Windows VM: mirror a handful of packages
(with the example blacklist and a 20 GB download cap), serve them, point the
VM's own winget client at the mirror, and install from it. Steps marked
**Verify** are the pass/fail checks.

Time: ~20 minutes. Needs: internet access (for the scrape), an admin
PowerShell (for the client setup), and the `winget` client
(`winget --version` ≥ 1.4 — any current Windows 10/11 box qualifies).

---

## 0. Files to copy to the VM

Into one folder (e.g. `C:\wingetmirror`):

```
winget-scraper.exe
winget-server.exe
blacklist.example.yaml
scripts\Setup-WingetClient.ps1
```

All later commands assume you're in that folder in PowerShell.

---

## 1. Scrape — blacklist + 20 GB cap

The package list below is chosen so every blacklist rule type fires at least
once, plus real packages that must pass:

| Package | Expected outcome |
|---|---|
| `7zip.7zip`, `Git.Git`, `BurntSushi.ripgrep.MSVC` | mirrored |
| `EpicGames.RADDebugger` | mirrored — proves the Epic *package-level* exception works |
| `Valve.Steam` | blocked — publisher rule (pre-filtered, no network traffic) |
| `EpicGames.EpicGamesLauncher` | blocked — package rule |
| `Mojang.MinecraftLauncher` | blocked — `Minecraft` pattern rule |
| `Baidu.BaiduNetdisk` | blocked — Han-script rule (manifests are fetched first: the Chinese name is only visible *inside* the manifest) |

```powershell
.\winget-scraper.exe -data .\data -blacklist .\blacklist.example.yaml -max-download 20GB -packages "7zip.7zip,Git.Git,BurntSushi.ripgrep.MSVC,EpicGames.RADDebugger,Valve.Steam,EpicGames.EpicGamesLauncher,Mojang.MinecraftLauncher,Baidu.BaiduNetdisk"
```

(Alternatively copy the blacklist to `.\data\blacklist.yaml` once — it is then
picked up automatically and the `-blacklist` flag can be dropped.)

**Verify:**

- Log shows `blacklisted` lines for Steam / EpicGamesLauncher / MinecraftLauncher
  (before any fetching) and for BaiduNetdisk (after its manifests are read),
  each with the matching reason.
- `downloaded` lines appear only for the four keepers.
- Summary line ends `... 0 deferred; 0 error(s)` and shows 4 packages.
- `.\winget-scraper.exe -data .\data -status` prints every version as `ok`
  and exits 0 (`$LASTEXITCODE` is 0).
- `Get-Content .\data\scrape-log.jsonl` shows the full audit trail, including
  `"event":"blacklisted"` entries.
- Re-run the exact same scrape command: it should finish in seconds with
  `versions: 0 fetched, 4 already mirrored` and download nothing.

> Rate-limit note: unauthenticated GitHub API allows 60 requests/hour and this
> list costs ~25. If you re-run many times within an hour, add
> `-github-token <token>` or wait. Blocked-by-identifier packages cost zero.

### 1b. (Optional, 2 min) See the download cap actually fire

20 GB won't be hit by the packages above, so prove the mechanism with a tiny
cap in a throwaway data dir:

```powershell
.\winget-scraper.exe -data .\data-captest -max-download 2MB -packages BurntSushi.ripgrep.MSVC
```

**Verify:** one payload downloads (~1.6 MiB), the rest log
`deferred (download budget reached)`, and the summary says
`download budget (-max-download 2MB) reached: N payload(s) deferred ...`.
Re-run with the cap removed and watch it fetch only the deferred files. Then
`Remove-Item -Recurse -Force .\data-captest`.

---

## 2. Serve

```powershell
.\winget-server.exe -data .\data -listen :8443
```

Leave this window running; server logs appear here throughout the test.

**Verify:**

- Startup logs: `loaded 4 package(s) ...`, `generated self-signed certificate
  data\tls\server.crt` (first run only), `serving HTTPS on :8443`.
- From a second PowerShell window:

```powershell
curl.exe -k https://localhost:8443/api/information
```

returns JSON with `"SourceIdentifier":"WingetMirror"` and the supported
version list. (`-k` is needed only until step 3 installs the certificate.
A browser at `https://localhost:8443/` shows a plain-text status page after a
certificate warning — same reason.)

> Testing from a *second* VM instead? Use
> `-tls-hosts <hostname-or-IP-clients-will-use>` on the server, delete
> `data\tls\` first if it already exists (the cert is only generated once),
> and open TCP 8443 in Windows Firewall:
> `New-NetFirewallRule -DisplayName WingetMirror -Direction Inbound -Protocol TCP -LocalPort 8443 -Action Allow`

---

## 3. Configure the winget client (the PowerShell script)

In an **elevated** (Run as administrator) PowerShell, in the folder with the
script:

```powershell
powershell -ExecutionPolicy Bypass -File .\Setup-WingetClient.ps1 -ServerUrl https://localhost:8443 -TrustServerCertificate
```

Notes:
- `-TrustServerCertificate` fetches the server's self-signed cert over the
  wire and installs it into `LocalMachine\Root` — required, winget refuses
  untrusted HTTPS. The script prints the thumbprint; note it down for cleanup.
- `-ServerUrl` must use a name covered by the cert (`localhost` is, by
  default).
- Deliberately **omit** `-RemoveDefaultSources` on a VM you keep using; add it
  when simulating a truly offline box (undo later with `winget source reset --force`).

**Verify:**

- Script output: winget version found → certificate installed (subject +
  thumbprint) → `Source 'WingetMirror', API versions: 1.0.0, ... 1.10.0` →
  `Adding source 'WingetMirror' ...` → green "Done".
- `winget source list` shows `WingetMirror  https://localhost:8443/api`.
- Re-running the script without `-Force` fails with "already exists"
  (expected); with `-Force` it replaces the source cleanly.

---

## 4. Use it — search and install from the mirror

Still in the second window (admin not required for search):

```powershell
winget search --source WingetMirror rip
winget show   --source WingetMirror --id BurntSushi.ripgrep.MSVC
winget install --source WingetMirror --id BurntSushi.ripgrep.MSVC --accept-package-agreements --accept-source-agreements
```

**Verify:**

- `search` lists RipGrep MSVC (and only mirrored packages — try
  `winget search --source WingetMirror steam`: no results, it was blacklisted).
- `show` prints the manifest, and its `Installer Url` points at
  `https://localhost:8443/installers/<sha256>/...` — the URL-rewrite working.
- `install` completes, and the **server window** logs the fetch:
  `GET /installers/<sha256>/ripgrep-... 200` — proof the payload came from the
  mirror, not the internet. winget verifies the SHA256 itself, so a corrupt
  mirror would fail loudly here.
- `rg --version` works in a fresh shell.
- Bonus (proves offline behavior): disconnect the VM's network, then
  `winget install --source WingetMirror --id 7zip.7zip` — still works.

---

## 5. (Optional) Exercise the transfer/prune lifecycle

```powershell
.\winget-scraper.exe -data .\data -prune-payloads        # record + delete payloads
.\winget-scraper.exe -data .\data -status                 # everything "pruned (in ledger)", exit 0
.\winget-scraper.exe -data .\data -blacklist .\blacklist.example.yaml -max-download 20GB -packages "7zip.7zip,Git.Git"
```

**Verify:** the last run logs `ledger: N previously pruned payload(s) will not
be re-downloaded` and downloads nothing. (Note `winget install` from this
server now fails until payloads exist again — the mirror's copy is gone; that
is what the ledger is for. Restore with `-ignore-ledger` or delete
`data\ledger.jsonl` and re-scrape.)

---

## 6. Cleanup / restore the VM

```powershell
# Remove the source (admin):
winget source remove --name WingetMirror
# If you used -RemoveDefaultSources:
winget source reset --force

# Remove the trusted certificate (admin) — thumbprint was printed in step 3:
Get-ChildItem Cert:\LocalMachine\Root | Where-Object Subject -like '*WingetMirror*' | Remove-Item

# Stop the server (Ctrl+C in its window) and delete the data:
Remove-Item -Recurse -Force .\data
```

---

## If something fails

| Symptom | Likely cause |
|---|---|
| `winget source add` certificate error | `-TrustServerCertificate` not used, or `-ServerUrl` host not in the cert's SANs (delete `data\tls\`, restart server with `-tls-hosts`) |
| Script fails at "Checking .../api/information" | server not running / firewall / wrong port |
| `winget source add` blocked by policy | group policy: `winget --info` → "Enable Additional Windows App Sources" must not be Disabled |
| Search finds nothing | server window: did it load 0 packages? Wrong `-data` path |
| Scrape 403s | GitHub rate limit — `-github-token` or wait an hour |
| Install hash mismatch | stale mirror payload — re-run the scraper, it re-fetches anything missing/partial |
