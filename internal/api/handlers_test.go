package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ethereum/launchpad-backend/internal/beacon"
)

const (
	testGenesis = 1606824023
	// handlerEpoch is the epoch of the test index.
	handlerEpoch = 1000
	// slotsPerEpoch is SLOTS_PER_EPOCH for the test index.
	slotsPerEpoch = 32
)

// staticIndex is an IndexSource that always returns one Index.
type staticIndex struct{ idx *beacon.Index }

func (s staticIndex) Current() *beacon.Index { return s.idx }

// testAddrBytes is testAddress as bytes.
var testAddrBytes = func() []byte {
	var a beacon.Address
	if !decodeHex(a[:], strings.ToLower(testAddress)) {
		panic("bad testAddress")
	}
	return a[:]
}()

func credentials(prefix byte, addr []byte) []byte {
	wc := make([]byte, 32)
	wc[0] = prefix
	copy(wc[12:], addr)
	return wc
}

func pubkey(b byte) phase0.BLSPubKey {
	var pk phase0.BLSPubKey
	for i := range pk {
		pk[i] = b
	}
	return pk
}

// testPubkeys are the pubkeys of the validators in testIndex.
var testPubkeys = []phase0.BLSPubKey{pubkey(0xa0), pubkey(0xa1), pubkey(0xa2), pubkey(0xa3)}

// testIndex holds:
//
//	0: active, 0x01 to testAddress, 32 ETH
//	1: exited, 0x02 to testAddress
//	2: active, 0x00 credentials, 2048 ETH
//	3: pending_initialized, 0x01 to testAddress, all epochs FAR_FUTURE
func testIndex(t *testing.T) *beacon.Index {
	t.Helper()
	far := beacon.FarFutureEpoch
	validators := []*phase0.Validator{
		{PublicKey: testPubkeys[0], WithdrawalCredentials: credentials(0x01, testAddrBytes), EffectiveBalance: 32e9,
			ActivationEligibilityEpoch: 1, ActivationEpoch: 2, ExitEpoch: far, WithdrawableEpoch: far},
		{PublicKey: testPubkeys[1], WithdrawalCredentials: credentials(0x02, testAddrBytes), EffectiveBalance: 32e9,
			ActivationEligibilityEpoch: 1, ActivationEpoch: 2, ExitEpoch: handlerEpoch - 1, WithdrawableEpoch: handlerEpoch + 255},
		{PublicKey: testPubkeys[2], WithdrawalCredentials: credentials(0x00, append(make([]byte, 19), 0xbb)), EffectiveBalance: 2048e9,
			ActivationEligibilityEpoch: 1, ActivationEpoch: 2, ExitEpoch: far, WithdrawableEpoch: far},
		{PublicKey: testPubkeys[3], WithdrawalCredentials: credentials(0x01, testAddrBytes), EffectiveBalance: 1e9,
			ActivationEligibilityEpoch: far, ActivationEpoch: far, ExitEpoch: far, WithdrawableEpoch: far},
	}
	balances := []phase0.Gwei{32_001_000_000, 32e9, 2048e9, 1e9}
	idx, err := beacon.BuildIndex(&spec.VersionedBeaconState{
		Version: spec.DataVersionFulu,
		Fulu: &fulu.BeaconState{
			GenesisTime: testGenesis,
			Slot:        handlerEpoch*slotsPerEpoch + 3,
			Validators:  validators,
			Balances:    balances,
		},
	}, phase0.Root{}, slotsPerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func testServer(t *testing.T) http.Handler {
	t.Helper()
	s := NewServer(testDeposits(), testChain, 10*time.Minute)
	s.now = func() time.Time { return testNow }
	return newHandler(t, s, staticIndex{testIndex(t)})
}

// get fetches path, expects a 200 OK envelope and decodes data into out.
func get(t *testing.T, h http.Handler, path string, out any) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, rr.Code, rr.Body)
	}
	var env struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s: %v: %s", path, err, rr.Body)
	}
	if env.Status != "OK" {
		t.Fatalf("%s: status %q", path, env.Status)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		t.Fatalf("%s: data: %v: %s", path, err, env.Data)
	}
}

func TestGetLatestEpoch(t *testing.T) {
	var got map[string]any
	get(t, testServer(t), "/api/v1/epoch/latest", &got)
	want := map[string]any{"epoch": float64(handlerEpoch), "validatorscount": float64(2)}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestGetLatestEthstore(t *testing.T) {
	var got struct {
		Day  *int     `json:"day"`
		APR  *float64 `json:"apr"`
		Wei  *float64 `json:"effective_balances_sum_wei"`
		Rest map[string]any
	}
	get(t, testServer(t), "/api/v1/ethstore/latest", &got)
	if got.Day == nil || *got.Day != 10 {
		t.Errorf("day %v, want 10", got.Day)
	}
	const stakeGwei = (32 + 2048) * 1e9
	if got.Wei == nil || *got.Wei != stakeGwei*1e9 {
		t.Errorf("effective_balances_sum_wei %v, want %v", got.Wei, stakeGwei*1e9)
	}
	wantAPR := 64 * 82181.25 / math.Sqrt(stakeGwei)
	if got.APR == nil || math.Abs(*got.APR-wantAPR) > 1e-12 {
		t.Errorf("apr %v, want %v", got.APR, wantAPR)
	}
}

func TestAPRAtMainnetScale(t *testing.T) {
	// DESIGN.md: about 2.85% at 34M ETH.
	apr := baseRewardFactor * epochsPerYear / math.Sqrt(34e6*1e9)
	if apr < 0.0284 || apr > 0.0286 {
		t.Errorf("apr %v at 34M ETH, want about 0.0285", apr)
	}
}

func TestGetValidators(t *testing.T) {
	h := testServer(t)
	pk0Upper := strings.ToUpper(strings.TrimPrefix(pubkey(0xa0).String(), "0x"))
	unknown := pubkey(0xff).String()
	path := "/api/v1/validator/3," + pk0Upper + ",0,99999999999999999999999,7," + unknown + ",3"

	var got []map[string]any
	get(t, h, path, &got)
	if len(got) != 2 {
		t.Fatalf("got %d validators, want 2 (0 and 3): %v", len(got), got)
	}
	v0, v3 := got[0], got[1]
	want0 := map[string]any{
		"validatorindex":             float64(0),
		"pubkey":                     pubkey(0xa0).String(),
		"withdrawalcredentials":      "0x010000000000000000000000" + strings.ToLower(strings.TrimPrefix(testAddress, "0x")),
		"balance":                    float64(32_001_000_000),
		"effectivebalance":           float64(32e9),
		"slashed":                    false,
		"activationeligibilityepoch": float64(1),
		"activationepoch":            float64(2),
		"exitepoch":                  float64(math.MaxInt64),
		"withdrawableepoch":          float64(math.MaxInt64),
		"status":                     "active_ongoing",
		"name":                       "",
		"lastattestationslot":        float64(0),
	}
	if fmt.Sprint(v0) != fmt.Sprint(want0) {
		t.Errorf("validator 0:\n got %v\nwant %v", v0, want0)
	}
	if v3["validatorindex"] != float64(3) || v3["status"] != "pending_initialized" {
		t.Errorf("validator 3: %v", v3)
	}

	// The far-future epoch must be the literal 2^63-1, not a float.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/validator/3", nil))
	if !strings.Contains(rr.Body.String(), `"activationepoch":9223372036854775807`) {
		t.Errorf("far-future epoch not serialized as 9223372036854775807: %s", rr.Body)
	}

	statuses := map[string]string{"1": "exited_unslashed", "2": "active_ongoing"}
	for id, want := range statuses {
		var one []map[string]any
		get(t, h, "/api/v1/validator/"+id, &one)
		if len(one) != 1 || one[0]["status"] != want {
			t.Errorf("validator %s: %v, want status %s", id, one, want)
		}
	}
}

func TestGetValidatorsUnknownIsEmptyArray(t *testing.T) {
	rr := httptest.NewRecorder()
	testServer(t).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/validator/4,"+pubkey(0xff).String(), nil))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"data":[],"status":"OK"}` {
		t.Errorf("got %d %s", rr.Code, rr.Body)
	}
}

func TestGetValidatorsByWithdrawalCredentials(t *testing.T) {
	h := testServer(t)
	bareUpper := strings.ToUpper(strings.TrimPrefix(testAddress, "0x"))
	addr := strings.ToLower(strings.TrimPrefix(testAddress, "0x"))
	tests := []struct {
		name  string
		query string
		want  []int64
	}{
		{"address, bare uppercase", bareUpper, []int64{0, 1, 3}},
		{"address, checksummed", testAddress, []int64{0, 1, 3}},
		{"address, page 2", testAddress + "?limit=2&offset=2", []int64{3}},
		{"address, limit", testAddress + "?limit=1&offset=1", []int64{1}},
		{"address, past the end", testAddress + "?offset=3", []int64{}},
		{"0x01 credentials", "0x010000000000000000000000" + addr, []int64{0, 3}},
		{"0x02 credentials", "0x020000000000000000000000" + addr, []int64{1}},
		{"0x01 credentials, paged", "0x010000000000000000000000" + addr + "?limit=1&offset=1", []int64{3}},
		{"0x00 credentials", "0x00" + strings.Repeat("00", 30) + "bb", []int64{2}},
		{"0x00 credentials as address", strings.Repeat("00", 19) + "bb", []int64{}},
		{"unknown address", strings.Repeat("11", 20), []int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []ValidatorIndexRef
			get(t, h, "/api/v1/validator/withdrawalCredentials/"+tt.query, &got)
			if got == nil {
				t.Fatal("data is null, want an array")
			}
			ids := make([]int64, len(got))
			for i, r := range got {
				ids[i] = r.Validatorindex
				if want := testPubkeys[r.Validatorindex].String(); r.Publickey != want {
					t.Errorf("validator %d publickey %s, want %s", r.Validatorindex, r.Publickey, want)
				}
			}
			if fmt.Sprint(ids) != fmt.Sprint(tt.want) {
				t.Errorf("got %v, want %v", ids, tt.want)
			}
		})
	}
}
