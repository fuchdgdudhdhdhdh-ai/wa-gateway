package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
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
	if !validPhoneNumber("15551234567") {
		t.Fatal("valid ASCII phone number was rejected")
	}
	for _, value := range []string{"0123456789", "١٢٣٤٥٦٧٨", "1234567890123456"} {
		if validPhoneNumber(value) {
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

func TestPostgresSQLStorePrimaryDevicePersistence(t *testing.T) {
	databaseURL := os.Getenv("WA_GATEWAY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WA_GATEWAY_TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	container, err := sqlstore.New(ctx, "pgx", databaseURL, nil)
	if err != nil {
		t.Fatalf("initialize PostgreSQL whatsmeow store: %v", err)
	}
	defer container.Close()

	device := container.NewDevice()
	jid := types.NewJID(fmt.Sprintf("1555%010d", time.Now().UnixNano()%10_000_000_000), types.DefaultUserServer)
	device.ID = &jid
	if err = ensurePrimaryAccountIdentity(device); err != nil {
		t.Fatal(err)
	}
	if err = device.Save(ctx); err != nil {
		t.Fatalf("save primary device: %v", err)
	}
	defer func() {
		if err := device.Delete(ctx); err != nil {
			t.Errorf("delete test device: %v", err)
		}
	}()

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		t.Fatalf("load devices from PostgreSQL: %v", err)
	}
	var stored *store.Device
	for _, candidate := range devices {
		if candidate.GetJID() == jid {
			stored = candidate
			break
		}
	}
	if stored == nil {
		t.Fatalf("saved device %s was not returned by GetAllDevices", jid)
	}
	if stored.Account == nil ||
		len(stored.Account.AccountSignatureKey) != 32 ||
		len(stored.Account.AccountSignature) != 64 ||
		len(stored.Account.DeviceSignature) != 64 {
		t.Fatal("stored primary ADV account identity is incomplete")
	}
}


func TestDurableDeviceOwnerMapping(t *testing.T) {
	databaseURL := os.Getenv("WA_GATEWAY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WA_GATEWAY_TEST_DATABASE_URL is not configured")
	}
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wa_gateway_device_owners (
		telegram_id BIGINT PRIMARY KEY,
		device_id TEXT NOT NULL UNIQUE,
		phone TEXT NOT NULL,
		push_name TEXT NOT NULL DEFAULT 'User',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		t.Fatal(err)
	}

	manager := &Manager{ownerDB: db}
	telegramID := time.Now().UnixNano()
	deviceID := fmt.Sprintf("owner-test-%d@s.whatsapp.net", telegramID)
	if err = manager.saveDeviceOwner(ctx, telegramID, deviceID, "15551234567", "Before"); err != nil {
		t.Fatalf("save device owner: %v", err)
	}
	owner, err := manager.deviceOwnerByID(ctx, deviceID)
	if err != nil {
		t.Fatalf("load device owner: %v", err)
	}
	if owner == nil || owner.TelegramID != telegramID || owner.Phone != "15551234567" || owner.PushName != "Before" {
		t.Fatalf("unexpected owner record: %#v", owner)
	}
	if err = manager.updateDeviceOwnerName(ctx, telegramID, "After"); err != nil {
		t.Fatalf("update device owner: %v", err)
	}
	owner, err = manager.deviceOwnerByID(ctx, deviceID)
	if err != nil || owner == nil || owner.PushName != "After" {
		t.Fatalf("updated owner record = %#v, err=%v", owner, err)
	}
	if err = manager.deleteDeviceOwner(ctx, telegramID); err != nil {
		t.Fatalf("delete device owner: %v", err)
	}
	owner, err = manager.deviceOwnerByID(ctx, deviceID)
	if err != nil || owner != nil {
		t.Fatalf("owner should be deleted: owner=%#v err=%v", owner, err)
	}
}
