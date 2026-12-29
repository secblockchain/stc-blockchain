package stcons

import (
	"crypto/ecdsa"
	"maps"
	"math/big"
	"math/rand"
	"testing"

	"github.com/bits-and-blooms/bitset"

	"github.com/ethereum/go-ethereum/common"
	cmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

// rewardTestChain is an in-memory header chain that counts header reads.
type rewardTestChain struct {
	consensus.ChainHeaderReader
	byHash  map[common.Hash]*types.Header
	headers []*types.Header
	reads   int
}

func (c *rewardTestChain) Config() *params.ChainConfig { return params.StconsTestChainConfig }
func (c *rewardTestChain) GetHeaderByHash(hash common.Hash) *types.Header {
	c.reads++
	return c.byHash[hash]
}
func (c *rewardTestChain) GetHeader(hash common.Hash, _ uint64) *types.Header {
	return c.GetHeaderByHash(hash)
}
func (c *rewardTestChain) GetHeaderByNumber(number uint64) *types.Header {
	return c.headers[number]
}
func (c *rewardTestChain) add(header *types.Header) {
	c.headers = append(c.headers, header)
	c.byHash[header.Hash()] = header
}

type rewardTestEpoch struct {
	validators []int // indexes of the validator keys
	turnLength uint8
}

// newRewardTestChain imports n signed blocks after genesis one by one, as a live
// node does. Most blocks carry an attestation for one of their last ancestors.
func newRewardTestChain(t *testing.T, n, epochLength uint64, epochs []rewardTestEpoch) (*rewardTestChain, *Stcons) {
	t.Helper()
	var (
		rnd     = rand.New(rand.NewSource(1))
		chainID = params.StconsTestChainConfig.ChainID
		keys    []*ecdsa.PrivateKey
		addrs   []common.Address
		byAddr  = make(map[common.Address]*ecdsa.PrivateKey)
	)
	for i := int64(1); i <= 12; i++ {
		key, err := crypto.ToECDSA(common.BigToHash(big.NewInt(i)).Bytes())
		if err != nil {
			t.Fatal(err)
		}
		addr := crypto.PubkeyToAddress(key.PublicKey)
		keys, addrs = append(keys, key), append(addrs, addr)
		byAddr[addr] = keys[i-1]
	}
	epochExtra := func(number uint64) []byte {
		epoch := epochs[int(number/epochLength)%len(epochs)]
		extra := append(make([]byte, extraVanity), byte(len(epoch.validators)))
		for _, v := range epoch.validators {
			extra = append(extra, addrs[v][:]...)
			extra = append(extra, make([]byte, types.BLSPublicKeyLength)...)
		}
		return append(extra, epoch.turnLength)
	}

	chain := &rewardTestChain{byHash: make(map[common.Hash]*types.Header)}
	genesis := &types.Header{Number: new(big.Int), Difficulty: common.Big1, Extra: append(epochExtra(0), make([]byte, extraSeal)...)}
	chain.add(genesis)
	p := New(params.StconsTestChainConfig, rawdb.NewMemoryDatabase(), nil, genesis.Hash())
	snap, err := p.snapshot(chain, 0, genesis.Hash(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap = snap.copy()
	snap.EpochLength = epochLength
	p.recentSnaps.Add(snap.Hash, snap)

	for number := uint64(1); number <= n; number++ {
		extra := make([]byte, extraVanity)
		if number%epochLength == 0 {
			extra = epochExtra(number)
		}
		// Vote for the parent, or up to two blocks further back.
		target := int64(number) - 1 - max(0, int64(rnd.Intn(6))-3)
		if target >= 1 && rnd.Intn(10) != 0 {
			targetHeader := chain.headers[target]
			voters, err := p.snapshot(chain, uint64(target)-1, targetHeader.ParentHash, nil)
			if err != nil {
				t.Fatal(err)
			}
			attestation, err := rlp.EncodeToBytes(&types.VoteAttestation{
				// One bit too many at times: such an attestation is ignored.
				VoteAddressSet: types.ValidatorsBitSet(rnd.Intn(1 << (len(voters.Validators) + rnd.Intn(2)))),
				Data: &types.VoteData{
					SourceNumber: uint64(target) - 1, SourceHash: targetHeader.ParentHash,
					TargetNumber: uint64(target), TargetHash: targetHeader.Hash(),
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			extra = append(extra, attestation...)
		}
		parent := chain.headers[number-1]
		header := &types.Header{
			ParentHash: parent.Hash(),
			Number:     new(big.Int).SetUint64(number),
			Coinbase:   snap.inturnValidator(),
			Difficulty: diffInTurn,
			Extra:      append(extra, make([]byte, extraSeal)...),
		}
		sig, err := crypto.Sign(types.SealHash(header, chainID).Bytes(), byAddr[header.Coinbase])
		if err != nil {
			t.Fatal(err)
		}
		copy(header.Extra[len(header.Extra)-extraSeal:], sig)
		chain.add(header)
		if snap, err = p.snapshot(chain, number, header.Hash(), nil); err != nil {
			t.Fatalf("block %d: %v", number, err)
		}
	}
	return chain, p
}

// referenceRewardWeights is the original algorithm: it requests the exact snapshot
// for every block. finalityRewardWeights must match it, or nodes would fork.
func referenceRewardWeights(t *testing.T, p *Stcons, chain *rewardTestChain, header *types.Header, interval uint64) map[common.Address]uint64 {
	t.Helper()
	weights := make(map[common.Address]uint64)
	head, current := header, header.Number.Uint64()
	for height := current - 1; height+interval >= current && height >= 1; height-- {
		head = chain.GetHeaderByHash(head.ParentHash)
		epochLength, err := p.epochLength(chain, head, nil)
		if err != nil {
			t.Fatal(err)
		}
		attestation, err := getVoteAttestationFromHeader(head, chain.Config(), epochLength)
		if err != nil {
			t.Fatal(err)
		}
		if attestation == nil {
			continue
		}
		target := chain.GetHeaderByHash(attestation.Data.TargetHash)
		snap, err := p.snapshot(chain, target.Number.Uint64()-1, target.ParentHash, nil)
		if err != nil {
			t.Fatal(err)
		}
		validators := snap.validators()
		votes := bitset.From([]uint64{uint64(attestation.VoteAddressSet)})
		if votes.Count() > uint(len(validators)) {
			continue
		}
		count := 0
		for i, val := range validators {
			if votes.Test(uint(i)) {
				weights[val]++
				count++
			}
		}
		if quorum := cmath.CeilDiv(len(validators)*2, 3); count > quorum {
			weights[head.Coinbase] += uint64((count - quorum) * collectAdditionalVotesRewardRatio / 100)
		}
	}
	return weights
}

func TestFinalityRewardWeightsMatchReference(t *testing.T) {
	const epochLength = 50
	chain, p := newRewardTestChain(t, 501, epochLength, []rewardTestEpoch{
		{[]int{0, 1, 2, 3, 4}, 1},
		{[]int{3, 4, 5, 6, 7, 8, 9}, 2},
		{[]int{0, 9}, 1},
		{[]int{11}, 1},
		{[]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 3},
		{[]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 3}, // unchanged set
		{[]int{5, 6, 7}, 1},
	})
	for _, interval := range []uint64{epochLength, 2 * epochLength, 30} {
		// All heights, so that the walk starts and ends everywhere in an epoch.
		for number := uint64(1); number <= 501; number++ {
			header := chain.headers[number]
			got, err := p.finalityRewardWeights(chain, header, interval)
			if err != nil {
				t.Fatalf("interval %d, block %d: %v", interval, number, err)
			}
			if want := referenceRewardWeights(t, p, chain, header, interval); !maps.Equal(got, want) {
				t.Fatalf("interval %d, block %d: got %v, want %v", interval, number, got, want)
			}
		}
	}
}

// The reward block must be computed within a slot, although its walk is much longer
// than the snapshot cache. Header reads are counted as time depends on the machine.
func TestFinalityRewardWeightsCost(t *testing.T) {
	const number = 2 * finalityRewardInterval
	chain, p := newRewardTestChain(t, number, defaultEpochLength, []rewardTestEpoch{
		{[]int{0, 1, 2, 3, 4}, 1},
		{[]int{2, 3, 4, 5, 6}, 1},
	})
	chain.reads = 0
	weights, err := p.finalityRewardWeights(chain, chain.headers[number], finalityRewardInterval)
	if err != nil {
		t.Fatal(err)
	}
	if len(weights) == 0 {
		t.Fatal("no weights")
	}
	// One per block of the walk, the rest for a few snapshot rebuilds.
	if limit := 2 * finalityRewardInterval; chain.reads > limit {
		t.Errorf("walk read %d headers, want at most %d", chain.reads, limit)
	}
}
