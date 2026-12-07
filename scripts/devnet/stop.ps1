<#
.SYNOPSIS
  Stop and remove the devnet containers and network. Chain data in data\ is kept
  (run .\init.ps1 to wipe and re-create it).
#>
$here = $PSScriptRoot
& docker compose -f (Join-Path $here "docker-compose.yml") down --timeout 30 2>&1 | ForEach-Object { "$_" }
if ($LASTEXITCODE -ne 0) { throw "docker compose down failed" }
