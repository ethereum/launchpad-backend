package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/gap"
)

// staticGap is a GapSource with a fixed snapshot; nil means none yet.
type staticGap struct{ s *gap.Snapshot }

func (g staticGap) Current() *gap.Snapshot { return g.s }

// gapPubkey is deposited in the gap, not in testIndex.
var gapPubkey = pubkey(0xb0)

// freshSnapshot is a valid gap for idx, holding gapPubkey's deposit, whose
// head is 12 s older than now.
func freshSnapshot(idx *beacon.Index, now time.Time) *gap.Snapshot {
	head := execution.Header{Number: 100, Time: uint64(now.Add(-12 * time.Second).Unix())} //nolint:gosec // test times are positive
	return gap.NewSnapshot(idx, head, 1, []phase0.BLSPubKey{gapPubkey})
}

func depositsHandler(t *testing.T, snap *gap.Snapshot) http.Handler {
	t.Helper()
	s := testNewServer(testDeposits(), staticGap{snap})
	s.now = func() time.Time { return testNow }
	return newHandler(t, s, staticIndex{testIndex(t)})
}

func depositsPath(pks ...string) string {
	return "/api/v1/validator/" + strings.Join(pks, ",") + "/deposits"
}

func TestValidatorDeposits(t *testing.T) {
	h := depositsHandler(t, freshSnapshot(testIndex(t), testNow))
	unknown := hexPubkey(pubkey(0xcc))
	inState := hexString(testPubkeys[2][:])
	inGap := hexString(gapPubkey[:])
	tests := []struct {
		name string
		pks  []string
		want []string
	}{
		{"never deposited", []string{unknown}, []string{}},
		{"in the state", []string{inState}, []string{inState}},
		{"in the gap", []string{inGap}, []string{inGap}},
		{
			"request order, deduplicated, any case and prefix",
			[]string{inGap, unknown, strings.ToUpper(inState[2:]), inGap[2:], inState},
			[]string{inGap, inState},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var data []Deposit
			get(t, h, depositsPath(tt.pks...), &data)
			got := make([]string, len(data))
			for i, d := range data {
				got[i] = d.Publickey
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// An empty result is "data": [], never null: the frontend treats null as
// "check unavailable".
func TestValidatorDepositsEmptyIsArray(t *testing.T) {
	h := depositsHandler(t, freshSnapshot(testIndex(t), testNow))
	var raw json.RawMessage
	get(t, h, depositsPath(hexPubkey(pubkey(0xcc))), &raw)
	if string(raw) != "[]" {
		t.Errorf("data = %s, want []", raw)
	}
}

func TestValidatorDepositsUnavailable(t *testing.T) {
	idx := testIndex(t)
	optimistic := testIndex(t)
	optimistic.Optimistic = true
	stale := freshSnapshot(idx, testNow.Add(-25*time.Second)) // head 37 s old
	tests := []struct {
		name   string
		snap   *gap.Snapshot
		status string
	}{
		{"no snapshot", nil, "deposit gap not ready"},
		{"optimistic index", freshSnapshot(optimistic, testNow), "beacon index is optimistic"},
		{"gap doesn't reach the state", &gap.Snapshot{Index: idx, Head: freshSnapshot(idx, testNow).Head}, "execution chain does not reach the beacon state"},
		{"stale execution head", stale, "execution head is 37s old"},
		{"expired", &gap.Snapshot{Head: stale.Head}, "execution head is 37s old"},
		// Not expected, but it must not panic or answer 200.
		{"no index", &gap.Snapshot{Head: freshSnapshot(idx, testNow).Head}, "execution chain does not reach the beacon state"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Even a key the state holds gets 503: a partial answer would
			// read as "the others were never deposited".
			code, env := do(t, depositsHandler(t, tt.snap), depositsPath(hexString(testPubkeys[0][:])))
			if code != http.StatusServiceUnavailable || env.Status != "ERROR: "+tt.status || env.Data != nil {
				t.Errorf("got %d %+v, want 503 %q", code, env, tt.status)
			}
		})
	}
}

// An optimistic index stops only the deposits endpoint.
func TestOptimisticIndexServesOtherEndpoints(t *testing.T) {
	idx := testIndex(t)
	idx.Optimistic = true
	s := testNewServer(testDeposits(), staticGap{freshSnapshot(idx, testNow)})
	s.now = func() time.Time { return testNow }
	h := newHandler(t, s, staticIndex{idx})
	var epoch json.RawMessage
	get(t, h, "/api/v1/epoch/latest", &epoch)
	if code, _ := do(t, h, depositsPath(hexString(testPubkeys[0][:]))); code != http.StatusServiceUnavailable {
		t.Errorf("deposits status %d, want 503", code)
	}
}

func hexPubkey(pk phase0.BLSPubKey) string { return hexString(pk[:]) }
