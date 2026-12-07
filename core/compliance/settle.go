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

package compliance

import (
	_ "embed"
	"encoding/hex"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// runtimeCodeHex is the deployed bytecode of the ComplianceHold contract
// (stc-genesis-contract, contracts/ComplianceHold.sol).
//
//go:embed compliancehold.runtime.hex
var runtimeCodeHex string

// RuntimeCode returns the ComplianceHold runtime bytecode.
func RuntimeCode() []byte {
	code, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(runtimeCodeHex), "0x"))
	if err != nil {
		panic("compliance: invalid embedded ComplianceHold bytecode: " + err.Error())
	}
	return code
}

// Finalize runs at the end of every block, in stcons Finalize and
// finalizeAndAssemble, in the same position on both paths. The first block at
// or after the fork installs the contract; every block after that settles
// decided holds and refunds expired ones.
func Finalize(config *params.ChainConfig, db StateDB, number *big.Int, time uint64) {
	if config == nil || !config.IsCompliance(number, time) {
		return
	}
	if db.GetCodeSize(ContractAddress) == 0 {
		Install(db, config.Compliance, time)
		return
	}
	n := number.Uint64()
	Settle(db, n)
	ExpireDue(db, n)
}

// Install writes the ComplianceHold runtime code and its initial storage.
func Install(db StateDB, cfg *params.ComplianceConfig, time uint64) {
	db.SetCode(ContractAddress, RuntimeCode(), tracing.CodeChangeSystemContractUpgrade)
	if db.GetNonce(ContractAddress) == 0 {
		db.SetNonce(ContractAddress, 1, tracing.NonceChangeNewContract)
	}
	if cfg == nil {
		cfg = &params.ComplianceConfig{}
	}
	threshold := uint256.MustFromBig(params.DefaultComplianceUsdLimit)
	if cfg.HoldThresholdUsd != nil {
		threshold = uint256.MustFromBig((*big.Int)(cfg.HoldThresholdUsd))
	}
	limit := uint256.MustFromBig(params.DefaultComplianceUsdLimit)
	if cfg.RollingLimitUsd != nil {
		limit = uint256.MustFromBig((*big.Int)(cfg.RollingLimitUsd))
	}
	timeout := uint64(params.DefaultComplianceHoldTimeoutBlocks)
	if cfg.HoldTimeoutBlocks != 0 {
		timeout = cfg.HoldTimeoutBlocks
	}
	maxSettle := uint64(params.DefaultComplianceMaxSettlePerBlock)
	if cfg.MaxSettlePerBlock != 0 {
		maxSettle = cfg.MaxSettlePerBlock
	}
	setU(db, slot(slotHoldThresholdUsd), threshold)
	setU(db, slot(slotRollingLimitUsd), limit)
	setUint64(db, slot(slotHoldTimeoutBlocks), timeout)
	setUint64(db, slot(slotMaxSettlePerBlock), maxSettle)
	if cfg.InitialPriceUsdE18 != nil && (*big.Int)(cfg.InitialPriceUsdE18).Sign() > 0 {
		setU(db, slot(slotPriceUsdE18), uint256.MustFromBig((*big.Int)(cfg.InitialPriceUsdE18)))
		setUint64(db, slot(slotPriceAsOf), time)
	} else {
		log.Warn("Compliance hold installed without a SEP/USD price; holds stay inactive until the oracle sets one")
	}
	setUint64(db, slot(slotOfficers), uint64(len(cfg.Officers)))
	first := arrayStart(slot(slotOfficers))
	for i, officer := range cfg.Officers {
		db.SetState(ContractAddress, offset(first, uint64(i)), addrKey(officer))
		setUint64(db, mapSlot(addrKey(officer), slotIsOfficer), 1)
	}
	setUint64(db, slot(slotQuorum), cfg.Quorum)
	db.SetState(ContractAddress, slot(slotOracle), addrKey(cfg.Oracle))
	log.Info("Installed ComplianceHold system contract", "address", ContractAddress, "officers", len(cfg.Officers), "quorum", cfg.Quorum)
}

func maxPerBlock(db StateReader) uint64 {
	n := getUint64(db, slot(slotMaxSettlePerBlock))
	if n == 0 {
		return params.DefaultComplianceMaxSettlePerBlock
	}
	return n
}

// Settle credits up to maxSettlePerBlock holds that officers decided: the
// receiver on release, the sender on refund.
func Settle(db StateDB, number uint64) {
	head := getUint64(db, slot(slotSettleHead))
	tail := getUint64(db, slot(slotSettleTail))
	if head >= tail {
		return
	}
	limit := maxPerBlock(db)
	for n := uint64(0); n < limit && head < tail; n++ {
		qs := mapSlot(uintKey(head), slotSettleQueue)
		id := db.GetState(ContractAddress, qs)
		db.SetState(ContractAddress, qs, common.Hash{})
		head++

		base := holdBase(id)
		switch getUint64(db, offset(base, fieldStatus)) {
		case StatusReleasing:
			credit(db, base, fieldTo, tracing.BalanceIncreaseComplianceRelease, StatusReleased, number)
		case StatusRefunding:
			credit(db, base, fieldFrom, tracing.BalanceIncreaseComplianceRefund, StatusRefunded, number)
		}
	}
	setUint64(db, slot(slotSettleHead), head)
}

// ExpireDue refunds holds that reached their expiry block without a decision.
// The expiry queue is in creation order; it stops at the first hold not yet due.
func ExpireDue(db StateDB, number uint64) {
	head := getUint64(db, slot(slotExpiryHead))
	tail := getUint64(db, slot(slotExpiryTail))
	if head >= tail {
		return
	}
	limit := maxPerBlock(db)
	var refunded, skipped uint64
	for head < tail && refunded < limit && skipped < maxExpiryScan {
		qs := mapSlot(uintKey(head), slotExpiryQueue)
		id := db.GetState(ContractAddress, qs)
		base := holdBase(id)
		if getUint64(db, offset(base, fieldStatus)) != StatusHeld {
			db.SetState(ContractAddress, qs, common.Hash{})
			head++
			skipped++
			continue
		}
		if getUint64(db, offset(base, fieldExpiryBlock)) > number {
			break
		}
		credit(db, base, fieldFrom, tracing.BalanceIncreaseComplianceRefund, StatusExpired, number)
		db.SetState(ContractAddress, qs, common.Hash{})
		head++
		refunded++
	}
	setUint64(db, slot(slotExpiryHead), head)
}

func credit(db StateDB, base common.Hash, who uint64, reason tracing.BalanceChangeReason, status uint64, number uint64) {
	account := common.BytesToAddress(db.GetState(ContractAddress, offset(base, who)).Bytes())
	amount := getU(db, offset(base, fieldAmount))
	db.AddBalance(account, amount, reason)
	setUint64(db, offset(base, fieldStatus), status)
	setUint64(db, offset(base, fieldSettledBlock), number)

	total := getU(db, slot(slotTotalHeld))
	if total.Cmp(amount) >= 0 {
		total.Sub(total, amount)
	} else {
		total.Clear()
	}
	setU(db, slot(slotTotalHeld), total)
}

// ReadHold returns the stored hold with the given id; Status is StatusNone if
// there is no such hold.
func ReadHold(db StateReader, id common.Hash) *HoldRecord {
	base := holdBase(id)
	return &HoldRecord{
		ID:           id,
		From:         common.BytesToAddress(db.GetState(ContractAddress, offset(base, fieldFrom)).Bytes()),
		To:           common.BytesToAddress(db.GetState(ContractAddress, offset(base, fieldTo)).Bytes()),
		Amount:       getU(db, offset(base, fieldAmount)),
		TxHash:       db.GetState(ContractAddress, offset(base, fieldTxHash)),
		CreatedBlock: getUint64(db, offset(base, fieldCreatedBlock)),
		ExpiryBlock:  getUint64(db, offset(base, fieldExpiryBlock)),
		Status:       getUint64(db, offset(base, fieldStatus)),
		SettledBlock: getUint64(db, offset(base, fieldSettledBlock)),
	}
}

// ReadParams returns the contract's current parameters.
func ReadParams(db StateReader) *Params {
	n := getUint64(db, slot(slotOfficers))
	if n > 256 {
		n = 256
	}
	officers := make([]common.Address, 0, n)
	first := arrayStart(slot(slotOfficers))
	for i := uint64(0); i < n; i++ {
		officers = append(officers, common.BytesToAddress(db.GetState(ContractAddress, offset(first, i)).Bytes()))
	}
	head, tail := getUint64(db, slot(slotSettleHead)), getUint64(db, slot(slotSettleTail))
	var pending uint64
	if tail > head {
		pending = tail - head
	}
	return &Params{
		HoldThresholdUsd:  getU(db, slot(slotHoldThresholdUsd)),
		RollingLimitUsd:   getU(db, slot(slotRollingLimitUsd)),
		PriceUsdE18:       getU(db, slot(slotPriceUsdE18)),
		PriceAsOf:         getUint64(db, slot(slotPriceAsOf)),
		HoldTimeoutBlocks: getUint64(db, slot(slotHoldTimeoutBlocks)),
		MaxSettlePerBlock: getUint64(db, slot(slotMaxSettlePerBlock)),
		HoldCount:         getUint64(db, slot(slotHoldCount)),
		TotalHeld:         getU(db, slot(slotTotalHeld)),
		Officers:          officers,
		Quorum:            getUint64(db, slot(slotQuorum)),
		Oracle:            common.BytesToAddress(db.GetState(ContractAddress, slot(slotOracle)).Bytes()),
		PendingSettle:     pending,
	}
}

// TotalHeld returns the wei currently parked in holds.
func TotalHeld(db StateReader) *uint256.Int {
	return getU(db, slot(slotTotalHeld))
}
