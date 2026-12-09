#!/bin/bash
# Runs inside a throwaway container from init.ps1. Prepares one validator's data
# volume (/data): keys, static-peer config, genesis, BLS vote key.
# Mounts: /data (named volume), /keys (keys/validatorN, ro), /stage (config.toml, ro),
#         /genesis.json (ro).
set -euo pipefail
D=/data
find "$D" -mindepth 1 -delete
mkdir -p "$D/geth"
cp -r /keys/keystore "$D/keystore"
cp /keys/password.txt /keys/bls-password.txt /keys/address.txt "$D/"
cp /keys/nodekey "$D/geth/nodekey"
cp /stage/config.toml "$D/config.toml"
chmod -R go-rwx "$D"
geth --datadir "$D" init /genesis.json 2>&1 | grep -E "Successfully wrote genesis|Fatal|ERROR" || true
test -d "$D/geth/chaindata" || { echo "geth init failed"; exit 1; }
geth bls account import --datadir "$D" --blspassword "$D/bls-password.txt" /keys/bls.key 2>&1 \
  | grep -E "Successfully|Fatal|Could not|failed" || true
geth bls account list --datadir "$D" --blspassword "$D/bls-password.txt" 2>/dev/null
