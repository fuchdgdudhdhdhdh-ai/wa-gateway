package whatsmeow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const registrationBaseURL = "https://v.whatsapp.net/v2"

var (
	ErrPhoneOccupied = errors.New("номер уже используется")
	ErrInvalidCode   = errors.New("неверный код")
	ErrCodeExpired   = errors.New("код истёк")
	ErrAttestation   = errors.New("требуется attestation-токен")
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
	RetrySec int    `json:"retry_after"`
	Routing  struct {
		CRSC string `json:"crsc"`
		DC   string `json:"dc"`
		Edge string `json:"edge_routing_info"`
	} `json:"routing_info"`
}

var countryCodes = []string{
	"7", "20", "27", "30", "31", "32", "33", "34", "36", "39", "40", "41",
	"43", "44", "45", "46", "47", "48", "49", "51", "52", "54", "55", "56",
	"57", "58", "60", "61", "62", "63", "64", "65", "66", "81", "82", "84",
	"86", "90", "91", "92", "93", "94", "95", "98", "212", "213", "216",
	"218", "220", "221", "234", "254", "255", "256", "260", "263", "351",
	"353", "358", "370", "371", "372", "380", "381", "385", "420", "421",
	"880", "886", "961", "962", "971", "972", "973", "974", "975", "976",
	"977", "992", "993", "994", "995", "998", "1",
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
	for _, c := range countryCodes {
		if strings.HasPrefix(digits, c) && len(digits) > len(c)+5 {
			return c, digits[len(c):], nil
		}
	}
	return digits[:1], digits[1:], nil
}

func (cli *Client) regPost(ctx context.Context, path string, form url.Values) (*regResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		registrationBaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "WhatsApp/2.24.6.77 Android")
	req.Header.Set("Accept", "application/json")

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
		return &out, mapRegReason(out.Reason)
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
	default:
		if strings.Contains(reason, "attest") {
			return ErrAttestation
		}
		return fmt.Errorf("отказ сервера: %s", reason)
	}
}

func (cli *Client) RequestCode(ctx context.Context, opts RegisterOptions) error {
	form := url.Values{}
	form.Set("cc", opts.CC)
	form.Set("phone", opts.Phone)
	form.Set("method", opts.Method)
	form.Set("mcc", orDefault(opts.MCC, "000"))
	form.Set("mnc", orDefault(opts.MNC, "000"))
	form.Set("sim_mcc", orDefault(opts.MCC, "000"))
	form.Set("sim_mnc", orDefault(opts.MNC, "000"))
	form.Set("client_type", "android")
	form.Set("push_name", orDefault(opts.VName, "User"))
	if AttestationToken != "" {
		form.Set("attestation", AttestationToken)
	}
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

	out, err := cli.regPost(ctx, "/register", form)
	if err != nil {
		return err
	}

	cli.Store.ID = types.NewJID(opts.Phone, types.DefaultUserServer)
	cli.Store.Platform = "android"
	cli.Store.PushName = opts.VName
	cli.Store.RoutingInfo = types.RoutingInfo{
		CRSC: out.Routing.CRSC,
		DC:   out.Routing.DC,
		Edge: out.Routing.Edge,
	}
	return cli.Connect()
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
