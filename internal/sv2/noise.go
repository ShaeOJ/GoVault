package sv2

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ellswift"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	secp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/chacha20poly1305"
)

// This file implements the INITIATOR side only of the SV2
// Noise_NX_Secp256k1+EllSwift_ChaChaPoly_SHA256 handshake (spec
// 04-Protocol-Security.md) — GoVault, as a Job Declaration Client, is always
// the initiator; a pool (like asicpool's SV2 Sovereign) is always the
// responder. Primitives mirror asicpool's responder-side noise.go (same
// spec, independently implemented — see frame.go's package doc comment for
// why there's no shared code between the two).

const protocolName = "Noise_NX_Secp256k1+EllSwift_ChaChaPoly_SHA256"

// ---- CipherState (spec 4.4.1) ----------------------------------------------

type cipherState struct {
	key   []byte
	nonce uint64
}

func (c *cipherState) initializeKey(key []byte) { c.key = key; c.nonce = 0 }

func (c *cipherState) nonceBytes() [12]byte {
	var n [12]byte
	binary.LittleEndian.PutUint64(n[4:], c.nonce)
	return n
}

func (c *cipherState) encryptWithAd(ad, plaintext []byte) ([]byte, error) {
	if len(c.key) == 0 {
		return plaintext, nil
	}
	aead, err := chacha20poly1305.New(c.key)
	if err != nil {
		return nil, err
	}
	n := c.nonceBytes()
	ct := aead.Seal(nil, n[:], plaintext, ad)
	c.nonce++
	return ct, nil
}

func (c *cipherState) decryptWithAd(ad, ciphertext []byte) ([]byte, error) {
	if len(c.key) == 0 {
		return ciphertext, nil
	}
	aead, err := chacha20poly1305.New(c.key)
	if err != nil {
		return nil, err
	}
	n := c.nonceBytes()
	pt, err := aead.Open(nil, n[:], ciphertext, ad)
	if err != nil {
		return nil, fmt.Errorf("sv2: decrypt: %w", err)
	}
	c.nonce++
	return pt, nil
}

// ---- Handshake state (initiator role only — NX means we have no static key)

type handshakeState struct {
	ck []byte
	h  [32]byte

	ePriv *btcec.PrivateKey
	eOurs [64]byte
}

func newInitiatorHandshakeState() *handshakeState {
	hs := &handshakeState{}
	h := sha256.Sum256([]byte(protocolName))
	hs.ck = h[:]
	hs.h = sha256.Sum256(h[:])
	return hs
}

func (hs *handshakeState) mixHash(data []byte) {
	sum := sha256.Sum256(append(append([]byte{}, hs.h[:]...), data...))
	hs.h = sum
}

func hkdf2(chainingKey, ikm []byte) (out1, out2 []byte) {
	tempKey := hmacSHA256(chainingKey, ikm)
	o1 := hmacSHA256(tempKey, []byte{0x01})
	o2 := hmacSHA256(tempKey, append(append([]byte{}, o1...), 0x02))
	return o1, o2
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func (hs *handshakeState) mixKey(ikm []byte) *handshakeCipher {
	ck, tempK := hkdf2(hs.ck, ikm)
	hs.ck = ck
	hc := &handshakeCipher{}
	hc.cs.initializeKey(tempK)
	return hc
}

type handshakeCipher struct {
	cs cipherState
}

func (hc *handshakeCipher) encryptAndHash(hs *handshakeState, plaintext []byte) ([]byte, error) {
	ct, err := hc.cs.encryptWithAd(hs.h[:], plaintext)
	if err != nil {
		return nil, err
	}
	hs.mixHash(ct)
	return ct, nil
}

func (hc *handshakeCipher) decryptAndHash(hs *handshakeState, ciphertext []byte) ([]byte, error) {
	pt, err := hc.cs.decryptWithAd(hs.h[:], ciphertext)
	if err != nil {
		return nil, err
	}
	hs.mixHash(ciphertext)
	return pt, nil
}

// ---- certificate verification (spec 4.5.2, 4.5.3) --------------------------

// certMessageHash computes spec 4.5.3.1's `m = SHA-256(version ||
// valid_from || not_valid_after || server_public_key)`.
func certMessageHash(version uint16, validFrom, notValidAfter uint32, serverPubX []byte) [32]byte {
	w := newWriter()
	w.U16(version)
	w.U32(validFrom)
	w.U32(notValidAfter)
	w.buf = append(w.buf, serverPubX...)
	return sha256.Sum256(w.Bytes())
}

func parseSchnorrSigFromCert(cert []byte) (version uint16, validFrom, notValidAfter uint32, sig []byte, err error) {
	if len(cert) != 74 {
		return 0, 0, 0, nil, fmt.Errorf("sv2: SIGNATURE_NOISE_MESSAGE wrong length %d", len(cert))
	}
	r := newReader(cert)
	version, _ = r.U16()
	validFrom, _ = r.U32()
	notValidAfter, _ = r.U32()
	sig = cert[10:74]
	return version, validFrom, notValidAfter, sig, nil
}

// decodeEllswiftX recovers the x-coordinate of the secp256k1 point a 64-byte
// EllSwift encoding represents (spec/BIP324's XSwiftEC) — needed to turn the
// responder's encrypted static key (what Act 2 actually carries) into the
// plain x-only pubkey a certificate signature verifies against and an
// operator's pinned pubkey string compares against.
func decodeEllswiftX(ellswiftBytes [64]byte) ([]byte, error) {
	var u, t secp256k1.FieldVal
	if overflow := u.SetByteSlice(ellswiftBytes[0:32]); overflow {
		return nil, fmt.Errorf("sv2: ellswift u-coordinate overflow")
	}
	if overflow := t.SetByteSlice(ellswiftBytes[32:64]); overflow {
		return nil, fmt.Errorf("sv2: ellswift t-coordinate overflow")
	}
	x, err := ellswift.XSwiftEC(&u, &t)
	if err != nil {
		return nil, fmt.Errorf("sv2: decode static key: %w", err)
	}
	xb := x.Normalize().Bytes()
	out := make([]byte, 32)
	copy(out, xb[:])
	return out, nil
}

// ---- base58check pubkey decode (spec 4.7) ----------------------------------

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// DecodeAuthorityPubkeyBase58 parses the base58check-encoded authority pubkey
// string a pool publishes (spec 4.7: 2-byte version prefix [1,0] + 32-byte
// x-only pubkey + 4-byte double-SHA256 checksum) back into the raw 32-byte
// x-only pubkey ConnectInitiator pins against. This is what an operator
// pastes from a pool's admin panel / public config page into GoVault's own
// pool configuration.
func DecodeAuthorityPubkeyBase58(s string) ([]byte, error) {
	num := new(big.Int)
	for _, c := range s {
		idx := -1
		for i, a := range base58Alphabet {
			if a == c {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("sv2: invalid base58 character %q", c)
		}
		num.Mul(num, big.NewInt(58))
		num.Add(num, big.NewInt(int64(idx)))
	}
	decoded := num.Bytes()
	// Restore leading zero bytes lost to big.Int (each leading '1' encodes one).
	leadingOnes := 0
	for _, c := range s {
		if c != rune(base58Alphabet[0]) {
			break
		}
		leadingOnes++
	}
	full := make([]byte, leadingOnes+len(decoded))
	copy(full[leadingOnes:], decoded)

	if len(full) != 2+32+4 {
		return nil, fmt.Errorf("sv2: decoded pubkey wrong length %d, want 38", len(full))
	}
	payload := full[:2+32]
	checksum := full[2+32:]
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	if string(h2[:4]) != string(checksum) {
		return nil, fmt.Errorf("sv2: checksum mismatch — mistyped pubkey?")
	}
	if payload[0] != 1 || payload[1] != 0 {
		return nil, fmt.Errorf("sv2: unexpected version prefix %x, want 0100", payload[0:2])
	}
	return payload[2:], nil
}

// ecdh wraps ellswift.V2Ecdh for the initiator role (initiating=true).
func ecdh(priv *btcec.PrivateKey, ellswiftOurs, ellswiftTheirs [64]byte) ([]byte, error) {
	h, err := ellswift.V2Ecdh(priv, ellswiftTheirs, ellswiftOurs, true /* initiating */)
	if err != nil {
		return nil, fmt.Errorf("sv2: ECDH: %w", err)
	}
	return h[:], nil
}

// ---- NX-handshake, initiator side (spec 4.5.1.1, 4.5.2.2) ------------------

// ConnectInitiator performs the full initiator-side NX handshake over conn:
// sends Act 1 (our ephemeral key), receives Act 2 (responder's ephemeral +
// encrypted static key + certificate), verifies the certificate against
// pinnedPubX (the pool's x-only pubkey, obtained out-of-band — e.g. via
// DecodeAuthorityPubkeyBase58 on a string from the pool's own config page),
// and returns a ready Transport. Returns an error — never a Transport — if
// the responder's actual static key doesn't match pinnedPubX: this is the
// whole point of pinning, a mismatch here means either a misconfigured pool
// address or a real MITM, and silently proceeding would defeat it.
func ConnectInitiator(conn io.ReadWriter, pinnedPubX []byte) (*Transport, error) {
	if len(pinnedPubX) != 32 {
		return nil, fmt.Errorf("sv2: pinned pubkey must be 32 bytes, got %d", len(pinnedPubX))
	}
	hs := newInitiatorHandshakeState()

	ePriv, eOurs, err := ellswift.EllswiftCreate()
	if err != nil {
		return nil, fmt.Errorf("sv2: handshake generate ephemeral: %w", err)
	}
	hs.ePriv, hs.eOurs = ePriv, eOurs

	// --- Act 1: send our ephemeral key (64 bytes, plaintext) --------------
	if _, err := conn.Write(eOurs[:]); err != nil {
		return nil, fmt.Errorf("sv2: handshake act1 write: %w", err)
	}
	hs.mixHash(eOurs[:])
	// Act 1's implicit empty payload still goes through MixHash — see
	// asicpool's noise.go Act1 comment for why (confirmed against the SRI
	// reference during that project's own real-hardware integration work).
	hs.mixHash(nil)

	// --- Act 2: receive responder's 234-byte message -----------------------
	var act2 [234]byte
	if _, err := io.ReadFull(conn, act2[:]); err != nil {
		return nil, fmt.Errorf("sv2: handshake act2 read: %w", err)
	}
	var rePub [64]byte
	copy(rePub[:], act2[0:64])
	hs.mixHash(rePub[:])

	eeSecret, err := ecdh(ePriv, eOurs, rePub)
	if err != nil {
		return nil, fmt.Errorf("sv2: ee ecdh: %w", err)
	}
	hc := hs.mixKey(eeSecret)

	encStatic := act2[64:144] // 64 + 16 MAC
	rsPubBytes, err := hc.decryptAndHash(hs, encStatic)
	if err != nil {
		return nil, fmt.Errorf("sv2: decrypt responder static key: %w", err)
	}
	var rsPub [64]byte
	copy(rsPub[:], rsPubBytes)

	esSecret, err := ecdh(ePriv, eOurs, rsPub)
	if err != nil {
		return nil, fmt.Errorf("sv2: es ecdh: %w", err)
	}
	hc = hs.mixKey(esSecret)

	encSig := act2[144:234] // 74 + 16 MAC
	sigMsg, err := hc.decryptAndHash(hs, encSig)
	if err != nil {
		return nil, fmt.Errorf("sv2: decrypt signature message: %w", err)
	}

	// --- Verify: the responder's actual static key matches what we pinned,
	// AND its certificate is a valid self-signature over that same key.
	// Both checks matter: pinning alone defeats a MITM; the signature check
	// additionally catches a pool that (bug or otherwise) sent a cert that
	// doesn't match its own key, which pinning-only wouldn't distinguish from
	// "wrong but internally self-consistent."
	staticX, err := decodeEllswiftX(rsPub)
	if err != nil {
		return nil, fmt.Errorf("sv2: decode responder static key: %w", err)
	}
	if !bytesEqual32(staticX, pinnedPubX) {
		return nil, fmt.Errorf("sv2: responder static key does not match pinned pubkey — possible MITM or wrong pool address")
	}

	version, validFrom, notValidAfter, sigBytes, err := parseSchnorrSigFromCert(sigMsg)
	if err != nil {
		return nil, fmt.Errorf("sv2: parse certificate: %w", err)
	}
	sig, err := schnorr.ParseSignature(sigBytes)
	if err != nil {
		return nil, fmt.Errorf("sv2: parse certificate signature: %w", err)
	}
	pubKey, err := schnorr.ParsePubKey(staticX)
	if err != nil {
		return nil, fmt.Errorf("sv2: parse responder pubkey: %w", err)
	}
	m := certMessageHash(version, validFrom, notValidAfter, staticX)
	if !sig.Verify(m[:], pubKey) {
		return nil, fmt.Errorf("sv2: certificate signature does not verify")
	}
	now := uint32(time.Now().Unix())
	if now < validFrom || now >= notValidAfter {
		return nil, fmt.Errorf("sv2: certificate not valid now (valid_from=%d not_valid_after=%d now=%d)", validFrom, notValidAfter, now)
	}

	// Initiator's c1 = encrypt (initiator->responder), c2 = decrypt
	// (responder->initiator).
	c1Key, c2Key := hkdf2(hs.ck, nil)
	t := &Transport{rw: conn}
	t.send.initializeKey(c1Key)
	t.recv.initializeKey(c2Key)
	return t, nil
}

func bytesEqual32(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
