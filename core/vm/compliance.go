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

package vm

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
)

// complianceOn reports whether native value transfers in this EVM go through
// the compliance hold rules.
func (evm *EVM) complianceOn() bool {
	return evm.chainRules.IsCompliance && !evm.Config.NoCompliance && compliance.Active(evm.StateDB)
}

// isPlainAccount reports whether addr has no code and is not a precompile.
// An EIP-7702 delegated account has code, so it is not a plain account.
func (evm *EVM) isPlainAccount(addr common.Address) bool {
	if _, ok := evm.precompile(addr); ok {
		return false
	}
	return evm.StateDB.GetCodeSize(addr) == 0
}

// canHoldFor reports whether a payment to addr can be parked in a hold. That is so
// for a plain account and, since the audit fix fork, for a delegated account that
// is only paid: the payment then does not run the delegated code.
func (evm *EVM) canHoldFor(addr common.Address, input []byte) bool {
	if evm.isPlainAccount(addr) {
		return true
	}
	if len(input) > 0 || !evm.chainConfig.IsAuditFix(evm.Context.BlockNumber) {
		return false
	}
	_, delegated := types.ParseDelegation(evm.StateDB.GetCode(addr))
	return delegated
}

// complianceCheck evaluates one native value transfer. It must be called
// inside the call's state snapshot. A contract creation passes the zero address as
// to, and the new contract as created.
func (evm *EVM) complianceCheck(from, to, created common.Address, value *uint256.Int, toIsEOA bool) compliance.Action {
	return compliance.Evaluate(evm.StateDB, compliance.Transfer{
		Origin:   evm.TxContext.Origin,
		From:     from,
		To:       to,
		Value:    value,
		ToIsEOA:  toIsEOA,
		TopLevel: evm.depth == 0,
		Created:  created,
		AuditFix: evm.chainConfig.IsAuditFix(evm.Context.BlockNumber),
	}, evm.Context.BlockNumber.Uint64(), evm.Context.Time)
}

// complianceHold debits from and parks value in a pending hold for to.
func (evm *EVM) complianceHold(from, to common.Address, value *uint256.Int) {
	compliance.Hold(evm.StateDB, evm.chainConfig.ChainID, from, to, value, evm.Context.BlockNumber.Uint64())
}

// selfdestructHeld applies the hold rules to a SELFDESTRUCT that pays a
// contract's balance to beneficiary. When it returns true the balance has been
// moved into a hold and the caller must neither credit the beneficiary nor
// debit the contract again. On an error the payout is not allowed.
func (evm *EVM) selfdestructHeld(this, beneficiary common.Address, balance *uint256.Int) (bool, error) {
	if this == beneficiary || balance.IsZero() || !evm.complianceOn() {
		return false, nil
	}
	canHold := evm.canHoldFor(beneficiary, nil)
	if !canHold && !evm.chainConfig.IsAuditFix(evm.Context.BlockNumber) {
		return false, nil
	}
	switch evm.complianceCheck(this, beneficiary, common.Address{}, balance, canHold) {
	case compliance.HoldTransfer:
		evm.complianceHold(this, beneficiary, balance)
		return true, nil
	case compliance.NeedApproval:
		return false, compliance.ErrComplianceApprovalRequired
	case compliance.LimitReached:
		return false, compliance.ErrComplianceLimitReached
	}
	return false, nil
}
