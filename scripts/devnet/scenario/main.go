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

// Command scenario runs the AML compliance hold end to end against a local
// multi-validator devnet and checks every node agrees on the result.
//
//	go run ./scripts/devnet/scenario -rpc http://node1:8545,http://node2:8545,... -accounts scripts/devnet/keys/scenario.json
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

const holdABI = `[
 {"type":"function","name":"decide","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"ds","type":"tuple[]","components":[{"name":"id","type":"bytes32"},{"name":"action","type":"uint8"},{"name":"nonce","type":"uint256"},{"name":"deadline","type":"uint256"}]},
  {"name":"sigs","type":"bytes[][]"}]},
 {"type":"function","name":"preApprove","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"sender","type":"address"},{"name":"to","type":"address"},{"name":"value","type":"uint256"},
  {"name":"validUntilBlock","type":"uint256"},{"name":"nonce","type":"uint256"},{"name":"sigs","type":"bytes[]"}]},
 {"type":"function","name":"setPrice","stateMutability":"nonpayable","outputs":[],"inputs":[
  {"name":"priceUsdE18","type":"uint256"},{"name":"nonce","type":"uint256"},{"name":"sigs","type":"bytes[]"}]}
]`

// accountsFile lists dev-only keys: at least 5 users and 2 officers.
type accountsFile struct {
	Users    []string `json:"users"`    // hex private keys
	Officers []string `json:"officers"` // hex private keys
}

type holdView struct {
	ID           common.Hash    `json:"id"`
	From         common.Address `json:"from"`
	To           common.Address `json:"to"`
	Amount       string         `json:"amount"`
	TxHash       common.Hash    `json:"txHash"`
	Status       uint64         `json:"status"`
	ExpiryBlock  uint64         `json:"expiryBlock"`
	SettledBlock uint64         `json:"settledBlock"`
}

type paramsView struct {
	PriceUsdE18       string `json:"priceUsdE18"`
	PriceAsOf         uint64 `json:"priceAsOf"`
	HoldTimeoutBlocks uint64 `json:"holdTimeoutBlocks"`
	HoldCount         uint64 `json:"holdCount"`
	TotalHeld         string `json:"totalHeld"`
	Quorum            uint64 `json:"quorum"`
}

type node struct {
	url string
	eth *ethclient.Client
	rpc *rpc.Client
}

type runner struct {
	ctx      context.Context
	nodes    []node
	chainID  *big.Int
	users    []*ecdsa.PrivateKey
	officers []*ecdsa.PrivateKey // sorted by address
	abi      abi.ABI
	nonce    int64
	failures int
}

var sep = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

func sepN(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), sep) }

func main() {
	rpcs := flag.String("rpc", "http://127.0.0.1:8545", "comma-separated RPC URLs; the first one is used to send")
	accounts := flag.String("accounts", "scripts/devnet/keys/scenario.json", "accounts file")
	setPrice := flag.String("set-price", "", "only have the officers set the SEP price to this many USD (e.g. 1.00), then exit")
	flag.Parse()

	r, err := newRunner(*rpcs, *accounts)
	if err != nil {
		fatalf("setup: %v", err)
	}
	if *setPrice != "" {
		usd, ok := new(big.Rat).SetString(*setPrice)
		if !ok || usd.Sign() <= 0 {
			fatalf("invalid -set-price %q", *setPrice)
		}
		price := new(big.Int).Quo(new(big.Int).Mul(usd.Num(), sep), usd.Denom())
		rc := r.setPrice(r.users[4], price)
		if rc.Status != 1 {
			fatalf("setPrice failed in block %d", rc.BlockNumber)
		}
		fmt.Printf("officers set the price to %s USD x 1e18 in block %d\n", price, rc.BlockNumber)
		return
	}
	r.run()
	if r.failures > 0 {
		fatalf("%d check(s) failed", r.failures)
	}
	fmt.Println("ALL CHECKS PASSED")
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", args...)
	os.Exit(1)
}

func newRunner(rpcs, accountsPath string) (*runner, error) {
	ctx := context.Background()
	r := &runner{ctx: ctx}
	for _, u := range strings.Split(rpcs, ",") {
		c, err := rpc.DialContext(ctx, strings.TrimSpace(u))
		if err != nil {
			return nil, err
		}
		r.nodes = append(r.nodes, node{url: u, eth: ethclient.NewClient(c), rpc: c})
	}
	var err error
	if r.chainID, err = r.nodes[0].eth.ChainID(ctx); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(accountsPath)
	if err != nil {
		return nil, err
	}
	var af accountsFile
	if err := json.Unmarshal(raw, &af); err != nil {
		return nil, err
	}
	for _, k := range af.Users {
		key, err := crypto.HexToECDSA(strings.TrimPrefix(k, "0x"))
		if err != nil {
			return nil, err
		}
		r.users = append(r.users, key)
	}
	for _, k := range af.Officers {
		key, err := crypto.HexToECDSA(strings.TrimPrefix(k, "0x"))
		if err != nil {
			return nil, err
		}
		r.officers = append(r.officers, key)
	}
	if len(r.users) < 5 || len(r.officers) < 2 {
		return nil, errors.New("need at least 5 users and 2 officers")
	}
	sort.Slice(r.officers, func(i, j int) bool {
		return bytes.Compare(addrOf(r.officers[i]).Bytes(), addrOf(r.officers[j]).Bytes()) < 0
	})
	if r.abi, err = abi.JSON(strings.NewReader(holdABI)); err != nil {
		return nil, err
	}
	return r, nil
}

func addrOf(k *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(k.PublicKey) }

func (r *runner) check(ok bool, format string, args ...any) {
	if ok {
		fmt.Printf("  PASS  "+format+"\n", args...)
		return
	}
	r.failures++
	fmt.Printf("  FAIL  "+format+"\n", args...)
}

func (r *runner) step(title string) { fmt.Printf("\n== %s\n", title) }

// --- chain helpers ---

func (r *runner) params(n node) paramsView {
	var p paramsView
	if err := n.rpc.CallContext(r.ctx, &p, "compliance_params", "latest"); err != nil {
		fatalf("compliance_params on %s: %v", n.url, err)
	}
	return p
}

func (r *runner) hold(n node, id common.Hash) holdView {
	var h holdView
	if err := n.rpc.CallContext(r.ctx, &h, "compliance_getHold", id, "latest"); err != nil {
		fatalf("compliance_getHold: %v", err)
	}
	return h
}

func (r *runner) holdsByTx(txHash common.Hash) []holdView {
	var hs []holdView
	if err := r.nodes[0].rpc.CallContext(r.ctx, &hs, "compliance_getHoldsByTx", txHash); err != nil {
		fatalf("compliance_getHoldsByTx: %v", err)
	}
	return hs
}

func (r *runner) balance(a common.Address, block *big.Int) *big.Int {
	b, err := r.nodes[0].eth.BalanceAt(r.ctx, a, block)
	if err != nil {
		fatalf("balance: %v", err)
	}
	return b
}

func (r *runner) head() uint64 {
	n, err := r.nodes[0].eth.BlockNumber(r.ctx)
	if err != nil {
		fatalf("blockNumber: %v", err)
	}
	return n
}

func (r *runner) waitBlock(n uint64) {
	for r.head() < n {
		time.Sleep(time.Second)
	}
}

// send signs and submits a legacy transaction; it returns without waiting.
func (r *runner) send(from *ecdsa.PrivateKey, nonce uint64, to *common.Address, value *big.Int, data []byte, gas uint64) common.Hash {
	gp, err := r.nodes[0].eth.SuggestGasPrice(r.ctx)
	if err != nil {
		fatalf("gasPrice: %v", err)
	}
	var tx *types.Transaction
	if to == nil {
		tx = types.NewContractCreation(nonce, value, gas, gp, data)
	} else {
		tx = types.NewTransaction(nonce, *to, value, gas, gp, data)
	}
	signed, err := types.SignTx(tx, types.NewEIP155Signer(r.chainID), from)
	if err != nil {
		fatalf("sign: %v", err)
	}
	if err := r.nodes[0].eth.SendTransaction(r.ctx, signed); err != nil {
		fatalf("send from %s: %v", addrOf(from).Hex(), err)
	}
	return signed.Hash()
}

func (r *runner) pendingNonce(k *ecdsa.PrivateKey) uint64 {
	n, err := r.nodes[0].eth.PendingNonceAt(r.ctx, addrOf(k))
	if err != nil {
		fatalf("nonce: %v", err)
	}
	return n
}

func (r *runner) transfer(from *ecdsa.PrivateKey, to common.Address, value *big.Int) *types.Receipt {
	h := r.send(from, r.pendingNonce(from), &to, value, nil, 21000)
	return r.receipt(h)
}

func (r *runner) receipt(h common.Hash) *types.Receipt {
	for i := 0; i < 120; i++ {
		rc, err := r.nodes[0].eth.TransactionReceipt(r.ctx, h)
		if err == nil {
			return rc
		}
		if !errors.Is(err, ethereum.NotFound) {
			fatalf("receipt %s: %v", h.Hex(), err)
		}
		time.Sleep(time.Second)
	}
	fatalf("receipt %s not found after 120 s", h.Hex())
	return nil
}

func heldIDs(rc *types.Receipt) []common.Hash {
	var ids []common.Hash
	for _, l := range rc.Logs {
		if l.Address == compliance.ContractAddress && len(l.Topics) == 4 && l.Topics[0] == compliance.HeldEventTopic {
			ids = append(ids, l.Topics[1])
		}
	}
	return ids
}

// --- officer signatures (EIP-712) ---

func (r *runner) digest(structHash common.Hash) []byte {
	typeHash := crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	dom := crypto.Keccak256Hash(typeHash[:], crypto.Keccak256([]byte("STC ComplianceHold")), crypto.Keccak256([]byte("1")),
		common.BigToHash(r.chainID).Bytes(), common.BytesToHash(compliance.ContractAddress.Bytes()).Bytes())
	return crypto.Keccak256([]byte{0x19, 0x01}, dom[:], structHash[:])
}

func (r *runner) sign(structHash common.Hash) [][]byte {
	d := r.digest(structHash)
	var sigs [][]byte
	for _, k := range r.officers[:2] {
		sig, err := crypto.Sign(d, k)
		if err != nil {
			fatalf("sign: %v", err)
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

func (r *runner) nextNonce() *big.Int {
	r.nonce++
	return big.NewInt(time.Now().UnixNano() + r.nonce)
}

func (r *runner) decide(relayer *ecdsa.PrivateKey, id common.Hash, action uint8) *types.Receipt {
	d := decision{Id: id, Action: action, Nonce: r.nextNonce(), Deadline: big.NewInt(time.Now().Unix() + 3600)}
	typeHash := crypto.Keccak256Hash([]byte("Decision(bytes32 id,uint8 action,uint256 nonce,uint256 deadline)"))
	sh := crypto.Keccak256Hash(typeHash[:], id[:], common.BigToHash(big.NewInt(int64(action))).Bytes(),
		common.BigToHash(d.Nonce).Bytes(), common.BigToHash(d.Deadline).Bytes())
	input, err := r.abi.Pack("decide", []decision{d}, [][][]byte{r.sign(sh)})
	if err != nil {
		fatalf("pack decide: %v", err)
	}
	to := compliance.ContractAddress
	return r.receipt(r.send(relayer, r.pendingNonce(relayer), &to, new(big.Int), input, 300000))
}

func (r *runner) preApprove(relayer *ecdsa.PrivateKey, sender, to common.Address, value *big.Int, validUntil uint64) *types.Receipt {
	nonce := r.nextNonce()
	typeHash := crypto.Keccak256Hash([]byte("PreApprove(address sender,address to,uint256 value,uint256 validUntilBlock,uint256 nonce)"))
	sh := crypto.Keccak256Hash(typeHash[:], common.BytesToHash(sender.Bytes()).Bytes(), common.BytesToHash(to.Bytes()).Bytes(),
		common.BigToHash(value).Bytes(), common.BigToHash(new(big.Int).SetUint64(validUntil)).Bytes(), common.BigToHash(nonce).Bytes())
	input, err := r.abi.Pack("preApprove", sender, to, value, new(big.Int).SetUint64(validUntil), nonce, r.sign(sh))
	if err != nil {
		fatalf("pack preApprove: %v", err)
	}
	c := compliance.ContractAddress
	return r.receipt(r.send(relayer, r.pendingNonce(relayer), &c, new(big.Int), input, 300000))
}

func (r *runner) setPrice(relayer *ecdsa.PrivateKey, price *big.Int) *types.Receipt {
	nonce := r.nextNonce()
	typeHash := crypto.Keccak256Hash([]byte("SetPrice(uint256 priceUsdE18,uint256 nonce)"))
	sh := crypto.Keccak256Hash(typeHash[:], common.BigToHash(price).Bytes(), common.BigToHash(nonce).Bytes())
	input, err := r.abi.Pack("setPrice", price, nonce, r.sign(sh))
	if err != nil {
		fatalf("pack setPrice: %v", err)
	}
	c := compliance.ContractAddress
	return r.receipt(r.send(relayer, r.pendingNonce(relayer), &c, new(big.Int), input, 300000))
}

// --- the scenario ---

func (r *runner) run() {
	u := r.users
	relayer := u[4]

	r.step("Fork active on every node")
	deadline := time.Now().Add(10 * time.Minute)
	for {
		p := r.params(r.nodes[0])
		if p.PriceUsdE18 != "0" && p.PriceUsdE18 != "" {
			break
		}
		if time.Now().After(deadline) {
			fatalf("compliance never activated")
		}
		time.Sleep(3 * time.Second)
	}
	activeAt := r.head()
	for _, n := range r.nodes {
		code, err := n.eth.CodeAt(r.ctx, compliance.ContractAddress, nil)
		r.check(err == nil && len(code) > 0, "%s has ComplianceHold code (%d bytes)", n.url, len(code))
		p := r.params(n)
		r.check(p.Quorum == 2, "%s quorum %d, price %s, timeout %d blocks", n.url, p.Quorum, p.PriceUsdE18, p.HoldTimeoutBlocks)
	}

	r.step("Below the limit: 5,000 SEP from user0 to user1 is a normal transfer")
	b1 := r.balance(addrOf(u[1]), nil)
	rc := r.transfer(u[0], addrOf(u[1]), sepN(5_000))
	r.check(rc.Status == 1 && len(heldIDs(rc)) == 0, "receipt success, no Held event")
	r.check(new(big.Int).Sub(r.balance(addrOf(u[1]), nil), b1).Cmp(sepN(5_000)) == 0, "user1 credited 5,000 SEP")

	r.step("Single transfer of $10,000 or more: 15,000 SEP from user0 to user1 is held")
	gas, err := r.nodes[0].eth.EstimateGas(r.ctx, ethereum.CallMsg{From: addrOf(u[0]), To: ptr(addrOf(u[1])), Value: sepN(15_000)})
	r.check(err == nil && gas == 21000, "eth_estimateGas for a held transfer = %d (err %v)", gas, err)
	b0, b1 := r.balance(addrOf(u[0]), nil), r.balance(addrOf(u[1]), nil)
	rc = r.transfer(u[0], addrOf(u[1]), sepN(15_000))
	ids := heldIDs(rc)
	r.check(rc.Status == 1 && len(ids) == 1, "receipt success with one Held event (block %d)", rc.BlockNumber)
	r.check(r.balance(addrOf(u[1]), nil).Cmp(b1) == 0, "user1 not credited")
	fee := new(big.Int).Mul(new(big.Int).SetUint64(rc.GasUsed), rc.EffectiveGasPrice)
	r.check(new(big.Int).Sub(b0, r.balance(addrOf(u[0]), nil)).Cmp(new(big.Int).Add(sepN(15_000), fee)) == 0, "user0 debited 15,000 SEP + fee")
	bigHold := ids[0]
	hs := r.holdsByTx(rc.TxHash)
	r.check(len(hs) == 1 && hs[0].Status == compliance.StatusHeld && hs[0].TxHash == rc.TxHash, "compliance_getHoldsByTx returns it as Held")

	r.step("Held transfer does not block the sender's nonce: 3 more transfers sent at once")
	n0 := r.pendingNonce(u[0])
	var hashes []common.Hash
	for i := uint64(0); i < 3; i++ {
		to := addrOf(u[2])
		hashes = append(hashes, r.send(u[0], n0+i, &to, sepN(1), nil, 21000))
	}
	var smallHolds []common.Hash
	for _, h := range hashes {
		rc := r.receipt(h)
		smallHolds = append(smallHolds, heldIDs(rc)...)
		r.check(rc.Status == 1, "tx %s mined in block %d", h.Hex()[:10], rc.BlockNumber)
	}
	r.check(len(smallHolds) == 3, "all three are held: user0 is over the 24-hour limit (%d held)", len(smallHolds))

	r.step("Rolling limit: user2 sends 6,000 then 5,000 SEP to user3")
	rc = r.transfer(u[2], addrOf(u[3]), sepN(6_000))
	r.check(rc.Status == 1 && len(heldIDs(rc)) == 0, "first transfer (6,000) goes through")
	rc = r.transfer(u[2], addrOf(u[3]), sepN(5_000))
	splitIDs := heldIDs(rc)
	r.check(rc.Status == 1 && len(splitIDs) == 1, "second transfer (total 11,000) is held")

	r.step("Officers release the 15,000 SEP hold (2-of-3); Finalize credits user1 in the same block")
	rc = r.decide(relayer, bigHold, 1)
	r.check(rc.Status == 1, "decide() succeeded in block %d", rc.BlockNumber)
	h := r.hold(r.nodes[0], bigHold)
	r.check(h.Status == compliance.StatusReleased && h.SettledBlock == rc.BlockNumber.Uint64(), "hold Released, settled in the decide block (status %d, settled %d)", h.Status, h.SettledBlock)
	before := r.balance(addrOf(u[1]), new(big.Int).Sub(rc.BlockNumber, big.NewInt(1)))
	after := r.balance(addrOf(u[1]), rc.BlockNumber)
	r.check(new(big.Int).Sub(after, before).Cmp(sepN(15_000)) == 0, "user1 +15,000 SEP in block %d", rc.BlockNumber)
	r.check(len(rc.Logs) >= 1, "decide() receipt carries the Decided event")

	r.step("Officers refund the split hold; user2 gets 5,000 SEP back")
	b2 := r.balance(addrOf(u[2]), nil)
	rc = r.decide(relayer, splitIDs[0], 2)
	h = r.hold(r.nodes[0], splitIDs[0])
	r.check(rc.Status == 1 && h.Status == compliance.StatusRefunded, "hold Refunded (status %d)", h.Status)
	r.check(new(big.Int).Sub(r.balance(addrOf(u[2]), nil), b2).Cmp(sepN(5_000)) == 0, "user2 +5,000 SEP")
	rc = r.decide(relayer, splitIDs[0], 1)
	r.check(rc.Status == 0, "deciding the same hold again fails")

	r.step("Large payment into a contract needs pre-approval")
	initcode := common.FromHex("0x6001600c60003960016000f300") // deploys a 1-byte STOP contract
	rc = r.receipt(r.send(u[3], r.pendingNonce(u[3]), nil, new(big.Int), initcode, 100000))
	shop := rc.ContractAddress
	r.check(rc.Status == 1 && shop != (common.Address{}), "deployed test contract %s", shop.Hex())
	rc = r.receipt(r.send(u[3], r.pendingNonce(u[3]), &shop, sepN(12_000), nil, 50000))
	shopBal := r.balance(shop, nil)
	r.check(rc.Status == 0 && shopBal.Sign() == 0, "12,000 SEP into the contract fails without pre-approval")
	rc = r.preApprove(relayer, addrOf(u[3]), shop, sepN(12_000), r.head()+100)
	r.check(rc.Status == 1, "officers pre-approve exactly that payment")
	rc = r.receipt(r.send(u[3], r.pendingNonce(u[3]), &shop, sepN(12_000), nil, 50000))
	r.check(rc.Status == 1 && r.balance(shop, nil).Cmp(sepN(12_000)) == 0, "pre-approved payment succeeds")
	rc = r.receipt(r.send(u[3], r.pendingNonce(u[3]), &shop, sepN(12_000), nil, 50000))
	r.check(rc.Status == 0, "the pre-approval cannot be reused")

	r.step("Undecided holds expire and are refunded automatically")
	var last uint64
	for _, id := range smallHolds {
		last = max(last, r.hold(r.nodes[0], id).ExpiryBlock)
	}
	fmt.Printf("  waiting for block %d (now %d)\n", last+1, r.head())
	r.waitBlock(last + 1)
	for _, id := range smallHolds {
		h := r.hold(r.nodes[0], id)
		r.check(h.Status == compliance.StatusExpired && h.SettledBlock == h.ExpiryBlock, "hold %s expired at its expiry block %d", id.Hex()[:10], h.ExpiryBlock)
	}

	r.step("Officers set the SEP price directly (2-of-3), beyond the oracle's 20% limit")
	newPrice := new(big.Int).Div(sep, big.NewInt(20)) // $1.00 to $0.05
	rc = r.setPrice(relayer, newPrice)
	r.check(rc.Status == 1 && len(rc.Logs) == 1, "setPrice() succeeded in block %d with a PriceUpdated event", rc.BlockNumber)
	blk, err := r.nodes[0].eth.HeaderByNumber(r.ctx, rc.BlockNumber)
	if err != nil {
		fatalf("header: %v", err)
	}
	p := r.params(r.nodes[0])
	r.check(p.PriceUsdE18 == newPrice.String() && p.PriceAsOf == blk.Time, "price is now $0.05 as of the block time (%s as of %d)", p.PriceUsdE18, p.PriceAsOf)

	r.step("Every node agrees")
	head := r.head()
	for _, n := range r.nodes[1:] {
		for {
			nh, err := n.eth.BlockNumber(r.ctx)
			if err == nil && nh >= head {
				break
			}
			time.Sleep(time.Second)
		}
	}
	mismatch := 0
	for num := activeAt; num <= head; num++ {
		var want common.Hash
		for i, n := range r.nodes {
			hd, err := n.eth.HeaderByNumber(r.ctx, new(big.Int).SetUint64(num))
			if err != nil {
				fatalf("header %d on %s: %v", num, n.url, err)
			}
			if i == 0 {
				want = hd.Hash()
			} else if hd.Hash() != want {
				mismatch++
			}
		}
	}
	r.check(mismatch == 0, "blocks %d..%d have the same hash on all %d nodes", activeAt, head, len(r.nodes))
	p0 := r.params(r.nodes[0])
	for _, n := range r.nodes[1:] {
		p := r.params(n)
		r.check(p.HoldCount == p0.HoldCount && p.TotalHeld == p0.TotalHeld && p.PriceUsdE18 == p0.PriceUsdE18,
			"%s: holdCount %d totalHeld %s price %s", n.url, p.HoldCount, p.TotalHeld, p.PriceUsdE18)
	}
	var fin *types.Header
	fin, err = r.nodes[0].eth.HeaderByNumber(r.ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	r.check(err == nil && fin.Number.Uint64()+5 >= head, "finality keeps up: finalized %v, head %d", fin.Number, head)
	signers := map[common.Address]bool{}
	for num := activeAt; num <= head; num++ {
		hd, _ := r.nodes[0].eth.HeaderByNumber(r.ctx, new(big.Int).SetUint64(num))
		signers[hd.Coinbase] = true
	}
	r.check(len(signers) == len(r.nodes), "%d distinct validators sealed blocks since the fork", len(signers))
}

func ptr[T any](v T) *T { return &v }
