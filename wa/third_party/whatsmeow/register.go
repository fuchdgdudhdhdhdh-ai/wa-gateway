package whatsmeow

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	requestToken, err := newRegistrationRequestToken()
	if err != nil {
		return nil, fmt.Errorf("create WhatsApp request token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		registrationBaseURL+path, strings.NewReader(form.Encode()))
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

func buildCodeRequestForm(opts RegisterOptions, identity []byte, attestation string) url.Values {
	form := url.Values{}
	form.Set("cc", opts.CC)
	// WhatsApp names the national-number field "in", not "phone".
	form.Set("in", opts.Phone)
	form.Set("id", base64.StdEncoding.EncodeToString(identity))
	form.Set("lg", "en")
	form.Set("lc", "ZZ")
	form.Set("method", opts.Method)
	form.Set("sim_mcc", orDefault(opts.MCC, "000"))
	form.Set("sim_mnc", orDefault(opts.MNC, "000"))
	if attestation != "" {
		form.Set("attestation", attestation)
	}
	return form
}

func (cli *Client) RequestCode(ctx context.Context, opts RegisterOptions) error {
	form := buildCodeRequestForm(opts, cli.Store.IdentityKey.Pub[:], AttestationToken)
	_, err := cli.regPost(ctx, "/code", form)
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
