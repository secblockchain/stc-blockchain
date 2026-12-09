<#
.SYNOPSIS
  Start the 5 devnet validators (containers stc-devnet-node1..5).
  HTTP RPC: node1 127.0.0.1:8545, node2..5 127.0.0.1:8546..8549. Logs: logs\nodeN.log.

.EXAMPLE
  .\start.ps1 -Image stc-geth-devnet:base
  .\start.ps1 -Image stc-geth-devnet:feature -Apis eth,net,web3,txpool,debug,compliance
  .\start.ps1 -Image stc-geth-devnet:feature -Apis eth,net,web3,txpool,debug,compliance -OracleNode node1

.NOTES
  Every start applies genesis.json to the nodes' stored chain config with geth init, keeping
  the chain. To schedule a fork on a running devnet: .\stop.ps1, edit genesis.json, .\start.ps1.

  -OracleNode runs the compliance price oracle on that node. It needs the dev oracle key as
  keys\oracle\keystore.json with its password in keys\oracle\password.txt, and the
  CoinMarketCap API key in keys\cmc.key (or -CmcKeyFile).
#>
param(
    [string]$Image = "stc-geth-devnet:local",
    # HTTP RPC namespaces. An unknown namespace only logs
    # "Unavailable modules in HTTP API list" in the base build; it does not stop geth.
    [string[]]$Apis = @("eth","net","web3","txpool","debug"),
    [string]$NodeMemory = "320m",
    [string]$GoMemLimit = "240MiB",
    [int]$Cache = 64,
    # Node-side breathe block interval (seconds); the dev contracts use 10 minutes.
    [int]$BreatheInterval = 600,
    [int]$Verbosity = 3,
    # Extra geth flags, space separated, passed to every node.
    [string]$ExtraArgs = "",
    # Node that runs the compliance price oracle (node1..node5); empty for none.
    [string]$OracleNode = "",
    # File holding the CoinMarketCap API key, for the oracle node.
    [string]$CmcKeyFile = (Join-Path $PSScriptRoot "keys\cmc.key")
)
$ErrorActionPreference = "Stop"
$here = $PSScriptRoot
foreach ($i in 1..5) {
    $ErrorActionPreference = "Continue"
    docker volume inspect "stc-devnet-node$i" *> $null
    $ErrorActionPreference = "Stop"
    if ($LASTEXITCODE -ne 0) { throw "volume stc-devnet-node$i is missing; run .\init.ps1 first" }
}
$env:STC_IMAGE = $Image
$env:STC_HTTP_APIS = ($Apis -join ",")
$env:STC_NODE_MEM = $NodeMemory
$env:STC_GOMEMLIMIT = $GoMemLimit
$env:STC_CACHE = "$Cache"
$env:STC_BREATHE_INTERVAL = "$BreatheInterval"
$env:STC_VERBOSITY = "$Verbosity"
$env:STC_EXTRA_ARGS = $ExtraArgs
$env:STC_ORACLE_NODE = $OracleNode
$env:STC_CMC_API_KEY = ""
if ($OracleNode -ne "") {
    if ($OracleNode -notmatch '^node[1-5]$') { throw "-OracleNode must be node1..node5" }
    foreach ($f in "keystore.json", "password.txt") {
        if (-not (Test-Path (Join-Path $here "keys\oracle\$f"))) { throw "Missing keys\oracle\$f (the dev oracle key)" }
    }
    if (-not (Test-Path $CmcKeyFile)) { throw "Missing CoinMarketCap API key file $CmcKeyFile" }
    $env:STC_CMC_API_KEY = (Get-Content -Raw $CmcKeyFile).Trim()
}

# Apply genesis.json to every node's stored chain config. On an existing chain
# geth init keeps the blocks and rewrites the config only when it changed, so a
# fork added to genesis.json (such as complianceBlock) takes effect on this start.
$genesisPath = Join-Path $here "genesis.json"
if (-not (Test-Path $genesisPath)) { throw "Missing $genesisPath; run .\init.ps1 first" }
foreach ($i in 1..5) {
    $ErrorActionPreference = "Continue"   # geth logs on stderr
    $out = & docker run --rm -v "stc-devnet-node${i}:/data" -v "${genesisPath}:/genesis.json:ro" $Image --datadir /data init /genesis.json 2>&1 | ForEach-Object { "$_" }
    $code = $LASTEXITCODE
    $ErrorActionPreference = "Stop"
    if ($code -ne 0) { $out | Write-Host; throw "node${i}: geth init with genesis.json failed; its chain data was not changed" }
}
Write-Host "Applied genesis.json to node1..node5"

$ErrorActionPreference = "Continue"   # compose reports progress on stderr
& docker compose -f (Join-Path $here "docker-compose.yml") up -d 2>&1 | ForEach-Object { "$_" }
if ($LASTEXITCODE -ne 0) { throw "docker compose up failed" }
Write-Host "Started. RPC: http://127.0.0.1:8545 (node1) .. 8549 (node5). Status: .\status.ps1  Logs: $here\logs"
