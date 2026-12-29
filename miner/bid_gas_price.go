// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.

package miner

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

var (
	errBidBlockAverageGasPriceTooLow = errors.New("BidBlock average gas price too low")
	errBidBlockGasFeeOverclaimed     = errors.New("BidBlock gasFee exceeds what the block pays")
)

// maxBidBlockGasFee returns the most the user txs can credit to SystemAddress
// without executing them: every tx uses its full gas limit, and direct transfers
// to SystemAddress succeed. Transfers made by contract code are not counted.
func maxBidBlockGasFee(config *params.ChainConfig, header *types.Header, userTxs types.Transactions) (*big.Int, error) {
	total := new(big.Int)
	for i, tx := range userTxs {
		tip, err := tx.EffectiveGasTip(header.BaseFee)
		if err != nil {
			return nil, fmt.Errorf("invalid gas price of tx at index %d: %w", i, err)
		}
		total.Add(total, tip.Mul(tip, new(big.Int).SetUint64(tx.Gas())))

		if tx.Type() == types.BlobTxType {
			if header.ExcessBlobGas == nil {
				return nil, fmt.Errorf("blob tx at index %d but header has no excessBlobGas", i)
			}
			blobFee := eip4844.CalcBlobFee(config, header)
			total.Add(total, new(big.Int).Mul(blobFee, new(big.Int).SetUint64(tx.BlobGas())))
		}
		if to := tx.To(); to != nil && *to == consensus.SystemAddress {
			total.Add(total, tx.Value())
		}
	}
	return total, nil
}

// checkBidBlockGasFee returns an error if the declared fee exceeds limit.
// Declaring less only harms the builder's own ranking and is allowed.
func checkBidBlockGasFee(gasFee, limit *big.Int) error {
	if gasFee.Cmp(limit) > 0 {
		return fmt.Errorf("%w, declared:%v, max:%v", errBidBlockGasFeeOverclaimed, gasFee, limit)
	}
	return nil
}

func validateBidBlockAverageGasPrice(
	gasFee *big.Int,
	receipts types.Receipts,
	systemTxStart int,
	minGasPrice *big.Int,
) (*big.Int, uint64, error) {
	gasUsed := calcNonSystemGasUsed(receipts[:systemTxStart])
	if gasUsed == 0 {
		return nil, 0, nil
	}
	avgGasPrice := new(big.Int).Div(new(big.Int).Set(gasFee), new(big.Int).SetUint64(gasUsed))
	if avgGasPrice.Cmp(minGasPrice) < 0 {
		return avgGasPrice, gasUsed, fmt.Errorf("%w, avg:%v, min:%v", errBidBlockAverageGasPriceTooLow, avgGasPrice, minGasPrice)
	}
	return avgGasPrice, gasUsed, nil
}

func calcNonSystemGasUsed(
	receipts types.Receipts,
) uint64 {
	gasUsed := uint64(0)
	for _, receipt := range receipts {
		gasUsed += receipt.GasUsed
	}
	return gasUsed
}
