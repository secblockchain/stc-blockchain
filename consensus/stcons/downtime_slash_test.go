package stcons

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sort"
	"strings"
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

// downtimeChain is a chain of three validators, the last of which is offline.
type downtimeChain struct {
	*core.BlockChain
	engine  *Stcons
	genesis *core.Genesis
	keys    map[common.Address]*ecdsa.PrivateKey
	vals    []common.Address
}

// newDowntimeChain starts a chain with the audit fix fork at forkBlock and the
// given code in the slash contract.
func newDowntimeChain(t *testing.T, forkBlock int64, slashCode []byte) *downtimeChain {
	config := *params.StconsTestChainConfig
	config.AuditFixBlock = big.NewInt(forkBlock)
	c := &downtimeChain{keys: make(map[common.Address]*ecdsa.PrivateKey)}
	for i := byte(1); i <= 3; i++ {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{i}, 32))
		if err != nil {
			t.Fatal(err)
		}
		addr := crypto.PubkeyToAddress(key.PublicKey)
		c.keys[addr] = key
		c.vals = append(c.vals, addr)
	}
	sort.Sort(validatorsAscending(c.vals))

	extra := append(make([]byte, extraVanity), byte(len(c.vals)))
	for _, val := range c.vals {
		extra = append(extra, val[:]...)
		extra = append(extra, make([]byte, types.BLSPublicKeyLength)...)
	}
	extra = append(extra, 1) // turn length
	c.genesis = &core.Genesis{
		Config:    &config,
		Timestamp: 1_760_011_200, // noon UTC, so no block is a breathe block
		ExtraData: append(extra, make([]byte, extraSeal)...),
		GasLimit:  40_000_000,
		BaseFee:   new(big.Int),
		Alloc:     types.GenesisAlloc{common.HexToAddress(systemcontracts.SlashContract): {Balance: new(big.Int), Code: slashCode}},
	}
	db := rawdb.NewMemoryDatabase()
	c.engine = New(c.genesis.Config, db, nil, c.genesis.ToBlock().Hash())
	chain, err := core.NewBlockChain(db, c.genesis, c.engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	c.BlockChain = chain
	return c
}

// seal builds the next block with the given engine. Block n is the turn of
// vals[n%3]. The two validators online take turns, as nobody may sign twice in a row.
func (c *downtimeChain) seal(t *testing.T, engine *Stcons) (*types.Block, error) {
	parent := c.CurrentBlock()
	n := parent.Number.Uint64() + 1
	signer := c.vals[n%2]
	engine.Authorize(signer, nil, func(_ accounts.Account, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
		return types.SignTx(tx, types.LatestSignerForChainID(chainID), c.keys[signer])
	})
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
	if err := engine.Prepare(c, header); err != nil {
		t.Fatal(err)
	}
	header.Time = parent.Time + 10
	statedb, err := c.StateAt(parent)
	if err != nil {
		t.Fatal(err)
	}
	evm := vm.NewEVM(core.NewEVMBlockContext(header, c, nil), statedb, c.Config(), vm.Config{})
	core.ProcessBeaconBlockRoot(*header.ParentBeaconRoot, evm)
	core.ProcessParentBlockHash(header.ParentHash, evm)
	block, _, err := engine.FinalizeAndAssemble(c, header, statedb, &types.Body{Withdrawals: []*types.Withdrawal{}}, nil, nil)
	if err != nil {
		return nil, err
	}
	sealed := block.Header()
	sig, err := crypto.Sign(types.SealHash(sealed, c.Config().ChainID).Bytes(), c.keys[signer])
	if err != nil {
		t.Fatal(err)
	}
	copy(sealed.Extra[len(sealed.Extra)-extraSeal:], sig)
	return block.WithSeal(sealed), nil
}

// extend seals the next block and imports it: the import path must expect the
// same system transactions as the sealing path.
func (c *downtimeChain) extend(t *testing.T) *types.Block {
	t.Helper()
	block, err := c.seal(t, c.engine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InsertChain(types.Blocks{block}); err != nil {
		t.Fatalf("block %d: %v", block.NumberU64(), err)
	}
	return block
}

// From the audit fix fork on, a block that hides a missed turn is invalid.
func TestBlockWithoutDowntimeSlash(t *testing.T) {
	const forkBlock = 4
	c := newDowntimeChain(t, forkBlock, nil)
	// An engine that does not know the fork leaves the slash out this early in the chain.
	config := *c.genesis.Config
	config.AuditFixBlock = nil
	silent := New(&config, rawdb.NewMemoryDatabase(), nil, c.genesis.ToBlock().Hash())

	for n := uint64(1); n <= 9; n++ {
		block, err := c.seal(t, silent)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.InsertChain(types.Blocks{block})
		if missed := c.vals[n%3] == c.vals[2]; missed && n >= forkBlock {
			if err == nil || !strings.Contains(err.Error(), "missing slash") {
				t.Fatalf("block %d without slash: got %v, want a missing slash", n, err)
			}
			c.extend(t)
		} else if err != nil {
			t.Fatalf("block %d: %v", n, err)
		}
	}
}

// A slash that the slash contract rejects is left out of the block. That block
// must stay valid, or the chain would stop.
func TestRejectedDowntimeSlash(t *testing.T) {
	// Accept init(), which has no arguments, and revert on slash(address).
	code := common.FromHex("0x36600511600c5760006000fd5b00")
	c := newDowntimeChain(t, 1, code)
	for n := uint64(1); n <= 9; n++ {
		for _, tx := range c.extend(t).Transactions() {
			if n > 1 && *tx.To() == common.HexToAddress(systemcontracts.SlashContract) {
				t.Errorf("block %d has a rejected slash", n)
			}
		}
	}
}

// A sealer that cannot sign the slash must not seal a block that others reject.
func TestUnsignedDowntimeSlash(t *testing.T) {
	c := newDowntimeChain(t, 1, nil)
	c.extend(t) // block 1 initializes the contracts
	parent := c.CurrentBlock()
	header := &types.Header{ParentHash: parent.Hash(), Number: big.NewInt(2), Time: parent.Time + 10, GasLimit: parent.GasLimit, BaseFee: new(big.Int), Coinbase: c.vals[0], Difficulty: diffNoTurn}
	c.engine.Authorize(c.vals[0], nil, func(accounts.Account, *types.Transaction, *big.Int) (*types.Transaction, error) {
		return nil, accounts.ErrUnknownAccount
	})
	statedb, err := c.StateAt(parent)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.engine.FinalizeAndAssemble(c, header, statedb, &types.Body{}, nil, nil); !errors.Is(err, accounts.ErrUnknownAccount) {
		t.Fatalf("got %v, want %v", err, accounts.ErrUnknownAccount)
	}
}

// From the audit fix fork on, every turn an offline validator misses must be
// reported to the slash contract, which applies the thresholds. Before it nothing
// is reported this early in the chain. A validator that is out of turn only because it
// signed recently must not be reported.
func TestDowntimeSlashOnEveryMissedTurn(t *testing.T) {
	const forkBlock = 7
	c := newDowntimeChain(t, forkBlock, nil)
	offline := c.vals[2]
	slashContract := common.HexToAddress(systemcontracts.SlashContract)
	for n := uint64(1); n <= 12; n++ {
		block := c.extend(t)
		slashData, err := c.engine.slashABI.Pack("slash", offline)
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
		if n >= forkBlock && c.vals[n%3] == offline {
			want = 1
		}
		if slashes != want {
			t.Errorf("block %d: got %d slashes, want %d", n, slashes, want)
		}
	}
}
