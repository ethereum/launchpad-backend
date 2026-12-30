package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/store"
)

// testNow is the handler tests' clock: day 10 of the test chain, noon.
var testNow = time.Unix(testGenesis+10*86400+43200, 0)

// fakeDeposits is a Deposits backed by a map.
type fakeDeposits struct {
	schemaErr, cursorErr, queryErr error
	cursor                         *store.Cursor
	bySender                       map[[20]byte][]store.SenderDeposit
	limit, offset                  int // the last page asked for
	onQuery                        func()
}

func (f *fakeDeposits) CheckSchema(context.Context) error { return f.schemaErr }

func (f *fakeDeposits) Cursor(context.Context) (*store.Cursor, error) {
	return f.cursor, f.cursorErr
}

func (f *fakeDeposits) DepositsBySender(_ context.Context, from [20]byte, limit, offset int) ([]store.SenderDeposit, error) {
	f.limit, f.offset = limit, offset
	if f.onQuery != nil {
		f.onQuery()
	}
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	all := f.bySender[from]
	if offset >= len(all) {
		return nil, nil
	}
	return all[offset:min(offset+limit, len(all))], nil
}

// testChain is the chain of the cursors below.
var testChain = staticChain{ok: true, c: DepositChain{ChainID: 1, Contract: [20]byte{0xdd}}}

// staticChain is a ChainSource with a fixed answer.
type staticChain struct {
	c  DepositChain
	ok bool
}

func (s staticChain) DepositChain() (DepositChain, bool) { return s.c, s.ok }

// freshCursor is a cursor whose block is a minute older than now.
func freshCursor(now time.Time) *store.Cursor {
	return &store.Cursor{ChainID: 1, Contract: [20]byte{0xdd}, BlockNumber: 100, BlockTime: uint64(now.Add(-time.Minute).Unix())} //nolint:gosec // test times are positive
}

// newServer returns a Server on the wall clock with a fresh, empty deposit
// index.
func newServer() *Server {
	return testNewServer(&fakeDeposits{cursor: freshCursor(time.Now())}, staticGap{})
}

// testNewServer returns a Server with the default lags.
func testNewServer(d Deposits, g GapSource) *Server {
	return NewServer(Config{Deposits: d, Chain: testChain, MaxDepositLag: 10 * time.Minute, Gap: g, MaxGapAge: 36 * time.Second})
}

// unknownPubkey is in the deposit index but not the beacon index.
var unknownPubkey = pubkey(0xee)

// testDeposits holds testAddress's deposits, in first-deposit order:
// validator 3, a pubkey the beacon chain hasn't processed (with an invalid
// signature), and validator 0.
func testDeposits() *fakeDeposits {
	var from [20]byte
	copy(from[:], testAddrBytes)
	return &fakeDeposits{
		cursor: freshCursor(testNow),
		bySender: map[[20]byte][]store.SenderDeposit{from: {
			{Pubkey: testPubkeys[3], ValidSignature: true},
			{Pubkey: unknownPubkey, ValidSignature: false},
			{Pubkey: testPubkeys[0], ValidSignature: true},
		}},
	}
}

func TestGetValidatorsByDepositor(t *testing.T) {
	h := testServer(t)
	// The raw body, to see the null and the hex exactly as sent.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/validator/eth1/"+strings.ToUpper(testAddress[2:]), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	want := fmt.Sprintf(`{"data":[`+
		`{"publickey":"%s","valid_signature":true,"validatorindex":3},`+
		`{"publickey":"%s","valid_signature":false,"validatorindex":null},`+
		`{"publickey":"%s","valid_signature":true,"validatorindex":0}],"status":"OK"}`,
		testPubkeys[3], unknownPubkey, testPubkeys[0])
	if got := strings.TrimSpace(rr.Body.String()); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

// swapIndex is an IndexSource whose Index can be replaced.
type swapIndex struct{ idx *beacon.Index }

func (s *swapIndex) Current() *beacon.Index { return s.idx }

// A request waiting for the database doesn't hold on to an index: it uses
// the one that is current once the query returns.
func TestGetValidatorsByDepositorTakesTheIndexLast(t *testing.T) {
	src := &swapIndex{&beacon.Index{}}
	next := testIndex(t)
	d := testDeposits()
	d.onQuery = func() { src.idx = next }
	s := testNewServer(d, staticGap{})
	s.now = func() time.Time { return testNow }

	var got []ValidatorRef
	get(t, newHandler(t, s, src), "/api/v1/validator/eth1/"+testAddress, &got)
	if len(got) != 3 || got[0].Validatorindex == nil || *got[0].Validatorindex != 3 {
		t.Errorf("got %+v, want validator indices from the new index", got)
	}
}

func TestGetValidatorsByDepositorPaging(t *testing.T) {
	d := testDeposits()
	s := testNewServer(d, staticGap{})
	s.now = func() time.Time { return testNow }
	h := newHandler(t, s, staticIndex{testIndex(t)})

	var got []ValidatorRef
	get(t, h, "/api/v1/validator/eth1/"+testAddress, &got)
	if d.limit != 100 || d.offset != 0 || len(got) != 3 {
		t.Errorf("default page: limit %d offset %d, %d rows", d.limit, d.offset, len(got))
	}
	get(t, h, "/api/v1/validator/eth1/"+testAddress+"?limit=1&offset=1", &got)
	if d.limit != 1 || d.offset != 1 || len(got) != 1 || got[0].Publickey != unknownPubkey.String() {
		t.Errorf("page 2: limit %d offset %d, %+v", d.limit, d.offset, got)
	}

	// Past the end, and an address with no deposits: [] rather than null.
	for _, path := range []string{
		"/api/v1/validator/eth1/" + testAddress + "?offset=3",
		"/api/v1/validator/eth1/0x" + strings.Repeat("cc", 20),
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil || rr.Code != http.StatusOK || string(env.Data) != "[]" {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body)
		}
	}
}

func TestGetValidatorsByDepositorUnavailable(t *testing.T) {
	// The cause must be logged, not sent: it can name database hosts.
	dbErr := errors.New("dial tcp db.internal:25060: connection refused")
	tests := []struct {
		name string
		edit func(*fakeDeposits)
		want string
	}{
		{"database down", func(d *fakeDeposits) { d.schemaErr = dbErr }, "deposit index unavailable"},
		{"schema behind", func(d *fakeDeposits) { d.schemaErr = fmt.Errorf("%w: database is at 0", store.ErrSchemaMismatch) }, "deposit index schema not ready"},
		{"cursor read fails", func(d *fakeDeposits) { d.cursorErr = dbErr }, "deposit index unavailable"},
		{"no cursor yet", func(d *fakeDeposits) { d.cursor = nil }, "deposit index not built yet"},
		{"stale cursor", func(d *fakeDeposits) {
			d.cursor.BlockTime = uint64(testNow.Add(-11 * time.Minute).Unix()) //nolint:gosec // test times are positive
		}, "deposit index is 11m0s behind"},
		{"page read fails", func(d *fakeDeposits) { d.queryErr = dbErr }, "deposit index unavailable"},
		{"another chain", func(d *fakeDeposits) { d.cursor.ChainID = 560048 }, "deposit index is for another chain or contract"},
		{"another contract", func(d *fakeDeposits) { d.cursor.Contract = [20]byte{0xee} }, "deposit index is for another chain or contract"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDeposits()
			tt.edit(d)
			s := testNewServer(d, staticGap{})
			s.now = func() time.Time { return testNow }
			code, env := do(t, newHandler(t, s, staticIndex{testIndex(t)}), "/api/v1/validator/eth1/"+testAddress)
			if code != http.StatusServiceUnavailable || env.Status != "ERROR: "+tt.want || env.Data != nil {
				t.Errorf("got %d %+v, want 503 %q", code, env, tt.want)
			}
		})
	}
}

func TestGetValidatorsByDepositorChainUnknown(t *testing.T) {
	s := NewServer(Config{Deposits: testDeposits(), Chain: staticChain{}, MaxDepositLag: 10 * time.Minute, Gap: staticGap{}, MaxGapAge: 36 * time.Second})
	s.now = func() time.Time { return testNow }
	code, env := do(t, newHandler(t, s, staticIndex{testIndex(t)}), "/api/v1/validator/eth1/"+testAddress)
	if code != http.StatusServiceUnavailable || env.Status != "ERROR: deposit index network not known yet" {
		t.Errorf("got %d %+v, want 503", code, env)
	}
}
