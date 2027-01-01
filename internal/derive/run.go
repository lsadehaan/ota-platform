package derive

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

// value is what an operation works on: bytes the script knows, or a handle.
type value struct {
	b []byte
	// secret marks the bytes that come from a key operation; nil for bytes
	// the script knows.
	secret []bool
	// master is set for a master key, which has no bytes here.
	master MasterKey
}

func (v *value) secretBytes() int {
	n := 0
	for _, s := range v.secret {
		if s {
			n++
		}
	}
	return n
}

// run is one execution: a runtime, its handles and its counters.
type run struct {
	ctx      context.Context
	vm       *goja.Runtime
	keys     Keys
	handles  map[*goja.Object]*value
	newBytes goja.Value // the Uint8Array constructor

	ops, total, compares int
	fatal                error // first error of a host function; the script cannot catch it

	hostMu   sync.Mutex
	hostFrom time.Time     // start of the key operation under way; zero: none
	hostSum  time.Duration // spent in the key operations before
	place    bool          // holds one of places
	stopped  atomic.Bool   // set with vm.Interrupt, for guard
}

func newRun(ctx context.Context, keys Keys) *run {
	vm := goja.New()
	vm.SetMaxCallStackSize(maxCallDepth)
	return &run{ctx: ctx, vm: vm, keys: keys, handles: map[*goja.Object]*value{}, place: true}
}

// hostTime is the time spent in key operations, the current one included.
func (r *run) hostTime() (d time.Duration, inHost bool) {
	r.hostMu.Lock()
	defer r.hostMu.Unlock()
	if r.hostFrom.IsZero() {
		return r.hostSum, false
	}
	return r.hostSum + time.Since(r.hostFrom), true
}

// wipe clears everything the run derived and closes its master keys.
func (r *run) wipe() {
	for _, v := range r.handles {
		if v.master != nil {
			v.master.Close()
			continue
		}
		clear(v.b)
	}
}

func (r *run) execute(prog *goja.Program, in Input, minLen int) (key []byte, err error) {
	defer func() {
		// Nothing a script does may end the engine.
		if x := recover(); x != nil {
			key, err = nil, scriptErr("the script made the interpreter fail")
		}
		if r.fatal != nil {
			clear(key)
			key, err = nil, r.fatal
		}
	}()
	if err := r.prepare(); err != nil {
		return nil, err
	}
	if _, err := r.vm.RunProgram(prog); err != nil {
		return nil, r.scriptFault(err)
	}
	fn, ok := goja.AssertFunction(r.vm.Get("derive"))
	if !ok {
		return nil, scriptErr("the script must define function derive(input)")
	}
	res, err := fn(goja.Undefined(), r.input(in))
	if err != nil {
		return nil, r.scriptFault(err)
	}
	obj, ok := res.(*goja.Object)
	if !ok {
		return nil, scriptErr("derive must return a key handle")
	}
	v := r.handles[obj]
	switch {
	case v == nil:
		return nil, scriptErr("derive must return a key handle; bytes the script knows are not a key")
	case v.master != nil:
		return nil, scriptErr("derive must not return a master key")
	case len(v.b) < max(minLen, minSecret) || len(v.b) > maxOutput:
		return nil, scriptErr("derive returned %d bytes; a key has %d to %d", len(v.b), minSecret, maxOutput)
	case v.secretBytes() < minSecret:
		return nil, scriptErr("the key has %d secret bytes, at least %d are needed", v.secretBytes(), minSecret)
	}
	return append([]byte(nil), v.b...), nil
}

// scriptFault turns an error of the interpreter into a message, while the
// time limit still holds (reading a thrown object may run script code).
func (r *run) scriptFault(err error) error {
	var ie *goja.InterruptedError
	var so *goja.StackOverflowError
	var ex *goja.Exception
	switch {
	case errors.As(err, &ie):
		return scriptErr("the run was stopped")
	case errors.As(err, &so):
		return scriptErr("the script calls deeper than %d functions", maxCallDepth)
	case errors.As(err, &ex):
		msg := "exception"
		val := ex.Value()
		_ = r.vm.Try(func() {
			if o, ok := val.(*goja.Object); ok {
				val = o.Get("message")
			}
		})
		if s, ok := val.(goja.String); ok {
			msg = s.String()
		}
		for _, f := range ex.Stack() {
			if f.SrcName() == scriptName { // not the prelude
				msg = fmt.Sprintf("%s (line %d)", clip(msg), f.Position().Line)
				break
			}
		}
		return scriptErr("%s", clip(msg))
	}
	return scriptErr("the script failed")
}

// What is left of the language's built-ins. All else is removed: code from
// text, clock, random numbers, JSON (it recurses without the call limit) and
// functions that allocate by a number. Those of arrays are replaced first, see
// prelude.
var (
	keepGlobals = set("Object Array String Number Boolean Math Error TypeError RangeError undefined NaN Infinity parseInt isNaN isFinite " + addName + " " + caughtName)
	keepProps   = map[string]map[string]bool{
		"Object":           set("keys values entries freeze hasOwn is prototype"),
		"Object.prototype": set("hasOwnProperty toString valueOf"),
		"Array":            set("isArray of prototype"),
		"Array.prototype":  set("at concat every filter find findIndex forEach includes indexOf length map pop push reduce slice some"),
		"String":           set("fromCharCode prototype"),
		"String.prototype": set("at charAt charCodeAt endsWith includes indexOf lastIndexOf length slice startsWith substring toLowerCase toUpperCase toString trim valueOf"),
		"Number":           set("isInteger isSafeInteger isNaN isFinite parseInt MAX_SAFE_INTEGER prototype"),
		"Number.prototype": set("toString valueOf"),
		"Math":             set("abs ceil floor max min round trunc sign imul"),
	}
	keepBytes    = set("at every find findIndex forEach includes indexOf length reduce slice some subarray")
	keepFunction = set("call")
)

// maxText is the longest text a script can build.
const maxText = 64 << 10

// prelude runs before the script. It replaces the methods that walk an array
// by script code: an array can have a length of 4 billion without the memory
// for it, goja's own methods cannot be interrupted, and some allocate for
// every element. In the same way guard wraps the step of the array iterator,
// on which spread arguments and destructuring run. The functions with a name no
// script can write are called by what rewrite puts into the script. Unlike the language's, the methods take an empty place in an
// array as undefined.
var prelude = goja.MustCompile("prelude.js", `"use strict";
(function (guard, addName, caughtName, maxText) {
	// Kept, as a script can replace what it sees.
	const call = Function.prototype.call.bind(Function.prototype.call);
	const isArray = Array.isArray, toText = String;
	const TooLong = RangeError;
	const begin = (a, f) => {
		if (typeof f !== "function") throw new TypeError("not a function");
		return Math.max(Math.trunc(a.length) || 0, 0);
	};
	const short = (x) => {
		if (typeof x === "string" && x.length > maxText) throw new TooLong("a text is longer than " + maxText + " characters");
		return x;
	};
	const none = () => {};
	const from = (n, len) => { n = Math.trunc(n) || 0; return n < 0 ? Math.max(len + n, 0) : Math.min(n, len); };
	const methods = {
		concat(...parts) {
			if (this === undefined || this === null) throw new TypeError("not an array");
			const out = [];
			for (let p = -1; p < parts.length; p++) {
				const x = p < 0 ? this : parts[p];
				if (!isArray(x)) { out.push(x); continue; }
				const n = x.length;
				for (let i = 0; i < n; i++) out.push(x[i]);
			}
			return out;
		},
		slice(start, end) {
			const len = begin(this, none), out = [];
			const to = end === undefined ? len : from(end, len);
			for (let i = from(start, len); i < to; i++) out.push(this[i]);
			return out;
		},
		indexOf(x, start) {
			const len = begin(this, none);
			for (let i = from(start, len); i < len; i++) if (this[i] === x) return i;
			return -1;
		},
		includes(x, start) {
			const len = begin(this, none);
			for (let i = from(start, len); i < len; i++) if (this[i] === x || (x !== x && this[i] !== this[i])) return true;
			return false;
		},
		every(f, self) { const len = begin(this, f); for (let i = 0; i < len; i++) if (!call(f, self, this[i], i, this)) return false; return true; },
		some(f, self) { const len = begin(this, f); for (let i = 0; i < len; i++) if (call(f, self, this[i], i, this)) return true; return false; },
		find(f, self) { const len = begin(this, f); for (let i = 0; i < len; i++) { const x = this[i]; if (call(f, self, x, i, this)) return x; } },
		findIndex(f, self) { const len = begin(this, f); for (let i = 0; i < len; i++) if (call(f, self, this[i], i, this)) return i; return -1; },
		forEach(f, self) { const len = begin(this, f); for (let i = 0; i < len; i++) call(f, self, this[i], i, this); },
		map(f, self) { const len = begin(this, f), out = []; for (let i = 0; i < len; i++) out.push(call(f, self, this[i], i, this)); return out; },
		filter(f, self) { const len = begin(this, f), out = []; for (let i = 0; i < len; i++) { const x = this[i]; if (call(f, self, x, i, this)) out.push(x); } return out; },
		reduce(f, ...first) {
			const len = begin(this, f);
			let i = 0, acc = first[0];
			if (first.length === 0) {
				if (len === 0) throw new TypeError("reduce of an empty array needs a first value");
				acc = this[i++];
			}
			for (; i < len; i++) acc = f(acc, this[i], i, this);
			return acc;
		},
	};
	for (const name of Object.keys(methods)) {
		Object.defineProperty(Array.prototype, name, {value: methods[name], enumerable: false, writable: true, configurable: true});
	}
	const steps = Object.getPrototypeOf([][Symbol.iterator]());
	Object.defineProperty(steps, "next", {value: guard(steps.next), enumerable: false, writable: false, configurable: false});
	// An error of the language makes texts from its name and message, of any
	// length. Scripts get a plain object instead, and nothing to make one with.
	const errors = [Error, TypeError, RangeError, ReferenceError, SyntaxError, EvalError, URIError];
	for (let i = 0; i < errors.length; i++) {
		delete errors[i].prototype.constructor;
		delete errors[i].prototype.toString;
	}
	const error = (name) => (message) => ({name, message: message === undefined ? "" : short(toText(message))});
	for (const name of ["Error", "TypeError", "RangeError"]) globalThis[name] = error(name);
	// What a script catches from the language is turned into such an object too
	// (rewrite): its stack property makes a text in the same way.
	const objectText = Object.prototype.toString, cut = String.prototype.slice;
	Object.defineProperty(globalThis, caughtName, {enumerable: false, writable: false, configurable: false, value: (e) => {
		if (call(objectText, e) !== "[object Error]") return e;
		return {name: e.name, message: call(cut, toText(e.message), 0, maxText)};
	}});
	const codes = String.fromCharCode;
	String.fromCharCode = (...c) => short(codes(...c));
	for (const name of ["toLowerCase", "toUpperCase"]) {
		const f = String.prototype[name];
		Object.defineProperty(String.prototype, name, {value: function () { return short(call(f, this)); }, enumerable: false, writable: true, configurable: true});
	}
	// text: b is part of a template, which takes toString before valueOf.
	Object.defineProperty(globalThis, addName, {enumerable: false, writable: false, configurable: false,
		value: (a, b, text) => short(a + (text ? toText(b) : b))});
})`, true)

// guard makes a function of the interpreter end when the run is stopped.
func (r *run) guard(c goja.FunctionCall) goja.Value {
	f, ok := goja.AssertFunction(c.Argument(0))
	if !ok {
		r.stop(errors.New("derive: guard needs a function"))
	}
	return r.vm.ToValue(func(c goja.FunctionCall) goja.Value {
		if r.stopped.Load() {
			r.stop(errors.New("the run was stopped"))
		}
		v, err := f(c.This, c.Arguments...)
		if err != nil {
			r.stop(r.scriptFault(err))
		}
		return v
	})
}

func set(names string) map[string]bool {
	m := map[string]bool{}
	for n := range strings.FieldsSeq(names) {
		m[n] = true
	}
	return m
}

func prune(o *goja.Object, keep map[string]bool) error {
	for _, n := range o.GetOwnPropertyNames() {
		if !keep[n] {
			if err := o.Delete(n); err != nil {
				// Constants (Math.E) cannot be removed and do no harm.
				if _, obj := o.Get(n).(*goja.Object); obj {
					return fmt.Errorf("derive: remove %s: %w", n, err)
				}
			}
		}
	}
	return nil
}

func (r *run) prepare() error {
	vm := r.vm
	g := vm.GlobalObject()
	start, err := vm.RunProgram(prelude)
	if err != nil {
		return err
	}
	install, _ := goja.AssertFunction(start)
	if _, err := install(goja.Undefined(), vm.ToValue(r.guard), vm.ToValue(addName), vm.ToValue(caughtName), vm.ToValue(maxText)); err != nil {
		return err
	}
	r.newBytes = g.Get("Uint8Array")
	u8 := r.newBytes.(*goja.Object)
	bytesProto := u8.Get("prototype").(*goja.Object)
	typedProto := bytesProto.Prototype()
	bufferProto := g.Get("ArrayBuffer").(*goja.Object).Get("prototype").(*goja.Object)
	funcProto := u8.Prototype().Prototype()
	for name, keep := range keepProps {
		root, sub, _ := strings.Cut(name, ".")
		o := g.Get(root).(*goja.Object)
		if sub != "" {
			o = o.Get(sub).(*goja.Object)
		}
		if err := prune(o, keep); err != nil {
			return err
		}
	}
	for _, x := range []struct {
		o    *goja.Object
		keep map[string]bool
	}{{bytesProto, nil}, {typedProto, keepBytes}, {bufferProto, nil}, {funcProto, keepFunction}, {g, keepGlobals}} {
		if err := prune(x.o, x.keep); err != nil {
			return err
		}
	}

	api := map[string]map[string]func(goja.FunctionCall) goja.Value{
		"keys": {"master": r.master},
		"crypto": {
			"aesEcb":     r.cipher(AlgAES, ECB),
			"aesCbc":     r.cipher(AlgAES, CBC),
			"des3Ecb":    r.cipher(AlgDES, ECB),
			"des3Cbc":    r.cipher(AlgDES, CBC),
			"aesCmac":    r.cmac,
			"hmac":       r.hmac,
			"hash":       r.hash,
			"kdfCounter": r.kdfCounter,
			"hkdf":       r.hkdf,
			"hkdfExpand": r.hkdfExpand,
			"equal":      r.equal,
		},
		"bytes": {
			"concat": r.concat, "slice": r.slice, "xor": r.xor, "of": r.bytesOf,
			"fromHex": r.fromHex, "toHex": r.toHex, "fromText": r.fromText, "toText": r.toText,
			"fromBcd": r.fromBCD, "toBcd": r.toBCD,
		},
		"tlv": {"parse": r.tlvParse, "find": r.tlvFind, "encode": r.tlvEncode},
	}
	for name, fns := range api {
		o := vm.NewObject()
		for fn, f := range fns {
			if err := o.DefineDataProperty(fn, vm.ToValue(f), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE); err != nil {
				return err
			}
		}
		if err := g.DefineDataProperty(name, o, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE); err != nil {
			return err
		}
	}
	return g.DefineDataProperty("fail", vm.ToValue(r.fail), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
}

func (r *run) input(in Input) goja.Value {
	o := r.vm.NewObject()
	for _, f := range []struct {
		name string
		v    goja.Value
	}{
		{"purpose", r.vm.ToValue(in.Purpose)}, {"identity", r.bytes(in.Identity)},
		{"iccid", r.vm.ToValue(in.ICCID)}, {"imsi", r.vm.ToValue(in.IMSI)}, {"eid", r.vm.ToValue(in.EID)},
		{"kvn", r.vm.ToValue(int(in.KVN))}, {"kid", r.vm.ToValue(int(in.KID))},
	} {
		_ = o.DefineDataProperty(f.name, f.v, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
	return o
}

// ---- helpers of the host functions ----

// stop ends the run with err: the script cannot catch it and go on with
// something else.
func (r *run) stop(err error) {
	if r.fatal == nil {
		r.fatal = err
	}
	r.vm.Interrupt("stopped")
	panic(r.vm.NewTypeError("stopped"))
}

func (r *run) stopf(format string, args ...any) { r.stop(scriptErr(format, args...)) }

// op counts a call.
func (r *run) op() {
	if r.fatal != nil {
		r.stop(r.fatal)
	}
	if r.ops++; r.ops > maxOps {
		r.stopf("the script makes more than %d calls", maxOps)
	}
}

// grow counts bytes handed out.
func (r *run) grow(n int) {
	if n > maxData {
		r.stopf("a result of %d bytes is too long (at most %d)", n, maxData)
	}
	if r.total += n; r.total > maxTotal {
		r.stopf("the script produces more than %d bytes", maxTotal)
	}
}

// bytes gives the script a Uint8Array with a copy of b.
func (r *run) bytes(b []byte) goja.Value {
	r.grow(len(b))
	o, err := r.vm.New(r.newBytes, r.vm.ToValue(r.vm.NewArrayBuffer(append([]byte{}, b...))))
	if err != nil {
		r.stopf("the script changed a built-in type")
	}
	return o
}

// handle gives the script an opaque object for v: no property but its length.
func (r *run) handle(v *value) goja.Value {
	o := r.vm.NewObject()
	r.handles[o] = v
	r.grow(len(v.b))
	if v.master == nil {
		_ = o.DefineDataProperty("length", r.vm.ToValue(len(v.b)), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
	return o
}

// secret is a handle of bytes that all come from a key operation.
func (r *run) secret(b []byte) goja.Value {
	s := make([]bool, len(b))
	for i := range s {
		s[i] = true
	}
	return r.handle(&value{b: b, secret: s})
}

var bytesType = reflect.TypeOf([]byte(nil))

// arg reads bytes or a handle. Nothing else is accepted, so no getter or
// conversion of the script runs here.
func (r *run) arg(v goja.Value, what string) *value {
	if o, ok := v.(*goja.Object); ok {
		if h := r.handles[o]; h != nil {
			return h
		}
		if o.ExportType() == bytesType {
			b, _ := o.Export().([]byte)
			if len(b) > maxData {
				r.stopf("%s has %d bytes, at most %d are allowed", what, len(b), maxData)
			}
			return &value{b: append([]byte{}, b...)}
		}
	}
	r.stopf("%s must be bytes (Uint8Array) or a key handle", what)
	return nil
}

// data is an argument that is processed: bytes or a derived handle. A master
// key is never data: encrypted under a key somebody knows it would be out.
func (r *run) data(v goja.Value, what string) *value {
	x := r.arg(v, what)
	if x.master != nil {
		r.stopf("%s must not be a master key: a master key is only used as a key", what)
	}
	return x
}

// public is an argument the script knows.
func (r *run) public(v goja.Value, what string) []byte {
	x := r.arg(v, what)
	if x.master != nil || x.secret != nil {
		r.stopf("%s must be bytes, not a key handle", what)
	}
	return x.b
}

// key is an argument used as a key: a master key of the algorithm or a
// derived handle. Known bytes are refused.
func (r *run) key(v goja.Value, alg string) MasterKey {
	x := r.arg(v, "the key")
	switch {
	case x.master != nil:
		if x.master.Algorithm() != alg {
			r.stopf("this master key is for %s, not for %s", x.master.Algorithm(), alg)
		}
		return x.master
	case x.secret == nil:
		r.stopf("the key must be a key handle, not bytes the script knows")
	case x.secretBytes() < minSecret:
		r.stopf("a key needs at least %d secret bytes, this one has %d", minSecret, x.secretBytes())
	}
	k, err := NewSoftKey(alg, x.b) // not closed: the handle owns the bytes
	if err != nil {
		r.stopf("the derived key does not fit: %s", err.Error())
	}
	return k
}

func (r *run) str(v goja.Value, what string) string {
	s, ok := v.(goja.String)
	if !ok {
		r.stopf("%s must be a string", what)
	}
	if s.Length() > maxData {
		r.stopf("%s is too long", what)
	}
	return s.String()
}

func (r *run) integer(v goja.Value, what string, lo, hi int) int {
	n, ok := int64(0), false
	if _, obj := v.(*goja.Object); !obj && v != nil && v.ExportType() != nil && v.ExportType().Kind() == reflect.Int64 {
		n, ok = v.Export().(int64)
	}
	if !ok || n < int64(lo) || n > int64(hi) {
		r.stopf("%s must be a whole number from %d to %d", what, lo, hi)
	}
	return int(n)
}

// call runs a key operation: its time is not the script's, and meanwhile
// another script may compute.
func (r *run) call(f func() ([]byte, error)) []byte {
	if err := r.ctx.Err(); err != nil {
		r.stop(errors.New("the run was stopped after its time limit"))
	}
	r.hostMu.Lock()
	r.hostFrom = time.Now()
	r.hostMu.Unlock()
	<-places
	r.place = false
	b, err := f()
	if e := takePlace(r.ctx); e == nil {
		r.place = true
	} else if err == nil {
		clear(b)
		err = e
	}
	r.hostMu.Lock()
	r.hostSum += time.Since(r.hostFrom)
	r.hostFrom = time.Time{}
	r.hostMu.Unlock()
	if err != nil {
		r.stop(err)
	}
	return b
}

func (r *run) fail(c goja.FunctionCall) goja.Value {
	r.stopf("%s", clip(r.str(c.Argument(0), "the text")))
	return nil
}

// ---- keys ----

func (r *run) master(c goja.FunctionCall) goja.Value {
	r.op()
	label := r.str(c.Argument(0), "the label")
	var k MasterKey
	known := false // wipe closes the key
	defer func() {
		if k != nil && !known {
			k.Close()
		}
	}()
	r.call(func() (_ []byte, err error) {
		k, err = r.keys(r.ctx, label)
		return nil, err
	})
	known = true
	return r.handle(&value{master: k})
}

// ---- crypto ----

func (r *run) cipher(alg string, mode Mode) func(goja.FunctionCall) goja.Value {
	bs := 16
	if alg == AlgDES {
		bs = 8
	}
	return func(c goja.FunctionCall) goja.Value {
		r.op()
		k := r.key(c.Argument(0), alg)
		next := 1
		var iv []byte
		if mode == CBC {
			if iv = r.public(c.Argument(1), "the IV"); len(iv) != bs {
				r.stopf("the IV must have %d bytes", bs)
			}
			next = 2
		}
		d := r.data(c.Argument(next), "the data")
		if len(d.b) == 0 || len(d.b)%bs != 0 {
			r.stopf("the data must be whole blocks of %d bytes, it has %d", bs, len(d.b))
		}
		return r.secret(r.call(func() ([]byte, error) { return k.Encrypt(r.ctx, mode, iv, d.b) }))
	}
}

func (r *run) cmac(c goja.FunctionCall) goja.Value {
	r.op()
	k := r.key(c.Argument(0), AlgAES)
	d := r.data(c.Argument(1), "the data")
	return r.secret(r.call(func() ([]byte, error) { return k.CMAC(r.ctx, d.b) }))
}

// hashName reads the name of a hash.
func (r *run) hashName(v goja.Value) (string, int) {
	name := r.str(v, "the hash")
	_, n, err := hashOf(name)
	if err != nil {
		r.stopf("%s", clip(err.Error()))
	}
	return name, n
}

func (r *run) hmac(c goja.FunctionCall) goja.Value {
	r.op()
	h, _ := r.hashName(c.Argument(0))
	k := r.key(c.Argument(1), AlgHMAC)
	d := r.data(c.Argument(2), "the data")
	return r.secret(r.call(func() ([]byte, error) { return k.HMAC(r.ctx, h, d.b) }))
}

// hash: bytes of known data, a handle of a derived value.
func (r *run) hash(c goja.FunctionCall) goja.Value {
	r.op()
	name, _ := r.hashName(c.Argument(0))
	d := r.data(c.Argument(1), "the data")
	nh, _, _ := hashOf(name)
	h := nh()
	h.Write(d.b)
	sum := h.Sum(nil)
	if d.secret == nil {
		return r.bytes(sum)
	}
	if d.secretBytes() < minSecret {
		r.stopf("hashed key material needs at least %d secret bytes, this has %d", minSecret, d.secretBytes())
	}
	return r.secret(sum)
}

// kdfCounter is the KDF in counter mode of SP 800-108r1 (4.1) with the
// counter first: PRF(key, [i] || label || 00 || context || [length in bits, 32]).
func (r *run) kdfCounter(c goja.FunctionCall) goja.Value {
	r.op()
	prf := r.str(c.Argument(0), "the PRF")
	size, alg := 16, AlgAES
	hash := ""
	switch prf {
	case "aes-cmac":
	case "hmac-sha256":
		size, alg, hash = 32, AlgHMAC, SHA256
	case "hmac-sha384":
		size, alg, hash = 48, AlgHMAC, SHA384
	default:
		r.stopf("the PRF must be aes-cmac, hmac-sha256 or hmac-sha384")
	}
	k := r.key(c.Argument(1), alg)
	label := r.public(c.Argument(2), "the label")
	context := r.public(c.Argument(3), "the context")
	n := r.integer(c.Argument(4), "the length", 1, 2*maxOutput)
	width := 32
	if v := c.Argument(5); !goja.IsUndefined(v) {
		width = r.integer(v, "the counter size", 8, 32)
		if width%8 != 0 {
			r.stopf("the counter size must be 8, 16, 24 or 32 bits")
		}
	}
	out := make([]byte, 0, n+size)
	done := false
	defer func() {
		if !done {
			clear(out)
		}
	}()
	for i := 1; len(out) < n; i++ {
		if i > 1 {
			r.op()
		}
		in := make([]byte, 0, 4+len(label)+1+len(context)+4)
		in = append(in, be32(i)[4-width/8:]...)
		in = append(in, label...)
		in = append(in, 0)
		in = append(in, context...)
		in = append(in, be32(n*8)...)
		b := r.call(func() ([]byte, error) {
			if hash == "" {
				return k.CMAC(r.ctx, in)
			}
			return k.HMAC(r.ctx, hash, in)
		})
		if len(b) != size {
			r.stop(errors.New("the key provider returned a result of the wrong length"))
		}
		out = append(out, b...)
		clear(b)
	}
	clear(out[n:])
	done = true
	return r.secret(out[:n:n])
}

func be32(n int) []byte { return []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)} }

// hkdf is HKDF (RFC 5869), extract and expand.
func (r *run) hkdf(c goja.FunctionCall) goja.Value {
	r.op()
	h, _ := r.hashName(c.Argument(0))
	k := r.key(c.Argument(1), AlgHMAC)
	salt := r.public(c.Argument(2), "the salt")
	info := r.public(c.Argument(3), "the info")
	n := r.integer(c.Argument(4), "the length", 1, 2*maxOutput)
	prk := r.call(func() ([]byte, error) { return k.HKDFExtract(r.ctx, h, salt) })
	defer clear(prk)
	return r.expand(&SoftKey{key: prk}, h, info, n)
}

// hkdfExpand is the expand step alone, with the key as PRK.
func (r *run) hkdfExpand(c goja.FunctionCall) goja.Value {
	r.op()
	h, _ := r.hashName(c.Argument(0))
	k := r.key(c.Argument(1), AlgHMAC)
	info := r.public(c.Argument(2), "the info")
	return r.expand(k, h, info, r.integer(c.Argument(3), "the length", 1, 2*maxOutput))
}

func (r *run) expand(k MasterKey, h string, info []byte, n int) goja.Value {
	out := make([]byte, 0, n+maxOutput)
	var t, in []byte
	done := false
	defer func() {
		clear(t)
		clear(in)
		if !done {
			clear(out)
		}
	}()
	for i := 1; len(out) < n; i++ {
		if i > 1 {
			r.op()
		}
		clear(in)
		in = make([]byte, 0, len(t)+len(info)+1)
		in = append(append(append(in, t...), info...), byte(i))
		next := r.call(func() ([]byte, error) { return k.HMAC(r.ctx, h, in) })
		clear(t)
		t = next
		if len(t) == 0 || len(t) > maxOutput {
			r.stop(errors.New("the key provider returned a result of the wrong length"))
		}
		out = append(out, t...)
	}
	clear(out[n:])
	done = true
	return r.secret(out[:n:n])
}

// equal compares in constant time. On a handle it tells the script one bit,
// so it needs minPiece secret bytes and is limited in number.
func (r *run) equal(c goja.FunctionCall) goja.Value {
	r.op()
	a, b := r.data(c.Argument(0), "the first value"), r.data(c.Argument(1), "the second value")
	if a.secret != nil || b.secret != nil {
		if r.compares++; r.compares > maxCompares {
			r.stopf("the script compares key material more than %d times", maxCompares)
		}
		for _, v := range []*value{a, b} {
			if v.secret != nil && v.secretBytes() < minPiece {
				r.stopf("a comparison needs at least %d secret bytes", minPiece)
			}
		}
	}
	return r.vm.ToValue(equalBytes(a.b, b.b))
}

// ---- bytes ----

// concat joins; the result is a handle if a part is one.
func (r *run) concat(c goja.FunctionCall) goja.Value {
	r.op()
	parts, n, known := make([]*value, len(c.Arguments)), 0, true
	for i, a := range c.Arguments {
		parts[i] = r.data(a, fmt.Sprintf("part %d", i+1))
		known = known && parts[i].secret == nil
		if n += len(parts[i].b); n > maxData {
			r.stopf("the joined parts are longer than %d bytes", maxData)
		}
	}
	// Of the final size, so that no copy of a secret is left behind.
	out := &value{b: make([]byte, 0, n), secret: make([]bool, 0, n)}
	for _, v := range parts {
		out.b = append(out.b, v.b...)
		if v.secret == nil {
			out.secret = append(out.secret, make([]bool, len(v.b))...)
		} else {
			out.secret = append(out.secret, v.secret...)
		}
	}
	if known {
		return r.bytes(out.b)
	}
	return r.handle(out)
}

// slice(x, start, end): a piece of a handle keeps at least minPiece secret
// bytes, or a script could find it by trying all values.
func (r *run) slice(c goja.FunctionCall) goja.Value {
	r.op()
	v := r.data(c.Argument(0), "the value")
	from := r.integer(c.Argument(1), "the start", 0, len(v.b))
	to := len(v.b)
	if e := c.Argument(2); !goja.IsUndefined(e) {
		to = r.integer(e, "the end", from, len(v.b))
	}
	if v.secret == nil {
		return r.bytes(v.b[from:to])
	}
	out := &value{b: append([]byte{}, v.b[from:to]...), secret: append([]bool{}, v.secret[from:to]...)}
	if out.secretBytes() < minPiece {
		r.stopf("a slice of key material needs at least %d secret bytes", minPiece)
	}
	return r.handle(out)
}

func (r *run) xor(c goja.FunctionCall) goja.Value {
	r.op()
	a, b := r.public(c.Argument(0), "the first value"), r.public(c.Argument(1), "the second value")
	if len(a) != len(b) {
		r.stopf("xor needs values of the same length, not %d and %d", len(a), len(b))
	}
	xorInto(a, b)
	return r.bytes(a)
}

func (r *run) bytesOf(c goja.FunctionCall) goja.Value {
	r.op()
	if len(c.Arguments) > maxData {
		r.stopf("too many values")
	}
	b := make([]byte, len(c.Arguments))
	for i, a := range c.Arguments {
		b[i] = byte(r.integer(a, "a byte", 0, 255))
	}
	return r.bytes(b)
}

func (r *run) fromHex(c goja.FunctionCall) goja.Value {
	r.op()
	b, err := hex.DecodeString(r.str(c.Argument(0), "the hex text"))
	if err != nil {
		r.stopf("not hex")
	}
	return r.bytes(b)
}

func (r *run) toHex(c goja.FunctionCall) goja.Value {
	r.op()
	return r.vm.ToValue(hex.EncodeToString(r.public(c.Argument(0), "the value")))
}

func printable(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

func (r *run) fromText(c goja.FunctionCall) goja.Value {
	r.op()
	s := r.str(c.Argument(0), "the text")
	if !printable(s) {
		r.stopf("the text must be printable ASCII")
	}
	return r.bytes([]byte(s))
}

func (r *run) toText(c goja.FunctionCall) goja.Value {
	r.op()
	s := string(r.public(c.Argument(0), "the value"))
	if !printable(s) {
		r.stopf("the value is not printable ASCII")
	}
	return r.vm.ToValue(s)
}

// fromBcd(digits, swap): two digits per byte, an F fills an odd number.
// swap puts the first digit in the low nibble, as EF.ICCID does.
func (r *run) fromBCD(c goja.FunctionCall) goja.Value {
	r.op()
	s := r.str(c.Argument(0), "the digits")
	swap := r.flag(c.Argument(1), "swap")
	b := make([]byte, 0, len(s)/2+1)
	for i := 0; i < len(s); i += 2 {
		hi, lo := digit(s[i]), byte(0xF)
		if i+1 < len(s) {
			lo = digit(s[i+1])
			if lo > 9 {
				hi = lo
			}
		}
		if hi > 9 {
			r.stopf("BCD needs digits")
		}
		if swap {
			hi, lo = lo, hi
		}
		b = append(b, hi<<4|lo)
	}
	return r.bytes(b)
}

func digit(c byte) byte {
	if c >= '0' && c <= '9' {
		return c - '0'
	}
	return 0xFF
}

// toBcd is the reverse; an F is only allowed as the last digit.
func (r *run) toBCD(c goja.FunctionCall) goja.Value {
	r.op()
	b := r.public(c.Argument(0), "the value")
	swap := r.flag(c.Argument(1), "swap")
	var sb strings.Builder
	for i, x := range b {
		hi, lo := x>>4, x&0xF
		if swap {
			hi, lo = lo, hi
		}
		if hi > 9 || lo > 9 && (lo != 0xF || i != len(b)-1) {
			r.stopf("the value is not BCD")
		}
		sb.WriteByte('0' + hi)
		if lo <= 9 {
			sb.WriteByte('0' + lo)
		}
	}
	return r.vm.ToValue(sb.String())
}

func (r *run) flag(v goja.Value, what string) bool {
	if goja.IsUndefined(v) {
		return false
	}
	// Not Export of an object: it would copy an array of any length.
	_, obj := v.(*goja.Object)
	b, ok := false, false
	if !obj {
		b, ok = v.Export().(bool)
	}
	if !ok {
		r.stopf("%s must be true or false", what)
	}
	return b
}

// ---- tlv ----

type tlvItem struct {
	tag string
	val []byte
}

// readTLVs reads BER-TLV data objects with definite lengths; what is left
// over is an error.
func readTLVs(b []byte) ([]tlvItem, error) {
	bad := errors.New("the value is not a list of TLV objects")
	var out []tlvItem
	for len(b) > 0 {
		n := 1
		if b[0]&0x1F == 0x1F {
			for {
				if n++; n > len(b) || n > 4 {
					return nil, bad
				}
				if b[n-1]&0x80 == 0 {
					break
				}
			}
		}
		tag := hex.EncodeToString(b[:n])
		if b = b[n:]; len(b) == 0 {
			return nil, bad
		}
		l := int(b[0])
		b = b[1:]
		if l > 0x80 {
			k := l - 0x80
			if k > 2 || len(b) < k {
				return nil, bad
			}
			l = 0
			for _, x := range b[:k] {
				l = l<<8 | int(x)
			}
			b = b[k:]
		} else if l == 0x80 {
			return nil, bad
		}
		if l > len(b) {
			return nil, bad
		}
		out = append(out, tlvItem{tag, b[:l]})
		b = b[l:]
	}
	return out, nil
}

func (r *run) tlvs(v goja.Value) []tlvItem {
	items, err := readTLVs(r.public(v, "the value"))
	if err != nil {
		r.stopf("%s", err.Error())
	}
	return items
}

// parse returns [{tag: "80", value: bytes}, ...].
func (r *run) tlvParse(c goja.FunctionCall) goja.Value {
	r.op()
	items := r.tlvs(c.Argument(0))
	out := make([]any, len(items))
	for i, it := range items {
		o := r.vm.NewObject()
		_ = o.Set("tag", it.tag)
		_ = o.Set("value", r.bytes(it.val))
		out[i] = o
	}
	return r.vm.NewArray(out...)
}

// find returns the value of the one object with the tag, and ends the run if
// there is none or more than one.
func (r *run) tlvFind(c goja.FunctionCall) goja.Value {
	r.op()
	items := r.tlvs(c.Argument(0))
	tag := strings.ToLower(r.str(c.Argument(1), "the tag"))
	var found []byte
	n := 0
	for _, it := range items {
		if it.tag == tag {
			found, n = it.val, n+1
		}
	}
	if n != 1 {
		r.stopf("there are %d TLV objects with tag %s, not one", n, clip(tag))
	}
	return r.bytes(found)
}

func (r *run) tlvEncode(c goja.FunctionCall) goja.Value {
	r.op()
	tag, err := hex.DecodeString(r.str(c.Argument(0), "the tag"))
	if err != nil || len(tag) == 0 || len(tag) > 4 {
		r.stopf("the tag must be 1 to 4 bytes of hex")
	}
	v := r.public(c.Argument(1), "the value")
	out := append([]byte{}, tag...)
	switch n := len(v); {
	case n < 0x80:
		out = append(out, byte(n))
	case n < 0x100:
		out = append(out, 0x81, byte(n))
	default:
		out = append(out, 0x82, byte(n>>8), byte(n))
	}
	out = append(out, v...)
	if items, err := readTLVs(out); err != nil || len(items) != 1 || !strings.EqualFold(items[0].tag, hex.EncodeToString(tag)) {
		r.stopf("the tag is not a TLV tag")
	}
	return r.bytes(out)
}
