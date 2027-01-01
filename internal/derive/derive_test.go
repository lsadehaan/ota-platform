package derive

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/google/uuid"
)

func testKeys(t testing.TB, m map[string]TestKey) Keys {
	return func(_ context.Context, label string) (MasterKey, error) {
		k, ok := m[label]
		if !ok {
			return nil, fmt.Errorf("no key %s", label)
		}
		return k.open()
	}
}

// oneKey: m is an AES master key, h an HMAC one.
var oneKey = map[string]TestKey{
	"m": {AlgAES, "000102030405060708090a0b0c0d0e0f"},
	"h": {AlgHMAC, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"},
}

var testInput = Input{Purpose: PurposeSCP81PSK, Identity: []byte("card-1"), ICCID: "89999012345678901234", KVN: 64, KID: 1}

func runBody(t testing.TB, body string) ([]byte, error) {
	t.Helper()
	p, err := Compile("function derive(input) {" + body + "\n}")
	if err != nil {
		return nil, err
	}
	return p.Run(context.Background(), testInput, testKeys(t, oneKey))
}

// The expected values come from Python cryptography (tools/gen_derive_vectors.py).
func TestPrimitivesAgainstPython(t *testing.T) {
	var vs []struct{ Name, Algorithm, Key, Expr, Out string }
	b, err := os.ReadFile("testdata/primitives.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &vs); err != nil || len(vs) < 40 {
		t.Fatal(err, len(vs))
	}
	for _, v := range vs {
		want, _ := hex.DecodeString(v.Out)
		// A result longer than a PSK is read in parts.
		for from := 0; from < len(want); from += 32 {
			to := min(from+32, len(want))
			if to-from < minSecret {
				from = to - minSecret
			}
			p, err := Compile(fmt.Sprintf(`function derive() { const m = keys.master("m"); return bytes.slice(%s, %d, %d); }`, v.Expr, from, to))
			if err != nil {
				t.Fatal(v.Name, err)
			}
			got, err := p.Run(context.Background(), testInput, testKeys(t, map[string]TestKey{"m": {v.Algorithm, v.Key}}))
			if err != nil || !bytes.Equal(got, want[from:to]) {
				t.Errorf("%s [%d:%d]: %x %v, want %x", v.Name, from, to, got, err, want[from:to])
			}
		}
	}
}

func TestExamples(t *testing.T) {
	files, _ := filepath.Glob("examples/*.js")
	if len(files) != 3 {
		t.Fatal(files)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		vec, err := os.ReadFile(strings.TrimSuffix(f, ".js") + ".json")
		if err != nil {
			t.Fatal(err)
		}
		vs, err := ParseVectors(string(vec))
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckVectors(vs); err != nil {
			t.Fatal(f, err)
		}
		p, err := Compile(string(src))
		if err != nil {
			t.Fatal(f, err)
		}
		res, ok := p.RunVectors(context.Background(), vs)
		if !ok {
			t.Errorf("%s: %+v", f, res)
		}
	}
}

// Ways to get at key bytes, or to have the script decide on them.
func TestNoKeyLeaks(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"return the master key":         {`return keys.master("m")`, "must not return a master key"},
		"hex of the master key":         {`bytes.toHex(keys.master("m"))`, "not a key handle"},
		"hex of a derived key":          {`bytes.toHex(crypto.aesCmac(keys.master("m"), input.identity))`, "not a key handle"},
		"text of a derived key":         {`bytes.toText(crypto.aesCmac(keys.master("m"), input.identity))`, "not a key handle"},
		"message with a handle":         {`fail(crypto.aesCmac(keys.master("m"), input.identity))`, "must be a string"},
		"handle as text":                {`fail("" + crypto.aesCmac(keys.master("m"), input.identity))`, "[object Object]"},
		"properties of a handle":        {`fail(Object.keys(crypto.aesCmac(keys.master("m"), input.identity)).concat(Object.keys(keys.master("m"))).length + " " + keys.master("m").length)`, "1 undefined"},
		"index of a handle":             {`fail("" + crypto.aesCmac(keys.master("m"), input.identity)[0])`, "undefined"},
		"master key as data":            {`return crypto.hmac("sha256", keys.master("h"), keys.master("m"))`, "must not be a master key"},
		"hash of the master key":        {`return crypto.hash("sha256", keys.master("m"))`, "must not be a master key"},
		"slice of the master key":       {`return bytes.slice(keys.master("m"), 0, 1)`, "must not be a master key"},
		"concat with the master key":    {`return bytes.concat(keys.master("m"), input.identity)`, "must not be a master key"},
		"compare the master key":        {`crypto.equal(keys.master("m"), input.identity)`, "must not be a master key"},
		"encrypt under a known key":     {`return crypto.aesEcb(bytes.fromHex("00000000000000000000000000000000"), crypto.aesCmac(keys.master("m"), input.identity))`, "not bytes the script knows"},
		"HMAC under a known key":        {`return crypto.hmac("sha256", bytes.fromHex("00000000000000000000000000000000"), crypto.aesCmac(keys.master("m"), input.identity))`, "not bytes the script knows"},
		"short slice":                   {`bytes.slice(crypto.aesCmac(keys.master("m"), input.identity), 0, 7)`, "at least 8 secret bytes"},
		"short slice, padded":           {`const s = crypto.aesCmac(keys.master("m"), input.identity); bytes.slice(bytes.concat(bytes.fromHex("0000000000000000"), s), 7, 15)`, "at least 8 secret bytes"},
		"key of few secret bytes":       {`const s = bytes.slice(crypto.aesCmac(keys.master("m"), input.identity), 0, 8); return crypto.aesCmac(bytes.concat(s, bytes.fromHex("0000000000000000")), input.identity)`, "16 secret bytes, this one has 8"},
		"hash of few secret bytes":      {`const s = bytes.slice(crypto.aesCmac(keys.master("m"), input.identity), 0, 8); return crypto.hash("sha256", s)`, "at least 16 secret bytes"},
		"result of few secret bytes":    {`const s = bytes.slice(crypto.aesCmac(keys.master("m"), input.identity), 0, 8); return bytes.concat(s, bytes.fromHex("0000000000000000"))`, "8 secret bytes, at least 16"},
		"result the script knows":       {`return crypto.hash("sha256", input.identity)`, "bytes the script knows are not a key"},
		"a forged handle":               {`return Object.freeze({length: 16})`, "must return a key handle"},
		"many comparisons":              {`const s = crypto.aesCmac(keys.master("m"), input.identity); for (let i = 0; i < 9; i++) crypto.equal(s, input.identity)`, "more than 8 times"},
		"master key of another use":     {`return crypto.aesCmac(keys.master("h"), input.identity)`, "is for hmac, not for aes"},
		"error of the API caught":       {`try { keys.master("x") } catch (e) {} return crypto.aesCmac(keys.master("m"), input.identity)`, "no key x"},
		"error of the API caught twice": {`try { bytes.toHex(keys.master("m")) } catch (e) {} finally { return crypto.aesCmac(keys.master("m"), input.identity) }`, "not a key handle"},
		"a short key":                   {`return bytes.slice(crypto.aesCmac(keys.master("m"), input.identity), 0, 8)`, "a key has 16 to 64"},
		"a long key":                    {`return crypto.hkdf("sha256", keys.master("h"), bytes.of(), bytes.of(), 65)`, "a key has 16 to 64"},
		"no result":                     {`keys.master("m")`, "must return a key handle"},
	} {
		got, err := runBody(t, c.body)
		if err == nil || got != nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %x %v, want %q", name, got, err, c.want)
		}
	}
}

// What the language offers beyond a derivation is not there.
func TestSandboxHasNothingElse(t *testing.T) {
	for _, expr := range []string{
		"typeof eval", "typeof Function", "typeof Date", "typeof JSON", "typeof RegExp", "typeof Promise", "typeof Proxy", "typeof Reflect",
		"typeof require", "typeof console", "typeof process", "typeof setTimeout", "typeof ArrayBuffer", "typeof Uint8Array", "typeof Symbol",
		"typeof BigInt", "typeof Map", "typeof WeakRef", "typeof SharedArrayBuffer", "typeof Atomics", "typeof Math.random", "typeof fetch",
		"typeof (function(){}).constructor", "typeof (() => 1).constructor", "typeof (function(){}).apply", "typeof (function(){}).bind",
		"typeof 'a'.repeat", "typeof 'a'.padStart", "typeof 'a'.replace", "typeof 'a'.split", "typeof [].fill", "typeof [].join", "typeof [].flat", "typeof [].sort",
		"typeof input.identity.constructor", "typeof input.identity.buffer", "typeof input.identity.fill", "typeof Object.create", "typeof Object.setPrototypeOf",
		"typeof ({}).__proto__", "typeof Object.getPrototypeOf", "typeof Object.defineProperty", "typeof Array.from", "typeof keys.constructor",
		"typeof crypto.aesCmac.constructor", "typeof Error.captureStackTrace", "typeof 'a'.match",
	} {
		_, err := runBody(t, "fail('' + ("+expr+"))")
		if err == nil || err.Error() != "undefined" {
			t.Errorf("%s: %v", expr, err)
		}
	}
	for src, want := range map[string]string{
		"/(a+)+$/":                     "regular expressions",
		"() => { const x = [/a/]; }":   "regular expressions",
		"10n":                          "big integers",
		"class A {}":                   "classes",
		"(class extends Object {})":    "classes",
		"async () => 1":                "async",
		"(async function() {})":        "async",
		"(function*() {})":             "generators",
		"new Array(5)":                 "new is not available",
		"({__proto__: {}})":            "__proto__",
		"({'__proto__': {}})":          "__proto__",
		"({f() { return {a: 2n} }})":   "big integers",
		"`${/a/}`":                     "regular expressions",
		"({} instanceof Object)":       "instanceof",
		"let {a = /x/} = {};":          "regular expressions",
		"for (const x of [/y/]) {}":    "regular expressions",
		"switch (1) { case /z/: ; }":   "regular expressions",
		"function f(a = class {}) { }": "classes",
		"syntax error":                 "syntax",
		strings.Repeat(" ", 70000):     "at most 65536",
		"\xff":                         "UTF-8",
	} {
		if _, err := Compile(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40q: %v, want %q", src, err, want)
		}
	}
	// A source map would make the parser read a file.
	if _, err := Compile("function derive() {}\n//# sourceMappingURL=C:/nothing/here.map"); err != nil {
		t.Error(err)
	}
}

// Nothing of one run is there in the next.
func TestRunsAreSeparate(t *testing.T) {
	p, err := Compile(`var n = 0;
		function derive(input) {
			n++; Array.prototype.seen = (Array.prototype.seen || 0) + 1; globalThis2 = 1;
			if (n !== 1 || [].seen !== 1) fail("state of an earlier run");
			return crypto.aesCmac(keys.master("m"), input.identity);
		}
		var globalThis2;`)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 50 {
				in := testInput
				in.Identity = fmt.Appendf(nil, "card-%d-%d", g, i)
				got, err := p.Run(context.Background(), in, testKeys(t, oneKey))
				if err != nil {
					t.Error(err)
					return
				}
				k, _ := oneKey["m"].open()
				want, _ := k.CMAC(context.Background(), in.Identity)
				if !bytes.Equal(got, want) {
					t.Errorf("%s: %x, want %x", in.Identity, got, want)
				}
			}
		})
	}
	wg.Wait()
}

// Scripts that try to take the engine down. Each must end with an error in
// bounded time, without ending the process.
func TestHostileScripts(t *testing.T) {
	for name, body := range map[string]string{
		"endless loop":        `for (;;) {}`,
		"loop in catch":       `for (;;) { try { for (;;) {} } catch (e) {} finally { for (;;) {} } }`,
		"recursion":           `function f() { return f() } return f()`,
		"mutual recursion":    `const o = {valueOf() { return o + 1 }}; return o + 1`,
		"string doubling":     `let s = "x"; for (;;) s += s`,
		"array growth":        `const a = []; for (;;) a.push({a: 1, b: [1]})`,
		"array doubling":      `let a = [1]; for (;;) a = a.concat(a)`,
		"spread doubling":     `let a = [1]; for (;;) a = [...a, ...a]`,
		"nested arrays":       `let a = []; for (;;) a = [a]`,
		"nested to text":      `let a = []; for (let i = 0; i < 300000; i++) a = [a]; fail("" + a)`,
		"nested thrown":       `let a = []; for (let i = 0; i < 300000; i++) a = [a]; throw a`,
		"nested getters":      `let a = {}; for (let i = 0; i < 100000; i++) { const b = a; a = {get message() { return b.message }} } throw a`,
		"message in a loop":   `throw {get message() { for (;;) {} }}`,
		"throw a handle":      `throw keys.master("m")`,
		"hash in a loop":      `for (;;) crypto.hash("sha256", input.identity)`,
		"large tlv":           `tlv.encode("80", bytes.concat(...[1,2,3,4,5].map(() => bytes.slice(crypto.hash("sha256", input.identity)))) )`,
		"closure chain":       `let f = () => 1; for (;;) { const g = f; f = () => g() }`,
		"call closure chain":  `let f = () => 1; for (let i = 0; i < 50000; i++) { const g = f; f = () => g() } f()`,
		"built-ins replaced":  `Object.prototype.length = 5; Array.prototype.push = 1; Object = null; return {}`,
		"long text read":      `let s = "x"; for (let i = 0; i < 36; i++) s += s; s.charAt(0)`,
		"long text joined":    `let s = "x"; for (let i = 0; i < 36; i++) s = s + s; [...s]`,
		"long template":       "let s = \"x\"; for (let i = 0; i < 36; i++) s = `${s}${s}`; s.indexOf(\"y\")",
		"long error":          `const e = Error("x"); for (let i = 0; i < 36; i++) { e.name = "" + e; e.message = e.name }; return ("" + e).charAt(0)`,
		"long native error":   `try { null.x } catch (e) { for (let i = 0; i < 36; i++) { e.message = String(e); e.name = e.message } return String(e).charAt(0) }`,
		"error constructor":   `try { null.x } catch (e) { return e.constructor("x") }`,
		"long stack":          `let s = "x"; for (let i = 0; i < 36; i++) { try { null.x } catch (e) { e.name = s; e.message = s; s = e.stack } } return s.charAt(0)`,
		"long native message": `let s = "x"; for (let i = 0; i < 16; i++) s += s; for (;;) { try { null[s] } catch (e) { s = e.message } }`,
		"long upper case":     `let s = "\u0149"; for (let i = 0; i < 16; i++) s += s; s.toUpperCase()`,
		"long text in field":  `const o = {s: "x"}; for (let i = 0; i < 36; i++) o.s += o.s; o.s.trim()`,
		"host function as cb": `[1,2,3].map(keys.master)`,
	} {
		start := time.Now()
		got, err := runBody(t, body)
		var se *ScriptError
		if got != nil || !errors.As(err, &se) {
			t.Errorf("%s: %x %v", name, got, err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s took %v", name, d)
		} else {
			t.Logf("%-20s %8v  %v", name, d.Round(time.Millisecond), err)
		}
		runtime.GC()
	}
	if n := stuckRuns.Load(); n != 0 {
		t.Logf("%d runs still going", n)
	}
}

// slowKey is an HSM that takes its time.
type slowKey struct {
	MasterKey
	d time.Duration
}

func (k slowKey) CMAC(ctx context.Context, b []byte) ([]byte, error) {
	select {
	case <-time.After(k.d):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return k.MasterKey.CMAC(ctx, b)
}

// The time of an HSM does not count as the script's.
func TestSlowProvider(t *testing.T) {
	p, err := Compile(`function derive(input) { return crypto.aesCmac(keys.master("m"), input.identity) }`)
	if err != nil {
		t.Fatal(err)
	}
	keys := func(d time.Duration) Keys {
		return func(context.Context, string) (MasterKey, error) {
			k, err := oneKey["m"].open()
			return slowKey{k, d}, err
		}
	}
	if _, err := p.Run(context.Background(), testInput, keys(3*scriptTime)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.Run(ctx, testInput, keys(time.Minute)); err == nil {
		t.Fatal("no error after the deadline")
	}
	if p.stuck.Load() {
		t.Fatal("the script is blamed for a slow provider")
	}
	if _, err := p.Run(context.Background(), testInput, keys(0)); err != nil {
		t.Fatal(err)
	}
}

// nativeArrays gives scripts the array methods of goja back, which cannot be
// interrupted: no script of today gets stuck, a later goja may have a way.
func nativeArrays(t *testing.T) {
	old := prelude
	prelude = goja.MustCompile("none.js", "(function () {})", true)
	t.Cleanup(func() { prelude = old })
}

// A built-in function cannot be interrupted: the run is given up, and the
// script is not run again.
func TestStuckScript(t *testing.T) {
	nativeArrays(t)
	p, err := Compile(`function derive() { const a = []; a.length = 30000000; a.indexOf(1) }`)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = p.Run(context.Background(), testInput, testKeys(t, oneKey))
	t.Logf("%v %v", time.Since(start), err)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

func TestBadInputs(t *testing.T) {
	for body, want := range map[string]string{
		`crypto.aesEcb(keys.master("m"), bytes.of(1))`:                                    "whole blocks",
		`crypto.aesEcb(keys.master("m"), bytes.of())`:                                     "whole blocks",
		`crypto.aesCbc(keys.master("m"), bytes.of(1), bytes.of(1))`:                       "IV must have 16",
		`crypto.hash("md5", input.identity)`:                                              "unknown hash",
		`crypto.hash("sha256", [1,2])`:                                                    "must be bytes",
		`crypto.hash("sha256", {get length() { return 1 }})`:                              "must be bytes",
		`bytes.fromHex("0")`:                                                              "not hex",
		`bytes.fromHex(5)`:                                                                "must be a string",
		`bytes.toText(bytes.of(0))`:                                                       "not printable",
		`bytes.of(256)`:                                                                   "from 0 to 255",
		`bytes.of(1.5)`:                                                                   "from 0 to 255",
		`bytes.slice(input.identity, 2, 1)`:                                               "from 2 to 6",
		`bytes.slice(input.identity, {valueOf() { return 1 }})`:                           "from 0 to 6",
		`bytes.fromBcd("12a4")`:                                                           "BCD needs digits",
		`bytes.toBcd(bytes.fromHex("1f22"))`:                                              "not BCD",
		`bytes.xor(bytes.of(1), bytes.of(1, 2))`:                                          "same length",
		`tlv.parse(bytes.fromHex("8002aa"))`:                                              "TLV",
		`tlv.parse(bytes.fromHex("80"))`:                                                  "TLV",
		`tlv.parse(bytes.fromHex("8080aa0000"))`:                                          "TLV",
		`tlv.parse(bytes.fromHex("9f"))`:                                                  "TLV",
		`tlv.find(bytes.fromHex("8001aa8001bb"), "80")`:                                   "2 TLV objects",
		`tlv.encode("9f", bytes.of(1))`:                                                   "not a TLV tag",
		`crypto.kdfCounter("aes-cmac", keys.master("m"), bytes.of(), bytes.of(), 16, 12)`: "8, 16, 24 or 32",
	} {
		if _, err := runBody(t, body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
	}
	// Helpers that give known results.
	for expr, want := range map[string]string{
		`bytes.toHex(bytes.fromBcd("12345", true))`:                                                     "2143f5",
		`bytes.toHex(bytes.fromBcd("1234"))`:                                                            "1234",
		`bytes.toBcd(bytes.fromHex("2143f5"), true)`:                                                    "12345",
		`bytes.toHex(tlv.encode("9f10", bytes.of(1, 2)))`:                                               "9f10020102",
		`tlv.parse(bytes.fromHex("8001aa9f10020102"))[1].tag`:                                           "9f10",
		`bytes.toHex(crypto.hash("sha256", bytes.fromText("abc")))`:                                     "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		`"" + crypto.equal(bytes.of(1), bytes.of(1)) + crypto.equal(bytes.of(1), bytes.of(1, 2))`:       "truefalse",
		`bytes.toHex(bytes.concat(input.identity.slice(0, 1), bytes.xor(bytes.of(0xff), bytes.of(1))))`: "63fe",
	} {
		if _, err := runBody(t, "fail("+expr+")"); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", expr, err, want)
		}
	}
}

func TestCheckKey(t *testing.T) {
	for _, c := range []struct {
		alg, key string
		ok       bool
	}{
		{AlgAES, strings.Repeat("11", 16), true}, {AlgAES, strings.Repeat("11", 15), false},
		{AlgDES, strings.Repeat("11", 16), false}, {AlgDES, "1111111111111111" + "1010101010101010", false}, // equal but for the parity bits
		{AlgDES, "0123456789abcdeffedcba9876543210", true}, {AlgDES, strings.Repeat("11", 8), false},
		{AlgHMAC, strings.Repeat("11", 64), true}, {AlgHMAC, strings.Repeat("11", 65), false}, {"rsa", strings.Repeat("11", 16), false},
	} {
		b, _ := hex.DecodeString(c.key)
		if err := CheckKey(c.alg, b); (err == nil) != c.ok {
			t.Errorf("%s %s: %v", c.alg, c.key, err)
		}
	}
}

// FuzzIdentity feeds the examples identities from a card: no panic, and no
// key unless the script accepts the identity.
func FuzzIdentity(f *testing.F) {
	type ex struct {
		p *Program
		v Vector
	}
	var exs []ex
	files, _ := filepath.Glob("examples/*.js")
	for _, file := range files {
		src, _ := os.ReadFile(file)
		vec, _ := os.ReadFile(strings.TrimSuffix(file, ".js") + ".json")
		p, err := Compile(string(src))
		if err != nil {
			f.Fatal(err)
		}
		vs, _ := ParseVectors(string(vec))
		for _, v := range vs {
			b, _ := hex.DecodeString(v.Identity)
			f.Add(b)
		}
		exs = append(exs, ex{p, vs[0]})
	}
	f.Fuzz(func(t *testing.T, id []byte) {
		if len(id) > 255 {
			return
		}
		for _, e := range exs {
			in, err := e.v.input()
			if err != nil {
				t.Fatal(err)
			}
			in.Identity = id
			key, err := e.p.Run(context.Background(), in, testKeys(t, e.v.Keys))
			if err == nil && len(key) < 16 {
				t.Fatalf("%d-byte key", len(key))
			}
		}
	})
}

func BenchmarkDerive(b *testing.B) {
	for _, name := range []string{"label-tlv-cmac", "text-des3", "eid-hkdf"} {
		src, _ := os.ReadFile("examples/" + name + ".js")
		vec, _ := os.ReadFile("examples/" + name + ".json")
		p, err := Compile(string(src))
		if err != nil {
			b.Fatal(err)
		}
		vs, _ := ParseVectors(string(vec))
		in, _ := vs[0].input()
		keys := testKeys(b, vs[0].Keys)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := p.Run(context.Background(), in, keys); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/parallel", func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := p.Run(context.Background(), in, keys); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// Many runs at once of a script that does not stop: only maxRunning of them
// can take a processor each, and every caller gets an answer.
func TestStuckRunsAreBounded(t *testing.T) {
	nativeArrays(t)
	deadline := time.Now().Add(20 * time.Second)
	for stuckRuns.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond) // of the tests before
	}
	p, err := Compile(`function derive() { const a = []; a.length = 30000000; a.indexOf(1) }`)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var most atomic.Int32
	for range 32 {
		wg.Go(func() {
			if _, err := p.Run(context.Background(), testInput, testKeys(t, oneKey)); err == nil {
				t.Error("no error")
			}
			n := stuckRuns.Load()
			for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
			}
		})
	}
	wg.Wait()
	if n := most.Load(); n > maxRunning {
		t.Errorf("%d runs stuck at a time", n)
	}
	for stuckRuns.Load() > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	// The places are free again.
	good, err := Compile(`function derive(input) { return crypto.aesCmac(keys.master("m"), input.identity) }`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := good.Run(context.Background(), testInput, testKeys(t, oneKey)); err != nil {
		t.Fatal(err)
	}
	if n := len(places); n != 0 {
		t.Errorf("%d places taken with nothing running", n)
	}
}

// A version that did not stop is not forgotten when others need its place.
func TestStuckVersionIsKept(t *testing.T) {
	s := NewService(nil, nil, nil, nil)
	stuck := versionRef{uuid.New(), 1}
	p := &Program{}
	p.stuck.Store(true)
	s.keep(stuck, p)
	for range 3 * maxPrograms {
		s.keep(versionRef{uuid.New(), 1}, &Program{})
	}
	if s.progs[stuck] != p || len(s.progs) != maxPrograms {
		t.Fatalf("%d versions kept, the stuck one: %v", len(s.progs), s.progs[stuck] == p)
	}
}

// closeKey records whether the run closed it.
type closeKey struct {
	MasterKey
	closed *atomic.Bool
}

func (k closeKey) Close() { k.closed.Store(true); k.MasterKey.Close() }

// A run that is stopped while it waits for its place again closes the key it
// has just opened.
func TestKeyClosedWhenStopped(t *testing.T) {
	p, err := Compile(`function derive(input) { return crypto.aesCmac(keys.master("m"), input.identity) }`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var closed atomic.Bool
	_, err = p.Run(ctx, testInput, func(context.Context, string) (MasterKey, error) {
		for range maxRunning {
			places <- struct{}{}
		}
		cancel()
		k, err := oneKey["m"].open()
		return closeKey{k, &closed}, err
	})
	// The run may still be ending.
	for i := 0; i < 100 && !closed.Load(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	for range maxRunning {
		<-places
	}
	if err == nil || !closed.Load() {
		t.Fatalf("%v, key closed: %v", err, closed.Load())
	}
}

// The array methods written for scripts do what those of the language do.
func TestArrayMethods(t *testing.T) {
	for expr, want := range map[string]string{
		`[1,2].concat(3, [4,[5]]).length`:                                                             "5",
		`[1,2,3,4].slice(1,-1).length + "" + [1,2,3].slice(-1)[0]`:                                    "23",
		`[1,2,3].indexOf(3) + "" + [1].indexOf(2)`:                                                    "2-1",
		`[1,2].includes(2) + "" + [1].includes(2)`:                                                    "truefalse",
		`[1,2].every((x) => x > 0) + "" + [1,2].some((x) => x > 2)`:                                   "truefalse",
		`[1,2,3].find((x) => x > 1) + "" + [1,2].findIndex((x) => x > 5)`:                             "2-1",
		`[1,2,3].map((x) => x * 2).reduce((a, b) => a + b)`:                                           "12",
		`[1,2,3].filter((x) => x !== 2).reduce((a, b) => a + b, "")`:                                  "13",
		`(() => { let n = 0; [1,2,3].forEach((x, i) => { n += x * i }); return n })()`:                "8",
		`[1,2].map(function (x) { return x * this.by }, {by: 5})[1]`:                                  "10",
		`(() => { const a = [1,2]; a.forEach((x) => a.push(x)); return a.length })()`:                 "4",
		`(() => { let s = "a", n = 1; s += "b"; s += 1; n += 2; return s + n })()`:                    "ab13",
		"`x${1 + 2}y${`z${\"q\"}`}` + `` + `\\n`.length":                                              "x3yzq1",
		"`${({toString() { return \"label\" }, valueOf() { return 7 }})}`":                            "label",
		`[].slice.call(input.identity).length - input.identity.length`:                                "0",
		`[].concat.call({length: 1, 0: "x"}).length + "" + [].concat.call([1, 2]).length`:             "12",
		`(() => { try { throw Error("why") } catch (e) { return e.name + e.message } })()`:            "Errorwhy",
		`(() => { try { null.x } catch (e) { return typeof e.constructor + e.name + String(e) } })()`: "undefinedTypeError[object Object]",
		`(() => { try { throw {a: 1} } catch (e) { return e.a } })()`:                                 "1",
		`(() => { try { null.x } catch (e) { return (() => typeof e.stack)() } })()`:                  "undefined",
		`(() => { try { null.x } catch { return "none" } })()`:                                        "none",
		`(() => { const f = (x) => x * 2; f.call = 1; return [4].map(f)[0] })()`:                      "8",
		`"aB".toUpperCase() + String.fromCharCode(65, 66) + "aB".toLowerCase()`:                       "ABABab",
		`1 + 2 + "3" + 4`: "334",
		`(() => { const f = (a = "x" + 1, {b = 1 + 1} = {}) => a + b; return f() })()`:  "x12",
		`(() => { let n = ""; for (const k in [7,8]) n += k; return n })()`:             "01",
		`(() => { const [a, ...b] = [1,2,3]; return a + b.length + Math.max(...b) })()`: "6",
	} {
		_, err := runBody(t, `fail("=" + (`+expr+`))`)
		if err == nil || err.Error() != "="+want {
			t.Errorf("%s: %v, want %s", expr, err, want)
		}
	}
}

// A tag is exactly one BER tag: 80 01 would become tag 80 with a value of 1 byte.
func TestEncodeTag(t *testing.T) {
	for tag, want := range map[string]string{"80": "=8000", "5f20": "=5F2000", "DF8101": "=DF810100", "8001": "not a TLV tag", "5f": "not a TLV tag", "5f2001": "not a TLV tag", "": "1 to 4 bytes"} {
		_, err := runBody(t, `fail("=" + bytes.toHex(tlv.encode("`+tag+`", bytes.of())))`)
		if err == nil || !strings.Contains(strings.ToUpper(err.Error()), strings.ToUpper(want)) {
			t.Errorf("%s: %v, want %s", tag, err, want)
		}
	}
}

// A script cannot replace the function its additions go through.
func TestAddCannotBeReplaced(t *testing.T) {
	for _, line := range []string{`this["\u0000add"] = (a) => a;`, `Object.freeze(this); delete this["\u0000add"];`, `this["\u0000add"] += 1;`} {
		p, err := Compile(line + ` function derive() { let s = "x"; for (let i = 0; i < 36; i++) s += s; fail("" + s.charAt(0)) }`)
		if err == nil {
			_, err = p.Run(context.Background(), testInput, testKeys(t, oneKey))
		}
		if err == nil || err.Error() == "x" {
			t.Errorf("%s: %v", line, err)
		} else {
			t.Log(err)
		}
	}
}

// A key provider that hangs holds a bounded number of runs.
func TestHangingProvider(t *testing.T) {
	p, err := Compile(`function derive(input) { return crypto.aesCmac(keys.master("m"), input.identity) }`)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	hang := func(context.Context, string) (MasterKey, error) {
		<-release
		return nil, errors.New("gone")
	}
	var wg sync.WaitGroup
	var refused atomic.Int32
	for range maxRuns + 40 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := p.Run(ctx, testInput, hang)
			if err == nil {
				t.Error("no error")
			} else if strings.Contains(err.Error(), "too many runs") {
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	if n := runs.Load(); n != maxRuns || refused.Load() != 40 {
		t.Errorf("%d runs under way, %d refused", n, refused.Load())
	}
	if p.stuck.Load() || stuckRuns.Load() != 0 {
		t.Error("the script is blamed for the provider")
	}
	if _, err := inTime(context.Background(), func(context.Context) ([]byte, error) { return nil, nil }); err == nil || !strings.Contains(err.Error(), "too many calls") {
		t.Errorf("a call outside a run: %v", err)
	}
	close(release)
	for i := 0; i < 500 && runs.Load() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	ended := make(chan struct{})
	if _, err := inTime(ctx, func(context.Context) ([]byte, error) { <-ended; return nil, nil }); err == nil {
		t.Error("no error from a call that hangs")
	}
	if n := runs.Load(); n != 1 {
		t.Errorf("%d calls under way", n)
	}
	close(ended)
	for i := 0; i < 500 && runs.Load() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := p.Run(context.Background(), testInput, testKeys(t, oneKey)); err != nil || runs.Load() != 0 || len(places) != 0 {
		t.Errorf("%v, %d runs, %d places", err, runs.Load(), len(places))
	}
}
