package stcons

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

func TestValidatorHeap(t *testing.T) {
	testCases := []struct {
		description string
		k           int64
		validators  []ValidatorItem
		expected    []common.Address
	}{
		{
			description: "normal case",
			k:           2,
			validators: []ValidatorItem{
				{
					address:     common.HexToAddress("0x1"),
					votingPower: new(big.Int).Mul(big.NewInt(300), big.NewInt(1e10)),
					voteAddress: []byte("0x1"),
				},
				{
					address:     common.HexToAddress("0x2"),
					votingPower: new(big.Int).Mul(big.NewInt(200), big.NewInt(1e10)),
					voteAddress: []byte("0x2"),
				},
				{
					address:     common.HexToAddress("0x3"),
					votingPower: new(big.Int).Mul(big.NewInt(100), big.NewInt(1e10)),
					voteAddress: []byte("0x3"),
				},
			},
			expected: []common.Address{
				common.HexToAddress("0x1"),
				common.HexToAddress("0x2"),
			},
		},
		{
			description: "same voting power",
			k:           2,
			validators: []ValidatorItem{
				{
					address:     common.HexToAddress("0x1"),
					votingPower: new(big.Int).Mul(big.NewInt(300), big.NewInt(1e10)),
					voteAddress: []byte("0x1"),
				},
				{
					address:     common.HexToAddress("0x2"),
					votingPower: new(big.Int).Mul(big.NewInt(100), big.NewInt(1e10)),
					voteAddress: []byte("0x2"),
				},
				{
					address:     common.HexToAddress("0x3"),
					votingPower: new(big.Int).Mul(big.NewInt(100), big.NewInt(1e10)),
					voteAddress: []byte("0x3"),
				},
			},
			expected: []common.Address{
				common.HexToAddress("0x1"),
				common.HexToAddress("0x2"),
			},
		},
		{
			description: "zero voting power and k > len(validators)",
			k:           5,
			validators: []ValidatorItem{
				{
					address:     common.HexToAddress("0x1"),
					votingPower: new(big.Int).Mul(big.NewInt(300), big.NewInt(1e10)),
					voteAddress: []byte("0x1"),
				},
				{
					address:     common.HexToAddress("0x2"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x2"),
				},
				{
					address:     common.HexToAddress("0x3"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x3"),
				},
				{
					address:     common.HexToAddress("0x4"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x4"),
				},
			},
			expected: []common.Address{
				common.HexToAddress("0x1"),
			},
		},
		{
			description: "zero voting power and k < len(validators)",
			k:           2,
			validators: []ValidatorItem{
				{
					address:     common.HexToAddress("0x1"),
					votingPower: new(big.Int).Mul(big.NewInt(300), big.NewInt(1e10)),
					voteAddress: []byte("0x1"),
				},
				{
					address:     common.HexToAddress("0x2"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x2"),
				},
				{
					address:     common.HexToAddress("0x3"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x3"),
				},
				{
					address:     common.HexToAddress("0x4"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x4"),
				},
			},
			expected: []common.Address{
				common.HexToAddress("0x1"),
			},
		},
		{
			description: "all zero voting power",
			k:           2,
			validators: []ValidatorItem{
				{
					address:     common.HexToAddress("0x1"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x1"),
				},
				{
					address:     common.HexToAddress("0x2"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x2"),
				},
				{
					address:     common.HexToAddress("0x3"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x3"),
				},
				{
					address:     common.HexToAddress("0x4"),
					votingPower: big.NewInt(0),
					voteAddress: []byte("0x4"),
				},
			},
			expected: []common.Address{},
		},
	}
	for _, tc := range testCases {
		eligibleValidators, _, _ := getTopValidatorsByVotingPower(tc.validators, big.NewInt(tc.k))

		// check
		if len(eligibleValidators) != len(tc.expected) {
			t.Errorf("expected %d, got %d", len(tc.expected), len(eligibleValidators))
		}
		for i := 0; i < len(tc.expected); i++ {
			if eligibleValidators[i] != tc.expected[i] {
				t.Errorf("expected %s, got %s", tc.expected[i].Hex(), eligibleValidators[i].Hex())
			}
		}
	}
}

func TestMergeElectedWithGenesis(t *testing.T) {
	g1 := common.HexToAddress("0xaaa1")
	g2 := common.HexToAddress("0xaaa2")
	e1 := common.HexToAddress("0xbbb1")
	e2 := common.HexToAddress("0xbbb2")

	var g1Vote, g2Vote types.BLSPublicKey
	g1Vote[0] = 0x11
	g2Vote[0] = 0x22
	genesisVotes := map[common.Address]types.BLSPublicKey{
		g1: g1Vote,
		g2: g2Vote,
	}
	genesis := []common.Address{g1, g2}

	t.Run("empty elected keeps genesis", func(t *testing.T) {
		addrs, powers, votes := mergeElectedWithGenesis(nil, nil, nil, genesis, genesisVotes)
		if len(addrs) != 2 || addrs[0] != g1 || addrs[1] != g2 {
			t.Fatalf("unexpected addrs: %v", addrs)
		}
		if powers[0] != genesisValidatorVotingPower || powers[1] != genesisValidatorVotingPower {
			t.Fatalf("unexpected powers: %v", powers)
		}
		if !bytes.Equal(votes[0], g1Vote[:]) || !bytes.Equal(votes[1], g2Vote[:]) {
			t.Fatalf("unexpected votes")
		}
	})

	t.Run("union genesis and elected", func(t *testing.T) {
		elected := []common.Address{e1, e2}
		powers := []uint64{100, 50}
		voteAddrs := [][]byte{{0x31}, {0x32}}
		addrs, outPowers, outVotes := mergeElectedWithGenesis(elected, powers, voteAddrs, genesis, genesisVotes)
		if len(addrs) != 4 {
			t.Fatalf("expected 4 validators, got %d: %v", len(addrs), addrs)
		}
		if addrs[0] != g1 || addrs[1] != g2 || addrs[2] != e1 || addrs[3] != e2 {
			t.Fatalf("unexpected order: %v", addrs)
		}
		if outPowers[2] != 100 || outPowers[3] != 50 {
			t.Fatalf("unexpected elected powers: %v", outPowers)
		}
		if !bytes.Equal(outVotes[2], []byte{0x31}) {
			t.Fatalf("unexpected elected vote")
		}
	})

	t.Run("genesis already in elected keeps elected power", func(t *testing.T) {
		elected := []common.Address{g1, e1}
		powers := []uint64{999, 10}
		voteAddrs := [][]byte{{0xaa}, {0xbb}}
		addrs, outPowers, outVotes := mergeElectedWithGenesis(elected, powers, voteAddrs, genesis, genesisVotes)
		if len(addrs) != 3 {
			t.Fatalf("expected 3 validators, got %d: %v", len(addrs), addrs)
		}
		if addrs[0] != g1 || addrs[1] != g2 || addrs[2] != e1 {
			t.Fatalf("unexpected order: %v", addrs)
		}
		if outPowers[0] != 999 {
			t.Fatalf("expected genesis validator to keep elected power, got %d", outPowers[0])
		}
		if !bytes.Equal(outVotes[0], []byte{0xaa}) {
			t.Fatalf("expected genesis validator to keep elected vote")
		}
		if outPowers[1] != genesisValidatorVotingPower {
			t.Fatalf("expected default power for g2, got %d", outPowers[1])
		}
	})

	t.Run("empty genesis returns elected unchanged", func(t *testing.T) {
		elected := []common.Address{e1}
		powers := []uint64{7}
		voteAddrs := [][]byte{{0x01}}
		addrs, outPowers, outVotes := mergeElectedWithGenesis(elected, powers, voteAddrs, nil, nil)
		if len(addrs) != 1 || addrs[0] != e1 || outPowers[0] != 7 || !bytes.Equal(outVotes[0], []byte{0x01}) {
			t.Fatalf("elected set should be unchanged")
		}
	})
}

// The validators of the built-in networks must be readable, or block 1 cannot
// be produced.
func TestBuiltinNetworkValidators(t *testing.T) {
	for _, tt := range []struct {
		genesis *core.Genesis
		count   int
	}{
		{core.DefaultSTCGenesisBlock(), 5},
		{core.DefaultStcTestnetGenesisBlock(), 1},
	} {
		header := tt.genesis.ToBlock().Header()
		vals, _, err := parseValidators(header, tt.genesis.Config, defaultEpochLength)
		if err != nil || len(vals) != tt.count {
			t.Errorf("chain %v: got %d validators, want %d, err %v", tt.genesis.Config.ChainID, len(vals), tt.count, err)
		}
		if turn, err := parseTurnLength(header, tt.genesis.Config, defaultEpochLength); err != nil || turn == nil || *turn != 1 {
			t.Errorf("chain %v: got turn length %v, want 1, err %v", tt.genesis.Config.ChainID, turn, err)
		}
	}
}

// From the audit fix fork on, a genesis validator that the contracts removed or
// jailed must stay out of the validator set, and one that never registered in
// StakeHub must stay in. Before the fork all of them stay in.
func TestRemovedGenesisValidatorStaysOut(t *testing.T) {
	var (
		jailed       = common.HexToAddress("0xaaa1")
		unregistered = common.HexToAddress("0xaaa2")
		elected      = common.HexToAddress("0xaaa3")
		outsider     = common.HexToAddress("0xbbb1")
		unelected    = common.HexToAddress("0xaaa4")
		moved        = common.HexToAddress("0xaaa5") // registered, now has another consensus address
	)
	before, fork := big.NewInt(99), big.NewInt(100)
	newEngine := func(genesis ...common.Address) *Stcons {
		p := &Stcons{chainConfig: &params.ChainConfig{AuditFixBlock: fork}, genesisVals: genesis, genesisVoteKeys: make(map[common.Address]types.BLSPublicKey)}
		for i, g := range genesis {
			p.genesisVoteKeys[g] = types.BLSPublicKey{byte(i + 1)}
		}
		p.genesisValsOnce.Do(func() {}) // already loaded
		return p
	}
	item := func(addr common.Address, power int64) ValidatorItem {
		return ValidatorItem{address: addr, votingPower: new(big.Int).Mul(big.NewInt(power), big.NewInt(1e10)), voteAddress: []byte{0xff}}
	}
	elect := func(p *Stcons, number *big.Int, limit int64, items ...ValidatorItem) []common.Address {
		genesis, err := p.genesisValidatorsToKeep(number, func(addr common.Address) (bool, error) {
			return addr == moved || slices.ContainsFunc(items, func(item ValidatorItem) bool { return item.address == addr }), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		addrs, powers, votes := getTopValidatorsByVotingPower(items, big.NewInt(limit))
		addrs, powers, votes = mergeElectedWithGenesis(addrs, powers, votes, genesis, p.genesisVoteKeys)
		if len(powers) != len(addrs) || len(votes) != len(addrs) {
			t.Fatalf("lengths differ: %d validators, %d powers, %d votes", len(addrs), len(powers), len(votes))
		}
		return addrs
	}

	t.Run("election", func(t *testing.T) {
		p := newEngine(jailed, unregistered, elected, unelected)
		got := elect(p, fork, 2, item(jailed, 0), item(elected, 90), item(outsider, 100), item(unelected, 10))
		if want := []common.Address{unregistered, outsider, elected}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("election after a changed consensus address", func(t *testing.T) {
		p := newEngine(moved, unregistered, elected)
		got := elect(p, fork, 45, item(outsider, 0), item(elected, 90))
		if want := []common.Address{unregistered, elected}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("election with a failed lookup", func(t *testing.T) {
		wantErr := errors.New("lookup failed")
		fail := func(common.Address) (bool, error) { return false, wantErr }
		if _, err := newEngine(elected).genesisValidatorsToKeep(fork, fail); !errors.Is(err, wantErr) {
			t.Errorf("got error %v, want %v", err, wantErr)
		}
	})
	t.Run("election with nobody registered", func(t *testing.T) {
		p := newEngine(jailed, unregistered)
		if got := elect(p, fork, 45); !slices.Equal(got, p.genesisVals) {
			t.Errorf("got %v, want %v", got, p.genesisVals)
		}
	})
	t.Run("election with everyone jailed", func(t *testing.T) {
		// updateValidatorSet then leaves the contract's set as it is.
		if got := elect(newEngine(jailed), fork, 45, item(jailed, 0)); len(got) != 0 {
			t.Errorf("got %v, want none", got)
		}
	})
	t.Run("epoch set", func(t *testing.T) {
		p := newEngine(jailed, elected)
		votes := map[common.Address]*types.BLSPublicKey{elected: {0xee}}
		got, gotVotes := p.unionGenesisValidators(fork, []common.Address{elected}, votes)
		if !slices.Equal(got, []common.Address{elected}) || len(gotVotes) != 1 || *gotVotes[elected] != *votes[elected] {
			t.Errorf("got %v with votes %v, want only %v", got, gotVotes, elected)
		}
	})
	t.Run("epoch set of an empty contract", func(t *testing.T) {
		p := newEngine(elected, jailed)
		got, votes := p.unionGenesisValidators(fork, nil, nil)
		if !slices.Equal(got, p.genesisVals) || *votes[elected] != p.genesisVoteKeys[elected] || *votes[jailed] != p.genesisVoteKeys[jailed] {
			t.Errorf("got %v with votes %v, want the genesis validators", got, votes)
		}
		got[0] = common.Address{}
		if p.genesisVals[0] != elected {
			t.Error("result shares memory with the cached genesis validators")
		}
	})
	t.Run("before the fork", func(t *testing.T) {
		p := newEngine(jailed, elected)
		if got := elect(p, before, 2, item(jailed, 0), item(elected, 90), item(outsider, 100)); !slices.Equal(got, []common.Address{jailed, elected, outsider}) {
			t.Errorf("election: got %v, want every genesis validator in the set", got)
		}
		got, votes := p.unionGenesisValidators(before, []common.Address{elected}, map[common.Address]*types.BLSPublicKey{elected: {0xee}})
		if !slices.Equal(got, []common.Address{elected, jailed}) || *votes[jailed] != p.genesisVoteKeys[jailed] {
			t.Errorf("epoch set: got %v, want every genesis validator in the set", got)
		}
	})
}
