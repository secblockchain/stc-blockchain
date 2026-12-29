// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.

package miner

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/consensus/stcons"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	buildertypes "github.com/ethereum/go-ethereum/core/types/builder"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/miner/minerconfig"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

const bidFeeTestGasCeil = 40_000_000

type bidFeeTestWorker struct {
	bidWorker
}

func (bidFeeTestWorker) etherbase() common.Address { return testBankAddress }
func (bidFeeTestWorker) getGasCeil() uint64        { return bidFeeTestGasCeil }

// newBidFeeTestChain returns a chain run by the real stcons engine, with
// testBankAddress as its only validator.
func newBidFeeTestChain(t *testing.T) (*core.BlockChain, *stcons.Stcons) {
	t.Helper()
	extra := make([]byte, 32+1+common.AddressLength+types.BLSPublicKeyLength+1+crypto.SignatureLength)
	extra[32] = 1 // validator count
	copy(extra[33:], testBankAddress[:])
	extra[32+1+common.AddressLength+types.BLSPublicKeyLength] = 1 // turn length

	gspec := &core.Genesis{
		Config:    params.StconsTestChainConfig,
		Timestamp: 1_760_011_200, // noon UTC, so block 1 is not a breathe block
		ExtraData: extra,
		GasLimit:  bidFeeTestGasCeil,
		BaseFee:   new(big.Int),
		Alloc:     types.GenesisAlloc{testBankAddress: {Balance: testBankFunds}},
	}
	db := rawdb.NewMemoryDatabase()
	engine := stcons.New(gspec.Config, db, nil, gspec.ToBlock().Hash())
	engine.Authorize(testBankAddress,
		func(_ accounts.Account, _ string, data []byte) ([]byte, error) {
			return crypto.Sign(crypto.Keccak256(data), testBankKey)
		},
		func(_ accounts.Account, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
			return types.SignTx(tx, types.LatestSignerForChainID(chainID), testBankKey)
		})
	chain, err := core.NewBlockChain(db, gspec, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	return chain, engine
}

func bidFeeTestHeader(t *testing.T, chain *core.BlockChain, engine *stcons.Stcons) *types.Header {
	t.Helper()
	parent := chain.Genesis()
	header := &types.Header{
		ParentHash:       parent.Hash(),
		Number:           big.NewInt(1),
		UncleHash:        types.EmptyUncleHash,
		BaseFee:          new(big.Int),
		GasLimit:         core.CalcGasLimit(parent.GasLimit(), bidFeeTestGasCeil),
		WithdrawalsHash:  &types.EmptyWithdrawalsHash,
		BlobGasUsed:      new(uint64),
		ExcessBlobGas:    new(uint64),
		ParentBeaconRoot: new(common.Hash),
		RequestsHash:     &types.EmptyRequestsHash,
	}
	if err := engine.Prepare(chain, header); err != nil {
		t.Fatal(err)
	}
	header.Time = parent.Time() + 3
	return header
}

func bidFeeTestTx(nonce uint64, to common.Address, value int64, gas uint64, gasPrice int64) *types.Transaction {
	return types.MustSignNewTx(testBankKey, types.LatestSigner(params.StconsTestChainConfig), &types.LegacyTx{
		Nonce: nonce, To: &to, Value: big.NewInt(value), Gas: gas, GasPrice: big.NewInt(gasPrice),
	})
}

func TestMaxBidBlockGasFee(t *testing.T) {
	config := params.StconsTestChainConfig
	excess := uint64(50_000_000)
	header := &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(10), ExcessBlobGas: &excess}
	blobFee := eip4844.CalcBlobFee(config, header)
	if blobFee.Cmp(common.Big1) <= 0 {
		t.Fatal("test needs a blob fee above the minimum")
	}
	to := testUserAddress
	blobTx := types.NewTx(&types.BlobTx{
		To: to, Gas: 21_000, Value: new(uint256.Int),
		GasTipCap: uint256.NewInt(3), GasFeeCap: uint256.NewInt(100), BlobFeeCap: uint256.NewInt(1000),
		BlobHashes: []common.Hash{{1}, {2}},
	})
	wantBlob := new(big.Int).Mul(blobFee, big.NewInt(2*params.BlobTxBlobGasPerBlob))
	wantBlob.Add(wantBlob, big.NewInt(3*21_000))

	for _, tt := range []struct {
		name string
		tx   *types.Transaction
		want *big.Int
	}{
		{"legacy", bidFeeTestTx(0, to, 5, 30_000, 12), big.NewInt(2 * 30_000)},
		{"dynamic, tip capped by fee cap", types.NewTx(&types.DynamicFeeTx{To: &to, Gas: 21_000, GasTipCap: big.NewInt(9), GasFeeCap: big.NewInt(14)}), big.NewInt(4 * 21_000)},
		{"direct transfer to SystemAddress", bidFeeTestTx(0, consensus.SystemAddress, 7, 21_000, 11), big.NewInt(21_000 + 7)},
		{"contract creation", types.NewTx(&types.LegacyTx{Gas: 60_000, GasPrice: big.NewInt(11), Value: big.NewInt(9)}), big.NewInt(60_000)},
		{"blob", blobTx, wantBlob},
	} {
		got, err := maxBidBlockGasFee(config, header, types.Transactions{tt.tx})
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got.Cmp(tt.want) != 0 {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
	if _, err := maxBidBlockGasFee(config, header, types.Transactions{bidFeeTestTx(0, to, 0, 21_000, 9)}); !errors.Is(err, types.ErrGasFeeCapTooLow) {
		t.Errorf("tx below base fee: got %v, want %v", err, types.ErrGasFeeCapTooLow)
	}
}

// A BidBlock must not enter the auction with a fee its txs cannot pay.
func TestPreSealVerifyBidBlockGasFee(t *testing.T) {
	chain, engine := newBidFeeTestChain(t)
	b := &bidSimulator{chain: chain, chainConfig: chain.Config(), engine: engine, bidWorker: bidFeeTestWorker{}}

	for _, tt := range []struct {
		name     string
		gasPrice int64
		gasFee   *big.Int
		wantErr  error
	}{
		{"zero-price tx, huge claim", 0, new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(params.Ether)), errBidBlockGasFeeOverclaimed},
		{"one wei over the maximum", params.GWei, big.NewInt(21_000*params.GWei + 1), errBidBlockGasFeeOverclaimed},
		{"exact fee", params.GWei, big.NewInt(21_000 * params.GWei), nil},
	} {
		header := bidFeeTestHeader(t, chain, engine)
		txs := types.Transactions{bidFeeTestTx(0, testUserAddress, 1, 21_000, tt.gasPrice)}
		header.GasUsed = 21_000
		header.TxHash = types.DeriveSha(txs, trie.NewStackTrie(nil))

		err := b.preSealVerifyBidBlock(&buildertypes.DecodedBidBlock{Header: header, Txs: txs, GasFee: tt.gasFee})
		if !errors.Is(err, tt.wantErr) {
			t.Errorf("%s: got %v, want %v", tt.name, err, tt.wantErr)
		}
	}
}

// After import the declared fee is compared with what the block really paid, so a
// claim inflated through unused gas is caught, while an honest builder that counts
// a direct transfer to SystemAddress keeps its permission.
func TestHandleBidBlockResultGasFee(t *testing.T) {
	paid := big.NewInt(2*21_000*params.GWei + 7)

	for _, tt := range []struct {
		name        string
		gasFee      *big.Int
		wantAllowed bool
	}{
		{"exact fee including direct transfer", paid, true},
		{"under-declared", new(big.Int).Sub(paid, common.Big1), true},
		{"one wei over", new(big.Int).Add(paid, common.Big1), false},
		{"inflated through unused gas", big.NewInt(121_000*params.GWei + 7), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chain, engine := newBidFeeTestChain(t)
			header := bidFeeTestHeader(t, chain, engine)
			statedb, err := chain.StateAt(chain.Genesis().Header())
			if err != nil {
				t.Fatal(err)
			}
			txs := types.Transactions{
				bidFeeTestTx(0, testUserAddress, 1, 100_000, params.GWei),
				bidFeeTestTx(1, consensus.SystemAddress, 7, 21_000, params.GWei),
			}
			maxFee, err := maxBidBlockGasFee(chain.Config(), header, txs)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkBidBlockGasFee(tt.gasFee, maxFee); err != nil {
				t.Fatalf("claim must pass admission for this test: %v", err)
			}

			evm := vm.NewEVM(core.NewEVMBlockContext(header, chain, nil), statedb, chain.Config(), vm.Config{})
			if header.ParentBeaconRoot != nil {
				core.ProcessBeaconBlockRoot(*header.ParentBeaconRoot, evm)
			}
			core.ProcessParentBlockHash(header.ParentHash, evm)
			gasPool := core.NewGasPool(header.GasLimit)
			var receipts []*types.Receipt
			for i, tx := range txs {
				statedb.SetTxContext(tx.Hash(), i)
				receipt, err := core.ApplyTransaction(evm, gasPool, statedb, header, tx)
				if err != nil {
					t.Fatal(err)
				}
				receipts = append(receipts, receipt)
				header.GasUsed += receipt.GasUsed
			}
			block, _, err := engine.FinalizeAndAssemble(chain, header, statedb,
				&types.Body{Transactions: txs, Withdrawals: make([]*types.Withdrawal, 0)}, receipts, nil)
			if err != nil {
				t.Fatal(err)
			}
			sealed := block.Header()
			sig, err := crypto.Sign(crypto.Keccak256(stcons.StconsRLP(sealed, chain.Config().ChainID)), testBankKey)
			if err != nil {
				t.Fatal(err)
			}
			copy(sealed.Extra[len(sealed.Extra)-crypto.SignatureLength:], sig)
			block = block.WithSeal(sealed)

			builder := common.HexToAddress("0xb1")
			w := &worker{
				chain:   chain,
				engine:  engine,
				mux:     new(event.TypeMux),
				permMgr: NewBidBlockPermissionManager(),
				config:  &minerconfig.Config{GasPrice: new(big.Int)},
			}
			w.handleBidBlockResult(block, &task{
				block:         block,
				miningStartAt: time.Now(),
				createdAt:     time.Now(),
				bidBlockInfo:  &bidBlockTaskInfo{builder: builder, gasFee: tt.gasFee, systemTxStart: len(txs)},
			})
			if !chain.HasBlock(block.Hash(), 1) {
				t.Fatal("block was not imported")
			}
			if income, ok := engine.BlockIncome(block.Hash()); !ok || income.Cmp(paid) != 0 {
				t.Fatalf("block income: got %v (known %v), want %v", income, ok, paid)
			}
			if got := w.permMgr.IsAllowed(builder); got != tt.wantAllowed {
				t.Errorf("builder allowed: got %v, want %v", got, tt.wantAllowed)
			}
		})
	}
}
