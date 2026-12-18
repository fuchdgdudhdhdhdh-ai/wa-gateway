package whatsmeow

import "testing"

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

func TestSplitPhoneRejectsInvalidLength(t *testing.T) {
	for _, phone := range []string{"1234567", "1234567890123456"} {
		if _, _, err := SplitPhone(phone); err == nil {
			t.Errorf("SplitPhone(%q) expected a length error", phone)
		}
	}
}
