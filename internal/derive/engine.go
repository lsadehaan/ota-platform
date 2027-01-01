// Package derive computes card keys from master keys with small scripts.
//
// An operator that does not store every card's key computes it from a master
// key and the card's data. How differs per operator, so the method is a
// JavaScript function run by goja, stored and versioned in the database
// (store.go). The script never holds key bytes: master keys and everything
// computed with them are opaque handles, and only the host reads the result.
//
// What a run may not do, and what the limits cannot promise, is in
// docs/key-derivation.md ("The sandbox").
package derive

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
	"github.com/dop251/goja/unistring"
)

// Limits of a script and of one run.
const (
	MaxSource = 64 << 10
	// scriptTime is the time a script may compute, without the time its key
	// operations take; runTime is the whole run, an HSM included.
	scriptTime = 100 * time.Millisecond
	runTime    = 3 * time.Second
	// stopGrace: how long a stopped script may take to notice. goja checks
	// between its instructions, not inside a built-in function.
	stopGrace = 250 * time.Millisecond

	maxCallDepth = 100
	maxOps       = 256      // calls of crypto and keys
	maxData      = 4 << 10  // bytes given to or returned by one call
	maxTotal     = 64 << 10 // bytes returned by all calls
	maxCompares  = 8        // crypto.equal on a handle
	maxOutput    = 64       // the derived key, as a TLS PSK in the key store
	minSecret    = 16       // secret bytes of a key, of hashed data and of the result
	minPiece     = 8        // secret bytes of a slice and of a comparison
	// maxRunning scripts compute at the same time; the others wait. A run that
	// was given up keeps its place until it really ends, so no more than this
	// can be stuck.
	maxRunning = 4
	// maxRuns are under way at most, with those that wait, and those that were
	// given up because the key provider hangs. The key service alone asks for
	// 64 at a time.
	maxRuns = 128
)

// Purpose tells a script what the key is for.
const PurposeSCP81PSK = "scp81_psk"

// Input is the card data a script gets.
type Input struct {
	Purpose  string
	Identity []byte // the TLS PSK identity, as the card sent it
	ICCID    string
	IMSI     string
	EID      string
	KVN      byte
	KID      byte
}

// Keys opens a master key by label. It refuses a label the card may not use.
type Keys func(ctx context.Context, label string) (MasterKey, error)

// Program is a compiled script. It holds no state between runs and is safe
// for concurrent use.
type Program struct {
	prog  *goja.Program
	stuck atomic.Bool
}

// ScriptError is a fault of the script: its syntax, an exception, a limit, a
// result that is not a key. It never holds key material, since a script has none.
type ScriptError struct{ Msg string }

func (e *ScriptError) Error() string { return e.Msg }

func scriptErr(format string, args ...any) error {
	return &ScriptError{Msg: fmt.Sprintf(format, args...)}
}

// scriptName is the file name in positions.
const scriptName = "method.js"

// Compile parses a script and refuses language features a derivation does
// not need and the limits do not cover.
func Compile(source string) (*Program, error) {
	if len(source) > MaxSource {
		return nil, scriptErr("the script has %d bytes, at most %d are allowed", len(source), MaxSource)
	}
	if !utf8.ValidString(source) {
		return nil, scriptErr("the script is not valid UTF-8")
	}
	// Without the option the parser would open the file a sourceMappingURL names.
	tree, err := goja.Parse(scriptName, source, parser.WithDisableSourceMaps)
	if err != nil {
		return nil, scriptErr("syntax: %s", clip(err.Error()))
	}
	if err := checkTree(reflect.ValueOf(tree.Body)); err != nil {
		return nil, err
	}
	rewrite(reflect.ValueOf(tree.Body))
	p, err := goja.CompileAST(tree, true)
	if err != nil {
		return nil, scriptErr("syntax: %s", clip(err.Error()))
	}
	return &Program{prog: p}, nil
}

var astPkg = reflect.TypeOf(ast.Program{}).PkgPath()

// checkTree walks the whole syntax tree by reflection, so a kind of node that
// a later goja adds is walked too.
func checkTree(v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		if v.CanInterface() {
			if err := checkNode(v.Interface()); err != nil {
				return err
			}
		}
		if v.Kind() == reflect.Pointer && v.Type().Elem().PkgPath() != astPkg {
			return nil
		}
		return checkTree(v.Elem())
	case reflect.Slice:
		for i := range v.Len() {
			if err := checkTree(v.Index(i)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		if v.Type().PkgPath() != astPkg {
			return nil
		}
		for i := range v.NumField() {
			if v.Type().Field(i).Name == "DeclarationList" {
				continue // repeats declarations of the body
			}
			if err := checkTree(v.Field(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Functions of the prelude. No script can write these names.
const (
	addName    = "\x00add"    // a + b
	caughtName = "\x00caught" // what catch (e) gives
)

// rewrite turns each a + b, a += b and template literal into calls of the
// prelude's add, which limits the length of a text. goja joins texts without
// using memory and allocates the whole, up to any length, when it is read.
// A catch block begins with e = caught(e), as the text of an error of goja has
// no limit either.
func rewrite(v reflect.Value) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || (v.Kind() == reflect.Pointer && v.Type().Elem().PkgPath() != astPkg) {
			return
		}
		rewrite(v.Elem())
		if v.Kind() != reflect.Interface || !v.CanSet() {
			return
		}
		switch x := v.Interface().(type) {
		case *ast.BinaryExpression:
			if x.Operator == token.PLUS {
				v.Set(reflect.ValueOf(add(x.Left, x.Right)))
			}
		case *ast.AssignExpression:
			if x.Operator == token.PLUS { // checkNode: Left is a variable
				x.Operator, x.Right = token.ASSIGN, add(x.Left, x.Right)
			}
		case *ast.TemplateLiteral:
			text := func(i int) ast.Expression {
				return &ast.StringLiteral{Idx: x.OpenQuote, Value: x.Elements[i].Parsed}
			}
			e := text(0)
			for i, part := range x.Expressions {
				e = add(add(e, part, &ast.BooleanLiteral{Idx: x.OpenQuote, Literal: "true", Value: true}), text(i+1))
			}
			v.Set(reflect.ValueOf(e))
		}
	case reflect.Slice:
		for i := range v.Len() {
			rewrite(v.Index(i))
		}
	case reflect.Struct:
		if v.Type().PkgPath() != astPkg {
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).Name != "DeclarationList" {
				rewrite(v.Field(i))
			}
		}
		if c, ok := v.Addr().Interface().(*ast.CatchStatement); ok && c.Parameter != nil {
			e := c.Parameter.(*ast.Identifier) // checkNode
			c.Body.List = append([]ast.Statement{&ast.ExpressionStatement{Expression: &ast.AssignExpression{Operator: token.ASSIGN,
				Left: &ast.Identifier{Name: e.Name, Idx: e.Idx}, Right: hostCall(caughtName, &ast.Identifier{Name: e.Name, Idx: e.Idx})}}}, c.Body.List...)
		}
	}
}

func add(args ...ast.Expression) ast.Expression { return hostCall(addName, args...) }

func hostCall(name unistring.String, args ...ast.Expression) ast.Expression {
	at := args[0].Idx0()
	return &ast.CallExpression{Callee: &ast.Identifier{Name: name, Idx: at}, LeftParenthesis: at, ArgumentList: args, RightParenthesis: at}
}

func checkNode(n any) error {
	switch x := n.(type) {
	case *ast.AssignExpression:
		if _, ok := x.Left.(*ast.Identifier); x.Operator == token.PLUS && !ok {
			return scriptErr("+= works on a variable only; write a.b = a.b + c")
		}
	case *ast.CatchStatement:
		if _, ok := x.Parameter.(*ast.Identifier); !ok && x.Parameter != nil {
			return scriptErr("catch takes a variable only")
		}
	case *ast.TemplateLiteral:
		if x.Tag != nil {
			return scriptErr("tagged templates are not available")
		}
	case *ast.RegExpLiteral:
		return scriptErr("regular expressions are not available")
	case *ast.NumberLiteral:
		switch x.Value.(type) {
		case int64, float64:
		default:
			return scriptErr("big integers are not available")
		}
	case *ast.ClassLiteral:
		return scriptErr("classes are not available")
	case *ast.FunctionLiteral:
		if x.Async || x.Generator {
			return scriptErr("async functions and generators are not available")
		}
	case *ast.ArrowFunctionLiteral:
		if x.Async {
			return scriptErr("async functions are not available")
		}
	case *ast.BinaryExpression:
		if x.Operator == token.INSTANCEOF {
			return scriptErr("instanceof is not available")
		}
	case *ast.NewExpression:
		return scriptErr("new is not available; use fail(text) for an error")
	case *ast.PropertyKeyed:
		if s, ok := x.Key.(*ast.StringLiteral); ok && s.Value == "__proto__" {
			return scriptErr("__proto__ is not available")
		}
	}
	return nil
}

var (
	// places holds a token for each script that computes. One that waits for
	// a key operation has none.
	places = make(chan struct{}, maxRunning)
	// stuckRuns counts runs that were given up and have not ended.
	stuckRuns atomic.Int32
	// runs counts the runs under way, until they really end.
	runs atomic.Int32
)

func takePlace(ctx context.Context) error {
	select {
	case places <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errors.New("the run was stopped after its time limit, waiting for other scripts")
	}
}

// Run executes the script's derive function for one card and returns the
// derived key. The caller wipes it. Every call has a runtime of its own.
func (p *Program) Run(ctx context.Context, in Input, keys Keys) ([]byte, error) {
	return p.run(ctx, in, keys, 1)
}

func (p *Program) run(ctx context.Context, in Input, keys Keys, minLen int) ([]byte, error) {
	if p.stuck.Load() {
		return nil, scriptErr("an earlier run of this script did not stop; it is not run again")
	}
	if stuckRuns.Load() >= maxRunning {
		return nil, scriptErr("%d script runs did not stop; no script is run until one ends", maxRunning)
	}
	if runs.Add(1) > maxRuns {
		runs.Add(-1)
		return nil, errors.New("too many runs are under way; the key provider may not answer")
	}
	started := false // the run gives its number back itself
	defer func() {
		if !started {
			runs.Add(-1)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, runTime)
	defer cancel()
	if err := takePlace(ctx); err != nil {
		return nil, err
	}
	if p.stuck.Load() { // since this run began to wait
		<-places
		return nil, scriptErr("an earlier run of this script did not stop; it is not run again")
	}
	r := newRun(ctx, keys)
	type result struct {
		key []byte
		err error
	}
	done := make(chan result, 1)
	// state: 0 running, 1 finished, 2 given up.
	var state atomic.Int32
	start := time.Now()
	started = true
	go func() {
		defer runs.Add(-1)
		key, err := r.execute(p.prog, in, minLen)
		r.wipe()
		if r.place {
			<-places
		}
		if !state.CompareAndSwap(0, 1) {
			clear(key)
			if state.Load() == 3 {
				stuckRuns.Add(-1)
			}
			return
		}
		done <- result{key, err}
	}()

	timer := time.NewTimer(scriptTime)
	defer timer.Stop()
	over := "" // why the run is being stopped
	for {
		select {
		case res := <-done:
			if over != "" && res.err != nil {
				return nil, scriptErr("%s", over)
			}
			return res.key, res.err
		case <-ctx.Done():
			if over == "" {
				over = "the run was stopped after its time limit"
				r.interrupt(over)
				timer.Reset(stopGrace)
			}
			ctx = context.WithoutCancel(ctx)
		case <-timer.C:
			if over == "" {
				if spent, _ := r.hostTime(); time.Since(start)-spent < scriptTime {
					left := scriptTime - (time.Since(start) - spent)
					timer.Reset(max(left, time.Millisecond))
					continue
				}
				over = fmt.Sprintf("the script computed longer than %v", scriptTime)
				r.interrupt(over)
				timer.Reset(stopGrace)
				continue
			}
			// It does not react. In a key operation the HSM is slow, and the
			// script is not to blame; else it sits in a built-in function.
			_, inHost := r.hostTime()
			next := int32(2)
			if !inHost {
				next = 3
				stuckRuns.Add(1)
			}
			if !state.CompareAndSwap(0, next) {
				if !inHost {
					stuckRuns.Add(-1)
				}
				continue // it has just ended
			}
			if inHost {
				return nil, errors.New("the key provider did not answer in time")
			}
			p.stuck.Store(true)
			return nil, scriptErr("%s and did not stop; it is not run again", over)
		}
	}
}

// inTime calls a key provider outside a run and gives up after runTime. The
// call counts as a run until it really ends.
func inTime(ctx context.Context, f func(context.Context) ([]byte, error)) ([]byte, error) {
	if runs.Add(1) > maxRuns {
		runs.Add(-1)
		return nil, errors.New("too many calls are under way; the key provider may not answer")
	}
	ctx, cancel := context.WithTimeout(ctx, runTime)
	defer cancel()
	type result struct {
		b   []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer runs.Add(-1)
		b, err := f(ctx)
		done <- result{b, err}
	}()
	select {
	case r := <-done:
		return r.b, r.err
	case <-ctx.Done():
		select {
		case r := <-done: // at the last moment
			return r.b, r.err
		default:
		}
		return nil, errors.New("the key provider did not answer in time")
	}
}

func (r *run) interrupt(why string) {
	r.stopped.Store(true)
	r.vm.Interrupt(why)
}

// clip makes a message of the script safe to log: one line, bounded.
func clip(s string) string {
	s = strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7F || c == utf8.RuneError || c > 0xFF {
			return ' '
		}
		return c
	}, s)
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	return s
}
