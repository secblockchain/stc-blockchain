package stcons

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// newSealTestBlock returns a chain with testAddr as its only validator and a
// sealed, not yet imported block 1.
func newSealTestBlock(t *testing.T, config *params.ChainConfig) (*core.BlockChain, *Stcons, *types.Block) {
	t.Helper()
	extra := append(make([]byte, extraVanity), 1)
	extra = append(extra, testAddr[:]...)
	extra = append(extra, make([]byte, types.BLSPublicKeyLength)...)
	extra = append(extra, 1) // turn length
	gspec := &core.Genesis{
		Config:    config,
		Timestamp: 1_760_011_200, // noon UTC, so block 1 is not a breathe block
		ExtraData: append(extra, make([]byte, extraSeal)...),
		GasLimit:  40_000_000,
		BaseFee:   new(big.Int),
	}
	db := rawdb.NewMemoryDatabase()
	engine := New(gspec.Config, db, nil, gspec.ToBlock().Hash())
	engine.Authorize(testAddr, nil, func(_ accounts.Account, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
		return types.SignTx(tx, types.LatestSignerForChainID(chainID), testKey)
	})
	chain, err := core.NewBlockChain(db, gspec, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)

	genesis := chain.Genesis()
	header := &types.Header{
		ParentHash:       genesis.Hash(),
		Number:           big.NewInt(1),
		UncleHash:        types.EmptyUncleHash,
		BaseFee:          new(big.Int),
		GasLimit:         genesis.GasLimit(),
		WithdrawalsHash:  &types.EmptyWithdrawalsHash,
		BlobGasUsed:      new(uint64),
		ExcessBlobGas:    new(uint64),
		ParentBeaconRoot: new(common.Hash),
		RequestsHash:     &types.EmptyRequestsHash,
	}
	if err := engine.Prepare(chain, header); err != nil {
		t.Fatal(err)
	}
	header.Time = genesis.Time() + 3
	statedb, err := chain.StateAt(genesis.Header())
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
	sig, err := crypto.Sign(types.SealHash(sealed, chain.Config().ChainID).Bytes(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	copy(sealed.Extra[len(sealed.Extra)-extraSeal:], sig)
	return chain, engine, block.WithSeal(sealed)
}

// A peer without the validator key must not be able to turn a sealed block into a
// second valid one with a different hash, by changing the parts of the header that
// the block hash covers but the seal does not.
// Before the audit fix fork such headers stay valid, as on nodes without the fix.
func TestSealedHeaderNotMalleable(t *testing.T) {
	beforeFork := *params.StconsTestChainConfig
	beforeFork.AuditFixBlock = big.NewInt(2)
	atFork := *params.StconsTestChainConfig
	atFork.AuditFixBlock = big.NewInt(1)

	for _, tt := range []struct {
		name  string
		alter func(*types.Header)
	}{
		{"BlockAccessListHash", func(h *types.Header) { h.BlockAccessListHash = &common.Hash{0xba, 0xad} }},
		{"SlotNumber", func(h *types.Header) {
			h.BlockAccessListHash, h.SlotNumber = new(common.Hash), new(uint64)
		}},
		{"high-s signature", func(h *types.Header) {
			// (r, n-s, v^1) recovers to the same key as (r, s, v).
			sig := h.Extra[len(h.Extra)-extraSeal:]
			s := new(big.Int).SetBytes(sig[32:64])
			s.Sub(crypto.S256().Params().N, s).FillBytes(sig[32:64])
			sig[64] ^= 1
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chain, engine, honest := newSealTestBlock(t, &atFork)
			altered := honest.Header()
			tt.alter(altered)

			// The altered header must reach other nodes as is.
			enc, err := rlp.EncodeToBytes(altered)
			if err != nil {
				t.Fatal(err)
			}
			altered = new(types.Header)
			if err := rlp.DecodeBytes(enc, altered); err != nil {
				t.Fatal(err)
			}
			chainID := chain.Config().ChainID
			if altered.Hash() == honest.Hash() || types.SealHash(altered, chainID) != types.SealHash(honest.Header(), chainID) {
				t.Fatal("test needs a new block hash under the same seal hash")
			}

			if err := engine.VerifyHeader(chain, altered); err == nil {
				t.Error("altered header passed verification")
			}
			if _, err := chain.InsertChain(types.Blocks{honest.WithSeal(altered)}); err == nil {
				t.Error("altered block was imported")
			}
			if _, err := chain.InsertChain(types.Blocks{honest}); err != nil {
				t.Errorf("honest block was rejected: %v", err)
			}
			if head := chain.CurrentBlock().Hash(); head != honest.Hash() {
				t.Errorf("chain head: got %s, want the honest block %s", head, honest.Hash())
			}

			chain, engine, honest = newSealTestBlock(t, &beforeFork)
			altered = honest.Header()
			tt.alter(altered)
			if err := engine.VerifyHeader(chain, altered); err != nil {
				t.Errorf("altered header was rejected before the fork: %v", err)
			}
		})
	}
}
