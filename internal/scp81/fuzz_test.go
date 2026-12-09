package scp81

import (
	"strings"
	"testing"
)

// FuzzParseHeader: the admin socket header line from the terminator.
func FuzzParseHeader(f *testing.F) {
	f.Add("SCP81/1 " + strings.Repeat("ab", 16) + " PSK-AES128-GCM-SHA256 TLSv1.2 127.0.10.60:40000 512")
	f.Add("SCP81/1 x y z w -1")
	f.Fuzz(func(t *testing.T, line string) {
		tid, ci, err := parseHeader(line)
		if err != nil {
			return
		}
		if !tokenRE.MatchString(tid) || ci.MFL < 0 || ci.MFL > 16384 || strings.ContainsAny(ci.Peer+ci.Cipher+ci.Version, " \r\n") {
			t.Fatalf("accepted %q: %q %+v", line, tid, ci)
		}
	})
}
