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
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

// Action is the outcome of a compliance check on one native value transfer.
type Action uint8

const (
	// Allow lets the transfer go through as a normal transfer.
	Allow Action = iota
	// HoldTransfer debits the sender and parks the value; the receiver is not credited.
	HoldTransfer
	// NeedApproval fails the call with ErrComplianceApprovalRequired.
	NeedApproval
	// LimitReached fails the call with ErrComplianceLimitReached.
	LimitReached
)

// Transfer describes one native value transfer seen by the EVM.
type Transfer struct {
	Origin   common.Address // tx.origin; the rolling window is kept per originator
	From     common.Address // the account the value leaves
	To       common.Address // the receiver; the zero address for a contract creation
	Value    *uint256.Int
	ToIsEOA  bool // receiver has no code and is not a precompile
	TopLevel bool // the transaction's own call or creation (depth 0)
	MinHold  bool // transfers below MinHoldUsd are rejected instead of held (audit fix fork)
}

// Active reports whether the hold rules apply in this state: the contract is
// installed and has a price to convert SEP to USD.
func Active(db StateReader) bool {
	return !getU(db, slot(slotPriceUsdE18)).IsZero()
}

// Evaluate applies the hold rules to one transfer and records its USD value in
// the originator's rolling window when the transfer is allowed or held. It must
// run inside the call's state snapshot, so a revert also undoes the window.
func Evaluate(db StateDB, t Transfer, number, time uint64) Action {
	price := getU(db, slot(slotPriceUsdE18))
	if price.IsZero() || t.Value == nil || t.Value.IsZero() {
		return Allow
	}
	usd := ToUsd(t.Value, price)
	threshold := getU(db, slot(slotHoldThresholdUsd))

	if t.ToIsEOA {
		if usd.Cmp(threshold) >= 0 {
			addWindow(db, t.Origin, usd, time)
			return HoldTransfer
		}
		limit := getU(db, slot(slotRollingLimitUsd))
		if satAdd(WindowUsd(db, t.Origin, time), usd).Cmp(limit) > 0 {
			if t.MinHold && usd.Cmp(MinHoldUsd) < 0 {
				return LimitReached
			}
			addWindow(db, t.Origin, usd, time)
			return HoldTransfer
		}
		addWindow(db, t.Origin, usd, time)
		return Allow
	}
	if t.TopLevel && usd.Cmp(threshold) >= 0 {
		s := mapSlot(PreApprovalKey(t.From, t.To, t.Value), slotPreApproved)
		validUntil := getU(db, s)
		if validUntil.IsZero() || validUntil.CmpUint64(number) < 0 {
			return NeedApproval
		}
		setU(db, s, new(uint256.Int)) // a pre-approval is used once
	}
	addWindow(db, t.Origin, usd, time)
	return Allow
}

// WindowUsd returns the originator's USD outflow over the last 24 hours, as
// seen at the given block time.
func WindowUsd(db StateReader, origin common.Address, time uint64) *uint256.Int {
	p := time / WindowPeriod
	oldest := uint64(0)
	if p >= WindowSlots-1 {
		oldest = p - (WindowSlots - 1)
	}
	periods := mapSlot(addrKey(origin), slotBucketPeriod)
	amounts := mapSlot(addrKey(origin), slotBucketUsd)
	sum := new(uint256.Int)
	for i := uint64(0); i < WindowSlots; i++ {
		bp := getU(db, innerSlot(uintKey(i), periods))
		if bp.IsZero() || !bp.IsUint64() {
			continue
		}
		if b := bp.Uint64(); b < oldest || b > p {
			continue
		}
		sum = satAdd(sum, getU(db, innerSlot(uintKey(i), amounts)))
	}
	return sum
}

func addWindow(db StateDB, origin common.Address, usd *uint256.Int, time uint64) {
	p := time / WindowPeriod
	i := p % WindowSlots
	ps := nestedSlot(addrKey(origin), slotBucketPeriod, uintKey(i))
	as := nestedSlot(addrKey(origin), slotBucketUsd, uintKey(i))
	if getUint64(db, ps) != p {
		setUint64(db, ps, p)
		setU(db, as, usd)
		return
	}
	setU(db, as, satAdd(getU(db, as), usd))
}

// Hold debits the sender, records a pending hold and logs a Held event from
// the contract address in the current transaction's receipt. The receiver is
// not credited. All writes are journaled, so a revert removes the hold.
func Hold(db StateDB, chainID *big.Int, from, to common.Address, amount *uint256.Int, number uint64) common.Hash {
	db.SubBalance(from, amount, tracing.BalanceDecreaseComplianceHold)

	count := getUint64(db, slot(slotHoldCount)) + 1
	setUint64(db, slot(slotHoldCount), count)
	id := HoldID(chainID, count)

	var txHash common.Hash
	if h, ok := db.(txHasher); ok {
		txHash = h.TxHash()
	}
	expiry := number + getUint64(db, slot(slotHoldTimeoutBlocks))

	base := holdBase(id)
	db.SetState(ContractAddress, offset(base, fieldFrom), addrKey(from))
	db.SetState(ContractAddress, offset(base, fieldTo), addrKey(to))
	setU(db, offset(base, fieldAmount), amount)
	db.SetState(ContractAddress, offset(base, fieldTxHash), txHash)
	setUint64(db, offset(base, fieldCreatedBlock), number)
	setUint64(db, offset(base, fieldExpiryBlock), expiry)
	setUint64(db, offset(base, fieldStatus), StatusHeld)

	tail := getUint64(db, slot(slotExpiryTail))
	db.SetState(ContractAddress, mapSlot(uintKey(tail), slotExpiryQueue), id)
	setUint64(db, slot(slotExpiryTail), tail+1)

	setU(db, slot(slotTotalHeld), satAdd(getU(db, slot(slotTotalHeld)), amount))

	data := make([]byte, 0, 96)
	toWord, amountWord, expiryWord := addrKey(to), common.Hash(amount.Bytes32()), uintKey(expiry)
	data = append(data, toWord[:]...)
	data = append(data, amountWord[:]...)
	data = append(data, expiryWord[:]...)
	db.AddLog(&types.Log{
		Address:     ContractAddress,
		Topics:      []common.Hash{HeldEventTopic, id, txHash, addrKey(from)},
		Data:        data,
		BlockNumber: number,
	})
	return id
}
