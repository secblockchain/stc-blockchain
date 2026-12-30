# Audit fix hard fork

Five fixes from the 2026 audit change consensus rules. They start together at
block `auditFixBlock`. Before that block, and as long as the field is not set,
the new release follows the old rules and can run next to nodes on the old
release.

| Audit finding | From `auditFixBlock` on |
|---|---|
| 5 | A block is valid only with a canonical (low-s) seal signature, and without `BlockAccessListHash` and `SlotNumber` before Amsterdam. A peer can no longer turn a sealed block into a second valid one. |
| 6 | The compliance limits cover every transfer, whatever kind of account receives it, including transfers made inside contract calls. A transfer into a contract that is $10,000 or more, or takes the sender over the 24-hour limit, fails without an officer pre-approval. A payment to an EIP-7702 delegated account is held like one to a plain account. |
| 7 | A genesis validator that the contracts jail or remove leaves the validator set. One that never registered in StakeHub stays in. One that was registered when the fork started does not come back by changing its consensus address. |
| 8 | Every turn a validator misses is reported to the slash contract, which applies its own thresholds. A block that leaves the report out is invalid. |
| 9 | An account over its 24-hour compliance limit can no longer create holds under $10: such a transfer fails instead. Holds from $10 up work as before. A contract can still return change of less than $10 in all out of a payment it receives in the same transaction. |

The other audit fixes need no fork and work as soon as a node runs the new
release.

## Before the fork block

- **Upgrade every node** (validators, RPC nodes and explorer nodes) to the new
  release with the new genesis.json. A node without the fork in its chain config
  computes different blocks after the fork and drops off the chain.
- **Check that every validator is online and signing.** Slashing for downtime
  becomes effective, so a validator that stays offline is penalized and jailed.
- **Check the genesis validators.** One that StakeHub holds as jailed leaves the
  set at the first daily validator update after the fork.
- **Register every genesis validator in StakeHub before the fork block**, with its
  own consensus address, and check that `consensusToOperator` returns the right
  operator for each. The state before the fork block decides which ones count as
  registered.
  - **Wrong operator: do not let the fork start.** StakeHub does not check who
    owns a consensus address, so another validator can take the address of an
    unregistered one. After the fork that genesis validator would leave the set
    for good once the other validator moves on. Move the fork block until this is
    solved.
  - **No operator:** the validator stays in the set, but if it registers later and
    is jailed, it can return with the lowest voting power by changing its
    consensus address.

## Schedule it

Add one field to `config` in the network's current genesis.json and change
nothing else:

```json
"auditFixBlock": 3000000
```

`3000000` is only an example. Blocks come every 3 seconds, so the fork block is
about the current block + seconds until the fork / 3 (28,800 blocks a day). Run
the fork on the testnet first.

Publish the file and roll it out as in steps 2 and 3 of the
[compliance hard fork](compliance-hard-fork.md#2-make-the-fork-genesis). The
fork can be moved or cancelled the same way until its block is reached, and not
after that.

Check each node after the restart. It must print the fork block:

```sh
docker exec stc-node geth attach --exec 'admin.nodeInfo.protocols.eth.config.auditFixBlock' /tmp/geth.ipc
```
