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
	AuditFix bool // the audit fix fork is active

	Created common.Address // the new contract, for a contract creation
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
	if t.AuditFix {
		return evaluateAuditFix(db, t, usd, price, threshold, number, time)
	}

	if t.ToIsEOA {
		if usd.Cmp(threshold) >= 0 {
			addWindow(db, t.Origin, usd, time)
			return HoldTransfer
		}
		limit := getU(db, slot(slotRollingLimitUsd))
		if satAdd(WindowUsd(db, t.Origin, time), usd).Cmp(limit) > 0 {
			addWindow(db, t.Origin, usd, time)
			return HoldTransfer
		}
		addWindow(db, t.Origin, usd, time)
		return Allow
	}
	if t.TopLevel && usd.Cmp(threshold) >= 0 && !usePreApproval(db, t, number) {
		return NeedApproval
	}
	addWindow(db, t.Origin, usd, time)
	return Allow
}

// evaluateAuditFix is Evaluate since the audit fix fork: the rolling limit binds
// whatever kind of account receives the value, at every call depth. A plain
// account's transfer is held; a contract would run without the value, so its
// transfer needs a pre-approval instead.
//
// Value that a contract received in the same transaction is in the window already
// and is not counted again when the contract passes it on. Otherwise a payment that
// goes through a router would use up the limit once per hop. An amount too small to
// be held may leave a contract over the limit only if all of it was counted that way,
// so that an approved payment to a contract can return small change. All such change
// in a transaction together stays below MinHoldUsd, or a contract could pay out any
// amount in small pieces and avoid the hold.
func evaluateAuditFix(db StateDB, t Transfer, usd, price, threshold *uint256.Int, number, time uint64) Action {
	received := getReceived(db, t.From)
	passedOn := received
	if t.Value.Lt(received) {
		passedOn = t.Value
	}
	fresh := new(uint256.Int).Sub(t.Value, passedOn)
	freshUsd := ToUsd(fresh, price)
	limit := getU(db, slot(slotRollingLimitUsd))
	overLimit := satAdd(WindowUsd(db, t.Origin, time), freshUsd).Gt(limit)

	if t.ToIsEOA {
		if !usd.Lt(threshold) || overLimit {
			if !usd.Lt(threshold) || !usd.Lt(MinHoldUsd) {
				setReceived(db, t.From, new(uint256.Int).Sub(received, passedOn))
				addWindow(db, t.Origin, freshUsd, time)
				return HoldTransfer
			}
			change := satAdd(getTransient(db, changeKey), usd)
			if !fresh.IsZero() || !change.Lt(MinHoldUsd) {
				return LimitReached
			}
			setTransient(db, changeKey, change)
		}
	} else if !fresh.IsZero() && (!freshUsd.Lt(threshold) || overLimit) && !usePreApproval(db, t, number) {
		return NeedApproval
	}
	setReceived(db, t.From, new(uint256.Int).Sub(received, passedOn))
	receiver := t.To
	if t.Created != (common.Address{}) {
		receiver = t.Created
	}
	setReceived(db, receiver, satAdd(getReceived(db, receiver), t.Value))
	addWindow(db, t.Origin, freshUsd, time)
	return Allow
}

// getReceived returns the value addr received in this transaction and has not
// passed on. It is transient storage: a revert undoes it and it ends with the
// transaction.
func getReceived(db StateDB, addr common.Address) *uint256.Int {
	return getTransient(db, addrKey(addr))
}

func setReceived(db StateDB, addr common.Address, v *uint256.Int) {
	setTransient(db, addrKey(addr), v)
}

// changeKey is the transient slot of the small change, in USD x 1e18, that this
// transaction returned over the limit. It is no address key: those have zeros first.
var changeKey = common.Hash{0x01}

func getTransient(db StateDB, key common.Hash) *uint256.Int {
	v := db.GetTransientState(ContractAddress, key)
	return new(uint256.Int).SetBytes32(v[:])
}

func setTransient(db StateDB, key common.Hash, v *uint256.Int) {
	db.SetTransientState(ContractAddress, key, common.Hash(v.Bytes32()))
}

// usePreApproval consumes the officers' pre-approval of exactly this transfer and
// reports whether there was a valid one.
func usePreApproval(db StateDB, t Transfer, number uint64) bool {
	s := mapSlot(PreApprovalKey(t.From, t.To, t.Value), slotPreApproved)
	validUntil := getU(db, s)
	if validUntil.IsZero() || validUntil.CmpUint64(number) < 0 {
		return false
	}
	setU(db, s, new(uint256.Int)) // a pre-approval is used once
	return true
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
