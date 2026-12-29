package stcons

import (
	"bytes"
	"crypto/ecdsa"
	"math/big"
	"sort"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// From the audit fix fork on, every turn an offline validator misses must be
// reported to the slash contract, which applies the thresholds. Before it nothing
// is reported this early in the chain. A validator that is out of turn only because it
// signed recently must not be reported.
func TestDowntimeSlashOnEveryMissedTurn(t *testing.T) {
	const forkBlock = 7
	config := *params.StconsTestChainConfig
	config.AuditFixBlock = big.NewInt(forkBlock)
	var (
		keys = make(map[common.Address]*ecdsa.PrivateKey)
		vals []common.Address
	)
	for i := byte(1); i <= 3; i++ {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{i}, 32))
		if err != nil {
			t.Fatal(err)
		}
		addr := crypto.PubkeyToAddress(key.PublicKey)
		keys[addr] = key
		vals = append(vals, addr)
	}
	sort.Sort(validatorsAscending(vals))
	offline := vals[2]

	extra := append(make([]byte, extraVanity), byte(len(vals)))
	for _, val := range vals {
		extra = append(extra, val[:]...)
		extra = append(extra, make([]byte, types.BLSPublicKeyLength)...)
	}
	extra = append(extra, 1) // turn length
	gspec := &core.Genesis{
		Config:    &config,
		Timestamp: 1_760_011_200, // noon UTC, so no block is a breathe block
		ExtraData: append(extra, make([]byte, extraSeal)...),
		GasLimit:  40_000_000,
		BaseFee:   new(big.Int),
	}
	db := rawdb.NewMemoryDatabase()
	engine := New(gspec.Config, db, nil, gspec.ToBlock().Hash())
	chain, err := core.NewBlockChain(db, gspec, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()

	// Block n is the turn of vals[n%3]. The two validators online take turns, as
	// nobody may sign twice in a row.
	signers := []common.Address{vals[1], vals[0]}
	slashContract := common.HexToAddress(systemcontracts.SlashContract)
	for n := uint64(1); n <= 12; n++ {
		signer := signers[(n-1)%2]
		engine.Authorize(signer, nil, func(_ accounts.Account, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
			return types.SignTx(tx, types.LatestSignerForChainID(chainID), keys[signer])
		})
		parent := chain.CurrentBlock()
		header := &types.Header{
			ParentHash:       parent.Hash(),
			Number:           new(big.Int).SetUint64(n),
			UncleHash:        types.EmptyUncleHash,
			BaseFee:          new(big.Int),
			GasLimit:         parent.GasLimit,
			WithdrawalsHash:  &types.EmptyWithdrawalsHash,
			BlobGasUsed:      new(uint64),
			ExcessBlobGas:    new(uint64),
			ParentBeaconRoot: new(common.Hash),
			RequestsHash:     &types.EmptyRequestsHash,
		}
		if err := engine.Prepare(chain, header); err != nil {
			t.Fatal(err)
		}
		header.Time = parent.Time + 10
		statedb, err := chain.StateAt(parent)
		if err != nil {
			t.Fatal(err)
		}
		evm := vm.NewEVM(core.NewEVMBlockContext(header, chain, nil), statedb, chain.Config(), vm.Config{})
		core.ProcessBeaconBlockRoot(*header.ParentBeaconRoot, evm)
		core.ProcessParentBlockHash(header.ParentHash, evm)
		block, _, err := engine.FinalizeAndAssemble(chain, header, statedb, &types.Body{Withdrawals: []*types.Withdrawal{}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sealed := block.Header()
		sig, err := crypto.Sign(types.SealHash(sealed, chain.Config().ChainID).Bytes(), keys[signer])
		if err != nil {
			t.Fatal(err)
		}
		copy(sealed.Extra[len(sealed.Extra)-extraSeal:], sig)
		block = block.WithSeal(sealed)

		// The import path must expect the same system transactions.
		if _, err := chain.InsertChain(types.Blocks{block}); err != nil {
			t.Fatalf("block %d: %v", n, err)
		}
		slashData, err := engine.slashABI.Pack("slash", offline)
		if err != nil {
			t.Fatal(err)
		}
		slashes := 0
		for _, tx := range block.Transactions() {
			if *tx.To() != slashContract || !bytes.Equal(tx.Data()[:4], slashData[:4]) {
				continue
			}
			slashes++
			if !bytes.Equal(tx.Data(), slashData) {
				t.Errorf("block %d: slashed a validator that is online", n)
			}
		}
		want := 0
		if n >= forkBlock && vals[n%3] == offline {
			want = 1
		}
		if slashes != want {
			t.Errorf("block %d: got %d slashes, want %d", n, slashes, want)
		}
	}
}
