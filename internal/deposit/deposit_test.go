package deposit

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// Real Mainnet deposits from the pending deposit queue, December 2026. The
// last one's signature is invalid: it fails for every network's domain,
// as checked independently with py_ecc.
var mainnetDeposits = []struct {
	pubkey, credentials, signature string
	amount                         uint64
	valid                          bool
}{
	{
		pubkey:      "0x8f112b6d59bc0f0d61d5b15094334c706bce48793b53a03aa7b1f1ba2d73c350f3543aa580a48968fe4760f4692a31f9",
		credentials: "0x010000000000000000000000b266274f55e784689e97b7e363b0666d92e6305b",
		amount:      32000000000,
		signature:   "0xa418fd0afa8cb2ee681367d20d99d7fba834623a8ddea00684d6069e262f31bda73624de53589d1ca824e3e32eb49d710a346d9c055d93599e90196e370f3e002aa442707d9d254a0b31a6899f5fb1cd38bd1267a92f0735183bbba340e04b71",
		valid:       true,
	},
	{
		pubkey:      "0x97ab27a91bbe0d461e5c4c11e1517d0fad937d61e524c926c3b2edefa8d3042f3349b47d0747e9642f728983db08963d",
		credentials: "0x020000000000000000000000b3ffb7e4bf85f7b863a997726366e630eb5293d1",
		amount:      1000000000,
		signature:   "0x8c31cce2fae1c372417e19ed9ab75f0a09101a837f9eddbc2c47ba11220ca8dcc4e07eaf63886a655fce5191f29af70400f68c8420a3eee87d8d9ad920e8d7e75f5432059c65b807f0999180e2b2c03d9474d400533e3d6d03e8229746850a56",
		valid:       true,
	},
	{
		pubkey:      "0x891c76244f75114009390ae68436e600888f75dab32ca0c76dc7f166bd779195f576f406073871dd8c40517d71d78d3b",
		credentials: "0x020000000000000000000000715871d1f0e281f52312005f5ec04089eab8567d",
		amount:      65000000000,
		signature:   "0x8406d6a1ba556286287d2e30f81a37e7fcb3b44ba1df02ee9e40526c6f8fe1e9e56b3ff309c9b8a13cf702b5e11e40910c0ec08507aeff021164469d77c64bad684f63ddd962843a659012566df3db4743cdae325de6ac43030f21af0638269f",
		valid:       true,
	},
	{
		pubkey:      "0xb6adf35fa84801487a2227abe46632f22457a0876782699913e7fe3311a33935a40dcc97ce8d15e7da4e3f5c53c1d322",
		credentials: "0x010000000000000000000000afbade80db461759051afd29efb5144119adfea0",
		amount:      1000000000,
		signature:   "0xb9053e096a452476966068586f779fb28fbee4be33b66b5fdd90ebec00224233cf1735be8d1e9fd60bbf5cd37c4bf306037ed5092d660f51ca746c0d907b02221a92be0e8f0dc1c2a4b86b7817c4ea9f3aee5801dec4bdefb2f7e055b3af5302",
		valid:       false,
	},
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func le64(n uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, n)
	return b
}

// encode ABI-encodes a DepositEvent's data, as the contract emits it.
func encode(t *testing.T, pubkey, creds, amount, sig, index []byte) []byte {
	t.Helper()
	data, err := event.Inputs.Pack(pubkey, creds, amount, sig, index)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDecode(t *testing.T) {
	d := mainnetDeposits[0]
	data := encode(t, unhex(t, d.pubkey), unhex(t, d.credentials), le64(d.amount), unhex(t, d.signature), le64(2600732))
	ev, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Pubkey.String() != d.pubkey || "0x"+hex.EncodeToString(ev.WithdrawalCredentials[:]) != d.credentials ||
		uint64(ev.Amount) != d.amount || ev.Signature.String() != d.signature || ev.Index != 2600732 {
		t.Errorf("decoded %+v", ev)
	}
}

func TestDecodeRejectsWrongLengths(t *testing.T) {
	d := mainnetDeposits[0]
	pk, wc, sig := unhex(t, d.pubkey), unhex(t, d.credentials), unhex(t, d.signature)
	tests := map[string][]byte{
		"short pubkey":     encode(t, pk[:47], wc, le64(1), sig, le64(0)),
		"long credentials": encode(t, pk, append(wc, 0), le64(1), sig, le64(0)),
		"short amount":     encode(t, pk, wc, le64(1)[:4], sig, le64(0)),
		"short signature":  encode(t, pk, wc, le64(1), sig[:95], le64(0)),
		"long index":       encode(t, pk, wc, le64(1), sig, append(le64(0), 0)),
		"truncated data":   encode(t, pk, wc, le64(1), sig, le64(0))[:100],
	}
	for name, data := range tests {
		if _, err := Decode(data); err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
}

func TestEventTopic(t *testing.T) {
	// keccak256("DepositEvent(bytes,bytes,bytes,bytes,bytes)")
	const want = "649bbc62d0e31342afea4e5cd82d4049e7e1ee912fc0889aa790803be39038c5"
	if got := hex.EncodeToString(EventTopic[:]); got != want {
		t.Errorf("topic %s, want %s", got, want)
	}
}

func TestVerifyMainnetDeposits(t *testing.T) {
	mainnet, hoodi := Domain([4]byte{}), Domain([4]byte{0x10, 0x00, 0x09, 0x10})
	for _, d := range mainnetDeposits {
		ev := Event{
			Pubkey:                phase0.BLSPubKey(unhex(t, d.pubkey)),
			WithdrawalCredentials: [32]byte(unhex(t, d.credentials)),
			Amount:                phase0.Gwei(d.amount),
			Signature:             phase0.BLSSignature(unhex(t, d.signature)),
		}
		if got := ev.Verify(mainnet); got != d.valid {
			t.Errorf("%s…: valid=%v on mainnet, want %v", d.pubkey[:14], got, d.valid)
		}
		if ev.Verify(hoodi) {
			t.Errorf("%s…: valid on hoodi's domain", d.pubkey[:14])
		}
		// Changing any signed field must invalidate a valid signature.
		changed := ev
		changed.Amount++
		if changed.Verify(mainnet) {
			t.Errorf("%s…: valid with a different amount", d.pubkey[:14])
		}
	}
}

func TestVerifyRejectsGarbage(t *testing.T) {
	var ev Event // all-zero pubkey and signature do not decompress
	if ev.Verify(Domain([4]byte{})) {
		t.Error("zero pubkey and signature verified")
	}
}

func TestDomain(t *testing.T) {
	// compute_domain(DOMAIN_DEPOSIT, 0x00000000, zero root) on Mainnet.
	const want = "03000000f5a5fd42d16a20302798ef6ed309979b43003d2320d9f0e8ea9831a9"
	d := Domain([4]byte{})
	if got := hex.EncodeToString(d[:]); got != want {
		t.Errorf("mainnet deposit domain %s, want %s", got, want)
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	e := Event{Pubkey: phase0.BLSPubKey{1}, WithdrawalCredentials: [32]byte{2}, Amount: 32_000_000_000, Signature: phase0.BLSSignature{3}, Index: 7}
	data, err := e.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if got != e {
		t.Errorf("got %+v, want %+v", got, e)
	}
}
