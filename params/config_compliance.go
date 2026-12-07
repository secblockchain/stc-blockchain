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

package params

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
)

// Default compliance hold parameters (decisions D1 and D2 of the AML spec).
const (
	DefaultComplianceHoldTimeoutBlocks = 201600 // 7 days of 3 s blocks
	DefaultComplianceMaxSettlePerBlock = 50
)

// DefaultComplianceUsdLimit is $10,000 in USD x 1e18.
var DefaultComplianceUsdLimit = new(big.Int).Mul(big.NewInt(10_000), big.NewInt(1e18))

// ComplianceConfig holds the initial ComplianceHold contract state written by
// the node when the compliance fork installs the contract. Later changes go
// through the contract itself (officer quorum or oracle signatures).
type ComplianceConfig struct {
	Officers           []common.Address      `json:"officers"`
	Quorum             uint64                `json:"quorum"`
	Oracle             common.Address        `json:"oracle"`
	InitialPriceUsdE18 *math.HexOrDecimal256 `json:"initialPriceUsdE18"`
	HoldThresholdUsd   *math.HexOrDecimal256 `json:"holdThresholdUsd,omitempty"`
	RollingLimitUsd    *math.HexOrDecimal256 `json:"rollingLimitUsd,omitempty"`
	HoldTimeoutBlocks  uint64                `json:"holdTimeoutBlocks,omitempty"`
	MaxSettlePerBlock  uint64                `json:"maxSettlePerBlock,omitempty"`
}
