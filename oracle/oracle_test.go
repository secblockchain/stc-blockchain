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

package oracle

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

const testAPIKey = "test-api-key"

var testChainID = big.NewInt(19599)

// cmcServer answers like CoinMarketCap's quotes/latest with the given price.
func cmcServer(t *testing.T, price string, hits *int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.URL.Path != "/v2/cryptocurrency/quotes/latest" || r.URL.Query().Get("convert") != "USD" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if id := r.URL.Query().Get("id"); id != "34239" {
			// an id CoinMarketCap does not know
			fmt.Fprint(w, `{"data":{},"status":{"error_code":0,"error_message":null}}`)
			return
		}
		if r.Header.Get("X-CMC_PRO_API_KEY") != testAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"status":{"error_code":1002,"error_message":"API key missing."}}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"34239":{"id":34239,"symbol":"SEP","quote":{"USD":{"price":%s,"last_updated":"2026-12-07T07:17:02.000Z"}}}},"status":{"error_code":0,"error_message":null}}`, price)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fakeChain struct {
	head      *types.Header
	installed bool
	params    compliance.Params
	nonce     uint64
	pending   uint64
	sent      []*types.Transaction
	syncing   bool
}

func (c *fakeChain) ChainID(context.Context) (*big.Int, error) { return testChainID, nil }
func (c *fakeChain) SyncProgress(context.Context) (*ethereum.SyncProgress, error) {
	if c.syncing {
		return &ethereum.SyncProgress{CurrentBlock: 1, HighestBlock: 100}, nil
	}
	return nil, nil
}
func (c *fakeChain) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return c.head, nil
}
func (c *fakeChain) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	if c.installed {
		return []byte{0x60}, nil
	}
	return nil, nil
}
func (c *fakeChain) NonceAt(context.Context, common.Address, *big.Int) (uint64, error) {
	return c.nonce, nil
}
func (c *fakeChain) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.pending, nil
}
func (c *fakeChain) SuggestGasPrice(context.Context) (*big.Int, error) { return big.NewInt(1e9), nil }
func (c *fakeChain) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	return 50000, nil
}
func (c *fakeChain) SendTransaction(_ context.Context, tx *types.Transaction) error {
	c.sent = append(c.sent, tx)
	return nil
}
func (c *fakeChain) ComplianceParams(context.Context, *big.Int) (*compliance.Params, error) {
	p := c.params
	return &p, nil
}

func newTestFeeder(t *testing.T, url string) *Feeder {
	key, _ := crypto.GenerateKey()
	f, err := newFeeder(Config{Key: key, APIKey: testAPIKey, URL: url})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// newTestChain has the contract installed with this feeder as oracle, the
// price $0.06 set at asOf 1,000,000 and the head one hour later.
func newTestChain(f *Feeder) *fakeChain {
	return &fakeChain{
		head:      &types.Header{Number: big.NewInt(500), Time: 1_000_000 + 3600},
		installed: true,
		params: compliance.Params{
			PriceUsdE18: uint256.NewInt(60_000_000_000_000_000),
			PriceAsOf:   1_000_000,
			Oracle:      f.addr,
		},
		nonce:   7,
		pending: 7,
	}
}

func TestFetchPrice(t *testing.T) {
	var hits int
	f := newTestFeeder(t, cmcServer(t, "0.0585276287271212", &hits).URL)
	price, err := f.fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := big.NewInt(58_527_628_727_121_200); price.Cmp(want) != 0 {
		t.Fatalf("price %v, want %v", price, want)
	}
}

func TestFetchErrors(t *testing.T) {
	var hits int
	srv := cmcServer(t, "0.05", &hits)
	f := newTestFeeder(t, srv.URL)
	f.cfg.APIKey = "wrong"
	if _, err := f.fetch(context.Background()); err == nil {
		t.Fatal("no error for a rejected API key")
	}
	f.cfg.APIKey = testAPIKey
	f.cfg.CoinID = 1
	if _, err := f.fetch(context.Background()); err == nil {
		t.Fatal("no error for a missing coin")
	}
	for _, bad := range []string{"null", "0", "-1", `"abc"`} {
		g := newTestFeeder(t, cmcServer(t, bad, &hits).URL)
		if _, err := g.fetch(context.Background()); err == nil {
			t.Errorf("no error for price %s", bad)
		}
	}
}

func TestParseUsdE18(t *testing.T) {
	for in, want := range map[string]string{
		"1":                     "1000000000000000000",
		"0.0585276287271212":    "58527628727121200",
		"5.85e-2":               "58500000000000000",
		"0.0000000000000000019": "1",
	} {
		got, err := parseUsdE18(in)
		if err != nil || got.String() != want {
			t.Errorf("parseUsdE18(%s) = %v, %v; want %s", in, got, err, want)
		}
	}
}

func TestRoundPushesSignedQuote(t *testing.T) {
	var hits int
	f := newTestFeeder(t, cmcServer(t, "0.0585276287271212", &hits).URL)
	c := newTestChain(f)
	if wait := f.round(context.Background(), c); wait != waitDelay {
		t.Fatalf("wait %v, want %v", wait, waitDelay)
	}
	if len(c.sent) != 1 {
		t.Fatalf("%d transactions sent, want 1", len(c.sent))
	}
	tx := c.sent[0]
	if *tx.To() != compliance.ContractAddress || tx.Nonce() != 7 || tx.Value().Sign() != 0 {
		t.Fatalf("bad transaction: to %v nonce %d value %v", tx.To(), tx.Nonce(), tx.Value())
	}
	if from, _ := types.Sender(types.LatestSignerForChainID(testChainID), tx); from != f.addr {
		t.Fatalf("sent from %v, want the oracle %v", from, f.addr)
	}
	price := big.NewInt(58_527_628_727_121_200)
	asOf := c.head.Time
	sig, _ := compliance.SignPrice(f.cfg.Key, testChainID, price, asOf)
	if want := compliance.SetPriceFromOracleInput(price, asOf, sig); string(tx.Data()) != string(want) {
		t.Fatalf("calldata\n got %x\nwant %x", tx.Data(), want)
	}
	pub, err := crypto.SigToPub(compliance.PriceDigest(testChainID, price, asOf).Bytes(), append(sig[:64:64], sig[64]-27))
	if err != nil || crypto.PubkeyToAddress(*pub) != f.addr {
		t.Fatalf("signature does not recover to the oracle: %v", err)
	}
}

func TestRoundSkipsLargeMove(t *testing.T) {
	var hits int
	f := newTestFeeder(t, cmcServer(t, "0.0479", &hits).URL) // more than 20% below $0.06
	c := newTestChain(f)
	if wait := f.round(context.Background(), c); wait != f.cfg.Interval {
		t.Fatalf("wait %v, want the interval", wait)
	}
	if len(c.sent) != 0 || hits != 1 {
		t.Fatalf("sent %d transactions after %d requests, want 0 after 1", len(c.sent), hits)
	}

	g := newTestFeeder(t, cmcServer(t, "0.072", &hits).URL) // exactly +20% is allowed
	c = newTestChain(g)
	g.round(context.Background(), c)
	if len(c.sent) != 1 {
		t.Fatal("+20% was not pushed")
	}
}

func TestRoundFirstPriceHasNoCap(t *testing.T) {
	var hits int
	f := newTestFeeder(t, cmcServer(t, "0.0585", &hits).URL)
	c := newTestChain(f)
	c.params.PriceUsdE18 = new(uint256.Int)
	c.params.PriceAsOf = 0
	f.round(context.Background(), c)
	if len(c.sent) != 1 {
		t.Fatal("first price was not pushed")
	}
}

func TestRoundWaits(t *testing.T) {
	var hits int
	f := newTestFeeder(t, cmcServer(t, "0.06", &hits).URL)

	// not due: wait for the rest of the hour, without asking CoinMarketCap
	c := newTestChain(f)
	c.head.Time = c.params.PriceAsOf + 3000
	if wait := f.round(context.Background(), c); wait != 605*time.Second {
		t.Fatalf("wait %v, want 605s", wait)
	}
	// fork not active
	c = newTestChain(f)
	c.installed = false
	if wait := f.round(context.Background(), c); wait != waitDelay {
		t.Fatalf("wait %v, want %v", wait, waitDelay)
	}
	// another key is the oracle
	c = newTestChain(f)
	c.params.Oracle = common.Address{1}
	if wait := f.round(context.Background(), c); wait != f.cfg.Interval {
		t.Fatalf("wait %v, want the interval", wait)
	}
	// the node is still syncing
	c = newTestChain(f)
	c.syncing = true
	if wait := f.round(context.Background(), c); wait != waitDelay {
		t.Fatalf("wait %v, want %v", wait, waitDelay)
	}
	// an earlier push is still pending
	c = newTestChain(f)
	c.pending = c.nonce + 1
	if wait := f.round(context.Background(), c); wait != waitDelay {
		t.Fatalf("wait %v, want %v", wait, waitDelay)
	}
	if hits != 0 || len(c.sent) != 0 {
		t.Fatalf("%d requests and %d transactions, want none", hits, len(c.sent))
	}
}

func TestRoundCoinMarketCapDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"status":{"error_code":1008,"error_message":"rate limit"}}`)
	}))
	defer srv.Close()
	f := newTestFeeder(t, srv.URL)
	c := newTestChain(f)
	if wait := f.round(context.Background(), c); wait != retryDelay {
		t.Fatalf("wait %v, want %v", wait, retryDelay)
	}
	if len(c.sent) != 0 {
		t.Fatal("pushed without a price")
	}
}

func TestNewFeederChecksConfig(t *testing.T) {
	key, _ := crypto.GenerateKey()
	if _, err := newFeeder(Config{Key: key, APIKey: "k", Interval: 59 * time.Minute}); err == nil {
		t.Error("accepted an interval under one hour")
	}
	if _, err := newFeeder(Config{Key: key}); err == nil {
		t.Error("accepted no API key")
	}
	if _, err := newFeeder(Config{APIKey: "k"}); err == nil {
		t.Error("accepted no key")
	}
	f, err := newFeeder(Config{Key: key, APIKey: "k"})
	if err != nil || f.cfg.Interval != time.Hour || f.cfg.CoinID != DefaultCoinID || f.cfg.URL != DefaultURL {
		t.Errorf("defaults not applied: %+v, %v", f.cfg, err)
	}
}
