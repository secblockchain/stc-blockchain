<#
.SYNOPSIS
  Devnet status: per-node head, peers, finalized/safe block; who sealed the last
  blocks (from node1).

.EXAMPLE
  .\status.ps1
  .\status.ps1 -Blocks 20
#>
param(
    [int]$Blocks = 10,
    [int]$BasePort = 8545
)
$ErrorActionPreference = "Stop"
$here = $PSScriptRoot
$script:rpcId = 0

function Invoke-Rpc([int]$Port, [string]$Method, [object[]]$Params = @()) {
    $script:rpcId++
    $body = @{ jsonrpc = "2.0"; id = $script:rpcId; method = $Method; params = $Params } | ConvertTo-Json -Depth 5 -Compress
    $r = Invoke-RestMethod -Uri "http://127.0.0.1:$Port" -Method Post -ContentType "application/json" -Body $body -TimeoutSec 5
    if ($r.error) { throw "$Method on :${Port}: $($r.error.message)" }
    return $r.result
}
function ConvertFrom-Hex([string]$h) { if (-not $h) { return $null }; return [Convert]::ToUInt64($h.Substring(2), 16) }

$names = @{}
$acctFile = Join-Path $here "keys\accounts.json"
if (Test-Path $acctFile) {
    foreach ($a in (Get-Content -Raw $acctFile | ConvertFrom-Json).accounts) { $names[$a.address.ToLower()] = $a.name }
}

$ErrorActionPreference = "Continue"
& docker compose -f (Join-Path $here "docker-compose.yml") ps --format "table {{.Name}}\t{{.State}}\t{{.Status}}" 2>&1 | ForEach-Object { "$_" }
$ErrorActionPreference = "Stop"

$rows = foreach ($i in 1..5) {
    $port = $BasePort + $i - 1
    try {
        $head = ConvertFrom-Hex (Invoke-Rpc $port "eth_blockNumber")
        $peers = ConvertFrom-Hex (Invoke-Rpc $port "net_peerCount")
        $fin = Invoke-Rpc $port "eth_getBlockByNumber" @("finalized", $false)
        $safe = Invoke-Rpc $port "eth_getBlockByNumber" @("safe", $false)
        $mining = Invoke-Rpc $port "eth_mining"
        [pscustomobject]@{ Node = "node$i"; Port = $port; Head = $head; Peers = $peers
            Finalized = $(if ($fin) { ConvertFrom-Hex $fin.number } else { "-" })
            Safe = $(if ($safe) { ConvertFrom-Hex $safe.number } else { "-" }); Mining = $mining }
    } catch {
        [pscustomobject]@{ Node = "node$i"; Port = $port; Head = "down"; Peers = "-"; Finalized = "-"; Safe = "-"; Mining = "-" }
    }
}
$rows | Format-Table -AutoSize | Out-String | Write-Host

try {
    $head = ConvertFrom-Hex (Invoke-Rpc $BasePort "eth_blockNumber")
    $from = [int][Math]::Max(1, [int64]$head - $Blocks + 1)
    $prevTs = $null
    $list = foreach ($n in $from..([int]$head)) {
        $b = Invoke-Rpc $BasePort "eth_getBlockByNumber" @(("0x{0:x}" -f $n), $false)
        $ts = ConvertFrom-Hex $b.timestamp
        $miner = $b.miner.ToLower()
        $who = $(if ($names.ContainsKey($miner)) { $names[$miner] } else { $b.miner })
        $gap = $(if ($null -ne $prevTs) { $ts - $prevTs } else { "" })
        $prevTs = $ts
        [pscustomobject]@{ Block = $n; Sealer = $who; Diff = (ConvertFrom-Hex $b.difficulty); Txs = $b.transactions.Count
            Time = [DateTimeOffset]::FromUnixTimeSeconds($ts).ToLocalTime().ToString("HH:mm:ss"); GapS = $gap }
    }
    Write-Host "Last $Blocks blocks on node1 (Diff 2 = in-turn, 1 = out-of-turn):"
    $list | Format-Table -AutoSize | Out-String | Write-Host
} catch {
    Write-Host "node1 RPC unavailable: $_"
}
