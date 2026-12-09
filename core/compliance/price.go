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
	"crypto/ecdsa"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Limits the ComplianceHold contract puts on oracle price quotes
// (setPriceFromOracle). Officers can set any price with setPrice.
const (
	MinPriceInterval = 3600 // seconds between the asOf of two quotes
	MaxPriceUpPct    = 120  // a quote may be at most 120% of the current price
	MaxPriceDownPct  = 80   // and at least 80% of it
)

var (
	domainTypeHash = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	priceTypeHash  = crypto.Keccak256Hash([]byte("Price(uint256 priceUsdE18,uint256 asOf)"))

	setPriceFromOracleSelector = crypto.Keccak256([]byte("setPriceFromOracle(uint256,uint256,bytes)"))[:4]
)

// DomainSeparator returns the EIP-712 domain separator of the ComplianceHold
// contract on the given chain.
func DomainSeparator(chainID *big.Int) common.Hash {
	return crypto.Keccak256Hash(domainTypeHash[:], crypto.Keccak256([]byte("STC ComplianceHold")), crypto.Keccak256([]byte("1")),
		common.BigToHash(chainID).Bytes(), common.BytesToHash(ContractAddress.Bytes()).Bytes())
}

// PriceDigest returns the EIP-712 digest the oracle signs for a price quote.
func PriceDigest(chainID, priceUsdE18 *big.Int, asOf uint64) common.Hash {
	dom := DomainSeparator(chainID)
	structHash := crypto.Keccak256Hash(priceTypeHash[:], common.BigToHash(priceUsdE18).Bytes(),
		common.BigToHash(new(big.Int).SetUint64(asOf)).Bytes())
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, dom[:], structHash[:])
}

// SignPrice signs a price quote with the oracle key and returns the 65-byte
// signature in the (r, s, v) form the contract expects, v being 27 or 28.
func SignPrice(key *ecdsa.PrivateKey, chainID, priceUsdE18 *big.Int, asOf uint64) ([]byte, error) {
	digest := PriceDigest(chainID, priceUsdE18, asOf)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

// SetPriceFromOracleInput returns the calldata of
// setPriceFromOracle(priceUsdE18, asOf, sig).
func SetPriceFromOracleInput(priceUsdE18 *big.Int, asOf uint64, sig []byte) []byte {
	word := func(v *big.Int) []byte { return common.BigToHash(v).Bytes() }
	padded := make([]byte, (len(sig)+31)/32*32)
	copy(padded, sig)

	input := make([]byte, 0, 4+4*32+len(padded))
	input = append(input, setPriceFromOracleSelector...)
	input = append(input, word(priceUsdE18)...)
	input = append(input, word(new(big.Int).SetUint64(asOf))...)
	input = append(input, word(big.NewInt(3*32))...) // offset of sig
	input = append(input, word(big.NewInt(int64(len(sig))))...)
	return append(input, padded...)
}

// PriceWithinCap reports whether the contract accepts an oracle quote of next
// when the current price is current: within 80% to 120% of it, or anything
// when no price is set yet.
func PriceWithinCap(current, next *big.Int) bool {
	if current.Sign() == 0 {
		return true
	}
	n := new(big.Int).Mul(next, big.NewInt(100))
	if n.Cmp(new(big.Int).Mul(current, big.NewInt(MaxPriceUpPct))) > 0 {
		return false
	}
	return n.Cmp(new(big.Int).Mul(current, big.NewInt(MaxPriceDownPct))) >= 0
}
