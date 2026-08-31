#Requires -RunAsAdministrator
<#
.SYNOPSIS
    Reverses the changes Setup-WingetClient.ps1 made on a winget client.

.DESCRIPTION
    Undoes the client configuration for a WingetMirror server:

      1. Removes the mirror winget source.
      2. Optionally removes the server's TLS certificate from the
         LocalMachine Trusted Root store (the counterpart of
         -TrustServerCertificate). The certificate is located, in order of
         preference, by an explicit -CertificateThumbprint, by a live TLS
         handshake with -ServerUrl, or by the subject of the certificate
         winget-server auto-generates (CN=WingetMirror).
      3. Optionally re-adds the default 'winget' and 'msstore' sources (the
         counterpart of -RemoveDefaultSources).

.PARAMETER SourceName
    Name of the mirror source to remove (default: WingetMirror).

.PARAMETER ServerUrl
    Base URL of the mirror, e.g. https://mirror.corp.local:8443. Only used
    with -RemoveTrustedCertificate to identify the certificate by connecting
    to the server; not required if the server is already unreachable.

.PARAMETER RemoveTrustedCertificate
    Remove the mirror server's certificate from Cert:\LocalMachine\Root.

.PARAMETER CertificateThumbprint
    Remove exactly this thumbprint from the Trusted Root store (implies
    -RemoveTrustedCertificate).

.PARAMETER RestoreDefaultSources
    Re-add the built-in 'winget' and 'msstore' sources if they are missing.

.EXAMPLE
    .\Remove-WingetClient.ps1 -ServerUrl https://mirror.corp.local:8443 -RemoveTrustedCertificate -RestoreDefaultSources
#>
[CmdletBinding()]
param(
    [string]$SourceName = 'WingetMirror',

    [ValidatePattern('^$|^https?://')]
    [string]$ServerUrl,

    [switch]$RemoveTrustedCertificate,

    [string]$CertificateThumbprint,

    [switch]$RestoreDefaultSources
)

$ErrorActionPreference = 'Stop'

if (-not (Get-Command winget -ErrorAction SilentlyContinue)) {
    throw 'winget was not found on this machine.'
}

# --- 1. Remove the mirror source ---------------------------------------------
$sourceList = ''
try { $sourceList = winget source list 2>&1 | Out-String } catch { }
if ($sourceList -match ("(?m)^\s*" + [regex]::Escape($SourceName) + "\s")) {
    Write-Host "Removing winget source '$SourceName' ..."
    winget source remove --name $SourceName | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "winget source remove failed (exit code $LASTEXITCODE)."
    }
    Write-Host "  Removed."
}
else {
    Write-Host "Source '$SourceName' is not configured — nothing to remove."
}

# --- 2. Remove the trusted certificate ----------------------------------------
if ($RemoveTrustedCertificate -or $CertificateThumbprint) {
    $thumbprints = @()

    if ($CertificateThumbprint) {
        $thumbprints = @($CertificateThumbprint.ToUpper() -replace '\s', '')
    }
    elseif ($ServerUrl) {
        $uri = [Uri]$ServerUrl.TrimEnd('/')
        Write-Host "Retrieving certificate from $($uri.Host):$($uri.Port) to identify it ..."
        try {
            $tcp = [System.Net.Sockets.TcpClient]::new($uri.Host, $uri.Port)
            try {
                $ssl = [System.Net.Security.SslStream]::new($tcp.GetStream(), $false, { param($s, $c, $ch, $e) $true })
                $ssl.AuthenticateAsClient($uri.Host)
                $cert = [System.Security.Cryptography.X509Certificates.X509Certificate2]::new($ssl.RemoteCertificate)
                $thumbprints = @($cert.Thumbprint)
            }
            finally {
                $tcp.Close()
            }
        }
        catch {
            Write-Warning "Could not reach $ServerUrl ($($_.Exception.Message)); falling back to matching by certificate subject."
        }
    }

    $store = [System.Security.Cryptography.X509Certificates.X509Store]::new('Root', 'LocalMachine')
    $store.Open([System.Security.Cryptography.X509Certificates.OpenFlags]::ReadWrite)
    try {
        $targets = if ($thumbprints.Count -gt 0) {
            $store.Certificates | Where-Object { $thumbprints -contains $_.Thumbprint }
        }
        else {
            # Subject of the certificate winget-server auto-generates.
            $store.Certificates | Where-Object { $_.Subject -match '(^|,\s*)CN=WingetMirror(,|$)' }
        }

        if (-not $targets) {
            Write-Host 'No matching certificate found in LocalMachine\Root — nothing to remove.'
        }
        foreach ($t in $targets) {
            Write-Host "Removing certificate from LocalMachine\Root:"
            Write-Host "  Subject:    $($t.Subject)"
            Write-Host "  Thumbprint: $($t.Thumbprint)"
            $store.Remove($t)
        }
    }
    finally {
        $store.Close()
    }
}

# --- 3. Restore the default sources -------------------------------------------
if ($RestoreDefaultSources) {
    $sourceList = ''
    try { $sourceList = winget source list 2>&1 | Out-String } catch { }

    $defaults = @(
        @{ Name = 'winget';  Arg = 'https://cdn.winget.microsoft.com/cache';           Type = 'Microsoft.PreIndexed.Package' },
        @{ Name = 'msstore'; Arg = 'https://storeedgefd.dsx.mp.microsoft.com/v9.0';    Type = 'Microsoft.Rest' }
    )
    foreach ($d in $defaults) {
        if ($sourceList -match ("(?m)^\s*" + [regex]::Escape($d.Name) + "\s")) {
            Write-Host "Default source '$($d.Name)' already present."
            continue
        }
        Write-Host "Restoring default source '$($d.Name)' ..."
        winget source add --name $d.Name --arg $d.Arg --type $d.Type --accept-source-agreements
        if ($LASTEXITCODE -ne 0) {
            Write-Warning "Could not restore source '$($d.Name)' (exit code $LASTEXITCODE)."
        }
    }
}

Write-Host ''
Write-Host 'Done. Current sources:' -ForegroundColor Green
winget source list
