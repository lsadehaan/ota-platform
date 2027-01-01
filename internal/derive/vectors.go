package derive

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Vector is a test vector: card data, made-up master keys and the key that must come
// out, or a part of the message the script must refuse the card with. The
// keys are stored in clear with the script, so they must be test keys.
type Vector struct {
	Name     string             `json:"name"`
	Identity string             `json:"identity"`
	ICCID    string             `json:"iccid,omitempty"`
	IMSI     string             `json:"imsi,omitempty"`
	EID      string             `json:"eid,omitempty"`
	KVN      int                `json:"kvn"`
	KID      int                `json:"kid"`
	Keys     map[string]TestKey `json:"keys"`
	PSK      string             `json:"psk,omitempty"`
	Error    string             `json:"error,omitempty"`
}

// TestKey is a made-up master key of a vector.
type TestKey struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

// Limits of a version's vectors.
const (
	MaxVectors     = 32
	maxVectorKeys  = 8
	maxVectorField = 128
)

// VectorResult is the outcome of one vector. PSK is what a test key gives.
type VectorResult struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	PSK   string `json:"psk,omitempty"`
	Error string `json:"error,omitempty"`
}

var labelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// CheckLabel checks the form of a master key label.
func CheckLabel(l string) error {
	if !labelRE.MatchString(l) {
		return errors.New("a master key label has 1 to 64 characters of A-Z a-z 0-9 . _ : - and starts with a letter or digit")
	}
	return nil
}

// input checks a vector and returns what the script gets.
func (v *Vector) input() (Input, error) {
	id, err := hex.DecodeString(v.Identity)
	if err != nil || len(id) < 1 || len(id) > 255 {
		return Input{}, errors.New("identity must be 1 to 255 bytes of hex")
	}
	if len(v.ICCID) > maxVectorField || len(v.IMSI) > maxVectorField || len(v.EID) > maxVectorField {
		return Input{}, errors.New("iccid, imsi or eid is too long")
	}
	if v.KVN < 1 || v.KVN > 127 || v.KID < 1 || v.KID > 127 {
		return Input{}, errors.New("kvn and kid must be 1 to 127")
	}
	return Input{Purpose: PurposeSCP81PSK, Identity: id, ICCID: v.ICCID, IMSI: v.IMSI, EID: v.EID, KVN: byte(v.KVN), KID: byte(v.KID)}, nil
}

// open decodes a vector's key. Each use gets a copy of its own.
func (k TestKey) open() (*SoftKey, error) {
	b, err := hex.DecodeString(k.Value)
	if err != nil {
		return nil, errors.New("the value is not hex")
	}
	return NewSoftKey(k.Algorithm, b)
}

// Check checks the form of a vector without running it. needResult: it must
// say what comes out.
func (v *Vector) Check(needResult bool) error {
	if _, err := v.input(); err != nil {
		return err
	}
	if len(v.Keys) == 0 || len(v.Keys) > maxVectorKeys {
		return fmt.Errorf("keys must hold 1 to %d test keys", maxVectorKeys)
	}
	for label, k := range v.Keys {
		if err := CheckLabel(label); err != nil {
			return err
		}
		if _, err := k.open(); err != nil {
			return fmt.Errorf("test key %s: %w", label, err)
		}
	}
	if needResult && (v.PSK == "") == (v.Error == "") {
		return errors.New("give psk (the expected key) or error (a part of the expected message)")
	}
	if b, err := hex.DecodeString(v.PSK); err != nil || v.PSK != "" && (len(b) < minSecret || len(b) > maxOutput) {
		return fmt.Errorf("psk must be %d to %d bytes of hex", minSecret, maxOutput)
	}
	return nil
}

// CheckVectors checks the vectors of a version: at least one with a key.
func CheckVectors(vs []Vector) error {
	if len(vs) == 0 || len(vs) > MaxVectors {
		return fmt.Errorf("a script needs 1 to %d test vectors", MaxVectors)
	}
	good := false
	for i := range vs {
		if err := vs[i].Check(true); err != nil {
			return fmt.Errorf("test vector %d (%s): %w", i+1, clip(vs[i].Name), err)
		}
		good = good || vs[i].PSK != ""
	}
	if !good {
		return errors.New("at least one test vector must have a psk")
	}
	return nil
}

// RunVector runs the script with the vector's own keys and no others.
func (p *Program) RunVector(ctx context.Context, v *Vector) VectorResult {
	res := VectorResult{Name: v.Name}
	in, err := v.input()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	key, err := p.Run(ctx, in, func(_ context.Context, label string) (MasterKey, error) {
		k, ok := v.Keys[label]
		if !ok {
			return nil, scriptErr("master key %q is not in the test vector", clip(label))
		}
		return k.open()
	})
	defer clear(key)
	want, _ := hex.DecodeString(v.PSK)
	switch {
	case err != nil:
		res.Error = err.Error()
		var se *ScriptError
		res.OK = v.Error != "" && errors.As(err, &se) && strings.Contains(se.Msg, v.Error)
	case v.Error != "":
		res.Error = "the script returned a key where it should have refused the card"
	default:
		res.PSK = hex.EncodeToString(key)
		res.OK = v.PSK == "" || subtle.ConstantTimeCompare(key, want) == 1
		if !res.OK {
			res.Error = "the derived key is not the expected one"
		}
	}
	return res
}

// RunVectors runs all; ok tells whether every one passed.
func (p *Program) RunVectors(ctx context.Context, vs []Vector) (results []VectorResult, ok bool) {
	ok = true
	for i := range vs {
		r := p.RunVector(ctx, &vs[i])
		ok = ok && r.OK
		results = append(results, r)
	}
	return results, ok
}

// ParseVectors reads stored vectors.
func ParseVectors(text string) ([]Vector, error) {
	var vs []Vector
	if err := json.Unmarshal([]byte(text), &vs); err != nil {
		return nil, fmt.Errorf("derive: stored test vectors: %w", err)
	}
	return vs, nil
}
