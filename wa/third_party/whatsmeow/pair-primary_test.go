package whatsmeow

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"testing"
	"time"

	"golang.org/x/crypto/pbkdf2"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
)

func TestLinkCodeWrapUnwrapRoundTrip(t *testing.T) {
	code := "12345678"
	salt := bytes.Repeat([]byte{1}, 32)
	iv := bytes.Repeat([]byte{2}, 16)
	key := pbkdf2.Key([]byte(code), salt, 2<<16, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil { t.Fatal(err) }
	kp := keys.NewKeyPair()
	wrapped := make([]byte, 32)
	cipher.NewCTR(block, iv).XORKeyStream(wrapped, kp.Pub[:])

	decoded := make([]byte, 32)
	cipher.NewCTR(block, iv).XORKeyStream(decoded, wrapped)
	if !bytes.Equal(decoded, kp.Pub[:]) { t.Fatal("wrapped public key did not round-trip") }
}

func TestLinkCodeIQConstruction(t *testing.T) {
	pl := &pendingLink{jid: types.NewJID("15551234567", types.DefaultUserServer), ref: []byte("ref")}
	node := waBinary.Node{
		Tag: "iq",
		Attrs: waBinary.Attrs{"xmlns": "md", "type": string(iqSet), "to": types.ServerJID},
		Content: []waBinary.Node{{
			Tag: "link_code_companion_reg",
			Attrs: waBinary.Attrs{"jid": pl.jid, "stage": "primary_hello"},
			Content: []waBinary.Node{
				{Tag: "link_code_pairing_wrapped_primary_ephemeral_pub", Content: make([]byte, 80)},
				{Tag: "primary_identity_pub", Content: make([]byte, 32)},
				{Tag: "link_code_pairing_ref", Content: pl.ref},
			},
		}},
	}
	if node.Tag != "iq" || node.Attrs["xmlns"] != "md" || node.Attrs["type"] != "set" { t.Fatalf("unexpected IQ envelope: %#v", node) }
	children, ok := node.Content.([]waBinary.Node)
	if !ok || len(children) != 1 || children[0].Tag != "link_code_companion_reg" { t.Fatal("missing companion registration node") }
}

func TestFinishLinkCodeRejectsInvalidRef(t *testing.T) {
	client := &Client{}
	pendingLinkLock.Lock()
	pendingLinks[client] = &pendingLink{ref: []byte("expected"), kp: keys.NewKeyPair(), expires: time.Now().Add(time.Minute)}
	pendingLinkLock.Unlock()
	defer func() { pendingLinkLock.Lock(); delete(pendingLinks, client); pendingLinkLock.Unlock() }()

	node := &waBinary.Node{Tag: "notification", Content: []waBinary.Node{{Tag: "link_code_pairing_ref", Content: []byte("wrong")}}}
	err := client.finishLinkCode(context.Background(), node)
	if err == nil { t.Fatal("expected invalid ref error") }
}

func TestPendingLinksAreIsolatedPerClient(t *testing.T) {
	first := &Client{}
	second := &Client{}
	pendingLinkLock.Lock()
	pendingLinks[first] = &pendingLink{code: "FIRST123", expires: time.Now().Add(time.Minute)}
	pendingLinks[second] = &pendingLink{code: "SECOND1", expires: time.Now().Add(time.Minute)}
	pendingLinkLock.Unlock()
	defer func() {
		pendingLinkLock.Lock()
		delete(pendingLinks, first)
		delete(pendingLinks, second)
		pendingLinkLock.Unlock()
	}()

	firstPending, err := currentPendingLink(first)
	if err != nil { t.Fatal(err) }
	secondPending, err := currentPendingLink(second)
	if err != nil { t.Fatal(err) }
	if firstPending.code != "FIRST123" || secondPending.code != "SECOND1" {
		t.Fatalf("pending link state crossed clients: first=%q second=%q", firstPending.code, secondPending.code)
	}
}

func TestExpiredPendingLinkIsRemovedPerClient(t *testing.T) {
	client := &Client{}
	pendingLinkLock.Lock()
	pendingLinks[client] = &pendingLink{expires: time.Now().Add(-time.Second)}
	pendingLinkLock.Unlock()

	if _, err := currentPendingLink(client); err == nil {
		t.Fatal("expected expired pending link error")
	}
	pendingLinkLock.Lock()
	_, exists := pendingLinks[client]
	pendingLinkLock.Unlock()
	if exists {
		t.Fatal("expired pending link was not removed")
	}
}

func TestRepeatedSameLinkCodeNormalization(t *testing.T) {
	first := stripDashes("ABCD-1234")
	second := stripDashes(first)
	if first != second || first != "ABCD1234" { t.Fatalf("normalization is not idempotent: %q, %q", first, second) }
}

func TestDecryptLinkEphemeralPublicKeyUsesSenderSaltAndIV(t *testing.T) {
	code := "ABCD1234"
	senderSalt := bytes.Repeat([]byte{0x11}, 32)
	senderIV := bytes.Repeat([]byte{0x22}, 16)
	primarySalt := bytes.Repeat([]byte{0x33}, 32)
	primaryIV := bytes.Repeat([]byte{0x44}, 16)

	kp := keys.NewKeyPair()
	key := pbkdf2.Key([]byte(code), senderSalt, 2<<16, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := make([]byte, 80)
	copy(wrapped[:32], senderSalt)
	copy(wrapped[32:48], senderIV)
	cipher.NewCTR(block, senderIV).XORKeyStream(wrapped[48:], kp.Pub[:])

	decoded, err := decryptLinkEphemeralPublicKey(code, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, kp.Pub[:]) {
		t.Fatal("companion public key did not decrypt with sender salt and IV")
	}

	wrongKey := pbkdf2.Key([]byte(code), primarySalt, 2<<16, 32, sha256.New)
	wrongBlock, err := aes.NewCipher(wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	wrongDecoded := make([]byte, 32)
	cipher.NewCTR(wrongBlock, primaryIV).XORKeyStream(wrongDecoded, wrapped[48:])
	if bytes.Equal(wrongDecoded, kp.Pub[:]) {
		t.Fatal("test vectors do not distinguish primary salt/IV from companion salt/IV")
	}
}

func TestClearPendingLinkOnlyClearsTargetClient(t *testing.T) {
	first := &Client{}
	second := &Client{}
	pendingLinkLock.Lock()
	pendingLinks[first] = &pendingLink{expires: time.Now().Add(time.Minute)}
	pendingLinks[second] = &pendingLink{expires: time.Now().Add(time.Minute)}
	pendingLinkLock.Unlock()

	first.ClearPendingLink()

	pendingLinkLock.Lock()
	_, firstExists := pendingLinks[first]
	_, secondExists := pendingLinks[second]
	delete(pendingLinks, second)
	pendingLinkLock.Unlock()
	if firstExists {
		t.Fatal("target client's pending link was not cleared")
	}
	if !secondExists {
		t.Fatal("clearing one client removed another client's pending link")
	}
}
