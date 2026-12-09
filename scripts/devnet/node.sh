#!/bin/bash
# Container entrypoint for one devnet validator. Usage: node.sh <nodeN>
# Data lives in the named volume mounted at /data (prepared by init.ps1).
set -euo pipefail

NODE="$1"
DATA="/data"
ADDR="$(tr -d '\r\n ' < "${DATA}/address.txt")"
IP="$(hostname -i | awk '{print $1}')"

# The node named in STC_ORACLE_NODE runs the compliance price oracle with the
# dev oracle key in keys/oracle (mounted at /oracle). The CoinMarketCap key
# reaches geth as GETH_ORACLE_CMC_APIKEY, not on the command line.
ORACLE_ARGS=()
if [ -n "${STC_ORACLE_NODE:-}" ] && [ "${STC_ORACLE_NODE}" = "${NODE}" ]; then
  export GETH_ORACLE_CMC_APIKEY="${STC_CMC_API_KEY:?STC_CMC_API_KEY is required on the oracle node}"
  ORACLE_ARGS=(--oracle --oracle.keyfile /oracle/keystore.json --oracle.password /oracle/password.txt)
fi
unset STC_CMC_API_KEY

# STC_EXTRA_ARGS is split on spaces on purpose (extra geth flags).
# shellcheck disable=SC2086
exec geth \
  --datadir "${DATA}" \
  --config "${DATA}/config.toml" \
  --networkid 19599 \
  --syncmode full \
  --nodiscover \
  --maxpeers 10 \
  --port 30303 \
  --nat "extip:${IP}" \
  --ipcpath /tmp/geth.ipc \
  --http --http.addr 0.0.0.0 --http.port 8545 \
  --http.api "${STC_HTTP_APIS:-eth,net,web3,txpool,debug}" \
  --http.vhosts '*' --http.corsdomain '*' \
  --rpc.txfeecap 0 \
  --mine \
  --miner.etherbase "${ADDR}" \
  --unlock "${ADDR}" \
  --password "${DATA}/password.txt" \
  --allow-insecure-unlock \
  --vote \
  --blspassword "${DATA}/bls-password.txt" \
  --cache "${STC_CACHE:-64}" \
  --override.breatheblockinterval "${STC_BREATHE_INTERVAL:-600}" \
  --verbosity "${STC_VERBOSITY:-3}" \
  --log.file "/logs/${NODE}.log" --log.rotate --log.maxsize 100 --log.maxbackups 3 \
  "${ORACLE_ARGS[@]}" \
  ${STC_EXTRA_ARGS:-}
