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

package compliance_test

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

func usdE18(cents int64) *big.Int {
	return new(big.Int).Div(new(big.Int).Mul(big.NewInt(cents), sep), big.NewInt(100))
}

// pushPrice sends an oracle quote the way the price feeder does.
func (e *testEnv) pushPrice(key *ecdsa.PrivateKey, price *big.Int, asOf uint64) error {
	sig, err := compliance.SignPrice(key, chainID, price, asOf)
	if err != nil {
		e.t.Fatal(err)
	}
	e.nonce++
	input := compliance.SetPriceFromOracleInput(price, asOf, sig)
	_, err = e.call(relayer, compliance.ContractAddress, new(uint256.Int), input, common.Hash{0x0a, byte(e.nonce)})
	return err
}

func (e *testEnv) setPriceByOfficers(price *big.Int) error {
	e.nonce++
	typeHash := crypto.Keccak256Hash([]byte("SetPrice(uint256 priceUsdE18,uint256 nonce)"))
	structHash := crypto.Keccak256Hash(typeHash[:], common.BigToHash(price).Bytes(), common.BigToHash(big.NewInt(e.nonce)).Bytes())
	input, err := e.abi.Pack("setPrice", price, big.NewInt(e.nonce), e.sign(structHash, 0, 1))
	if err != nil {
		e.t.Fatal(err)
	}
	_, err = e.call(relayer, compliance.ContractAddress, new(uint256.Int), input, common.Hash{0x0b, byte(e.nonce)})
	return err
}

// TestOraclePrice checks the feeder's signing and calldata against the real
// contract, and that the contract's limits match PriceWithinCap.
func TestOraclePrice(t *testing.T) {
	e := newEnv(t)
	key, _ := crypto.GenerateKey()
	oracle := crypto.PubkeyToAddress(key.PublicKey)
	e.db.SetState(compliance.ContractAddress, common.BigToHash(big.NewInt(24)), common.BytesToHash(oracle.Bytes()))

	// installed at startTime with $1; the first quote may come one hour later
	e.time = startTime + compliance.MinPriceInterval - 1
	if err := e.pushPrice(key, usdE18(110), e.time); err == nil {
		t.Fatal("quote less than an hour after the last one was accepted")
	}
	e.time++
	if err := e.pushPrice(key, usdE18(110), e.time); err != nil {
		t.Fatalf("quote rejected: %v", err)
	}
	if p := e.params(); p.PriceUsdE18.ToBig().Cmp(usdE18(110)) != 0 || p.PriceAsOf != e.time {
		t.Fatalf("price %v as of %d, want $1.10 as of %d", p.PriceUsdE18, p.PriceAsOf, e.time)
	}

	// the contract's +-20% agrees with PriceWithinCap at the edges
	e.time += compliance.MinPriceInterval
	current := usdE18(110)
	up := usdE18(132) // exactly +20%
	tooHigh := new(big.Int).Add(up, big.NewInt(1))
	if compliance.PriceWithinCap(current, tooHigh) {
		t.Fatal("PriceWithinCap accepts more than +20%")
	}
	if err := e.pushPrice(key, tooHigh, e.time); err == nil {
		t.Fatal("contract accepted more than +20%")
	}
	if !compliance.PriceWithinCap(current, up) {
		t.Fatal("PriceWithinCap rejects exactly +20%")
	}
	if err := e.pushPrice(key, up, e.time); err != nil {
		t.Fatalf("contract rejected exactly +20%%: %v", err)
	}
	e.time += compliance.MinPriceInterval
	down := new(big.Int).Div(new(big.Int).Mul(up, big.NewInt(80)), big.NewInt(100))
	tooLow := new(big.Int).Sub(down, big.NewInt(1))
	if compliance.PriceWithinCap(up, tooLow) || !compliance.PriceWithinCap(up, down) {
		t.Fatal("PriceWithinCap disagrees at -20%")
	}
	if err := e.pushPrice(key, tooLow, e.time); err == nil {
		t.Fatal("contract accepted more than -20%")
	}
	if err := e.pushPrice(key, down, e.time); err != nil {
		t.Fatalf("contract rejected exactly -20%%: %v", err)
	}

	// only the oracle key may sign quotes
	e.time += compliance.MinPriceInterval
	if err := e.pushPrice(e.officers[0], down, e.time); err == nil {
		t.Fatal("quote signed by an officer was accepted")
	}
}

// TestOfficersSetPrice checks the officers' override and that the hook uses
// the new price at once.
func TestOfficersSetPrice(t *testing.T) {
	e := newEnv(t)
	sender, receiver := addr(1), addr(2)
	e.fund(sender, sepAmount(1_000_000))

	// $1 to $0.05: far beyond what the oracle may move in one step
	if err := e.setPriceByOfficers(usdE18(5)); err != nil {
		t.Fatalf("setPrice rejected: %v", err)
	}
	if p := e.params(); p.PriceUsdE18.ToBig().Cmp(usdE18(5)) != 0 || p.PriceAsOf != e.time {
		t.Fatalf("price %v as of %d, want $0.05 as of %d", p.PriceUsdE18, p.PriceAsOf, e.time)
	}
	// 150,000 SEP is $7,500: not held
	if _, err := e.send(sender, receiver, sepAmount(150_000)); err != nil {
		t.Fatal(err)
	}
	if n := e.params().HoldCount; n != 0 {
		t.Fatalf("%d holds, want 0", n)
	}
	// 200,000 SEP is $10,000: held
	if _, err := e.send(sender, receiver, sepAmount(200_000)); err != nil {
		t.Fatal(err)
	}
	if n := e.params().HoldCount; n != 1 {
		t.Fatalf("%d holds, want 1", n)
	}
}
