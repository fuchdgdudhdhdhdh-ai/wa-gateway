package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func TestValidProfileName(t *testing.T) {
	for _, name := range []string{"Alice", "Алиса", "😀😀"} {
		if !validProfileName(name) {
			t.Errorf("valid profile name %q rejected", name)
		}
	}
	for _, name := range []string{"", " ", "x", "123456", strings.Repeat("a", 26), "bad\nname"} {
		if validProfileName(name) {
			t.Errorf("invalid profile name %q accepted", name)
		}
	}
}

func TestDecodeJSONRejectsTrailingValuesAndUnknownFields(t *testing.T) {
	type input struct {
		Name string `json:"name"`
	}
	for _, body := range []string{`{"name":"Alice"} {}`, `{"name":"Alice","extra":true}`, `{"name":`} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		var decoded input
		if err := decodeJSON(req, &decoded); err == nil {
			t.Errorf("decodeJSON accepted invalid body %q", body)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"Alice"}`))
	var decoded input
	if err := decodeJSON(req, &decoded); err != nil || decoded.Name != "Alice" {
		t.Fatalf("valid JSON rejected: name=%q err=%v", decoded.Name, err)
	}
}

func TestWriteWAErrorUsesActionableHTTPStatuses(t *testing.T) {
	tests := []struct {
		name string
		err error
		want int
	}{
		{"occupied", whatsmeow.ErrPhoneOccupied, http.StatusConflict},
		{"invalid code", fmt.Errorf("registration: %w", whatsmeow.ErrInvalidCode), http.StatusUnprocessableEntity},
		{"expired code", whatsmeow.ErrCodeExpired, http.StatusGone},
		{"temporary unavailable", fmt.Errorf("%w (retry_after=75)", whatsmeow.ErrTemporarilyUnavailable), http.StatusTooManyRequests},
		{"attestation", whatsmeow.ErrAttestation, http.StatusServiceUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeWAError(recorder, test.err)
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, test.want, recorder.Body.String())
			}
			if errors.Is(test.err, whatsmeow.ErrTemporarilyUnavailable) && recorder.Header().Get("Retry-After") != "75" {
				t.Fatalf("Retry-After = %q, want 75", recorder.Header().Get("Retry-After"))
			}
		})
	}
}

func TestDecodeJSONRejectsOversizedBody(t *testing.T) {
	body := bytes.NewBufferString(`{"name":"` + strings.Repeat("a", (1<<20)+10) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/", body)
	var decoded map[string]any
	if err := decodeJSON(req, &decoded); err == nil {
		t.Fatal("decodeJSON accepted oversized body")
	}
}
