package persofile

import (
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The synthetic test files in testdata/ are written by this generator
// (go test ./pkg/persofile -run TestTestdataCurrent -update) and checked in.
// Every value is a made-up lab value: test PLMN 001-01, ICCIDs 8999901...,
// keys from public test vectors or counting patterns.

var update = flag.Bool("update", false, "rewrite testdata/ and the golden reports")

// Lab transport keys (public test values, not from any real batch).
const (
	labTKDES  = "0123456789abcdef"                 // single DES, 8 bytes
	labTK3DES = "0123456789abcdeffedcba9876543210" // two-key triple DES
	labTKAES  = "000102030405060708090a0b0c0d0e0f" // FIPS-197 example key
	labOP     = "cdc202d5123e20f62b6d676ac72cb318" // TS 35.208 test set 1 OP
)

type synthCard struct {
	iccid, imsi   string
	ki            string
	kic, kid, kik string
	pin1, puk1    string
	pin2, puk2    string
	adm1          string
	psk           string
}

func synthCards(n int) []synthCard {
	var out []synthCard
	for i := 0; i < n; i++ {
		base := fmt.Sprintf("899990100000000%03d", 100+i) // 18 digits
		iccid := base + string(LuhnDigit(base))           // 19 digits with Luhn
		out = append(out, synthCard{
			iccid: iccid,
			imsi:  fmt.Sprintf("0010100000%05d", 500+i),
			ki:    fmt.Sprintf("%02x%s", 0x10+i, strings.Repeat("11", 15)),
			kic:   fmt.Sprintf("%02x%s", 0x20+i, strings.Repeat("22", 15)),
			kid:   fmt.Sprintf("%02x%s", 0x30+i, strings.Repeat("33", 15)),
			kik:   fmt.Sprintf("%02x%s", 0x40+i, strings.Repeat("44", 15)),
			pin1:  "1234", puk1: fmt.Sprintf("1111%04d", i), pin2: "5678", puk2: fmt.Sprintf("2222%04d", i),
			adm1: fmt.Sprintf("8765%04d", i),
			psk:  fmt.Sprintf("%02x%s", 0x50+i, strings.Repeat("55", 15)),
		})
	}
	return out
}

func mustTK(t testing.TB, spec string) *TransportKey {
	t.Helper()
	tk, err := ParseTransportKey(spec)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func enc(t testing.TB, tk *TransportKey, h string) string {
	t.Helper()
	b, _ := hex.DecodeString(h)
	ct, err := tk.Encrypt(b)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ToUpper(hex.EncodeToString(ct))
}

func kcvHex(h string) string {
	b, _ := hex.DecodeString(h)
	return strings.ToUpper(hex.EncodeToString(KCV(b)))
}

// testFiles returns name -> content of every synthetic file.
func testFiles(t testing.TB) map[string]string {
	cards := synthCards(3)
	files := map[string]string{}
	crlf := func(lines ...string) string { return strings.Join(lines, "\r\n") + "\r\n" }

	// 1. Generic OUT file, clear keys, two OTA key sets, CRLF.
	var l []string
	l = append(l, "*HEADER DESCRIPTION", "***************************************",
		"Customer        : LAB OPERATOR", "Quantity        : 3", "Type            : USIM",
		"Profile         : TEST-PROFILE-A", "Batch           : 000101",
		"***************************************", "* INPUT VARIABLES", "***************************************",
		"var_In:", " ICCID: "+cards[0].iccid, " IMSI: "+cards[0].imsi,
		"***************************************", "* OUTPUT VARIABLES", "***************************************",
		"var_Out: ICCID/IMSI/PIN1/PUK1/PIN2/PUK2/KI/OPC/ADM1/ACC/KIC1/KID1/KIK1/KIC2/KID2/KIK2",
		"***************************************")
	op, _ := hex.DecodeString(labOP)
	for i, c := range cards {
		ki, _ := hex.DecodeString(c.ki)
		opc, _ := DeriveOPc(ki, op)
		l = append(l, strings.Join([]string{c.iccid, c.imsi, c.pin1, c.puk1, c.pin2, c.puk2, strings.ToUpper(c.ki),
			strings.ToUpper(hex.EncodeToString(opc)), c.adm1, fmt.Sprintf("%04x", 1<<(i+1)),
			c.kic, c.kid, c.kik, c.kid, c.kik, c.kic}, " "))
	}
	files["generic.out"] = crlf(l...)

	// 2. Order echo layout: the order (header, var_In IMSI/Ser_nb with the
	// IMSI-ICCID pairs, var_Out), a blank line, then each card line repeats
	// the input values before the var_Out values. Ki DES-ECB under the
	// transport key the header names by index. LF line ends.
	des := mustTK(t, "key="+labTKDES+" alg=des mode=ecb")
	l = []string{"*HEADER DESCRIPTION", "Customer: LAB OPERATOR", "Quantity: 3", "SIM Type: TEST SIM",
		"Profile: TEST-PROFILE-B", "Artwork: TEST-ARTWORK", "Batch: 000102", "Transport_key: 7",
		"SMSC: +99900041", "Print_ref: T001", "*INPUT VARIABLES", "Var_In:IMSI/Ser_nb"}
	order := []int{2, 0, 1} // IMSIs shuffled against ICCIDs: the order's pairing is authoritative
	for i, c := range cards {
		l = append(l, cards[order[i]].imsi+" "+c.iccid)
	}
	l = append(l, "*OUTPUT VARIABLES", "Var_Out:PIN1/PUK1/PIN2/PUK2/KI/ADM1/Print_ref", "")
	for i, c := range cards {
		l = append(l, strings.Join([]string{cards[order[i]].imsi, c.iccid, c.pin1, c.puk1, c.pin2, c.puk2,
			enc(t, des, c.ki), c.adm1, "T001"}, " "))
	}
	files["order-echo.out"] = strings.Join(l, "\n")

	// 3. pySim card data CSV with pySim column encryption (AES-CBC, IV 23..)
	// of KI and OPC, quoted header, lower case.
	py := mustTK(t, "key="+labTKAES+" preset=pysim")
	l = []string{`"id","imsi","iccid","acc","pin1","puk1","pin2","puk2","ki","opc","adm1"`}
	for i, c := range cards {
		ki, _ := hex.DecodeString(c.ki)
		opc, _ := DeriveOPc(ki, op)
		l = append(l, fmt.Sprintf("%d,%s,%s,%04x,%s,%s,%s,%s,%s,%s,%s", i+1, c.imsi, c.iccid, 1<<(i+1), c.pin1, c.puk1,
			c.pin2, c.puk2, strings.ToLower(enc(t, py, c.ki)), strings.ToLower(enc(t, py, hex.EncodeToString(opc))), c.adm1))
	}
	files["pysim-encrypted.csv"] = strings.Join(l, "\n") + "\n"

	// 4. Perso machine style CSV: semicolons, identities as EF contents, PINs
	// as FF-padded ASCII, OTA keys 3DES-encrypted (eKIC1 ...) with KCV
	// columns, SCP81 PSK and identity, a comment line, unknown column.
	t3 := mustTK(t, "key="+labTK3DES+" alg=3des mode=ecb")
	l = []string{"# lab perso machine export", "ICCID;IMSI;PIN1;PUK1;KI;eKIC1;eKID1;eKIK1;KIC1_KCV;ISD_TLS_PSK;PSK_IDENTITY;PRINT_LINE"}
	for _, c := range cards {
		efICCID := swapNibbles(c.iccid + "F")
		efIMSI := "08" + swapNibbles("9"+c.imsi)
		pin := hex.EncodeToString([]byte(c.pin1)) + "ffffffff"
		puk := hex.EncodeToString([]byte(c.puk1))
		l = append(l, strings.Join([]string{efICCID, efIMSI, pin, puk, c.ki, enc(t, t3, c.kic), enc(t, t3, c.kid),
			enc(t, t3, c.kik), kcvHex(c.kic), c.psk, hex.EncodeToString([]byte("lab-" + c.iccid)), "card " + c.iccid[12:]}, ";"))
	}
	files["perso-machine.csv"] = strings.Join(l, "\r\n") + "\r\n"

	// 5. Key file: one row per card and key set, KIC/KID marked encrypted
	// in the header (:enc), KIK by a directive, the transport key named by
	// a directive, semicolons, attributes per key set.
	l = []string{"#@ transport_key: 12", "#@ encrypted: KIK",
		"ICCID;IMSI;KVN;ALG;KIC:enc;KID:enc;KIK;KIC_KCV;TAR;SPI;COUNTER"}
	for i, c := range cards {
		l = append(l, strings.Join([]string{c.iccid, c.imsi, "1", "3DES", enc(t, t3, c.kic), enc(t, t3, c.kid), enc(t, t3, c.kik),
			kcvHex(c.kic), "B00010", "1221", fmt.Sprint(i)}, ";"))
		if i == 0 {
			l = append(l, strings.Join([]string{c.iccid, "", "0x02", "aes", enc(t, t3, c.kid), enc(t, t3, c.kik), enc(t, t3, c.kic),
				"", "B00011 B00012", "1621", ""}, ";"))
		}
	}
	files["keyfile.csv"] = strings.Join(l, "\n") + "\n"
	files["template.csv"] = KeyFileTemplate()

	// Negative files.
	c1 := cards[1].iccid
	wrong := c1[:len(c1)-1] + string(rune('0'+(c1[len(c1)-1]-'0'+1)%10))
	files["bad-luhn.out"] = strings.ReplaceAll(files["generic.out"], c1, wrong)
	dup := strings.Split(files["generic.out"], "\r\n")
	dup = append(dup[:len(dup)-1], dup[len(dup)-2], "")
	files["bad-duplicate.out"] = strings.Join(dup, "\r\n")
	files["bad-columns.out"] = strings.Replace(files["generic.out"], " "+cards[2].adm1+" ", " ", 1)
	files["bad-keylength.out"] = strings.Replace(files["generic.out"], strings.ToUpper(cards[0].ki), strings.ToUpper(cards[0].ki[:30]), 1)
	return files
}

// writeTestdata rewrites testdata/ (go test -update).
func writeTestdata(t *testing.T) {
	for name, content := range testFiles(t) {
		if err := os.WriteFile(filepath.Join("testdata", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTestdataCurrent keeps the checked-in files in step with the generator.
// TestTestdataCurrent checks that testdata/ is what testFiles generates;
// with -update it rewrites it first.
func TestTestdataCurrent(t *testing.T) {
	if *update {
		writeTestdata(t)
	}
	for name, want := range testFiles(t) {
		got, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatalf("%s: %v (run with -update)", name, err)
		}
		if string(got) != want {
			t.Errorf("testdata/%s is stale: run go test ./pkg/persofile -run TestTestdataCurrent -update", name)
		}
	}
}
