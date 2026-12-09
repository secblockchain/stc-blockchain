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

package ethapi

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
)

const (
	complianceDefaultLimit = 50
	complianceMaxLimit     = 200
	complianceMaxScan      = 10000
)

// ComplianceAPI is the read-only compliance_ namespace over the
// ComplianceHold system contract.
type ComplianceAPI struct {
	b Backend
}

// NewComplianceAPI creates the compliance_ namespace.
func NewComplianceAPI(b Backend) *ComplianceAPI {
	return &ComplianceAPI{b: b}
}

func latestIfNil(blockNrOrHash *rpc.BlockNumberOrHash) rpc.BlockNumberOrHash {
	if blockNrOrHash == nil {
		return rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	}
	return *blockNrOrHash
}

func (api *ComplianceAPI) state(ctx context.Context, blockNrOrHash *rpc.BlockNumberOrHash) (compliance.StateReader, uint64, error) {
	db, header, err := api.b.StateAndHeaderByNumberOrHash(ctx, latestIfNil(blockNrOrHash))
	if err != nil {
		return nil, 0, err
	}
	if db == nil || header == nil {
		return nil, 0, errors.New("state not found")
	}
	return db, header.Time, nil
}

// GetHold returns the hold with the given id. Status 0 means there is no such hold.
func (api *ComplianceAPI) GetHold(ctx context.Context, id common.Hash, blockNrOrHash *rpc.BlockNumberOrHash) (*compliance.HoldRecord, error) {
	db, _, err := api.state(ctx, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	return compliance.ReadHold(db, id), nil
}

// GetHoldsByTx returns the holds created by a transaction, read from the Held
// events in its receipt, with their current state.
func (api *ComplianceAPI) GetHoldsByTx(ctx context.Context, txHash common.Hash) ([]*compliance.HoldRecord, error) {
	found, _, blockHash, _, index := api.b.GetCanonicalTransaction(txHash)
	if !found {
		if !api.b.TxIndexDone() {
			return nil, NewTxIndexingError()
		}
		return nil, nil
	}
	receipts, err := api.b.GetReceipts(ctx, blockHash)
	if err != nil {
		return nil, err
	}
	if uint64(len(receipts)) <= index {
		return nil, errors.New("receipt not found")
	}
	db, _, err := api.state(ctx, nil)
	if err != nil {
		return nil, err
	}
	holds := []*compliance.HoldRecord{}
	for _, l := range receipts[index].Logs {
		if l.Address == compliance.ContractAddress && len(l.Topics) == 4 && l.Topics[0] == compliance.HeldEventTopic {
			holds = append(holds, compliance.ReadHold(db, l.Topics[1]))
		}
	}
	return holds, nil
}

// HoldsPage is one page of compliance_getHoldsByAddress.
type HoldsPage struct {
	Holds []*compliance.HoldRecord `json:"holds"`
	// NextCursor is the hold number to pass as cursor for the next page; 0 when done.
	NextCursor hexutil.Uint64 `json:"nextCursor"`
}

// GetHoldsByAddress returns holds sent or received by addr, newest first. The
// optional status filters by hold status; cursor is a hold number to start
// below (0 or empty starts at the newest hold).
func (api *ComplianceAPI) GetHoldsByAddress(ctx context.Context, addr common.Address, status *hexutil.Uint64, cursor *hexutil.Uint64, limit *hexutil.Uint64) (*HoldsPage, error) {
	db, _, err := api.state(ctx, nil)
	if err != nil {
		return nil, err
	}
	n := compliance.ReadParams(db).HoldCount
	if cursor != nil && uint64(*cursor) != 0 && uint64(*cursor) <= n {
		n = uint64(*cursor)
	}
	max := uint64(complianceDefaultLimit)
	if limit != nil && *limit > 0 {
		max = min(uint64(*limit), complianceMaxLimit)
	}
	chainID := api.b.ChainConfig().ChainID
	page := &HoldsPage{Holds: []*compliance.HoldRecord{}}
	for scanned := 0; n > 0 && scanned < complianceMaxScan; scanned++ {
		h := compliance.ReadHold(db, compliance.HoldID(chainID, n))
		n--
		if h.From != addr && h.To != addr {
			continue
		}
		if status != nil && h.Status != uint64(*status) {
			continue
		}
		page.Holds = append(page.Holds, h)
		if uint64(len(page.Holds)) == max {
			break
		}
	}
	page.NextCursor = hexutil.Uint64(n)
	return page, nil
}

// Params returns the current ComplianceHold parameters.
func (api *ComplianceAPI) Params(ctx context.Context, blockNrOrHash *rpc.BlockNumberOrHash) (*compliance.Params, error) {
	db, _, err := api.state(ctx, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	return compliance.ReadParams(db), nil
}

// WindowResult is an originator's rolling 24-hour outflow.
type WindowResult struct {
	UsdE18   *uint256.Int `json:"usdE18"`
	LimitE18 *uint256.Int `json:"limitE18"`
}

// Window returns the originator's USD outflow over the last 24 hours at the
// given block, and the rolling limit.
func (api *ComplianceAPI) Window(ctx context.Context, addr common.Address, blockNrOrHash *rpc.BlockNumberOrHash) (*WindowResult, error) {
	db, time, err := api.state(ctx, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	return &WindowResult{
		UsdE18:   compliance.WindowUsd(db, addr, time),
		LimitE18: compliance.ReadParams(db).RollingLimitUsd,
	}, nil
}
