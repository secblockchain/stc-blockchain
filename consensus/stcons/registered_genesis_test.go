package stcons

import (
	"context"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// stateBackend answers eth_call from one state.
type stateBackend struct {
	ethapi.Backend
	config *params.ChainConfig
	db     *state.StateDB
	header *types.Header
}

func (b *stateBackend) StateAndHeaderByNumberOrHash(context.Context, rpc.BlockNumberOrHash) (*state.StateDB, *types.Header, error) {
	return b.db.Copy(), b.header, nil
}
func (b *stateBackend) Engine() consensus.Engine         { return &Stcons{} }
func (b *stateBackend) ChainConfig() *params.ChainConfig { return b.config }
func (b *stateBackend) RPCGasCap() uint64                { return 50_000_000 }
func (b *stateBackend) RPCEVMTimeout() time.Duration     { return 5 * time.Second }
func (b *stateBackend) GetEVM(_ context.Context, db *state.StateDB, _ *types.Header, vmConfig *vm.Config, blockCtx *vm.BlockContext) *vm.EVM {
	return vm.NewEVM(*blockCtx, db, b.config, *vmConfig)
}

// The mainnet and testnet genesis blocks have no vote keys. A genesis validator
// registered when the fork starts must stay registered after it changes its
// consensus address, and a stranger that takes an address later must not be able
// to push the genesis validator out.
func TestRegisteredGenesisRecordedAtFork(t *testing.T) {
	var (
		hub      = common.HexToAddress(systemcontracts.StakeHubContract)
		early    = common.HexToAddress("0xaaa1")
		late     = common.HexToAddress("0xaaa2")
		operator = common.HexToHash("0xbbb1")
		config   = *params.StconsTestChainConfig
	)
	config.AuditFixBlock = big.NewInt(100)
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	// Stands in for StakeHub: returns the storage slot named by its first argument.
	db.SetCode(hub, common.FromHex("0x600435545f5260205ff3"), tracing.CodeChangeUnspecified)
	db.SetState(hub, common.BytesToHash(early[:]), operator)

	backend := &stateBackend{config: &config, db: db, header: &types.Header{Number: big.NewInt(99), Difficulty: new(big.Int), BaseFee: new(big.Int), GasLimit: 40_000_000, ExcessBlobGas: new(uint64)}}
	p := New(&config, nil, ethapi.NewBlockChainAPI(backend), common.Hash{})
	p.genesisValsOnce.Do(func() {}) // already loaded
	p.genesisVals = []common.Address{early, late}
	p.genesisVoteKeys = make(map[common.Address]types.BLSPublicKey)

	keep := func() []common.Address {
		vals, err := p.genesisValidatorsToKeep(big.NewInt(101), nil, func(addr common.Address) (bool, error) {
			return p.isRegisteredGenesis(db, rpc.BlockNumberOrHash{}, addr)
		})
		if err != nil {
			t.Fatal(err)
		}
		return vals
	}
	for _, number := range []int64{99, 101} {
		if err := p.recordRegisteredGenesis(db, &types.Header{Number: big.NewInt(number)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := keep(); !slices.Equal(got, p.genesisVals) {
		t.Fatalf("recorded outside the fork block: kept %v", got)
	}
	if err := p.recordRegisteredGenesis(db, &types.Header{Number: big.NewInt(100)}); err != nil {
		t.Fatal(err)
	}
	db.SetState(hub, common.BytesToHash(late[:]), operator) // a stranger takes the address
	if got := keep(); !slices.Equal(got, []common.Address{late}) {
		t.Fatalf("kept %v, want only %v", got, late)
	}
}
