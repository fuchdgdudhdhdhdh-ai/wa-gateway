package main

import (
	"bytes"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/util/keys"
)

func TestEnsurePrimaryAccountIdentity(t *testing.T) {
	identityKey := keys.NewKeyPair()
	device := &store.Device{IdentityKey: identityKey}

	ensurePrimaryAccountIdentity(device)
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

	existing := device.Account
	ensurePrimaryAccountIdentity(device)
	if device.Account != existing {
		t.Fatal("existing account identity was unexpectedly replaced")
	}
}
