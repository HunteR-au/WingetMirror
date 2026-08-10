#Requires -RunAsAdministrator
<#
.SYNOPSIS
    Configures a Windows winget client to use a WingetMirror REST server.

.DESCRIPTION
    Performs the steps a stock Windows box needs to consume a WingetMirror
    server:

      1. Optionally retrieves the server's TLS certificate over the wire and
         installs it into the LocalMachine Trusted Root store (needed for the
         self-signed certificate winget-server generates by default — winget
         refuses REST sources whose HTTPS chain does not validate).
      2. Verifies the server is reachable (GET /api/information).
      3. Optionally removes the default 'winget' and 'msstore' sources so an
         offline box stops trying to reach the internet.
      4. Adds the mirror as a Microsoft.Rest source.

.PARAMETER ServerUrl
    Base URL of the WingetMirror server, e.g. https://mirror.corp.local:8443

.PARAMETER SourceName
    Name for the winget source (default: WingetMirror).

.PARAMETER TrustServerCertificate
    Fetch the server's TLS certificate and install it into
    Cert:\LocalMachine\Root. Only use this for a server you control.

.PARAMETER RemoveDefaultSources
    Remove the built-in 'winget' and 'msstore' sources (recommended for
    fully offline machines).

.PARAMETER Force
    Remove and re-add the source if one with the same name already exists.

.EXAMPLE
    .\Setup-WingetClient.ps1 -ServerUrl https://mirror.corp.local:8443 -TrustServerCertificate -RemoveDefaultSources
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidatePattern('^https?://')]
    [string]$ServerUrl,

    [string]$SourceName = 'WingetMirror',

    [switch]$TrustServerCertificate,

    [switch]$RemoveDefaultSources,

    [switch]$Force
)

$ErrorActionPreference = 'Stop'
$ServerUrl = $ServerUrl.TrimEnd('/')
$uri = [Uri]$ServerUrl

# PowerShell 5.1 defaults to older TLS versions.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

if ($uri.Scheme -ne 'https') {
    Write-Warning 'winget only accepts HTTPS REST sources. An http:// URL will fail at "winget source add".'
}

# --- 1. winget present? ------------------------------------------------------
if (-not (Get-Command winget -ErrorAction SilentlyContinue)) {
    throw 'winget was not found on this machine. Install "App Installer" (Microsoft.DesktopAppInstaller) first.'
}
Write-Host "winget found: $(winget --version)"

# --- 2. Trust the server certificate ----------------------------------------
if ($TrustServerCertificate -and $uri.Scheme -eq 'https') {
    Write-Host "Retrieving TLS certificate from $($uri.Host):$($uri.Port) ..."
    $tcp = [System.Net.Sockets.TcpClient]::new($uri.Host, $uri.Port)
    try {
        $ssl = [System.Net.Security.SslStream]::new($tcp.GetStream(), $false, { param($s, $c, $ch, $e) $true })
        $ssl.AuthenticateAsClient($uri.Host)
        $cert = [System.Security.Cryptography.X509Certificates.X509Certificate2]::new($ssl.RemoteCertificate)
    }
    finally {
        $tcp.Close()
    }
    Write-Host "  Subject:    $($cert.Subject)"
    Write-Host "  Thumbprint: $($cert.Thumbprint)"

    $store = [System.Security.Cryptography.X509Certificates.X509Store]::new('Root', 'LocalMachine')
    $store.Open([System.Security.Cryptography.X509Certificates.OpenFlags]::ReadWrite)
    try {
        if ($store.Certificates | Where-Object { $_.Thumbprint -eq $cert.Thumbprint }) {
            Write-Host '  Certificate is already in LocalMachine\Root.'
        }
        else {
            $store.Add($cert)
            Write-Host '  Certificate installed into LocalMachine\Root (Trusted Root Certification Authorities).'
        }
    }
    finally {
        $store.Close()
    }
}

# --- 3. Verify the server answers the REST information endpoint --------------
$infoUrl = "$ServerUrl/api/information"
Write-Host "Checking $infoUrl ..."
try {
    $info = Invoke-RestMethod -Uri $infoUrl -Method Get -TimeoutSec 15
}
catch {
    $hint = if (-not $TrustServerCertificate) {
        ' If the server uses a self-signed certificate, re-run with -TrustServerCertificate.'
    } else { '' }
    throw "Could not reach the mirror server at ${infoUrl}: $($_.Exception.Message).$hint"
}
Write-Host "  Source '$($info.Data.SourceIdentifier)', API versions: $($info.Data.ServerSupportedVersions -join ', ')"

# --- 4. Optionally remove the default online sources --------------------------
if ($RemoveDefaultSources) {
    foreach ($name in @('winget', 'msstore')) {
        winget source remove --name $name *> $null
        if ($LASTEXITCODE -eq 0) {
            Write-Host "Removed default source '$name'."
        }
    }
}

# --- 5. Add the mirror source --------------------------------------------------
$existing = (winget source list) -match ("^\s*" + [regex]::Escape($SourceName) + "\s")
if ($existing) {
    if (-not $Force) {
        throw "A source named '$SourceName' already exists. Re-run with -Force to replace it."
    }
    Write-Host "Removing existing source '$SourceName' ..."
    winget source remove --name $SourceName | Out-Null
}

$sourceArg = "$ServerUrl/api"
Write-Host "Adding source '$SourceName' -> $sourceArg ..."
winget source add --name $SourceName --arg $sourceArg --type 'Microsoft.Rest' --accept-source-agreements
if ($LASTEXITCODE -ne 0) {
    throw "winget source add failed (exit code $LASTEXITCODE). Check that HTTPS validates and that group policy allows additional sources."
}

Write-Host ''
Write-Host "Done. Try it:" -ForegroundColor Green
Write-Host "  winget search --source $SourceName --query <name>"
Write-Host "  winget install --source $SourceName --id <PackageIdentifier>"
