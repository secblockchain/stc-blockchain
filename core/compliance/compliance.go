// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

// Package compliance implements the STC AML compliance hold: native SEP
// transfers that break the hold rules are taken from the sender and parked in
// the ComplianceHold system contract's storage until compliance officers
// release or refund them, or until they expire.
//
// Every function here works directly on contract storage, at the slots frozen
// in the ComplianceHold contract. The contract itself only records officer
// decisions, pre-approvals and parameter changes; all balance changes happen
// in this package, so every node applies them identically.
package compliance

import (
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// ContractAddress is the address of the ComplianceHold system contract.
var ContractAddress = common.HexToAddress("0x000000000000000000000000000000000000100A")

var (
	// ErrComplianceApprovalRequired is returned when a top-level transfer of at
	// least the hold threshold goes into a contract without a pre-approval. Since
	// the audit fix fork it covers every transfer into a contract that is over the
	// threshold or takes the originator over the rolling limit.
	ErrComplianceApprovalRequired = errors.New("compliance: large transfer into a contract needs pre-approval")

	// ErrComplianceLimitReached is returned when the originator is over the rolling
	// limit and the transfer is below MinHoldUsd, too small to be held for review.
	ErrComplianceLimitReached = errors.New("compliance: 24h transfer limit reached and transfer is too small to be held")
)

// Storage slots of the ComplianceHold contract. They are frozen: the contract
// declares its state variables in exactly this order.
const (
	slotHoldThresholdUsd  = 0
	slotRollingLimitUsd   = 1
	slotPriceUsdE18       = 2
	slotHoldTimeoutBlocks = 3
	slotMaxSettlePerBlock = 4
	slotHoldCount         = 5
	slotHolds             = 6
	slotSettleQueue       = 7
	slotSettleHead        = 8
	slotSettleTail        = 9
	slotExpiryQueue       = 10
	slotExpiryHead        = 11
	slotExpiryTail        = 12
	slotBucketPeriod      = 13
	slotBucketUsd         = 14
	slotPriceAsOf         = 15
	slotPreApproved       = 16
	slotTotalHeld         = 17
	slotOfficers          = 20
	slotIsOfficer         = 21
	slotQuorum            = 22
	slotOracle            = 24
)

// Fields of the Hold struct, as offsets from the struct's base slot.
const (
	fieldFrom = iota
	fieldTo
	fieldAmount
	fieldTxHash
	fieldCreatedBlock
	fieldExpiryBlock
	fieldStatus
	fieldSettledBlock
)

// Hold statuses.
const (
	StatusNone uint64 = iota
	StatusHeld
	StatusReleasing
	StatusRefunding
	StatusReleased
	StatusRefunded
	StatusExpired
)

// Rolling window: 97 buckets of 15 minutes, so the window always covers at
// least 24 hours and at most 24 hours 15 minutes.
const (
	WindowPeriod = 900
	WindowSlots  = 97
)

// maxExpiryScan bounds how many already-decided holds ExpireDue skips per block.
const maxExpiryScan = 1000

// HeldEventTopic is keccak256("Held(bytes32,bytes32,address,address,uint256,uint256)").
var HeldEventTopic = crypto.Keccak256Hash([]byte("Held(bytes32,bytes32,address,address,uint256,uint256)"))

// MinHoldUsd is the smallest transfer, in USD x 1e18, that is held for being over
// the rolling limit since the audit fix fork. All holds share the per-block refund
// cap and the officers' review list, so filling them must tie up real money.
var MinHoldUsd = uint256.NewInt(10_000_000_000_000_000_000)

var e18 = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// StateReader is the read-only state the compliance queries need.
type StateReader interface {
	GetState(common.Address, common.Hash) common.Hash
}

// StateDB is the subset of vm.StateDB the compliance hold writes to. It is
// declared here so that core/vm can depend on this package.
type StateDB interface {
	StateReader
	SetState(common.Address, common.Hash, common.Hash) common.Hash
	GetTransientState(common.Address, common.Hash) common.Hash
	SetTransientState(common.Address, common.Hash, common.Hash)
	GetBalance(common.Address) *uint256.Int
	SubBalance(common.Address, *uint256.Int, tracing.BalanceChangeReason) uint256.Int
	AddBalance(common.Address, *uint256.Int, tracing.BalanceChangeReason) uint256.Int
	AddLog(*types.Log)
	GetCodeSize(common.Address) int
	SetCode(common.Address, []byte, tracing.CodeChangeReason) []byte
	GetNonce(common.Address) uint64
	SetNonce(common.Address, uint64, tracing.NonceChangeReason)
}

// txHasher is implemented by state databases that know the hash of the
// transaction being executed.
type txHasher interface {
	TxHash() common.Hash
}

// HoldRecord is a held transfer as stored in the contract.
type HoldRecord struct {
	ID           common.Hash    `json:"id"`
	From         common.Address `json:"from"`
	To           common.Address `json:"to"`
	Amount       *uint256.Int   `json:"amount"`
	TxHash       common.Hash    `json:"txHash"`
	CreatedBlock uint64         `json:"createdBlock"`
	ExpiryBlock  uint64         `json:"expiryBlock"`
	Status       uint64         `json:"status"`
	SettledBlock uint64         `json:"settledBlock"`
}

// Params are the contract's current parameters.
type Params struct {
	HoldThresholdUsd  *uint256.Int     `json:"holdThresholdUsd"`
	RollingLimitUsd   *uint256.Int     `json:"rollingLimitUsd"`
	PriceUsdE18       *uint256.Int     `json:"priceUsdE18"`
	PriceAsOf         uint64           `json:"priceAsOf"`
	HoldTimeoutBlocks uint64           `json:"holdTimeoutBlocks"`
	MaxSettlePerBlock uint64           `json:"maxSettlePerBlock"`
	HoldCount         uint64           `json:"holdCount"`
	TotalHeld         *uint256.Int     `json:"totalHeld"`
	Officers          []common.Address `json:"officers"`
	Quorum            uint64           `json:"quorum"`
	Oracle            common.Address   `json:"oracle"`
	PendingSettle     uint64           `json:"pendingSettle"`
}

// --- storage helpers ---

func slot(n uint64) common.Hash {
	return common.Hash(uint256.NewInt(n).Bytes32())
}

// mapSlot returns the storage slot of mapping[key] for a mapping at slot base.
func mapSlot(key common.Hash, base uint64) common.Hash {
	b := slot(base)
	return crypto.Keccak256Hash(key[:], b[:])
}

// innerSlot returns the slot of inner[key] where inner is the slot of an
// already-resolved mapping value (used for nested mappings).
func innerSlot(key common.Hash, inner common.Hash) common.Hash {
	return crypto.Keccak256Hash(key[:], inner[:])
}

// nestedSlot returns the slot of mapping[outer][inner] for a nested mapping at slot base.
func nestedSlot(outer common.Hash, base uint64, inner common.Hash) common.Hash {
	return innerSlot(inner, mapSlot(outer, base))
}

func uintKey(n uint64) common.Hash {
	return slot(n)
}

func addrKey(a common.Address) common.Hash {
	return common.BytesToHash(a.Bytes())
}

func offset(h common.Hash, k uint64) common.Hash {
	v := new(uint256.Int).SetBytes32(h[:])
	v.Add(v, uint256.NewInt(k))
	return common.Hash(v.Bytes32())
}

func getU(db StateReader, s common.Hash) *uint256.Int {
	v := db.GetState(ContractAddress, s)
	return new(uint256.Int).SetBytes32(v[:])
}

func setU(db StateDB, s common.Hash, v *uint256.Int) {
	db.SetState(ContractAddress, s, common.Hash(v.Bytes32()))
}

func getUint64(db StateReader, s common.Hash) uint64 {
	v := getU(db, s)
	if !v.IsUint64() {
		return ^uint64(0)
	}
	return v.Uint64()
}

func setUint64(db StateDB, s common.Hash, v uint64) {
	setU(db, s, uint256.NewInt(v))
}

func holdBase(id common.Hash) common.Hash {
	return mapSlot(id, slotHolds)
}

// HoldID returns the id of the n-th hold on a chain.
func HoldID(chainID *big.Int, n uint64) common.Hash {
	c := common.Hash(uint256.MustFromBig(chainID).Bytes32())
	k := uintKey(n)
	return crypto.Keccak256Hash(c[:], k[:])
}

// PreApprovalKey returns keccak256(abi.encode(sender, to, value)), the key of
// the contract's preApproved mapping.
func PreApprovalKey(sender, to common.Address, value *uint256.Int) common.Hash {
	s, t, v := addrKey(sender), addrKey(to), common.Hash(value.Bytes32())
	return crypto.Keccak256Hash(s[:], t[:], v[:])
}

// ToUsd converts an amount of wei to USD x 1e18 at the given price, rounding up.
func ToUsd(value, priceUsdE18 *uint256.Int) *uint256.Int {
	n := new(big.Int).Mul(value.ToBig(), priceUsdE18.ToBig())
	n.Add(n, new(big.Int).Sub(e18, big.NewInt(1)))
	n.Div(n, e18)
	usd, overflow := uint256.FromBig(n)
	if overflow {
		return new(uint256.Int).SetAllOne()
	}
	return usd
}

func satAdd(a, b *uint256.Int) *uint256.Int {
	r, overflow := new(uint256.Int).AddOverflow(a, b)
	if overflow {
		return new(uint256.Int).SetAllOne()
	}
	return r
}

// arrayStart returns the slot of element 0 of a dynamic array whose length is at slot s.
func arrayStart(s common.Hash) common.Hash {
	return crypto.Keccak256Hash(s[:])
}
