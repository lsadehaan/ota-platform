package transport

import "testing"

func TestSourceAddress(t *testing.T) {
	cases := []struct {
		addr, ton, npi string
		want           string
		wantTON        byte
		wantNPI        byte
	}{
		{"99900060", "", "", "99900060", TONInternational, NPIISDN},
		{"+491770000001", "", "", "491770000001", TONInternational, NPIISDN},
		{"OTA", "", "", "OTA", TONAlphanumeric, NPIUnknown},
		{"OTA 1", "", "", "OTA 1", TONAlphanumeric, NPIUnknown},
		{"+", "", "", "+", TONAlphanumeric, NPIUnknown},
		{"", "", "", "", TONAlphanumeric, NPIUnknown},
		{"357", "2", "1", "357", 2, NPIISDN},
		{"357", "0", "", "357", TONUnknown, NPIISDN},
	}
	for _, c := range cases {
		a, ton, npi, err := SourceAddress(c.addr, c.ton, c.npi)
		if err != nil {
			t.Fatalf("%q: %v", c.addr, err)
		}
		if a != c.want || ton != c.wantTON || npi != c.wantNPI {
			t.Errorf("SourceAddress(%q, %q, %q) = %q %d %d, want %q %d %d", c.addr, c.ton, c.npi, a, ton, npi, c.want, c.wantTON, c.wantNPI)
		}
	}
	for _, bad := range [][2]string{{"x", ""}, {"", "256"}, {"-1", ""}} {
		if _, _, _, err := SourceAddress("357", bad[0], bad[1]); err == nil {
			t.Errorf("ton %q npi %q: no error", bad[0], bad[1])
		}
	}
}
