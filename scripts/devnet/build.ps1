<#
.SYNOPSIS
  Build the devnet node image (Linux geth) from any STC node source tree.

.EXAMPLE
  .\build.ps1 -Source C:\path\to\stc-base
  .\build.ps1 -Source F:\SmartEnergyPay\stc-blockchain -Tag feature
#>
param(
    # Node source tree used as the Docker build context (a checkout or worktree).
    [Parameter(Mandatory = $true)][string]$Source,
    # Image tag; start.ps1 uses stc-geth-devnet:<Tag> (or -Image).
    [string]$Tag = "local",
    # go build -p value; keep low with a small Docker Desktop memory limit.
    [int]$Parallel = 4
)
$ErrorActionPreference = "Stop"
$here = $PSScriptRoot
$src = (Resolve-Path $Source).Path
if (-not (Test-Path (Join-Path $src "cmd\geth"))) { throw "$src does not look like the node source tree (no cmd\geth)" }

$image = "stc-geth-devnet:$Tag"
Write-Host "Building $image from $src"
$env:DOCKER_BUILDKIT = "1"
docker build --progress plain -f (Join-Path $here "Dockerfile") --build-arg "GO_BUILD_PARALLEL=$Parallel" -t $image $src
if ($LASTEXITCODE -ne 0) { throw "docker build failed" }
docker run --rm $image version
