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
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestCheckCompliance(t *testing.T) {
	a := common.HexToAddress("0x01")
	b := common.HexToAddress("0x02")
	forkBlock := big.NewInt(1000)
	tests := []struct {
		name  string
		block *big.Int
		cfg   *ComplianceConfig
		ok    bool
	}{
		{"no fork", nil, nil, true},
		{"fork without config", forkBlock, nil, false},
		{"no officers", forkBlock, &ComplianceConfig{Quorum: 1}, false},
		{"zero quorum", forkBlock, &ComplianceConfig{Officers: []common.Address{a, b}}, false},
		{"quorum above officers", forkBlock, &ComplianceConfig{Officers: []common.Address{a, b}, Quorum: 3}, false},
		{"zero officer", forkBlock, &ComplianceConfig{Officers: []common.Address{a, {}}, Quorum: 1}, false},
		{"duplicate officer", forkBlock, &ComplianceConfig{Officers: []common.Address{a, a}, Quorum: 1}, false},
		{"valid", forkBlock, &ComplianceConfig{Officers: []common.Address{a, b}, Quorum: 2}, true},
	}
	for _, tt := range tests {
		c := &ChainConfig{ComplianceBlock: tt.block, Compliance: tt.cfg}
		if err := c.CheckConfigForkOrder(); (err == nil) != tt.ok {
			t.Errorf("%s: got error %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}
