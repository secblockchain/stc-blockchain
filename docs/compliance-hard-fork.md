# Compliance hold hard fork

The compliance hold changes consensus rules. In block `complianceBlock`, every
node installs the ComplianceHold contract at
`0x000000000000000000000000000000000000100A`, and from the next block on
large transfers are held until officers release or refund them. A node that
does not have the fork in its chain config computes a different state for
that block and drops off the chain. Every node (validators, RPC nodes and
explorer nodes) must be upgraded before the chain reaches the fork block.

The chain keeps its history: nothing is re-initialized and no chaindata is
deleted. Until the fork block the new release behaves like the old one.

## Networks

The fork is scheduled in the network's genesis.json and applied with `geth init`.
No new release is needed per network. `--mainnet` and `--testnet` use the genesis
built into the binary, but keep the forks that `geth init` stored in the datadir.

| Network | Chain ID | Genesis hash | Public RPC |
|---|---|---|---|
| Mainnet | 19518 | `0xe329aeaf190bf21b60365ad759f93963ae2766134373572a8ef02308a916f852` | https://rpc.stcexplorer.io |
| Testnet | 19517 | `0xaae037e4e3838af4034c9ea48af0e0e2997be751bf06d9aac11122b882ec8645` | https://testnet-rpc.stcexplorer.io |

Run the fork on the testnet first, and on mainnet only after the testnet has
run it without problems.

## 1. Choose the values

| Field | Meaning |
|---|---|
| `complianceBlock` | Fork block number. Leave every operator time to upgrade: days on the testnet, longer on mainnet. Blocks come every 3 seconds, so the fork block is about the current block + seconds until the fork / 3 (28,800 blocks a day). |
| `officers` | Officer addresses. Use dedicated keys, ideally hardware wallets. |
| `quorum` | Officer signatures needed for a decision, from 1 to the number of officers. |
| `oracle` | Address of the oracle key that pushes the SEP/USD price. |
| `initialPriceUsdE18` | SEP price in USD × 10^18 at the fork, such as `58515235414024580` for $0.0585. Take it from CoinMarketCap shortly before publishing the file. Each oracle push may move the price by at most 20%. If the market has moved further by the fork, officers set the price with `setPrice`. |
| `holdTimeoutBlocks` | Blocks before an undecided hold is refunded. Default 201600 (7 days of 3 s blocks). |
| `maxSettlePerBlock` | Decided holds settled per block. Default 50. |
| `holdThresholdUsd`, `rollingLimitUsd` | USD × 10^18. Both default to $10,000. |

Read the current block from the network's public RPC:

```sh
curl -s -X POST -H 'Content-Type: application/json' \
  --data '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}' \
  https://testnet-rpc.stcexplorer.io
```

The node refuses to start if the fork is scheduled with no officers, with a
quorum of 0 or above the number of officers, or with an officer that is the
zero address or listed twice.

These are the starting values only. After the fork they change through the
contract with officer signatures (`setOfficers`, `setOracle`, `setParams`,
`setLimits`, `setPrice`); editing them in genesis.json then has no effect.

## 2. Make the fork genesis

Take the network's current genesis.json and add two fields to `config`.
Change nothing else: a different `alloc`, `extraData`, `timestamp` or any
other genesis field is a different genesis block, and the node refuses it.

```json
{
  "config": {
    "chainId": 19517,
    "...": "existing fields unchanged",
    "complianceBlock": 2700000,
    "compliance": {
      "officers": [
        "0x1111111111111111111111111111111111111111",
        "0x2222222222222222222222222222222222222222",
        "0x3333333333333333333333333333333333333333"
      ],
      "quorum": 2,
      "oracle": "0x4444444444444444444444444444444444444444",
      "initialPriceUsdE18": "58515235414024580",
      "holdTimeoutBlocks": 201600,
      "maxSettlePerBlock": 50
    }
  }
}
```

One person makes this file and publishes it with its SHA-256. Every operator
uses that exact file and checks the hash: a node with different officers, quorum or
price installs a different contract state at the fork and drops off the chain.

```sh
sha256sum genesis.json
```

## 3. Upgrade every node before the fork block

On each node, stop it, then start it again with the new image and the new
genesis, using the same options as before:

```sh
bash scripts/stop-node.sh
bash scripts/start-node.sh --genesis ./genesis.json --datadir ./node-data \
  --image ghcr.io/<org>/<image>:<release> [--validator | --rpc] ...
```

`--validator` and `--rpc` cannot be combined: a validator's key is unlocked, so
an open RPC port lets anyone who reaches it spend the validator's funds. If a
node ran with both, stop it, move its funds and rotate its key. Serve RPC from a
separate node.

`start-node.sh` runs `geth init` with the genesis on every start. On an
existing chain this keeps the chaindata and rewrites only the stored chain
config. It stops without touching the chaindata if the genesis block differs
or the change is not allowed, for example moving a fork block the chain has
already passed.

Use the new image for this step. An older release does not know the
compliance fields: it ignores them, and the node does not fork.

Check the node after the restart. It must print the fork block:

```sh
docker exec stc-node geth attach --exec 'admin.nodeInfo.protocols.eth.config.complianceBlock' /tmp/geth.ipc
```

## 4. Start the oracle on one node

Run the price oracle on exactly one node, with the key whose address is
`oracle` and a CoinMarketCap API key. The oracle account pays gas for its
price transactions, so give it some SEP.

```sh
STC_CMC_API_KEY=... bash scripts/start-node.sh ... --oracle \
  --oracle-key ./node-data/oracle/keystore.json \
  --oracle-password ./node-data/oracle/password.txt
```

The node it runs on does not matter; the key does. Its first push is due one
hour after the fork block.

## 5. Check the fork

After the fork block, on several nodes:

```sh
docker logs stc-node 2>&1 | grep "Installed ComplianceHold"

curl -s -X POST -H 'Content-Type: application/json' \
  --data '{"jsonrpc":"2.0","id":1,"method":"compliance_params","params":["latest"]}' \
  http://127.0.0.1:8545
```

Every node must report the same officers, quorum, price and timeout.

## Changing the plan

- **Before the fork block** the fork can be moved or cancelled: publish a
  genesis with a new `complianceBlock`, or without the two fields, and restart
  every node with it as in step 3.
- **After the fork block** it can no longer be changed, and `geth init`
  refuses a genesis that tries.
- **A node that missed the fork** stops importing blocks at the fork block.
  Upgrade it as in step 3 and it continues from there. A validator that kept
  sealing on the old rules has a chain of its own past the fork and must be
  resynced.
- **New nodes** that join later use the fork genesis, so they apply the fork
  when they sync past it.

Do not use `--override.compliance` on these networks. It sets only the fork
block, on the node it is given to, and is meant for tests.
