package main

import (
	"bytes"
	"testing"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/util/keys"
)

func TestEnsurePrimaryAccountIdentity(t *testing.T) {
	identityKey := keys.NewKeyPair()
	device := &store.Device{IdentityKey: identityKey}

	if err := ensurePrimaryAccountIdentity(device); err != nil {
		t.Fatal(err)
	}
	if device.Account == nil {
		t.Fatal("account identity was not initialized")
	}
	if len(device.Account.AccountSignatureKey) != 32 ||
		len(device.Account.AccountSignature) != 64 ||
		len(device.Account.DeviceSignature) != 64 {
		t.Fatalf("account identity has invalid field lengths: key=%d account_sig=%d device_sig=%d",
			len(device.Account.AccountSignatureKey),
			len(device.Account.AccountSignature),
			len(device.Account.DeviceSignature))
	}
	if !bytes.Equal(device.Account.AccountSignatureKey, identityKey.Pub[:]) {
		t.Fatal("account signature key does not match the device identity key")
	}

	publicKey := ecc.NewDjbECPublicKey(*identityKey.Pub)
	accountMessage := append(append([]byte{}, whatsmeow.AdvAccountSignaturePrefix...), device.Account.Details...)
	var accountSignature [64]byte
	copy(accountSignature[:], device.Account.AccountSignature)
	if !ecc.VerifySignature(publicKey, accountMessage, accountSignature) {
		t.Fatal("primary account signature is invalid")
	}

	deviceMessage := append(append([]byte{}, whatsmeow.AdvDeviceSignaturePrefix...), device.Account.Details...)
	deviceMessage = append(deviceMessage, identityKey.Pub[:]...)
	deviceMessage = append(deviceMessage, device.Account.AccountSignatureKey...)
	var deviceSignature [64]byte
	copy(deviceSignature[:], device.Account.DeviceSignature)
	if !ecc.VerifySignature(publicKey, deviceMessage, deviceSignature) {
		t.Fatal("primary device signature is invalid")
	}

	existing := device.Account
	if err := ensurePrimaryAccountIdentity(device); err != nil {
		t.Fatal(err)
	}
	if device.Account != existing {
		t.Fatal("existing account identity was unexpectedly replaced")
	}
}

func TestEnsurePrimaryAccountIdentityRejectsMissingKey(t *testing.T) {
	if err := ensurePrimaryAccountIdentity(&store.Device{}); err == nil {
		t.Fatal("expected an error when the device identity key is missing")
	}
}

func TestPrimaryADVIdentityDefaultsToE2EE(t *testing.T) {
	if got := (&waAdv.ADVDeviceIdentity{}).GetDeviceType(); got != waAdv.ADVEncryptionType_E2EE {
		t.Fatalf("default device type = %v, want E2EE", got)
	}
}

func TestSidecarInputValidators(t *testing.T) {
	if !validASCIIDigits("15551234567", 8, 15) {
		t.Fatal("valid ASCII phone number was rejected")
	}
	for _, value := range []string{"0123456789", "١٢٣٤٥٦٧٨", "1234567890123456"} {
		if validASCIIDigits(value, 8, 15) {
			t.Errorf("invalid phone input %q was accepted", value)
		}
	}
	if !validASCIIDigits("123456", 6, 6) {
		t.Fatal("valid six-digit code was rejected")
	}
	if validASCIIDigits("12345a", 6, 6) {
		t.Fatal("non-digit code was accepted")
	}
	if !validLinkCode("ABCD1234") {
		t.Fatal("valid link code was rejected")
	}
	for _, value := range []string{"ABCD-1234", "ABCD１２３４", "1234567", "abcdefgh"} {
		if validLinkCode(value) {
			t.Errorf("invalid link code %q was accepted", value)
		}
	}
}
