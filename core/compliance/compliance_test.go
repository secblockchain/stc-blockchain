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
	"bytes"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sort"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

const holdABI = `[
 {"type":"function","name":"decide","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"ds","type":"tuple[]","components":[{"name":"id","type":"bytes32"},{"name":"action","type":"uint8"},{"name":"nonce","type":"uint256"},{"name":"deadline","type":"uint256"}]},
  {"name":"sigs","type":"bytes[][]"}]},
 {"type":"function","name":"preApprove","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"sender","type":"address"},{"name":"to","type":"address"},{"name":"value","type":"uint256"},
  {"name":"validUntilBlock","type":"uint256"},{"name":"nonce","type":"uint256"},{"name":"sigs","type":"bytes[]"}]},
 {"type":"function","name":"setPrice","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"priceUsdE18","type":"uint256"},{"name":"nonce","type":"uint256"},{"name":"sigs","type":"bytes[]"}]},
 {"type":"function","name":"getHold","stateMutability":"view","inputs":[{"name":"id","type":"bytes32"}],"outputs":[]}
]`

var (
	sep       = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil) // 1 SEP in wei
	chainID   = big.NewInt(19599)
	startTime = uint64(1_800_000_000)
	startNum  = uint64(1000)
	relayer   = common.HexToAddress("0x00000000000000000000000000000000000000AA")
)

func sepAmount(n int64) *uint256.Int {
	return uint256.MustFromBig(new(big.Int).Mul(big.NewInt(n), sep))
}

type testEnv struct {
	t        *testing.T
	db       *state.StateDB
	config   *params.ChainConfig
	officers []*ecdsa.PrivateKey // sorted by address
	number   uint64
	time     uint64
	abi      abi.ABI
	nonce    int64
	vmConfig vm.Config
}

// newEnv installs ComplianceHold with price $1/SEP, the default $10,000 limits,
// 2-of-3 officers and a hold timeout of 10 blocks.
func newEnv(t *testing.T) *testEnv {
	t.Helper()
	db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	var keys []*ecdsa.PrivateKey
	for i := 0; i < 3; i++ {
		k, _ := crypto.GenerateKey()
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(crypto.PubkeyToAddress(keys[i].PublicKey).Bytes(), crypto.PubkeyToAddress(keys[j].PublicKey).Bytes()) < 0
	})
	officers := make([]common.Address, len(keys))
	for i, k := range keys {
		officers[i] = crypto.PubkeyToAddress(k.PublicKey)
	}
	config := *params.MergedTestChainConfig
	config.ChainID = chainID
	config.ComplianceBlock = big.NewInt(0)
	config.Compliance = &params.ComplianceConfig{
		Officers:           officers,
		Quorum:             2,
		Oracle:             common.HexToAddress("0x0000000000000000000000000000000000000BEE"),
		InitialPriceUsdE18: (*math.HexOrDecimal256)(new(big.Int).Set(sep)),
		HoldTimeoutBlocks:  10,
		MaxSettlePerBlock:  50,
	}
	parsed, err := abi.JSON(strings.NewReader(holdABI))
	if err != nil {
		t.Fatal(err)
	}
	compliance.Finalize(&config, db, new(big.Int).SetUint64(startNum), startTime)
	if !compliance.Active(db) {
		t.Fatal("compliance not active after install")
	}
	return &testEnv{t: t, db: db, config: &config, officers: keys, number: startNum + 1, time: startTime + 3, abi: parsed}
}

func (e *testEnv) evm(origin common.Address) *vm.EVM {
	random := common.Hash{}
	ctx := vm.BlockContext{
		CanTransfer: core.CanTransfer,
		Transfer:    core.Transfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		GasLimit:    30_000_000,
		BlockNumber: new(big.Int).SetUint64(e.number),
		Time:        e.time,
		Difficulty:  big.NewInt(0),
		BaseFee:     big.NewInt(0),
		BlobBaseFee: big.NewInt(0),
		Random:      &random,
	}
	evm := vm.NewEVM(ctx, e.db, e.config, e.vmConfig)
	evm.SetTxContext(vm.TxContext{Origin: origin, GasPrice: new(uint256.Int)})
	return evm
}

// call runs a top-level call as if it were transaction txHash from origin.
func (e *testEnv) call(from, to common.Address, value *uint256.Int, input []byte, txHash common.Hash) ([]byte, error) {
	e.db.SetTxContext(txHash, 0)
	e.db.Prepare(params.Rules{}, from, common.Address{}, &to, nil, nil)
	ret, _, err := e.evm(from).Call(from, to, input, vm.NewGasBudget(5_000_000), value)
	e.db.Finalise(true)
	return ret, err
}

func (e *testEnv) send(from, to common.Address, value *uint256.Int) (common.Hash, error) {
	txHash := crypto.Keccak256Hash(from.Bytes(), to.Bytes(), value.Bytes(), big.NewInt(int64(e.db.GetNonce(from))).Bytes())
	e.db.SetNonce(from, e.db.GetNonce(from)+1, tracing.NonceChangeEoACall)
	_, err := e.call(from, to, value, nil, txHash)
	return txHash, err
}

// nextBlock runs the compliance Finalize step for the current block and moves on.
func (e *testEnv) nextBlock() {
	compliance.Finalize(e.config, e.db, new(big.Int).SetUint64(e.number), e.time)
	e.number++
	e.time += 3
}

func (e *testEnv) fund(addr common.Address, amount *uint256.Int) {
	e.db.AddBalance(addr, amount, tracing.BalanceChangeUnspecified)
}

func (e *testEnv) balance(addr common.Address) *uint256.Int {
	return e.db.GetBalance(addr)
}

func (e *testEnv) params() *compliance.Params {
	return compliance.ReadParams(e.db)
}

func (e *testEnv) lastHoldID() common.Hash {
	return compliance.HoldID(chainID, e.params().HoldCount)
}

func (e *testEnv) domainSeparator() common.Hash {
	typeHash := crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	return crypto.Keccak256Hash(typeHash[:], crypto.Keccak256([]byte("STC ComplianceHold")), crypto.Keccak256([]byte("1")),
		common.BigToHash(chainID).Bytes(), common.BytesToHash(compliance.ContractAddress.Bytes()).Bytes())
}

// sign returns signatures over structHash from the given officers, in ascending signer order.
func (e *testEnv) sign(structHash common.Hash, signers ...int) [][]byte {
	dom := e.domainSeparator()
	digest := crypto.Keccak256([]byte{0x19, 0x01}, dom[:], structHash[:])
	sigs := make([][]byte, 0, len(signers))
	for _, i := range signers {
		sig, err := crypto.Sign(digest, e.officers[i])
		if err != nil {
			e.t.Fatal(err)
		}
		sig[64] += 27
		sigs = append(sigs, sig)
	}
	return sigs
}

type decision struct {
	Id       [32]byte
	Action   uint8
	Nonce    *big.Int
	Deadline *big.Int
}

func (e *testEnv) decide(id common.Hash, action uint8) error {
	e.nonce++
	d := decision{Id: id, Action: action, Nonce: big.NewInt(e.nonce), Deadline: new(big.Int).SetUint64(e.time + 3600)}
	typeHash := crypto.Keccak256Hash([]byte("Decision(bytes32 id,uint8 action,uint256 nonce,uint256 deadline)"))
	structHash := crypto.Keccak256Hash(typeHash[:], id[:], common.BigToHash(big.NewInt(int64(action))).Bytes(),
		common.BigToHash(d.Nonce).Bytes(), common.BigToHash(d.Deadline).Bytes())
	input, err := e.abi.Pack("decide", []decision{d}, [][][]byte{e.sign(structHash, 0, 2)})
	if err != nil {
		e.t.Fatal(err)
	}
	_, err = e.call(relayer, compliance.ContractAddress, new(uint256.Int), input, common.Hash{0xde, byte(e.nonce)})
	return err
}

func (e *testEnv) preApprove(sender, to common.Address, value *uint256.Int, validUntil uint64) error {
	e.nonce++
	typeHash := crypto.Keccak256Hash([]byte("PreApprove(address sender,address to,uint256 value,uint256 validUntilBlock,uint256 nonce)"))
	structHash := crypto.Keccak256Hash(typeHash[:], common.BytesToHash(sender.Bytes()).Bytes(), common.BytesToHash(to.Bytes()).Bytes(),
		common.Hash(value.Bytes32()).Bytes(), common.BigToHash(new(big.Int).SetUint64(validUntil)).Bytes(), common.BigToHash(big.NewInt(e.nonce)).Bytes())
	input, err := e.abi.Pack("preApprove", sender, to, value.ToBig(), new(big.Int).SetUint64(validUntil), big.NewInt(e.nonce), e.sign(structHash, 1, 2))
	if err != nil {
		e.t.Fatal(err)
	}
	_, err = e.call(relayer, compliance.ContractAddress, new(uint256.Int), input, common.Hash{0xaa, byte(e.nonce)})
	return err
}

func addr(b byte) common.Address { return common.BytesToAddress([]byte{0xc0, b}) }

func checkSupply(t *testing.T, e *testEnv, total *uint256.Int, accounts ...common.Address) {
	t.Helper()
	sum := new(uint256.Int).Set(compliance.TotalHeld(e.db))
	for _, a := range accounts {
		sum.Add(sum, e.balance(a))
	}
	if sum.Cmp(total) != 0 {
		t.Fatalf("supply invariant broken: balances + totalHeld = %v, want %v", sum, total)
	}
}

func TestThresholdHoldAndRelease(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	total := sepAmount(50_000)
	e.fund(alice, total)

	// 1 wei below $10,000 goes through.
	below := new(uint256.Int).Sub(sepAmount(10_000), uint256.NewInt(1))
	if _, err := e.send(alice, bob, below); err != nil {
		t.Fatal(err)
	}
	if e.balance(bob).Cmp(below) != 0 || e.params().HoldCount != 0 {
		t.Fatalf("transfer below threshold was held")
	}

	// From a fresh originator, exactly $10,000 is held.
	carol, dave := addr(3), addr(4)
	e.fund(carol, sepAmount(20_000))
	txHash, err := e.send(carol, dave, sepAmount(10_000))
	if err != nil {
		t.Fatal(err)
	}
	id := e.lastHoldID()
	h := compliance.ReadHold(e.db, id)
	if h.Status != compliance.StatusHeld || h.From != carol || h.To != dave || h.Amount.Cmp(sepAmount(10_000)) != 0 || h.TxHash != txHash {
		t.Fatalf("unexpected hold: %+v", h)
	}
	if h.ExpiryBlock != e.number+10 {
		t.Fatalf("expiry %d, want %d", h.ExpiryBlock, e.number+10)
	}
	if !e.balance(dave).IsZero() || e.balance(carol).Cmp(sepAmount(10_000)) != 0 {
		t.Fatalf("balances after hold: carol %v dave %v", e.balance(carol), e.balance(dave))
	}
	logs := e.db.GetLogs(txHash, e.number, common.Hash{}, e.time)
	if len(logs) != 1 || logs[0].Address != compliance.ContractAddress || logs[0].Topics[0] != compliance.HeldEventTopic || logs[0].Topics[1] != id || logs[0].Topics[2] != txHash {
		t.Fatalf("missing or wrong Held log: %+v", logs)
	}
	checkSupply(t, e, new(uint256.Int).Add(total, sepAmount(20_000)), alice, bob, carol, dave)

	// Officers release it through the real contract; Finalize credits dave in the same block.
	if err := e.decide(id, 1); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if s := compliance.ReadHold(e.db, id).Status; s != compliance.StatusReleasing {
		t.Fatalf("status after decide %d", s)
	}
	settleBlock := e.number
	e.nextBlock()
	h = compliance.ReadHold(e.db, id)
	if h.Status != compliance.StatusReleased || h.SettledBlock != settleBlock {
		t.Fatalf("hold not released: %+v", h)
	}
	if e.balance(dave).Cmp(sepAmount(10_000)) != 0 || !compliance.TotalHeld(e.db).IsZero() {
		t.Fatalf("dave %v, totalHeld %v", e.balance(dave), compliance.TotalHeld(e.db))
	}
	checkSupply(t, e, new(uint256.Int).Add(total, sepAmount(20_000)), alice, bob, carol, dave)

	// Deciding again fails.
	if err := e.decide(id, 2); err == nil {
		t.Fatal("second decision accepted")
	}
}

func TestRefundDecision(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	e.fund(alice, sepAmount(30_000))
	if _, err := e.send(alice, bob, sepAmount(15_000)); err != nil {
		t.Fatal(err)
	}
	id := e.lastHoldID()
	if err := e.decide(id, 2); err != nil {
		t.Fatal(err)
	}
	e.nextBlock()
	if s := compliance.ReadHold(e.db, id).Status; s != compliance.StatusRefunded {
		t.Fatalf("status %d", s)
	}
	if e.balance(alice).Cmp(sepAmount(30_000)) != 0 || !e.balance(bob).IsZero() {
		t.Fatalf("alice %v bob %v", e.balance(alice), e.balance(bob))
	}
}

func TestRollingWindow(t *testing.T) {
	e := newEnv(t)
	alice, bob, carol := addr(1), addr(2), addr(3)
	e.fund(alice, sepAmount(100_000))

	for _, n := range []int64{6_000, 4_000} { // total exactly $10,000: not above the limit
		if _, err := e.send(alice, bob, sepAmount(n)); err != nil {
			t.Fatal(err)
		}
	}
	if e.params().HoldCount != 0 || e.balance(bob).Cmp(sepAmount(10_000)) != 0 {
		t.Fatal("transfers up to the limit were held")
	}
	// Any further transfer in the window, even to another receiver, is held.
	if _, err := e.send(alice, carol, uint256.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	if e.params().HoldCount != 1 || !e.balance(carol).IsZero() {
		t.Fatal("transfer over the rolling limit was not held")
	}
	// Still inside 24 h: held.
	e.time = startTime + 86_400 - 1
	if _, err := e.send(alice, carol, sepAmount(1)); err != nil {
		t.Fatal(err)
	}
	if e.params().HoldCount != 2 {
		t.Fatal("transfer 24 h - 1 s later was not held")
	}
	// After 24 h 15 min plus one period the earlier outflow has left the window.
	e.time = startTime + 3 + 86_400 + 2*compliance.WindowPeriod
	if _, err := e.send(alice, carol, sepAmount(1)); err != nil {
		t.Fatal(err)
	}
	if e.params().HoldCount != 2 || e.balance(carol).Cmp(sepAmount(1)) != 0 {
		t.Fatal("window did not roll over")
	}
}

// Since the audit fix fork, an originator over the rolling limit cannot fill the
// shared refund queue with holds that cost nothing.
func TestDustIsNotHeld(t *testing.T) {
	e := newEnv(t)
	e.config.AuditFixBlock = new(big.Int).SetUint64(e.number + 1)
	mallory, bob, victim := addr(1), addr(2), addr(3)
	e.fund(mallory, sepAmount(20_000))
	e.fund(victim, sepAmount(20_000))
	for i := 0; i < 2; i++ { // fill the window by paying herself
		if _, err := e.send(mallory, mallory, sepAmount(5_000)); err != nil {
			t.Fatal(err)
		}
	}
	// Before the fork a dust transfer is held.
	if _, err := e.send(mallory, bob, uint256.NewInt(1)); err != nil || e.params().HoldCount != 1 {
		t.Fatalf("before the fork: %d holds, err %v", e.params().HoldCount, err)
	}
	e.nextBlock()

	window := compliance.WindowUsd(e.db, mallory, e.time)
	below := new(uint256.Int).Sub(sepAmount(10), uint256.NewInt(1))
	for _, amount := range []*uint256.Int{uint256.NewInt(1), below} {
		txHash, err := e.send(mallory, bob, amount)
		if !errors.Is(err, compliance.ErrComplianceLimitReached) {
			t.Fatalf("%v wei: got %v, want ErrComplianceLimitReached", amount, err)
		}
		if len(e.db.GetLogs(txHash, e.number, common.Hash{}, e.time)) != 0 {
			t.Fatal("rejected transfer left a log")
		}
	}
	// Payouts of contracts called by her, and SELFDESTRUCT, are no way around it.
	payer, sd := addr(4), addr(5)
	e.db.SetCode(payer, forwardCode(bob, uint256.NewInt(1), false), tracing.CodeChangeUnspecified)
	e.db.SetCode(sd, append(append([]byte{0x73}, bob.Bytes()...), 0xff), tracing.CodeChangeUnspecified)
	e.fund(payer, uint256.NewInt(1))
	e.fund(sd, uint256.NewInt(1))
	if _, err := e.call(mallory, payer, new(uint256.Int), nil, common.Hash{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.call(mallory, sd, new(uint256.Int), nil, common.Hash{2}); !errors.Is(err, compliance.ErrComplianceLimitReached) {
		t.Fatalf("selfdestruct: got %v, want ErrComplianceLimitReached", err)
	}
	if e.params().HoldCount != 1 || !e.balance(bob).IsZero() || e.balance(payer).CmpUint64(1) != 0 || e.balance(sd).CmpUint64(1) != 0 {
		t.Fatalf("dust moved or was held: %d holds, bob %v, contracts %v %v", e.params().HoldCount, e.balance(bob), e.balance(payer), e.balance(sd))
	}
	if got := compliance.WindowUsd(e.db, mallory, e.time); !got.Eq(window) {
		t.Fatalf("rejected transfers changed the window from %v to %v", window, got)
	}

	// From $10 on the transfer is held, and dust is fine for anyone below the limit.
	if _, err := e.send(mallory, bob, sepAmount(10)); err != nil || e.params().HoldCount != 2 {
		t.Fatalf("$10: %d holds, err %v", e.params().HoldCount, err)
	}
	if _, err := e.send(victim, bob, uint256.NewInt(1)); err != nil || e.balance(bob).CmpUint64(1) != 0 {
		t.Fatalf("dust below the limit: bob %v, err %v", e.balance(bob), err)
	}
}

// One block full of dust transfers must not delay the refund of a later hold.
func TestDustDoesNotDelayRefunds(t *testing.T) {
	e := newEnv(t)
	e.config.AuditFixBlock = new(big.Int)
	mallory, victim := addr(1), addr(2)
	e.fund(mallory, sepAmount(9_000))
	e.fund(victim, sepAmount(20_000))
	for i := 0; i < 2; i++ {
		if _, err := e.send(mallory, mallory, sepAmount(5_000)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 1900; i++ { // 40M block gas limit / 21000
		if _, err := e.send(mallory, addr(9), uint256.NewInt(1)); !errors.Is(err, compliance.ErrComplianceLimitReached) {
			t.Fatalf("got %v, want ErrComplianceLimitReached", err)
		}
	}
	if _, err := e.send(victim, addr(8), sepAmount(20_000)); err != nil {
		t.Fatal(err)
	}
	id := e.lastHoldID()
	expiry := compliance.ReadHold(e.db, id).ExpiryBlock
	for e.number <= expiry {
		e.nextBlock()
	}
	if h := compliance.ReadHold(e.db, id); h.Status != compliance.StatusExpired || h.SettledBlock != expiry {
		t.Fatalf("refund due at block %d: %+v", expiry, h)
	}
}

func TestWindowKeyedOnOrigin(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	// A splitter contract that forwards its call value to bob.
	splitter := addr(9)
	e.db.SetCode(splitter, forwardCode(bob, sepAmount(6_000), false), tracing.CodeChangeUnspecified)
	e.fund(alice, sepAmount(100_000))
	e.fund(splitter, sepAmount(100_000))
	for i := 0; i < 2; i++ {
		if _, err := e.call(alice, splitter, new(uint256.Int), nil, common.Hash{byte(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	// The splitter paid bob 2 x 6,000 on alice's behalf: the second payout is held.
	if e.params().HoldCount != 1 || e.balance(bob).Cmp(sepAmount(6_000)) != 0 {
		t.Fatalf("holds %d, bob %v", e.params().HoldCount, e.balance(bob))
	}
	if h := compliance.ReadHold(e.db, e.lastHoldID()); h.From != splitter {
		t.Fatalf("hold from %v, want the contract", h.From)
	}
}

func TestContractNeedsPreApproval(t *testing.T) {
	e := newEnv(t)
	alice, shop := addr(1), addr(5)
	e.db.SetCode(shop, []byte{0x00}, tracing.CodeChangeUnspecified) // STOP
	e.fund(alice, sepAmount(50_000))

	if _, err := e.send(alice, shop, sepAmount(10_000)); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("got %v, want ErrComplianceApprovalRequired", err)
	}
	if !e.balance(shop).IsZero() || e.balance(alice).Cmp(sepAmount(50_000)) != 0 {
		t.Fatal("value moved without approval")
	}
	// Below the threshold is fine.
	if _, err := e.send(alice, shop, sepAmount(9_000)); err != nil {
		t.Fatal(err)
	}
	// Officers pre-approve exactly this payment; it goes through once.
	if err := e.preApprove(alice, shop, sepAmount(12_000), e.number+5); err != nil {
		t.Fatalf("preApprove: %v", err)
	}
	if _, err := e.send(alice, shop, sepAmount(12_000)); err != nil {
		t.Fatalf("pre-approved payment failed: %v", err)
	}
	if _, err := e.send(alice, shop, sepAmount(12_000)); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("pre-approval reused: %v", err)
	}
	// A 7702-delegated account has code, so it is treated like a contract.
	delegated := addr(6)
	e.db.SetCode(delegated, types.AddressToDelegation(shop), tracing.CodeChangeUnspecified)
	carol := addr(7)
	e.fund(carol, sepAmount(20_000))
	if _, err := e.send(carol, delegated, sepAmount(10_000)); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("7702 receiver: got %v", err)
	}
}

// newAuditFixEnv is newEnv with the audit fix fork active, a contract that accepts
// value and a funded originator.
func newAuditFixEnv(t *testing.T) (e *testEnv, alice, shop common.Address) {
	e = newEnv(t)
	e.config.AuditFixBlock = new(big.Int)
	alice, shop = addr(1), addr(5)
	e.db.SetCode(shop, []byte{0x00}, tracing.CodeChangeUnspecified) // STOP
	e.fund(alice, sepAmount(1_000_000))
	return e, alice, shop
}

func TestRollingLimitCoversContracts(t *testing.T) {
	e, alice, shop := newAuditFixEnv(t)
	for _, n := range []int64{6_000, 4_000} { // up to the limit
		if _, err := e.send(alice, shop, sepAmount(n)); err != nil {
			t.Fatal(err)
		}
	}
	for _, amount := range []*uint256.Int{uint256.NewInt(1), sepAmount(9_000), sepAmount(10_000)} {
		if _, err := e.send(alice, shop, amount); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
			t.Fatalf("%v wei over the limit: got %v, want ErrComplianceApprovalRequired", amount, err)
		}
	}
	// A contract creation is no way around it.
	create := func() error {
		_, _, _, err := e.evm(alice).Create(alice, []byte{0x00}, vm.NewGasBudget(5_000_000), sepAmount(5_000))
		e.db.Finalise(true)
		return err
	}
	if err := create(); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("creation: got %v, want ErrComplianceApprovalRequired", err)
	}
	if e.balance(shop).Cmp(sepAmount(10_000)) != 0 || e.params().HoldCount != 0 {
		t.Fatalf("shop has %v, %d holds", e.balance(shop), e.params().HoldCount)
	}
	// A pre-approval lets exactly one such payment through.
	if err := e.preApprove(alice, shop, sepAmount(9_000), e.number+5); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(alice, shop, sepAmount(9_000)); err != nil {
		t.Fatalf("pre-approved payment failed: %v", err)
	}
	if _, err := e.send(alice, shop, sepAmount(9_000)); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("pre-approval reused: %v", err)
	}
	// Before the fork the limit does not bind contracts.
	e.config.AuditFixBlock = nil
	if _, err := e.send(alice, shop, sepAmount(9_999)); err != nil {
		t.Fatalf("before the fork: %v", err)
	}
}

// Transfers that contracts make are bound by the limits too, unless they only pass
// on value that was counted when it came in.
func TestLimitsCoverInternalTransfers(t *testing.T) {
	const amount = 8_000
	target := addr(6)
	for _, tt := range []struct {
		name      string
		own, sent int64 // SEP the contract owns and is sent
		pays      int64
		moved     bool
	}{
		{"own funds over the threshold", 500_000, 0, 500_000, false},
		{"own funds below the limit", 500_000, 0, 9_000, true},
		{"passes on what it got", 0, amount, amount, true},
		{"adds own funds within the limit", 2_000, amount, amount + 2_000, true},
		{"adds own funds over the limit", 2_001, amount, amount + 2_001, false},
	} {
		for _, selfdestruct := range []bool{false, true} {
			if selfdestruct && tt.own+tt.sent != tt.pays {
				continue // SELFDESTRUCT pays everything
			}
			e, alice, _ := newAuditFixEnv(t)
			e.db.SetCode(target, []byte{0x00}, tracing.CodeChangeUnspecified)
			payer := addr(7)
			code := forwardCode(target, sepAmount(tt.pays), false)
			if selfdestruct {
				code = append(append([]byte{0x73}, target.Bytes()...), 0xff)
			}
			e.db.SetCode(payer, code, tracing.CodeChangeUnspecified)
			e.fund(payer, sepAmount(tt.own))
			_, err := e.call(alice, payer, sepAmount(tt.sent), nil, common.Hash{1})
			if selfdestruct && !tt.moved {
				if !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
					t.Errorf("%s: selfdestruct: got %v", tt.name, err)
				}
			} else if err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
			want := new(uint256.Int)
			if tt.moved {
				want = sepAmount(tt.pays)
			}
			if got := e.balance(target); !got.Eq(want) || e.params().HoldCount != 0 {
				t.Errorf("%s (selfdestruct %v): target got %v, want %v, %d holds", tt.name, selfdestruct, got, want, e.params().HoldCount)
			}
			if tt.moved { // value counts once, however many hops it takes
				if got, want := compliance.WindowUsd(e.db, alice, e.time), sepAmount(tt.pays); !got.Eq(want) {
					t.Errorf("%s (selfdestruct %v): window %v, want %v", tt.name, selfdestruct, got, want)
				}
			}
		}
	}
}

// What a contract received may be passed on uncounted in the same transaction only.
// A pre-approved payment takes the sender over the limit. The contract must still
// be able to return small change from it, but no value of its own.
func TestApprovedPaymentReturnsChange(t *testing.T) {
	for _, tt := range []struct {
		change *uint256.Int // sent back to alice by the contract
		times  int64
		value  *uint256.Int // pre-approved payment
		funds  *uint256.Int // what the contract had before
		want   error
		holds  uint64
	}{
		{change: sepAmount(3), times: 1, value: sepAmount(20_000), funds: new(uint256.Int)},
		{change: sepAmount(3), times: 3, value: sepAmount(20_000), funds: new(uint256.Int)},
		{change: sepAmount(3), times: 4, value: sepAmount(20_000), funds: new(uint256.Int), want: vm.ErrExecutionReverted}, // $12 in all
		{change: sepAmount(10), times: 1, value: sepAmount(20_000), funds: new(uint256.Int), holds: 1},
		{change: sepAmount(3), times: 1, value: new(uint256.Int), funds: sepAmount(3), want: vm.ErrExecutionReverted},
	} {
		e, alice, shop := newAuditFixEnv(t)
		router := addr(7)
		var code []byte
		for range tt.times {
			code = append(code, forwardCode(alice, tt.change, false)...)
			code = code[:len(code)-2]                                                                    // drop POP STOP
			code = append(code, 0x61, 0x00, byte(len(code)+9), 0x57, 0x60, 0x00, 0x60, 0x00, 0xfd, 0x5b) // revert if the call failed
		}
		e.db.SetCode(router, code, tracing.CodeChangeUnspecified)
		e.fund(router, tt.funds)

		payTo := router
		if tt.value.IsZero() {
			payTo = shop // goes over the limit without the router
		}
		if err := e.preApprove(alice, payTo, sepAmount(20_000), e.number+5); err != nil {
			t.Fatal(err)
		}
		if tt.value.IsZero() {
			if _, err := e.send(alice, shop, sepAmount(20_000)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.call(alice, router, tt.value, nil, common.Hash{1}); !errors.Is(err, tt.want) {
			t.Fatalf("change %v of %v: got %v, want %v", tt.change, tt.value, err, tt.want)
		}
		want := new(uint256.Int).Set(tt.funds)
		if tt.want == nil {
			want.Add(want, tt.value)
			want.Sub(want, new(uint256.Int).Mul(tt.change, uint256.NewInt(uint64(tt.times))))
		}
		if got := e.balance(router); !got.Eq(want) || e.params().HoldCount != tt.holds {
			t.Fatalf("change %v of %v: contract has %v, want %v, %d holds, want %d", tt.change, tt.value, got, want, e.params().HoldCount, tt.holds)
		}
	}
}

func TestPassedOnValueEndsWithTransaction(t *testing.T) {
	e, alice, shop := newAuditFixEnv(t)
	payer := addr(7)
	e.db.SetCode(payer, []byte{0x00}, tracing.CodeChangeUnspecified)
	if _, err := e.send(alice, payer, sepAmount(9_000)); err != nil {
		t.Fatal(err)
	}
	e.db.SetCode(payer, forwardCode(shop, sepAmount(9_000), false), tracing.CodeChangeUnspecified)
	if _, err := e.call(alice, payer, new(uint256.Int), nil, common.Hash{2}); err != nil {
		t.Fatal(err)
	}
	if !e.balance(shop).IsZero() {
		t.Fatal("value received in an earlier transaction was passed on uncounted")
	}
}

// A payment to a delegated account is held like one to a plain account, and its
// code does not run until it is really paid.
func TestDelegatedReceiverIsHeld(t *testing.T) {
	e, alice, _ := newAuditFixEnv(t)
	wallet, impl, bob := addr(6), addr(7), addr(8)
	e.db.SetCode(impl, forwardCode(bob, uint256.NewInt(1), false), tracing.CodeChangeUnspecified)
	e.db.SetCode(wallet, types.AddressToDelegation(impl), tracing.CodeChangeUnspecified)
	e.fund(wallet, uint256.NewInt(1))
	if _, err := e.send(alice, wallet, sepAmount(20_000)); err != nil {
		t.Fatal(err)
	}
	if h := compliance.ReadHold(e.db, e.lastHoldID()); e.params().HoldCount != 1 || h.From != alice || h.To != wallet || h.Amount.Cmp(sepAmount(20_000)) != 0 {
		t.Fatalf("not held: %d holds, last %+v", e.params().HoldCount, h)
	}
	if e.balance(wallet).CmpUint64(1) != 0 || !e.balance(bob).IsZero() {
		t.Fatal("delegated code ran without the payment")
	}
	// A call with data needs the value at once, so it is not held.
	if _, err := e.call(alice, wallet, sepAmount(20_000), []byte{1}, common.Hash{3}); !errors.Is(err, compliance.ErrComplianceApprovalRequired) {
		t.Fatalf("call with data: got %v, want ErrComplianceApprovalRequired", err)
	}
	if err := e.decide(e.lastHoldID(), 1); err != nil {
		t.Fatal(err)
	}
	e.nextBlock()
	if want := new(uint256.Int).AddUint64(sepAmount(20_000), 1); !e.balance(wallet).Eq(want) {
		t.Fatalf("after release: wallet has %v, want %v", e.balance(wallet), want)
	}
}

func TestHoldRevertedWithCall(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	reverter := addr(8)
	e.db.SetCode(reverter, forwardCode(bob, sepAmount(15_000), true), tracing.CodeChangeUnspecified)
	e.fund(reverter, sepAmount(20_000))
	txHash := common.Hash{0x77}
	if _, err := e.call(alice, reverter, new(uint256.Int), nil, txHash); !errors.Is(err, vm.ErrExecutionReverted) {
		t.Fatalf("got %v, want revert", err)
	}
	if e.params().HoldCount != 0 || !compliance.TotalHeld(e.db).IsZero() {
		t.Fatal("hold survived the revert")
	}
	if len(e.db.GetLogs(txHash, e.number, common.Hash{}, e.time)) != 0 {
		t.Fatal("Held log survived the revert")
	}
	if e.balance(reverter).Cmp(sepAmount(20_000)) != 0 || !e.balance(bob).IsZero() {
		t.Fatal("balances changed")
	}
}

func TestSelfdestructToEOAHeld(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	sd := addr(10)
	code := append([]byte{0x73}, bob.Bytes()...) // PUSH20 bob
	code = append(code, 0xff)                    // SELFDESTRUCT
	e.db.SetCode(sd, code, tracing.CodeChangeUnspecified)
	e.fund(sd, sepAmount(25_000))
	if _, err := e.call(alice, sd, new(uint256.Int), nil, common.Hash{0x55}); err != nil {
		t.Fatal(err)
	}
	if !e.balance(bob).IsZero() || !e.balance(sd).IsZero() {
		t.Fatalf("bob %v contract %v", e.balance(bob), e.balance(sd))
	}
	h := compliance.ReadHold(e.db, e.lastHoldID())
	if h.Status != compliance.StatusHeld || h.From != sd || h.Amount.Cmp(sepAmount(25_000)) != 0 {
		t.Fatalf("unexpected hold %+v", h)
	}
}

func TestExpiryAndSettleCap(t *testing.T) {
	e := newEnv(t)
	alice := addr(1)
	e.fund(alice, sepAmount(100_000))
	for i := 0; i < 3; i++ {
		if _, err := e.send(alice, addr(byte(20+i)), sepAmount(10_000)); err != nil {
			t.Fatal(err)
		}
	}
	ids := []common.Hash{compliance.HoldID(chainID, 1), compliance.HoldID(chainID, 2), compliance.HoldID(chainID, 3)}
	expiry := compliance.ReadHold(e.db, ids[2]).ExpiryBlock

	// Cap settlement at 1 per block: three releases take three blocks.
	compliance.SetMaxSettlePerBlockForTest(e.db, 1)
	for _, id := range ids[:2] {
		if err := e.decide(id, 1); err != nil {
			t.Fatal(err)
		}
	}
	e.nextBlock()
	if compliance.ReadHold(e.db, ids[0]).Status != compliance.StatusReleased || compliance.ReadHold(e.db, ids[1]).Status != compliance.StatusReleasing {
		t.Fatal("cap not applied")
	}
	e.nextBlock()
	if compliance.ReadHold(e.db, ids[1]).Status != compliance.StatusReleased {
		t.Fatal("capped settlement not carried to the next block")
	}
	// The third hold gets no decision and expires exactly at its expiry block.
	for e.number < expiry {
		e.nextBlock()
		if compliance.ReadHold(e.db, ids[2]).Status != compliance.StatusHeld {
			t.Fatalf("expired early at block %d", e.number-1)
		}
	}
	e.nextBlock() // Finalize of block == expiry
	h := compliance.ReadHold(e.db, ids[2])
	if h.Status != compliance.StatusExpired || h.SettledBlock != expiry {
		t.Fatalf("hold not expired at its expiry block: %+v", h)
	}
	if e.balance(alice).Cmp(sepAmount(80_000)) != 0 || !compliance.TotalHeld(e.db).IsZero() {
		t.Fatalf("alice %v totalHeld %v", e.balance(alice), compliance.TotalHeld(e.db))
	}
	// Deciding an expired hold fails.
	if err := e.decide(ids[2], 1); err == nil {
		t.Fatal("decided an expired hold")
	}
}

func TestExemptions(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	e.fund(alice, sepAmount(50_000))
	// Messages created by the consensus engine in Finalize are not held.
	e.vmConfig = vm.Config{NoCompliance: true}
	if _, err := e.send(alice, bob, sepAmount(20_000)); err != nil {
		t.Fatal(err)
	}
	if e.params().HoldCount != 0 || e.balance(bob).Cmp(sepAmount(20_000)) != 0 {
		t.Fatal("engine message was held")
	}
	// Before the fork nothing is held.
	e.vmConfig = vm.Config{}
	e.config.ComplianceBlock = big.NewInt(1 << 40)
	if _, err := e.send(alice, bob, sepAmount(20_000)); err != nil {
		t.Fatal(err)
	}
	if e.params().HoldCount != 0 || e.balance(bob).Cmp(sepAmount(40_000)) != 0 {
		t.Fatal("transfer held before the fork")
	}
}

func TestGetHoldMatchesStorage(t *testing.T) {
	e := newEnv(t)
	alice, bob := addr(1), addr(2)
	e.fund(alice, sepAmount(20_000))
	txHash, err := e.send(alice, bob, sepAmount(12_345))
	if err != nil {
		t.Fatal(err)
	}
	id := e.lastHoldID()
	input, err := e.abi.Pack("getHold", id)
	if err != nil {
		t.Fatal(err)
	}
	ret, err := e.call(relayer, compliance.ContractAddress, new(uint256.Int), input, common.Hash{0x01})
	if err != nil {
		t.Fatal(err)
	}
	if len(ret) != 8*32 {
		t.Fatalf("getHold returned %d bytes", len(ret))
	}
	word := func(i int) common.Hash { return common.BytesToHash(ret[i*32 : (i+1)*32]) }
	h := compliance.ReadHold(e.db, id)
	want := []common.Hash{
		common.BytesToHash(alice.Bytes()), common.BytesToHash(bob.Bytes()), common.Hash(sepAmount(12_345).Bytes32()), txHash,
		common.BigToHash(new(big.Int).SetUint64(h.CreatedBlock)), common.BigToHash(new(big.Int).SetUint64(h.ExpiryBlock)),
		common.BigToHash(big.NewInt(int64(compliance.StatusHeld))), {},
	}
	for i, w := range want {
		if word(i) != w {
			t.Fatalf("getHold field %d = %x, want %x", i, word(i), w)
		}
	}
}

// forwardCode returns contract code that sends value from its own balance to
// target, then reverts if revert is set.
func forwardCode(target common.Address, value *uint256.Int, revert bool) []byte {
	code := []byte{0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0x60, 0x00} // retSize retOffset argsSize argsOffset
	v := value.Bytes32()
	code = append(code, 0x7f) // PUSH32 value
	code = append(code, v[:]...)
	code = append(code, 0x73)
	code = append(code, target.Bytes()...)
	code = append(code, 0x5a, 0xf1, 0x50) // GAS CALL POP
	if revert {
		code = append(code, 0x60, 0x00, 0x60, 0x00, 0xfd) // REVERT(0, 0)
	} else {
		code = append(code, 0x00)
	}
	return code
}
