package whatsmeow

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

const registrationBaseURL = "https://v.whatsapp.net/v2"

var (
	ErrPhoneOccupied            = errors.New("номер уже используется")
	ErrInvalidCode              = errors.New("неверный код")
	ErrCodeExpired               = errors.New("код истёк")
	ErrAttestation               = errors.New("требуется attestation-токен")
	ErrTemporarilyUnavailable    = errors.New("temporarily_unavailable")
)

// AttestationToken можно заполнить снаружи, если сервер его требует.
var AttestationToken string

type RegisterOptions struct {
	CC     string
	Phone  string
	Method string // "sms" | "voice"
	MCC    string
	MNC    string
	VName  string
}

type regResponse struct {
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Param    string `json:"param"`
	RetrySec int    `json:"retry_after"`
	Routing  struct {
		CRSC string `json:"crsc"`
		DC   string `json:"dc"`
		Edge string `json:"edge_routing_info"`
	} `json:"routing_info"`
}

var countryCodes = []string{
	// Three-digit country calling codes must come before two-digit codes.
	"211", "212", "213", "216", "218",
	"220", "221", "222", "223", "224", "225", "226", "227", "228", "229",
	"230", "231", "232", "233", "234", "235", "236", "237", "238", "239",
	"240", "241", "242", "243", "244", "245", "246", "247", "248", "249",
	"250", "251", "252", "253", "254", "255", "256", "257", "258", "259",
	"260", "261", "262", "263", "264", "265", "266", "267", "268", "269",
	"290", "291", "297", "298", "299",
	"350", "351", "352", "353", "354", "355", "356", "357", "358", "359",
	"370", "371", "372", "373", "374", "375", "376", "377", "378", "380",
	"381", "382", "383", "385", "386", "387", "389",
	"420", "421", "423",
	"500", "501", "502", "503", "504", "505", "506", "507", "508", "509",
	"590", "591", "592", "593", "594", "595", "596", "597", "598", "599",
	"670", "672", "673", "674", "675", "676", "677", "678", "679", "680",
	"681", "682", "683", "685", "686", "687", "688", "689", "690", "691", "692",
	"800", "808", "850", "852", "853", "855", "856", "870", "878", "880", "881", "882", "883", "886", "888", "979",
	"960", "961", "962", "963", "964", "965", "966", "967", "968",
	"970", "971", "972", "973", "974", "975", "976", "977",
	"992", "993", "994", "995", "996", "998",
	// Two-digit calling codes.
	"20", "27", "30", "31", "32", "33", "34", "36", "39", "40", "41",
	"43", "44", "45", "46", "47", "48", "49", "51", "52", "53", "54",
	"55", "56", "57", "58", "60", "61", "62", "63", "64", "65", "66",
	"81", "82", "84", "86", "90", "91", "92", "93", "94", "95", "98",
	// Single-digit calling codes.
	"1", "7",
}

// SplitPhone отделяет код страны от номера.
func SplitPhone(raw string) (cc, phone string, err error) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, raw)
	if len(digits) < 8 || len(digits) > 15 {
		return "", "", fmt.Errorf("некорректная длина номера: %d", len(digits))
	}
	if strings.HasPrefix(digits, "0") {
		return "", "", fmt.Errorf("номер не должен начинаться с 0")
	}
	for _, c := range countryCodes {
		if strings.HasPrefix(digits, c) && len(digits) >= len(c)+4 {
			return c, digits[len(c):], nil
		}
	}
	return "", "", fmt.Errorf("неизвестный код страны в номере")
}

func registrationUserAgent() string {
	// WhatsApp derives the client platform from this exact User-Agent shape.
	// Keep the two spaces separating app, OS and device components intact.
	return "WhatsApp/2.26.29.73 Android/14 Device/Google-Pixel_7"
}

func newRegistrationRequestToken() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	// RFC 4122 UUIDv4 formatting, matching the native Android request header.
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:], nil
}

func (cli *Client) regPost(ctx context.Context, path string, form url.Values) (*regResponse, error) {
	return cli.regPostBody(ctx, path, form.Encode())
}

func (cli *Client) regPostBody(ctx context.Context, path, body string) (*regResponse, error) {
	requestToken, err := newRegistrationRequestToken()
	if err != nil {
		return nil, fmt.Errorf("create WhatsApp request token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		registrationBaseURL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", registrationUserAgent())
	req.Header.Set("Accept", "text/json")
	req.Header.Set("WaMsysRequest", "1")
	req.Header.Set("request_token", requestToken)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("запрос %s: %w", path, err)
	}
	defer resp.Body.Close()

	var out regResponse
	if err = json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("разбор ответа %s (http %d): %w", path, resp.StatusCode, err)
	}
	switch out.Status {
	case "ok":
		return &out, nil
	case "fail":
		log.Printf("WhatsApp registration %s failed: reason=%q param=%q retry_after=%d", path, out.Reason, out.Param, out.RetrySec)
		err := mapRegReason(out.Reason)
		if out.Param != "" {
			err = fmt.Errorf("%w (param=%s)", err, out.Param)
		}
		if out.RetrySec > 0 {
			err = fmt.Errorf("%w (retry_after=%d)", err, out.RetrySec)
		}
		return &out, err
	default:
		return &out, fmt.Errorf("неожиданный статус %q: %s", out.Status, out.Reason)
	}
}

func mapRegReason(reason string) error {
	switch reason {
	case "code_invalid", "incorrect":
		return ErrInvalidCode
	case "code_expired", "expired", "too_recent", "too_many":
		return ErrCodeExpired
	case "blocked", "temporarily_blocked":
		return ErrPhoneOccupied
	case "temporarily_unavailable":
		return ErrTemporarilyUnavailable
	default:
		if strings.Contains(reason, "attest") {
			return ErrAttestation
		}
		return fmt.Errorf("отказ сервера: %s", reason)
	}
}

// ensureRegistrationID keeps the Signal registration ID in the range used by WhatsApp clients.
func ensureRegistrationID(device *store.Device) error {
	if device == nil {
		return fmt.Errorf("WhatsApp device is unavailable")
	}
	if device.RegistrationID > 0 && device.RegistrationID <= 0x3FFF {
		return nil
	}
	value, err := rand.Int(rand.Reader, big.NewInt(0x3FFF))
	if err != nil {
		return fmt.Errorf("generate Signal registration ID: %w", err)
	}
	device.RegistrationID = uint32(value.Int64()) + 1
	return nil
}

// registrationFingerprint derives stable, purpose-separated install identifiers from the
// per-device AdvSecretKey. This keeps them stable across code retries and process restarts
// without reusing the Signal identity public key as the recovery token.
func registrationFingerprint(device *store.Device, purpose string, size int) ([]byte, error) {
	if device == nil || len(device.AdvSecretKey) < 16 {
		return nil, fmt.Errorf("WhatsApp device fingerprint key is unavailable")
	}
	if size < 1 || size > sha256.Size {
		return nil, fmt.Errorf("invalid registration fingerprint size %d", size)
	}
	mac := hmac.New(sha256.New, device.AdvSecretKey)
	_, _ = mac.Write([]byte("wa-gateway/registration/" + purpose))
	return mac.Sum(nil)[:size], nil
}

func registrationUUID(device *store.Device, purpose string) (string, []byte, error) {
	value, err := registrationFingerprint(device, purpose, 16)
	if err != nil {
		return "", nil, err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value)
	id := encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
	return id, value, nil
}

func fixedBigEndian(value uint32, size int) []byte {
	out := make([]byte, size)
	for i := size - 1; i >= 0; i-- {
		out[i] = byte(value)
		value >>= 8
	}
	return out
}

// percentEncodeBytes is the native request builder's raw-byte A05 encoding.
// The returned value is already escaped and must not be URL-escaped again.
func percentEncodeBytes(value []byte) string {
	const hexDigits = "0123456789ABCDEF"
	var out strings.Builder
	out.Grow(len(value) * 3)
	for _, b := range value {
		c := byte(b)
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			out.WriteByte(c)
			continue
		}
		out.WriteByte('%')
		out.WriteByte(hexDigits[c>>4])
		out.WriteByte(hexDigits[c&0x0f])
	}
	return out.String()
}

// encodeRegistrationForm combines ordinary form fields with A05 byte fields, whose
// percent-encoding must be preserved rather than escaped a second time by url.Values.
func encodeRegistrationForm(values url.Values, raw map[string]string) string {
	keys := make([]string, 0, len(values)+len(raw))
	for key := range values {
		keys = append(keys, key)
	}
	for key := range raw {
		if _, exists := values[key]; !exists {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	var parts []string
	for _, key := range keys {
		if value, ok := raw[key]; ok {
			parts = append(parts, url.QueryEscape(key)+"="+value)
			continue
		}
		for _, value := range values[key] {
			parts = append(parts, url.QueryEscape(key)+"="+url.QueryEscape(value))
		}
	}
	return strings.Join(parts, "&")
}

const androidTokenMaterialEnv = "WA_ANDROID_APK_MATERIAL_JSON"

type androidTokenMaterialJSON struct {
	PackageName   string   `json:"packageName"`
	SecretKey     string   `json:"secretKey"`
	ClassesDexMD5 string   `json:"classesDexMd5"`
	Certificates  []string `json:"certificates"`
}

// computeAndroidRegistrationToken calculates the Android /code token from
// material extracted from the official WhatsApp APK. The material is supplied
// as JSON so the APK itself never needs to be copied into the gateway image.
func computeAndroidRegistrationToken(national, rawMaterial string) (string, error) {
	if strings.TrimSpace(rawMaterial) == "" {
		return "", fmt.Errorf("%s is required: provide JSON extracted from an official WhatsApp APK", androidTokenMaterialEnv)
	}
	if national == "" {
		return "", fmt.Errorf("national phone number is empty")
	}
	for _, digit := range national {
		if digit < '0' || digit > '9' {
			return "", fmt.Errorf("national phone number must contain digits only")
		}
	}

	var material androidTokenMaterialJSON
	if err := json.Unmarshal([]byte(rawMaterial), &material); err != nil {
		return "", fmt.Errorf("parse %s JSON: %w", androidTokenMaterialEnv, err)
	}
	if material.PackageName != "" && material.PackageName != "com.whatsapp" {
		return "", fmt.Errorf("%s must contain consumer WhatsApp APK material (packageName=com.whatsapp), got %q", androidTokenMaterialEnv, material.PackageName)
	}
	secretKey, err := base64.StdEncoding.DecodeString(material.SecretKey)
	if err != nil {
		return "", fmt.Errorf("decode Android token secretKey: %w", err)
	}
	if len(secretKey) != 64 {
		return "", fmt.Errorf("Android token secretKey has %d bytes, want 64", len(secretKey))
	}
	classesDexMD5, err := base64.StdEncoding.DecodeString(material.ClassesDexMD5)
	if err != nil {
		return "", fmt.Errorf("decode Android classesDexMd5: %w", err)
	}
	if len(classesDexMD5) != 16 {
		return "", fmt.Errorf("Android classesDexMd5 has %d bytes, want 16", len(classesDexMD5))
	}
	if len(material.Certificates) == 0 {
		return "", fmt.Errorf("Android APK material contains no signing certificates")
	}

	mac := hmac.New(sha1.New, secretKey)
	for i, encodedCert := range material.Certificates {
		certificate, decodeErr := base64.StdEncoding.DecodeString(encodedCert)
		if decodeErr != nil {
			return "", fmt.Errorf("decode Android signing certificate %d: %w", i, decodeErr)
		}
		if len(certificate) == 0 {
			return "", fmt.Errorf("Android signing certificate %d is empty", i)
		}
		_, _ = mac.Write(certificate)
	}
	_, _ = mac.Write(classesDexMD5)
	_, _ = mac.Write([]byte(national))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// buildCodeRequestForm creates the native mobile registration form body.
// The E2E key fields use URL-safe Base64 without padding; id and backup_token
// are raw bytes encoded with the native percent-encoding scheme.
func buildCodeRequestForm(opts RegisterOptions, device *store.Device, attestation string) (string, error) {
	if device == nil || device.NoiseKey == nil || device.NoiseKey.Pub == nil ||
		device.IdentityKey == nil || device.IdentityKey.Pub == nil ||
		device.SignedPreKey == nil || device.SignedPreKey.Pub == nil ||
		device.SignedPreKey.Signature == nil {
		return "", fmt.Errorf("WhatsApp registration key bundle is incomplete")
	}
	if device.SignedPreKey.KeyID > 0xFFFFFF {
		return "", fmt.Errorf("signed pre-key ID %d exceeds 24-bit wire format", device.SignedPreKey.KeyID)
	}
	if err := ensureRegistrationID(device); err != nil {
		return "", err
	}

	registrationToken, err := computeAndroidRegistrationToken(opts.Phone, os.Getenv(androidTokenMaterialEnv))
	if err != nil {
		return "", err
	}

	fdid, _, err := registrationUUID(device, "fdid")
	if err != nil {
		return "", err
	}
	_, expid, err := registrationUUID(device, "expid")
	if err != nil {
		return "", err
	}
	recoveryID, err := registrationFingerprint(device, "recovery-id", 16)
	if err != nil {
		return "", err
	}
	backupToken, err := registrationFingerprint(device, "backup-token", 20)
	if err != nil {
		return "", err
	}

	encode := base64.RawURLEncoding.EncodeToString
	form := url.Values{}
	form.Set("cc", opts.CC)
	form.Set("in", opts.Phone)
	form.Set("lg", "en")
	form.Set("lc", "US")
	form.Set("fdid", fdid)
	form.Set("expid", encode(expid))
	form.Set("method", opts.Method)

	mcc := orDefault(opts.MCC, "000")
	mnc := orDefault(opts.MNC, "000")
	form.Set("mcc", mcc)
	form.Set("mnc", mnc)
	form.Set("sim_mcc", mcc)
	form.Set("sim_mnc", mnc)
	form.Set("network_radio_type", "1")
	form.Set("simnum", "1")
	form.Set("hasinrc", "0")
	form.Set("pid", fmt.Sprintf("%d", os.Getpid()))
	form.Set("rc", "0")

	// Classic seven-field Signal/Noise registration key bundle.
	form.Set("authkey", encode(device.NoiseKey.Pub[:]))
	form.Set("e_regid", encode(fixedBigEndian(device.RegistrationID, 4)))
	form.Set("e_keytype", encode([]byte{0x05}))
	form.Set("e_ident", encode(device.IdentityKey.Pub[:]))
	form.Set("e_skey_id", encode(fixedBigEndian(device.SignedPreKey.KeyID, 3)))
	form.Set("e_skey_val", encode(device.SignedPreKey.Pub[:]))
	form.Set("e_skey_sig", encode(device.SignedPreKey.Signature[:]))

	if attestation != "" {
		form.Set("attestation", attestation)
	}

	raw := map[string]string{
		"token":        percentEncodeBytes([]byte(registrationToken)),
		"id":           percentEncodeBytes(recoveryID),
		"backup_token": percentEncodeBytes(backupToken),
	}
	return encodeRegistrationForm(form, raw), nil
}

func (cli *Client) RequestCode(ctx context.Context, opts RegisterOptions) error {
	body, err := buildCodeRequestForm(opts, cli.Store, AttestationToken)
	if err != nil {
		return err
	}
	_, err = cli.regPostBody(ctx, "/code", body)
	return err
}

func (cli *Client) Register(ctx context.Context, opts RegisterOptions, code string) error {
	form := url.Values{}
	form.Set("cc", opts.CC)
	form.Set("phone", opts.Phone)
	form.Set("code", code)
	form.Set("client_type", "android")
	form.Set("vname", orDefault(opts.VName, "User"))
	form.Set("id", base64.StdEncoding.EncodeToString(cli.Store.IdentityKey.Pub[:]))
	form.Set("skey", base64.StdEncoding.EncodeToString(cli.Store.SignedPreKey.Pub[:]))
	form.Set("sig", base64.StdEncoding.EncodeToString(cli.Store.SignedPreKey.Signature[:]))

	if _, err := cli.regPost(ctx, "/register", form); err != nil {
		return err
	}

	jid := types.NewJID(opts.Phone, types.DefaultUserServer)
	cli.Store.ID = &jid
	cli.Store.Platform = "android"
	cli.Store.PushName = opts.VName
	return cli.Connect()
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
