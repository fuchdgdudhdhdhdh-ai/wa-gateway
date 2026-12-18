package whatsmeow

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/store"
	waKeys "go.mau.fi/whatsmeow/util/keys"
)

func TestSplitPhoneCountryCallingCodes(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		cc    string
		phone string
	}{
		{name: "North America", raw: "15551234567", cc: "1", phone: "5551234567"},
		{name: "United Kingdom", raw: "447700900123", cc: "44", phone: "7700900123"},
		{name: "Switzerland", raw: "41791234567", cc: "41", phone: "791234567"},
		{name: "Ghana", raw: "+233201234567", cc: "233", phone: "201234567"},
		{name: "Bangladesh", raw: "8801712345678", cc: "880", phone: "1712345678"},
		{name: "Taiwan", raw: "886912345678", cc: "886", phone: "912345678"},
		{name: "Short valid three-digit code", raw: "35812345", cc: "358", phone: "12345"},
		{name: "South Sudan", raw: "211912345678", cc: "211", phone: "912345678"},
		{name: "United Arab Emirates", raw: "971501234567", cc: "971", phone: "501234567"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, phone, err := SplitPhone(tt.raw)
			if err != nil {
				t.Fatalf("SplitPhone(%q) returned error: %v", tt.raw, err)
			}
			if cc != tt.cc || phone != tt.phone {
				t.Fatalf("SplitPhone(%q) = (%q, %q), want (%q, %q)", tt.raw, cc, phone, tt.cc, tt.phone)
			}
		})
	}
}

func TestSplitPhoneRejectsUnknownCallingCode(t *testing.T) {
	if _, _, err := SplitPhone("999123456"); err == nil {
		t.Fatal("SplitPhone should reject an unknown calling code")
	}
}

func TestSplitPhoneRejectsInvalidLength(t *testing.T) {
	for _, phone := range []string{"1234567", "1234567890123456"} {
		if _, _, err := SplitPhone(phone); err == nil {
			t.Errorf("SplitPhone(%q) expected a length error", phone)
		}
	}
}

func TestSplitPhoneRejectsLeadingZero(t *testing.T) {
	if _, _, err := SplitPhone("0123456789"); err == nil {
		t.Fatal("SplitPhone should reject numbers beginning with zero")
	}
}

func TestMapRegReasonTemporarilyUnavailable(t *testing.T) {
	if err := mapRegReason("temporarily_unavailable"); !errors.Is(err, ErrTemporarilyUnavailable) {
		t.Fatalf("mapRegReason returned %v, want ErrTemporarilyUnavailable", err)
	}
}

func testAndroidTokenMaterialJSON() string {
	secretKey := bytes.Repeat([]byte{0x42}, 64)
	classesDexMD5 := bytes.Repeat([]byte{0x24}, 16)
	certificate := []byte{0x30, 0x03, 0x02, 0x01, 0x01}
	material := androidTokenMaterialJSON{
		PackageName:   "com.whatsapp",
		SecretKey:     base64.StdEncoding.EncodeToString(secretKey),
		ClassesDexMD5: base64.StdEncoding.EncodeToString(classesDexMD5),
		Certificates:  []string{base64.StdEncoding.EncodeToString(certificate)},
	}
	encoded, _ := json.Marshal(material)
	return string(encoded)
}

func setTestAndroidTokenMaterial(t *testing.T) {
	t.Helper()
	t.Setenv(androidTokenMaterialEnv, testAndroidTokenMaterialJSON())
}

func newRegistrationTestDevice() *store.Device {
	identity := waKeys.NewKeyPair()
	return &store.Device{
		NoiseKey:       waKeys.NewKeyPair(),
		IdentityKey:    identity,
		SignedPreKey:   identity.CreateSignedPreKey(1),
		RegistrationID: 0x1234,
		AdvSecretKey:   []byte("0123456789abcdef0123456789abcdef"),
	}
}

func TestComputeAndroidRegistrationTokenMatchesHMAC(t *testing.T) {
	materialJSON := testAndroidTokenMaterialJSON()
	got, err := computeAndroidRegistrationToken("791234567", materialJSON)
	if err != nil {
		t.Fatalf("computeAndroidRegistrationToken returned error: %v", err)
	}

	secretKey := bytes.Repeat([]byte{0x42}, 64)
	classesDexMD5 := bytes.Repeat([]byte{0x24}, 16)
	certificate := []byte{0x30, 0x03, 0x02, 0x01, 0x01}
	mac := hmac.New(sha1.New, secretKey)
	_, _ = mac.Write(certificate)
	_, _ = mac.Write(classesDexMD5)
	_, _ = mac.Write([]byte("791234567"))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("registration token = %q, want %q", got, want)
	}
	otherNumber, err := computeAndroidRegistrationToken("791234568", materialJSON)
	if err != nil {
		t.Fatal(err)
	}
	if otherNumber == got {
		t.Fatal("registration token must be bound to the national phone number")
	}
}

func TestComputeAndroidRegistrationTokenRejectsMissingMaterial(t *testing.T) {
	if _, err := computeAndroidRegistrationToken("791234567", ""); err == nil {
		t.Fatal("missing Android APK material should be rejected")
	}
}

func TestBuildCodeRequestForm(t *testing.T) {
	setTestAndroidTokenMaterial(t)
	device := newRegistrationTestDevice()
	body, err := buildCodeRequestForm(RegisterOptions{
		CC: "41", Phone: "791234567", Method: "sms", MCC: "228", MNC: "01",
	}, device, "")
	if err != nil {
		t.Fatalf("buildCodeRequestForm returned error: %v", err)
	}
	form, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("ParseQuery returned error: %v", err)
	}
	if got := form.Get("in"); got != "791234567" {
		t.Fatalf("in = %q, want national number", got)
	}
	if got := form.Get("phone"); got != "" {
		t.Fatalf("legacy field phone unexpectedly set to %q", got)
	}
	if got := form.Get("method"); got != "sms" {
		t.Fatalf("method = %q, want sms", got)
	}
	if got := form.Get("token"); got == "" {
		t.Fatal("Android registration token is missing")
	} else if want, err := computeAndroidRegistrationToken("791234567", testAndroidTokenMaterialJSON()); err != nil {
		t.Fatal(err)
	} else if got != want {
		t.Fatalf("token = %q, want per-number Android token %q", got, want)
	}
	if got := form.Get("mcc"); got != "228" {
		t.Fatalf("mcc = %q, want 228", got)
	}
	if got := form.Get("sim_mcc"); got != "228" {
		t.Fatalf("sim_mcc = %q, want 228", got)
	}
	if _, ok := form["platform"]; ok {
		t.Fatal("platform must be advertised in User-Agent, not as a form parameter")
	}
	if got := form.Get("id"); len(got) != 16 {
		t.Fatalf("decoded recovery id has %d bytes, want 16", len(got))
	}
	if got := form.Get("backup_token"); len(got) != 20 {
		t.Fatalf("decoded backup token has %d bytes, want 20", len(got))
	}
	if got := form.Get("fdid"); len(got) != 36 {
		t.Fatalf("fdid = %q, want UUID string", got)
	}
	if got := form.Get("expid"); got == "" {
		t.Fatal("expid is missing")
	}
	if got := form.Get("attestation"); got != "" {
		t.Fatalf("attestation should be absent, got %q", got)
	}
}

func TestBuildCodeRequestFormIncludesKeyBundle(t *testing.T) {
	setTestAndroidTokenMaterial(t)
	device := newRegistrationTestDevice()
	body, err := buildCodeRequestForm(RegisterOptions{
		CC: "41", Phone: "791234567", Method: "sms",
	}, device, "")
	if err != nil {
		t.Fatalf("buildCodeRequestForm returned error: %v", err)
	}
	form, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("ParseQuery returned error: %v", err)
	}

	decode := func(name string) []byte {
		t.Helper()
		value, err := base64.RawURLEncoding.DecodeString(form.Get(name))
		if err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		return value
	}
	if got := decode("authkey"); !bytes.Equal(got, device.NoiseKey.Pub[:]) {
		t.Fatal("authkey does not match the device Noise public key")
	}
	if got := decode("e_ident"); !bytes.Equal(got, device.IdentityKey.Pub[:]) {
		t.Fatal("e_ident does not match the Signal identity public key")
	}
	if got := decode("e_keytype"); !bytes.Equal(got, []byte{0x05}) {
		t.Fatalf("e_keytype = %x, want 05", got)
	}
	if got := decode("e_regid"); len(got) != 4 || binary.BigEndian.Uint32(got) != device.RegistrationID {
		t.Fatalf("e_regid = %x, want 4-byte big-endian %d", got, device.RegistrationID)
	}
	if got := decode("e_skey_id"); len(got) != 3 || binary.BigEndian.Uint32(append([]byte{0}, got...)) != device.SignedPreKey.KeyID {
		t.Fatalf("e_skey_id = %x, want 3-byte big-endian %d", got, device.SignedPreKey.KeyID)
	}
	if got := decode("e_skey_val"); !bytes.Equal(got, device.SignedPreKey.Pub[:]) {
		t.Fatal("e_skey_val does not match the signed pre-key public key")
	}
	if got := decode("e_skey_sig"); !bytes.Equal(got, device.SignedPreKey.Signature[:]) {
		t.Fatal("e_skey_sig does not match the signed pre-key signature")
	}
}

func TestBuildCodeRequestFormIncludesAttestation(t *testing.T) {
	setTestAndroidTokenMaterial(t)
	body, err := buildCodeRequestForm(RegisterOptions{
		CC: "41", Phone: "791234567", Method: "voice",
	}, newRegistrationTestDevice(), "test-attestation")
	if err != nil {
		t.Fatalf("buildCodeRequestForm returned error: %v", err)
	}
	form, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("ParseQuery returned error: %v", err)
	}
	if got := form.Get("attestation"); got != "test-attestation" {
		t.Fatalf("attestation = %q, want configured value", got)
	}
}

func TestRegistrationFingerprintStableAcrossRequests(t *testing.T) {
	setTestAndroidTokenMaterial(t)
	device := newRegistrationTestDevice()
	opts := RegisterOptions{CC: "41", Phone: "791234567", Method: "sms"}
	first, err := buildCodeRequestForm(opts, device, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildCodeRequestForm(opts, device, "")
	if err != nil {
		t.Fatal(err)
	}
	firstForm, _ := url.ParseQuery(first)
	secondForm, _ := url.ParseQuery(second)
	for _, key := range []string{"fdid", "expid", "id", "backup_token"} {
		if firstForm.Get(key) != secondForm.Get(key) {
			t.Errorf("%s changed between repeated requests", key)
		}
	}
}

func TestBuildCodeRequestFormNormalizesRegistrationID(t *testing.T) {
	setTestAndroidTokenMaterial(t)
	device := newRegistrationTestDevice()
	device.RegistrationID = 0xffffffff
	body, err := buildCodeRequestForm(RegisterOptions{
		CC: "41", Phone: "791234567", Method: "sms",
	}, device, "")
	if err != nil {
		t.Fatalf("buildCodeRequestForm returned error: %v", err)
	}
	if device.RegistrationID == 0 || device.RegistrationID > 0x3fff {
		t.Fatalf("registration ID = %d, want range 1..0x3fff", device.RegistrationID)
	}
	form, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("ParseQuery returned error: %v", err)
	}
	encodedID, err := base64.RawURLEncoding.DecodeString(form.Get("e_regid"))
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint32(encodedID); got != device.RegistrationID {
		t.Fatalf("encoded registration ID = %d, want %d", got, device.RegistrationID)
	}
}

func TestRegistrationUserAgentHasNativeAndroidShape(t *testing.T) {
	const want = "WhatsApp/2.26.29.73 Android/14 Device/Google-Pixel_7"
	if got := registrationUserAgent(); got != want {
		t.Fatalf("registrationUserAgent() = %q, want %q", got, want)
	}
	if strings.Count(registrationUserAgent(), " ") != 2 {
		t.Fatal("registration User-Agent must preserve the two native separators")
	}
}

func TestNewRegistrationRequestTokenIsUUIDv4(t *testing.T) {
	token, err := newRegistrationRequestToken()
	if err != nil {
		t.Fatalf("newRegistrationRequestToken() error: %v", err)
	}
	if len(token) != 36 || token[8] != '-' || token[13] != '-' || token[18] != '-' || token[23] != '-' {
		t.Fatalf("request token is not UUID-shaped: %q", token)
	}
	raw := strings.ReplaceAll(token, "-", "")
	decoded, err := hex.DecodeString(raw)
	if err != nil || len(decoded) != 16 {
		t.Fatalf("request token is not a 16-byte UUID: %q", token)
	}
	if decoded[6]>>4 != 4 || decoded[8]>>6 != 2 {
		t.Fatalf("request token is not RFC 4122 UUIDv4: %q", token)
	}
}
