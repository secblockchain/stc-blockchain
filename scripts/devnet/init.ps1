<#
.SYNOPSIS
  (Re)initialise the 5-validator STC devnet: write genesis.json, recreate the data
  volumes stc-devnet-node1..5, run `geth init` and import the validator + BLS keys,
  all inside containers. Stops a running devnet first.

.EXAMPLE
  .\init.ps1 -Image stc-geth-devnet:base
  .\init.ps1 -Image stc-geth-devnet:feature -ComplianceBlock 100 -ComplianceJson .\compliance.json
  .\init.ps1 -Image stc-geth-devnet:feature -ComplianceBlock 0 -ComplianceJson .\keys\compliance.json
#>
param(
    # Node image (see build.ps1).
    [string]$Image = "stc-geth-devnet:local",
    # Block number for config.complianceBlock; leave empty to omit the field.
    [string]$ComplianceBlock = "",
    # Path to a JSON object written as config.compliance; leave empty to omit.
    [string]$ComplianceJson = ""
)
$ErrorActionPreference = "Stop"
$here = $PSScriptRoot
$keys = Join-Path $here "keys"
$dataRoot = Join-Path $here "data"
$logs = Join-Path $here "logs"
$utf8 = New-Object System.Text.UTF8Encoding $false
$nodes = 1..5
$ips = @{ 1 = "172.30.99.11"; 2 = "172.30.99.12"; 3 = "172.30.99.13"; 4 = "172.30.99.14"; 5 = "172.30.99.15" }

function Invoke-Docker {
    # Runs docker, merges stderr (geth logs there) as plain strings, throws on a
    # non-zero exit. Windows PowerShell turns native stderr into error records,
    # so the preference is relaxed inside this function only.
    $ErrorActionPreference = "Continue"
    $out = & docker @args 2>&1 | ForEach-Object { "$_" }
    if ($LASTEXITCODE -ne 0) { $out | Write-Host; throw "docker $($args -join ' ') failed (exit $LASTEXITCODE)" }
    return $out
}

try { Invoke-Docker image inspect $Image | Out-Null } catch { throw "Image $Image not found. Build it with .\build.ps1 -Source <node source> -Tag <tag>" }
if (-not (Test-Path (Join-Path $keys "accounts.json"))) { throw "Missing $keys\accounts.json (dev keys)" }

# Stop a running devnet first; data is about to be wiped.
Invoke-Docker compose -f (Join-Path $here "docker-compose.yml") down | Out-Null

# --- genesis.json -----------------------------------------------------------
$genesis = Get-Content -Raw (Join-Path $here "genesis.base.json") | ConvertFrom-Json
if ($ComplianceBlock -ne "") {
    $genesis.config | Add-Member -NotePropertyName complianceBlock -NotePropertyValue ([uint64]$ComplianceBlock) -Force
}
if ($ComplianceJson -ne "") {
    $compliance = Get-Content -Raw (Resolve-Path $ComplianceJson) | ConvertFrom-Json
    $genesis.config | Add-Member -NotePropertyName compliance -NotePropertyValue $compliance -Force
}
$genesisPath = Join-Path $here "genesis.json"
[System.IO.File]::WriteAllText($genesisPath, ($genesis | ConvertTo-Json -Depth 100), $utf8)
Write-Host "Wrote $genesisPath (complianceBlock=$(if ($ComplianceBlock -ne '') { $ComplianceBlock } else { 'unset' }), compliance=$(if ($ComplianceJson -ne '') { $ComplianceJson } else { 'unset' }))"

# --- staging (host) and data volumes ------------------------------------------
# data\nodeN on the host only holds the generated config.toml; chain data, keystore
# and BLS wallet live in the named volume stc-devnet-nodeN (see docker-compose.yml).
if (Test-Path $dataRoot) { Remove-Item -Recurse -Force $dataRoot }
if (Test-Path $logs) { Remove-Item -Recurse -Force $logs }
New-Item -ItemType Directory -Force $dataRoot, $logs | Out-Null

$enodes = @{}
foreach ($i in $nodes) {
    $id = (Get-Content (Join-Path $keys "validator$i\enode-id.txt") -Raw).Trim()
    $enodes[$i] = "enode://$id@$($ips[$i]):30303"
}

$accounts = (Get-Content -Raw (Join-Path $keys "accounts.json") | ConvertFrom-Json).accounts
$initScript = Join-Path $here "init-node.sh"
foreach ($i in $nodes) {
    $k = Join-Path $keys "validator$i"
    $d = Join-Path $dataRoot "node$i"
    New-Item -ItemType Directory -Force $d | Out-Null
    $peers = ($nodes | Where-Object { $_ -ne $i } | ForEach-Object { '"' + $enodes[$_] + '"' }) -join ", "
    $toml = "[Node.P2P]`nNoDiscovery = true`nStaticNodes = [$peers]`nTrustedNodes = [$peers]`n"
    [System.IO.File]::WriteAllText((Join-Path $d "config.toml"), $toml, $utf8)

    $vol = "stc-devnet-node$i"
    try { Invoke-Docker volume rm -f $vol | Out-Null } catch { }
    Invoke-Docker volume create $vol | Out-Null

    $expectBls = (($accounts | Where-Object { $_.name -eq "validator$i" }).blsPublicKey).ToLower().Substring(2)
    Write-Host "node${i}: geth init + keystore + BLS vote key"
    $out = Invoke-Docker run --rm --entrypoint /bin/bash `
        -v "${vol}:/data" -v "${k}:/keys:ro" -v "${d}:/stage:ro" `
        -v "${genesisPath}:/genesis.json:ro" -v "${initScript}:/init-node.sh:ro" `
        $Image /init-node.sh
    $out | Where-Object { $_ -match "Successfully|Fatal|failed" } | ForEach-Object { Write-Host "  $_" }
    if ((($out -join "`n").ToLower()) -notmatch $expectBls) { $out | Write-Host; throw "node${i}: BLS wallet does not hold the expected vote key 0x$expectBls" }
    Write-Host "  vote key 0x$expectBls OK"
}
Write-Host "Devnet initialised. Start it with .\start.ps1 -Image $Image"
