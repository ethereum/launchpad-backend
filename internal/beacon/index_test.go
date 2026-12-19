package beacon

import (
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

const (
	testEpoch         = phase0.Epoch(1000)
	testSlotsPerEpoch = 32
)

// testValidator returns an active validator with 0x01 credentials for addr.
func testValidator(pubkeyByte, addrByte byte) *phase0.Validator {
	wc := make([]byte, 32)
	wc[0] = 0x01
	wc[31] = addrByte
	return &phase0.Validator{
		PublicKey:                  phase0.BLSPubKey{pubkeyByte},
		WithdrawalCredentials:      wc,
		EffectiveBalance:           32_000_000_000,
		ActivationEligibilityEpoch: 1,
		ActivationEpoch:            2,
		ExitEpoch:                  FarFutureEpoch,
		WithdrawableEpoch:          FarFutureEpoch,
	}
}

func fuluState(slot phase0.Slot, validators []*phase0.Validator, balances []phase0.Gwei) *spec.VersionedBeaconState {
	return &spec.VersionedBeaconState{
		Version: spec.DataVersionFulu,
		Fulu: &fulu.BeaconState{
			GenesisTime: 1606824023,
			Slot:        slot,
			Validators:  validators,
			Balances:    balances,
		},
	}
}

func build(t *testing.T, validators []*phase0.Validator, balances []phase0.Gwei) *Index {
	t.Helper()
	if balances == nil {
		balances = make([]phase0.Gwei, len(validators))
		for i, v := range validators {
			balances[i] = v.EffectiveBalance
		}
	}
	idx, err := BuildIndex(fuluState(phase0.Slot(testEpoch)*testSlotsPerEpoch+5, validators, balances), phase0.Root{1}, testSlotsPerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func TestStatus(t *testing.T) {
	const e = testEpoch
	tests := []struct {
		name                                  string
		eligibility, activation, exit, wdable phase0.Epoch
		slashed                               bool
		balance                               phase0.Gwei
		want                                  apiv1.ValidatorState
	}{
		{"pending_initialized", FarFutureEpoch, FarFutureEpoch, FarFutureEpoch, FarFutureEpoch, false, 32e9, apiv1.ValidatorStatePendingInitialized},
		{"pending_queued", e - 1, FarFutureEpoch, FarFutureEpoch, FarFutureEpoch, false, 32e9, apiv1.ValidatorStatePendingQueued},
		{"pending_queued, activation scheduled", e - 1, e + 1, FarFutureEpoch, FarFutureEpoch, false, 32e9, apiv1.ValidatorStatePendingQueued},
		{"active_ongoing from its activation epoch", 1, e, FarFutureEpoch, FarFutureEpoch, false, 32e9, apiv1.ValidatorStateActiveOngoing},
		{"active_exiting", 1, 2, e + 1, e + 257, false, 32e9, apiv1.ValidatorStateActiveExiting},
		{"active_slashed", 1, 2, e + 1, e + 8192, true, 31e9, apiv1.ValidatorStateActiveSlashed},
		{"exited_unslashed from its exit epoch", 1, 2, e, e + 256, false, 32e9, apiv1.ValidatorStateExitedUnslashed},
		{"exited_slashed", 1, 2, e - 1, e + 8000, true, 31e9, apiv1.ValidatorStateExitedSlashed},
		{"withdrawal_possible from its withdrawable epoch", 1, 2, e - 256, e, false, 32e9, apiv1.ValidatorStateWithdrawalPossible},
		{"withdrawal_done", 1, 2, e - 300, e - 44, false, 0, apiv1.ValidatorStateWithdrawalDone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := testValidator(1, 1)
			v.ActivationEligibilityEpoch = tt.eligibility
			v.ActivationEpoch = tt.activation
			v.ExitEpoch = tt.exit
			v.WithdrawableEpoch = tt.wdable
			v.Slashed = tt.slashed
			idx := build(t, []*phase0.Validator{v}, []phase0.Gwei{tt.balance})
			got, ok := idx.Validator(0)
			if !ok {
				t.Fatal("validator 0 not found")
			}
			if got.Status != tt.want {
				t.Errorf("status %s, want %s", got.Status, tt.want)
			}
			if got.Balance != tt.balance {
				t.Errorf("balance %d, want %d", got.Balance, tt.balance)
			}
		})
	}
}

func TestAggregates(t *testing.T) {
	active := testValidator(1, 1)
	exiting := testValidator(2, 1)
	exiting.ExitEpoch = testEpoch + 1
	exited := testValidator(3, 1)
	exited.ExitEpoch = testEpoch
	pending := testValidator(4, 1)
	pending.ActivationEpoch = testEpoch + 1
	pending.EffectiveBalance = 2048e9

	idx := build(t, []*phase0.Validator{active, exiting, exited, pending}, nil)
	if idx.Epoch != testEpoch {
		t.Errorf("epoch %d, want %d", idx.Epoch, testEpoch)
	}
	if idx.ActiveValidators != 2 {
		t.Errorf("active validators %d, want 2", idx.ActiveValidators)
	}
	if idx.ActiveEffectiveBalance != 64e9 {
		t.Errorf("active effective balance %d, want 64e9", idx.ActiveEffectiveBalance)
	}
	if want := time.Unix(1606824023, 0); !idx.GenesisTime.Equal(want) {
		t.Errorf("genesis time %s, want %s", idx.GenesisTime, want)
	}
}

func TestLookups(t *testing.T) {
	// 0: 0x01 to address 7. 1: 0x02 to address 7. 2: 0x01 to address 8.
	// 3: 0x00. 4: 0x01 to address 7. 5: 0x01 to address 7, nonzero byte 5.
	v1 := testValidator(1, 7)
	v1.WithdrawalCredentials[0] = 0x02
	bls := testValidator(3, 9)
	bls.WithdrawalCredentials[0] = 0x00
	padded := testValidator(5, 7)
	padded.WithdrawalCredentials[5] = 0xff
	validators := []*phase0.Validator{testValidator(0, 7), v1, testValidator(2, 8), bls, testValidator(4, 7), padded}
	idx := build(t, validators, nil)

	if i, ok := idx.ValidatorIndex(phase0.BLSPubKey{4}); !ok || i != 4 {
		t.Errorf("pubkey 4: %d %v", i, ok)
	}
	if _, ok := idx.ValidatorIndex(phase0.BLSPubKey{6}); ok {
		t.Error("unknown pubkey found")
	}
	if _, ok := idx.Validator(6); ok {
		t.Error("validator past the end found")
	}

	addr7 := Address{19: 7}
	if got := idx.ByWithdrawalAddress(addr7); !slices.Equal(got, []phase0.ValidatorIndex{0, 1, 4, 5}) {
		t.Errorf("address 7: %v", got)
	}
	if got := idx.ByWithdrawalAddress(Address{19: 9}); got != nil {
		t.Errorf("0x00 credentials matched by address: %v", got)
	}

	creds := func(prefix, last byte) [32]byte { return [32]byte{0: prefix, 31: last} }
	tests := []struct {
		name          string
		creds         [32]byte
		offset, limit int
		want          []phase0.ValidatorIndex
	}{
		{"0x01 exact", creds(0x01, 7), 0, 100, []phase0.ValidatorIndex{0, 4}},
		{"0x02 exact", creds(0x02, 7), 0, 100, []phase0.ValidatorIndex{1}},
		{"0x01 paged", creds(0x01, 7), 1, 1, []phase0.ValidatorIndex{4}},
		{"0x01 limit", creds(0x01, 7), 0, 1, []phase0.ValidatorIndex{0}},
		{"0x01 past the end", creds(0x01, 7), 2, 100, nil},
		{"0x00 exact", [32]byte(bls.WithdrawalCredentials), 0, 100, []phase0.ValidatorIndex{3}},
		{"0x00 past the end", [32]byte(bls.WithdrawalCredentials), 1, 100, nil},
		{"0x01 nonzero padding", [32]byte(padded.WithdrawalCredentials), 0, 100, []phase0.ValidatorIndex{5}},
		{"0x01 query padding differs", [32]byte{0: 0x01, 1: 0xaa, 31: 7}, 0, 100, nil},
		{"no match", creds(0x01, 9), 0, 100, nil},
	}
	for _, tt := range tests {
		if got := idx.ByWithdrawalCredentials(tt.creds, tt.offset, tt.limit); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestPage(t *testing.T) {
	items := []int{0, 1, 2, 3, 4}
	tests := []struct {
		offset, limit int
		want          []int
	}{
		{0, 2, []int{0, 1}},
		{3, 100, []int{3, 4}},
		{5, 1, nil},
		{1 << 62, 1 << 62, nil},
		{0, 0, nil},
	}
	for _, tt := range tests {
		if got := Page(items, tt.offset, tt.limit); !slices.Equal(got, tt.want) {
			t.Errorf("Page(%d, %d) = %v, want %v", tt.offset, tt.limit, got, tt.want)
		}
	}
}

func TestBuildIndexRejectsZeroSlotsPerEpoch(t *testing.T) {
	if _, err := BuildIndex(fuluState(1, nil, nil), phase0.Root{}, 0); err == nil {
		t.Fatal("built an index with 0 slots per epoch")
	}
}

func TestBuildIndexRejectsMismatchedBalances(t *testing.T) {
	_, err := BuildIndex(fuluState(1, []*phase0.Validator{testValidator(1, 1)}, nil), phase0.Root{}, testSlotsPerEpoch)
	if err == nil {
		t.Fatal("built an index with no balances")
	}
}

// TestBuildIndexFromStateFile builds an index from a real SSZ state and
// reports the time and heap it takes. Set LAUNCHPAD_TEST_STATE to a Fulu
// state file to run it.
func TestBuildIndexFromStateFile(t *testing.T) {
	path := os.Getenv("LAUNCHPAD_TEST_STATE")
	if path == "" {
		t.Skip("LAUNCHPAD_TEST_STATE not set")
	}
	// Decode and build in a function, so the raw bytes and the rest of the
	// state are unreachable when the heap is measured.
	idx, decoded, built := func() (*Index, time.Duration, time.Duration) {
		raw, err := os.ReadFile(path) //nolint:gosec // the path is the test's own setting
		if err != nil {
			t.Fatal(err)
		}
		state := &fulu.BeaconState{}
		start := time.Now()
		if err := state.UnmarshalSSZ(raw); err != nil {
			t.Fatal(err)
		}
		decoded := time.Since(start)
		start = time.Now()
		idx, err := BuildIndex(&spec.VersionedBeaconState{Version: spec.DataVersionFulu, Fulu: state}, phase0.Root{}, testSlotsPerEpoch)
		if err != nil {
			t.Fatal(err)
		}
		return idx, decoded, time.Since(start)
	}()

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	t.Logf("slot %d, %d validators, %d active with %d ETH, %d addresses, %d other credentials",
		idx.Slot, len(idx.validators), idx.ActiveValidators, idx.ActiveEffectiveBalance/1e9,
		len(idx.byAddress), len(idx.byOtherCredentials))
	t.Logf("decode %s, build %s, heap after GC %d MiB", decoded.Round(time.Millisecond), built.Round(time.Millisecond), ms.HeapAlloc>>20)
	runtime.KeepAlive(idx)
}

func TestSlotsBehind(t *testing.T) {
	genesis := time.Unix(1_600_000_000, 0)
	x := &Index{Slot: 100, GenesisTime: genesis, SlotDuration: 12 * time.Second}
	at := func(slot int64, extra time.Duration) time.Time {
		return genesis.Add(time.Duration(slot)*12*time.Second + extra)
	}
	tests := []struct {
		name string
		now  time.Time
		want uint64
	}{
		{"same slot", at(100, 11*time.Second), 0},
		{"ahead of the clock", at(99, 0), 0},
		{"behind", at(103, time.Second), 3},
		{"before genesis", genesis.Add(-time.Hour), 0},
	}
	for _, tt := range tests {
		if got := x.SlotsBehind(tt.now); got != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, got, tt.want)
		}
	}
	if got := (&Index{Slot: 1, GenesisTime: genesis}).SlotsBehind(at(50, 0)); got != 0 {
		t.Errorf("no slot duration: %d, want 0", got)
	}
}

func TestDeposited(t *testing.T) {
	v := testValidator(1, 1)
	pending := []*electra.PendingDeposit{{Pubkey: phase0.BLSPubKey{2}}, {Pubkey: phase0.BLSPubKey{1}}}
	hash := phase0.Hash32{0xaa}
	cases := []struct {
		name  string
		state *spec.VersionedBeaconState
		// builder is whether pubkey 3 is a builder.
		builder bool
	}{
		{"electra", &spec.VersionedBeaconState{Version: spec.DataVersionElectra, Electra: &electra.BeaconState{
			Validators: []*phase0.Validator{v}, Balances: []phase0.Gwei{0}, PendingDeposits: pending,
			LatestExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{BlockHash: hash},
		}}, false},
		{"fulu", &spec.VersionedBeaconState{Version: spec.DataVersionFulu, Fulu: &fulu.BeaconState{
			Validators: []*phase0.Validator{v}, Balances: []phase0.Gwei{0}, PendingDeposits: pending,
			LatestExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{BlockHash: hash},
		}}, false},
		{"gloas", &spec.VersionedBeaconState{Version: spec.DataVersionGloas, Gloas: &gloas.BeaconState{
			Validators: []*phase0.Validator{v}, Balances: []phase0.Gwei{0}, PendingDeposits: pending,
			Builders:        []*gloas.Builder{{PublicKey: phase0.BLSPubKey{3}}},
			LatestBlockHash: hash,
			// The current block's payload: its requests are not applied.
			LatestExecutionPayloadBid: &gloas.ExecutionPayloadBid{BlockHash: phase0.Hash32{0xbb}},
		}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			idx, err := BuildIndex(c.state, phase0.Root{}, testSlotsPerEpoch)
			if err != nil {
				t.Fatal(err)
			}
			if !idx.HasCoverage || idx.CoverageHash != hash {
				t.Errorf("coverage = %x, %v; want %x, true", idx.CoverageHash, idx.HasCoverage, hash)
			}
			for pk, want := range map[byte]bool{1: true, 2: true, 3: c.builder, 4: false} {
				if got := idx.Deposited(phase0.BLSPubKey{pk}); got != want {
					t.Errorf("Deposited(%d) = %v, want %v", pk, got, want)
				}
			}
		})
	}
}

func TestNoCoverageBeforeElectra(t *testing.T) {
	state := &spec.VersionedBeaconState{Version: spec.DataVersionDeneb, Deneb: &deneb.BeaconState{
		Validators: []*phase0.Validator{testValidator(1, 1)}, Balances: []phase0.Gwei{0},
		LatestExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{BlockHash: phase0.Hash32{0xaa}},
	}}
	idx, err := BuildIndex(state, phase0.Root{}, testSlotsPerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if idx.HasCoverage {
		t.Error("a Deneb index has coverage")
	}
	if !idx.Deposited(phase0.BLSPubKey{1}) || idx.Deposited(phase0.BLSPubKey{2}) {
		t.Error("Deposited is wrong for a Deneb index")
	}
}

func TestBuildIndexRejectsNilDepositEntries(t *testing.T) {
	for name, state := range map[string]*spec.VersionedBeaconState{
		"pending deposit": {Version: spec.DataVersionFulu, Fulu: &fulu.BeaconState{PendingDeposits: []*electra.PendingDeposit{nil}}},
		"builder":         {Version: spec.DataVersionGloas, Gloas: &gloas.BeaconState{Builders: []*gloas.Builder{nil}}},
	} {
		if _, err := BuildIndex(state, phase0.Root{}, testSlotsPerEpoch); err == nil {
			t.Errorf("built an index with a nil %s", name)
		}
	}
}
