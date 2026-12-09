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

// Package oracle feeds the SEP/USD price to the ComplianceHold contract. One
// node, the one holding the oracle key, runs it: about once an hour it reads
// the price from CoinMarketCap, signs it with the oracle key and sends it to
// the contract in a setPriceFromOracle transaction.
package oracle

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/compliance"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	// DefaultURL is the CoinMarketCap API.
	DefaultURL = "https://pro-api.coinmarketcap.com"
	// DefaultCoinID is Smart Energy Pay (SEP) on CoinMarketCap.
	DefaultCoinID = 34239
	// DefaultInterval is how often the price is pushed. The contract accepts at
	// most one oracle quote per hour.
	DefaultInterval = time.Hour

	waitDelay      = time.Minute     // fork not active yet, or a push in flight
	retryDelay     = 5 * time.Minute // CoinMarketCap or the transaction failed
	requestTimeout = 30 * time.Second
	roundTimeout   = 2 * time.Minute
	maxBody        = 1 << 20
)

var e18 = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// Config is the price oracle configuration.
type Config struct {
	Key      *ecdsa.PrivateKey // oracle key, the contract's oracle address
	APIKey   string            // CoinMarketCap API key
	CoinID   uint64            // CoinMarketCap id of SEP
	URL      string            // CoinMarketCap API base URL
	Interval time.Duration     // time between two pushes, at least one hour
}

// chain is what the feeder needs from the node.
type chain interface {
	ChainID(ctx context.Context) (*big.Int, error)
	SyncProgress(ctx context.Context) (*ethereum.SyncProgress, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	CodeAt(ctx context.Context, account common.Address, number *big.Int) ([]byte, error)
	NonceAt(ctx context.Context, account common.Address, number *big.Int) (uint64, error)
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) error
	ComplianceParams(ctx context.Context, number *big.Int) (*compliance.Params, error)
}

// rpcChain talks to the node over its in-process RPC.
type rpcChain struct {
	*ethclient.Client
	rpc *rpc.Client
}

func (c *rpcChain) ComplianceParams(ctx context.Context, number *big.Int) (*compliance.Params, error) {
	var p compliance.Params
	if err := c.rpc.CallContext(ctx, &p, "compliance_params", hexutil.EncodeBig(number)); err != nil {
		return nil, err
	}
	return &p, nil
}

// Feeder pushes the SEP price to the ComplianceHold contract.
type Feeder struct {
	cfg      Config
	addr     common.Address
	http     *http.Client
	newChain func() chain

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New registers the price oracle with the node.
func New(stack *node.Node, cfg Config) error {
	f, err := newFeeder(cfg)
	if err != nil {
		return err
	}
	f.newChain = func() chain {
		c := stack.Attach()
		return &rpcChain{Client: ethclient.NewClient(c), rpc: c}
	}
	stack.RegisterLifecycle(f)
	return nil
}

func newFeeder(cfg Config) (*Feeder, error) {
	if cfg.Key == nil {
		return nil, errors.New("no oracle key")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("no CoinMarketCap API key")
	}
	if cfg.URL == "" {
		cfg.URL = DefaultURL
	}
	if cfg.CoinID == 0 {
		cfg.CoinID = DefaultCoinID
	}
	if cfg.Interval == 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.Interval < compliance.MinPriceInterval*time.Second {
		return nil, fmt.Errorf("interval %v is shorter than the contract's minimum of %v", cfg.Interval, compliance.MinPriceInterval*time.Second)
	}
	return &Feeder{
		cfg:  cfg,
		addr: crypto.PubkeyToAddress(cfg.Key.PublicKey),
		http: &http.Client{Timeout: requestTimeout},
	}, nil
}

// Start implements node.Lifecycle.
func (f *Feeder) Start() error {
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.wg.Add(1)
	go f.loop()
	return nil
}

// Stop implements node.Lifecycle.
func (f *Feeder) Stop() error {
	f.cancel()
	f.wg.Wait()
	return nil
}

func (f *Feeder) loop() {
	defer f.wg.Done()

	c := f.newChain()
	log.Info("Compliance price oracle started", "oracle", f.addr, "coin", f.cfg.CoinID, "interval", f.cfg.Interval)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-timer.C:
		}
		ctx, cancel := context.WithTimeout(f.ctx, roundTimeout)
		wait := f.round(ctx, c)
		cancel()
		timer.Reset(wait)
	}
}

// round pushes the price if one is due, and returns how long to wait before
// the next round.
func (f *Feeder) round(ctx context.Context, c chain) time.Duration {
	// A syncing node has an old head and old state: wait until it is done.
	if progress, err := c.SyncProgress(ctx); err != nil || progress != nil {
		log.Debug("Price oracle: waiting for the node to sync", "err", err)
		return waitDelay
	}
	head, err := c.HeaderByNumber(ctx, nil)
	if err != nil {
		log.Warn("Price oracle: cannot read the chain head", "err", err)
		return waitDelay
	}
	code, err := c.CodeAt(ctx, compliance.ContractAddress, head.Number)
	if err != nil {
		log.Warn("Price oracle: cannot read the ComplianceHold contract", "err", err)
		return waitDelay
	}
	if len(code) == 0 {
		log.Debug("Price oracle: ComplianceHold is not installed yet", "number", head.Number)
		return waitDelay
	}
	p, err := c.ComplianceParams(ctx, head.Number)
	if err != nil {
		log.Warn("Price oracle: cannot read the compliance parameters", "err", err)
		return waitDelay
	}
	if p.Oracle != f.addr {
		log.Warn("Price oracle: this key is not the contract's oracle; nothing pushed", "key", f.addr, "oracle", p.Oracle)
		return f.cfg.Interval
	}
	// The contract takes quotes at least an hour apart, by their asOf.
	if due := p.PriceAsOf + uint64(f.cfg.Interval/time.Second); head.Time < due {
		return time.Duration(due-head.Time)*time.Second + 5*time.Second
	}
	nonce, err := c.NonceAt(ctx, f.addr, nil)
	if err != nil {
		log.Warn("Price oracle: cannot read the oracle nonce", "err", err)
		return waitDelay
	}
	pending, err := c.PendingNonceAt(ctx, f.addr)
	if err != nil {
		log.Warn("Price oracle: cannot read the oracle nonce", "err", err)
		return waitDelay
	}
	if pending > nonce {
		log.Warn("Price oracle: an earlier price transaction is still pending", "nonce", nonce, "pending", pending)
		return waitDelay
	}
	price, err := f.fetch(ctx)
	if err != nil {
		log.Warn("Price oracle: CoinMarketCap request failed", "err", err)
		return retryDelay
	}
	current := new(big.Int)
	if p.PriceUsdE18 != nil {
		current = p.PriceUsdE18.ToBig()
	}
	if !compliance.PriceWithinCap(current, price) {
		log.Warn("Price oracle: SEP price moved more than 20%; not pushed. Officers can set it with setPrice",
			"chain", formatUsd(current), "market", formatUsd(price))
		return f.cfg.Interval
	}
	tx, err := f.push(ctx, c, price, head.Time, nonce)
	if err != nil {
		log.Warn("Price oracle: sending the price failed", "usd", formatUsd(price), "err", err)
		return retryDelay
	}
	log.Info("Price oracle: pushed the SEP price", "usd", formatUsd(price), "asOf", head.Time, "tx", tx.Hash())
	return waitDelay
}

// push signs the quote and sends it in a transaction from the oracle account.
// asOf is the head's timestamp: the block that includes the transaction is
// later, and the contract rejects quotes from the future.
func (f *Feeder) push(ctx context.Context, c chain, price *big.Int, asOf, nonce uint64) (*types.Transaction, error) {
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	sig, err := compliance.SignPrice(f.cfg.Key, chainID, price, asOf)
	if err != nil {
		return nil, err
	}
	input := compliance.SetPriceFromOracleInput(price, asOf, sig)
	gasPrice, err := c.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}
	to := compliance.ContractAddress
	gas, err := c.EstimateGas(ctx, ethereum.CallMsg{From: f.addr, To: &to, GasPrice: gasPrice, Data: input})
	if err != nil {
		return nil, fmt.Errorf("estimate gas: %w", err)
	}
	tx, err := types.SignNewTx(f.cfg.Key, types.LatestSignerForChainID(chainID), &types.LegacyTx{
		Nonce:    nonce,
		GasPrice: gasPrice,
		Gas:      gas + gas/5,
		To:       &to,
		Data:     input,
	})
	if err != nil {
		return nil, err
	}
	if err := c.SendTransaction(ctx, tx); err != nil {
		return nil, err
	}
	return tx, nil
}

type cmcResponse struct {
	Status struct {
		ErrorCode    int    `json:"error_code"`
		ErrorMessage string `json:"error_message"`
	} `json:"status"`
	Data map[string]struct {
		Quote map[string]struct {
			Price json.Number `json:"price"`
		} `json:"quote"`
	} `json:"data"`
}

// fetch returns the SEP price in USD x 1e18 from CoinMarketCap.
func (f *Feeder) fetch(ctx context.Context) (*big.Int, error) {
	id := strconv.FormatUint(f.cfg.CoinID, 10)
	url := strings.TrimRight(f.cfg.URL, "/") + "/v2/cryptocurrency/quotes/latest?convert=USD&id=" + id
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-CMC_PRO_API_KEY", f.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	var r cmcResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("HTTP %d: %v", resp.StatusCode, err)
	}
	if r.Status.ErrorCode != 0 {
		return nil, fmt.Errorf("error %d: %s", r.Status.ErrorCode, r.Status.ErrorMessage)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	quote, ok := r.Data[id].Quote["USD"]
	if !ok {
		return nil, fmt.Errorf("no USD quote for coin %s", id)
	}
	return parseUsdE18(quote.Price.String())
}

// parseUsdE18 converts a decimal USD price to USD x 1e18, rounding down.
func parseUsdE18(s string) (*big.Int, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid price %q", s)
	}
	r.Mul(r, new(big.Rat).SetInt(e18))
	v := new(big.Int).Quo(r.Num(), r.Denom())
	if v.Sign() <= 0 {
		return nil, fmt.Errorf("price %q is not positive", s)
	}
	return v, nil
}

func formatUsd(v *big.Int) string {
	return new(big.Rat).SetFrac(v, e18).FloatString(8)
}
