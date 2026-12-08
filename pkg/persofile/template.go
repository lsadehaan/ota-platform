package persofile

import (
	"encoding/hex"
	"strings"
)

// KeyFileTemplate is the generic key file: CSV with a header row, one row per
// card and key set. It is what the console offers for download. The values
// are lab test values (test PLMN 001-01, FIPS-197 / SP 800-38A example keys).
func KeyFileTemplate() string {
	base := "899990100000000999"
	iccid := base + string(LuhnDigit(base))
	ki := "000102030405060708090a0b0c0d0e0f"
	op := mustHex("cdc202d5123e20f62b6d676ac72cb318") // TS 35.208 test set 1 OP
	opc, _ := DeriveOPc(mustHex(ki), op)
	kic := "2b7e151628aed2a6abf7158809cf4f3c"
	kid := "000102030405060708090a0b0c0d0e0f"
	kik := "603deb1015ca71be2b73aef0857d7781"
	psk := "a0a1a2a3a4a5a6a7a8a9aaabacadaeaf"
	dek := "b0b1b2b3b4b5b6b7b8b9babbbcbdbebf"
	lines := []string{
		"# Key file: one row per card and key set. Lab test values only; replace every row.",
		"# Columns are matched by name in any order, case-insensitive; leave out the ones you do not have.",
		"# KVN is the key version in decimal (64 is '40'; 0x40 works too). Keys, TAR, SPI and KCVs in hex.",
		"# Encrypted values: add :enc to the column name (KIC:enc) or a line \"#@ encrypted: KIC,KID,KIK\",",
		"# and enter the transport key at import. \"#@ transport_key: 7\" names the transport key the file expects.",
		"# Several TARs in one cell are separated by spaces. A second row with the same ICCID adds a key set.",
		"ICCID,IMSI,MSISDN,KI,OPC,KVN,ALG,KIC,KID,KIK,KIC_KCV,TAR,SPI,COUNTER,PSK,PSK_IDENTITY,DEK",
		strings.Join([]string{iccid, "001010000009990", "99915000990", ki, hex.EncodeToString(opc), "1", "aes", kic, kid, kik,
			hex.EncodeToString(KCV(mustHex(kic))), "b00011 b00012", "1621", "0", "", "", ""}, ","),
		strings.Join([]string{iccid, "", "", "", "", "64", "", "", "", "", "", "", "", "", psk,
			hex.EncodeToString([]byte("lab-psk-identity-" + iccid)), dek}, ","),
	}
	return strings.Join(lines, "\n") + "\n"
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}
