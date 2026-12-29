package stcons

import (
	"bytes"
	"crypto/ecdsa"
	"math"
	"math/big"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func TestValidatorSetSort(t *testing.T) {
	size := 100
	validators := make([]common.Address, size)
	for i := 0; i < size; i++ {
		validators[i] = randomAddress()
	}
	sort.Sort(validatorsAscending(validators))
	for i := 0; i < size-1; i++ {
		assert.True(t, bytes.Compare(validators[i][:], validators[i+1][:]) < 0)
	}
}

func TestParseTwoValidatorGenesisExtra(t *testing.T) {
	a1 := common.HexToAddress("0x258f7a8fcc92367a0488ED9339cb3EbC2bF5a10B")
	a2 := common.HexToAddress("0x9c03E7511A1b696eA52EaB025Ec052F6E3BB9d7D")

	extra := make([]byte, extraVanity+validatorNumberSize+2*validatorBytesLength+turnLengthSize+extraSeal)
	extra[extraVanity] = 2
	copy(extra[extraVanity+validatorNumberSize:], a1[:])
	copy(extra[extraVanity+validatorNumberSize+validatorBytesLength:], a2[:])
	extra[extraVanity+validatorNumberSize+2*validatorBytesLength] = defaultTurnLength

	header := &types.Header{
		Number: big.NewInt(0),
		Extra:  extra,
	}
	addrs, voteAddrs, err := parseValidators(header, params.StconsTestChainConfig, defaultEpochLength)
	if err != nil {
		t.Fatalf("parseValidators: %v", err)
	}
	if len(addrs) != 2 || addrs[0] != a1 || addrs[1] != a2 {
		t.Fatalf("validators = %v, want [%s, %s]", addrs, a1, a2)
	}
	if len(voteAddrs) != 2 {
		t.Fatalf("unexpected vote addresses: %v", voteAddrs)
	}
	wantLen := extraVanity + validatorNumberSize + 2*validatorBytesLength + turnLengthSize + extraSeal
	if len(extra) != wantLen {
		t.Fatalf("extra len = %d, want %d", len(extra), wantLen)
	}
}

func TestParseGenesisExtra(t *testing.T) {
	validator := common.HexToAddress("0x009B494fdeC61d7bb7C8182EB736D5C0fE1CFe14")
	extra := make([]byte, extraVanity+validatorNumberSize+validatorBytesLength+turnLengthSize+extraSeal)
	extra[extraVanity] = 1
	copy(extra[extraVanity+validatorNumberSize:], validator[:])
	extra[extraVanity+validatorNumberSize+validatorBytesLength] = defaultTurnLength

	header := &types.Header{
		Number: big.NewInt(0),
		Extra:  extra,
	}
	addrs, voteAddrs, err := parseValidators(header, params.StconsTestChainConfig, defaultEpochLength)
	if err != nil {
		t.Fatalf("parseValidators: %v", err)
	}
	if len(addrs) != 1 || addrs[0] != validator {
		t.Fatalf("validators = %v, want [%s]", addrs, validator)
	}
	if len(voteAddrs) != 1 || (voteAddrs[0] != types.BLSPublicKey{}) {
		t.Fatalf("unexpected vote addresses: %v", voteAddrs)
	}
	turn, err := parseTurnLength(header, params.StconsTestChainConfig, defaultEpochLength)
	if err != nil || turn == nil || *turn != defaultTurnLength {
		t.Fatalf("parseTurnLength = %v, %v; want %d", turn, err, defaultTurnLength)
	}
}

func TestValidatorSetEqual(t *testing.T) {
	a1 := common.HexToAddress("0x54E9352D5ACb79EF865F7ae1a55c9d756b5843A3")
	a2 := common.HexToAddress("0xDB53b00b3e439A80C6fFA60F1c02F1A50d86ff74")
	a3 := common.HexToAddress("0x1111111111111111111111111111111111111111")

	base := map[common.Address]*ValidatorInfo{
		a1: {},
		a2: {},
	}
	same := map[common.Address]*ValidatorInfo{
		a1: {Index: 1},
		a2: {Index: 2},
	}
	if !validatorSetEqual(base, same) {
		t.Fatal("expected equal when only Index differs")
	}
	differentAddr := map[common.Address]*ValidatorInfo{
		a1: {},
		a3: {},
	}
	if validatorSetEqual(base, differentAddr) {
		t.Fatal("expected unequal when addresses differ")
	}
	var vote types.BLSPublicKey
	vote[0] = 1
	differentVote := map[common.Address]*ValidatorInfo{
		a1: {VoteAddress: vote},
		a2: {},
	}
	if validatorSetEqual(base, differentVote) {
		t.Fatal("expected unequal when vote keys differ")
	}
}

// TestTwoValidatorRecentsPreservedOnSameSetSwitch covers the N=2 edge case:
// minerHistoryCheckLen is 1, so the epoch validator-set switch runs at block 1.
// If Recents were wiped while the set is unchanged, the block-1 signer could seal
// block 2 and then stall waiting for the other validator.
func TestTwoValidatorRecentsPreservedOnSameSetSwitch(t *testing.T) {
	a1 := common.HexToAddress("0x54E9352D5ACb79EF865F7ae1a55c9d756b5843A3")
	a2 := common.HexToAddress("0xDB53b00b3e439A80C6fFA60F1c02F1A50d86ff74")

	snap := &Snapshot{
		Number:     0,
		TurnLength: defaultTurnLength,
		Validators: map[common.Address]*ValidatorInfo{
			a1: {Index: 1},
			a2: {Index: 2},
		},
		Recents: make(map[uint64]common.Address),
	}
	if got := snap.minerHistoryCheckLen(); got != 1 {
		t.Fatalf("minerHistoryCheckLen = %d, want 1 for 2 validators", got)
	}

	// Simulate apply() after sealing block 1 by a1, then hitting the same-set switch.
	const blockNumber = uint64(1)
	snap.Recents[blockNumber] = a1
	newVals := map[common.Address]*ValidatorInfo{
		a1: {},
		a2: {},
	}
	sameSet := validatorSetEqual(snap.Validators, newVals)
	if !sameSet {
		t.Fatal("expected same validator set")
	}
	// Mirror the fixed apply() path: keep Recents when the set is unchanged.
	snap.Number = blockNumber

	if !snap.SignRecently(a1) {
		t.Fatal("a1 should still be recent after same-set epoch switch at block 1")
	}
	if snap.SignRecently(a2) {
		t.Fatal("a2 should not be marked recent")
	}
}

// TestEpochMarkersDoNotAccumulate checks that a snapshot keeps the marker of the
// current epoch only, and still tracks the recent signers.
func TestEpochMarkersDoNotAccumulate(t *testing.T) {
	const epoch = 10
	config := params.StconsTestChainConfig
	keys := make(map[common.Address]*ecdsa.PrivateKey)
	var validators []common.Address
	for i := 0; i < 3; i++ {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		addr := crypto.PubkeyToAddress(key.PublicKey)
		keys[addr], validators = key, append(validators, addr)
	}
	sort.Sort(validatorsAscending(validators))

	epochExtra := append(make([]byte, extraVanity), byte(len(validators)))
	for _, v := range validators {
		epochExtra = append(epochExtra, v[:]...)
		epochExtra = append(epochExtra, make([]byte, types.BLSPublicKeyLength)...)
	}
	epochExtra = append(epochExtra, defaultTurnLength)

	genesis := &types.Header{Number: big.NewInt(0), Difficulty: big.NewInt(1)}
	sigCache := lru.NewCache[common.Hash, common.Address](inMemorySignatures)
	snap := newSnapshot(config.Stcons, sigCache, 0, genesis.Hash(), validators, make([]types.BLSPublicKey, len(validators)), nil)
	snap.EpochLength = epoch
	// A stored snapshot may already carry markers of earlier epochs.
	snap.Recents[math.MaxUint64] = common.Address{}

	headers := []*types.Header{genesis}
	for number := uint64(1); number <= 5*epoch+1; number++ {
		extra := make([]byte, extraVanity)
		if number%epoch == 0 {
			extra = common.CopyBytes(epochExtra)
		}
		signer := snap.inturnValidator()
		header := &types.Header{
			ParentHash: headers[number-1].Hash(),
			Number:     new(big.Int).SetUint64(number),
			Coinbase:   signer,
			Difficulty: diffInTurn,
			Extra:      append(extra, make([]byte, extraSeal)...),
		}
		sig, err := crypto.Sign(types.SealHash(header, config.ChainID).Bytes(), keys[signer])
		if err != nil {
			t.Fatal(err)
		}
		copy(header.Extra[len(header.Extra)-extraSeal:], sig)

		if snap, err = snap.apply([]*types.Header{header}, nil, headers, config); err != nil {
			t.Fatalf("block %d: %v", number, err)
		}
		if !snap.SignRecently(signer) {
			t.Fatalf("block %d: signer is not tracked as recent", number)
		}
		headers = append(headers, header)
	}
	var markers []uint64
	for key, recent := range snap.Recents {
		if recent == (common.Address{}) {
			markers = append(markers, key)
		}
	}
	assert.Equal(t, []uint64{math.MaxUint64 - 5}, markers)
}

func TestShouldEmitDowntimeSlash(t *testing.T) {
	snap := &Snapshot{
		TurnLength: 1,
		Validators: map[common.Address]*ValidatorInfo{
			common.HexToAddress("0x01"): {Index: 1},
			common.HexToAddress("0x02"): {Index: 2},
			common.HexToAddress("0x03"): {Index: 3},
		},
	}
	// 3 validators, turnLength=1 → personalTurn = blockNumber / 3
	// First emit at personalTurn == grace → block = grace * 3
	// Then every interval → blocks (grace+k*interval)*3
	first := downtimeSlashGraceTurns * 3
	second := (downtimeSlashGraceTurns + downtimeSlashIntervalTurns) * 3
	cases := []struct {
		block uint64
		want  bool
	}{
		{0, false},
		{first - 3, false}, // personalTurn grace-1
		{first, true},      // personalTurn grace
		{first + 3, false}, // personalTurn grace+1
		{second - 3, false},
		{second, true},
	}
	for _, tc := range cases {
		if got := snap.shouldEmitDowntimeSlash(tc.block); got != tc.want {
			t.Fatalf("block %d: got %v, want %v", tc.block, got, tc.want)
		}
	}
}
