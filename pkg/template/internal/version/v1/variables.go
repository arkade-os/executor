package v1

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/version/v1/schema"
	"github.com/btcsuite/btcd/txscript/v2"
)

const onchainHTLCV2ID = "e3fd7b06a1e4e71b75bdb4a04a3a22895d96ec1234fc2921d3228df6bf7cfd01"

type intValue struct {
	literal  int64
	variable string
}

func (c *compiler) declarations() error {
	maps.Copy(c.t.variables, c.doc.Variables)
	if d := c.doc.Delegation; d != nil {
		for _, x := range d.Sealed {
			if _, ok := c.t.variables[x.Name]; !ok {
				return bad("sealed %q is not a declared variable", x.Name)
			}
			c.t.sealed[x.Name] = true
		}
	}
	return nil
}

func (c *compiler) intValue(v schema.IntOrVar) (intValue, error) {
	if v.Int != nil {
		return intValue{literal: *v.Int}, nil
	}
	if c.t.variables[v.Var] != "int" {
		return intValue{}, bad("%q is not an int variable", "<"+v.Var+">")
	}
	return intValue{variable: v.Var}, nil
}

func (t *Template) open(
	vars map[string][]byte, decrypt func([]byte) ([]byte, error),
) (map[string][]byte, error) {
	if decrypt == nil || len(t.sealed) == 0 {
		return vars, nil
	}
	out := maps.Clone(vars)
	for _, n := range slices.Sorted(maps.Keys(t.sealed)) {
		ct, ok := vars[n]
		if !ok {
			continue
		}
		p, err := decrypt(ct)
		if err == nil {
			err = asm.CanonicalBytes(t.variables[n], p)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: sealed %q: %v", failure.ErrIneligible, n, err)
		}
		out[n] = p
	}
	return out, nil
}

func (t *Template) validateVariables(vars map[string][]byte, skipSealed bool) error {
	if len(vars) != len(t.variables) {
		return fmt.Errorf(
			"%w: %d values for %d variables", failure.ErrInvalidVariables, len(vars),
			len(t.variables),
		)
	}
	for _, n := range slices.Sorted(maps.Keys(t.variables)) {
		typ := t.variables[n]
		v, ok := vars[n]
		if !ok {
			return fmt.Errorf("%w: missing %q", failure.ErrInvalidVariables, n)
		}
		if t.isTaptree(n) || skipSealed && t.sealed[n] {
			continue
		}
		if err := asm.CanonicalBytes(typ, v); err != nil {
			return fmt.Errorf("%w: variable %q: %v", failure.ErrInvalidVariables, n, err)
		}
	}
	if t.ID() == onchainHTLCV2ID && !matchesHTLCReceiver(vars) {
		return fmt.Errorf("%w: HTLC receiver script mismatch", failure.ErrInvalidVariables)
	}
	return t.checkRanges(vars, skipSealed)
}

func matchesHTLCReceiver(vars map[string][]byte) bool {
	script, program := vars["receiver_script"], vars["receiver_program"]
	version, err := asm.ParseScriptNum(vars["receiver_version"])
	if err != nil {
		return false
	}
	switch version {
	case -1:
		if !txscript.IsPayToPubKeyHash(script) && !txscript.IsPayToScriptHash(script) {
			return false
		}
		hash := sha256.Sum256(script)
		return bytes.Equal(hash[:], program)
	case 0:
		wpkh := txscript.IsPayToWitnessPubKeyHash(script)
		wsh := txscript.IsPayToWitnessScriptHash(script)
		return (wpkh || wsh) && bytes.Equal(script[2:], program)
	case 1:
		return txscript.IsPayToTaproot(script) && bytes.Equal(script[2:], program)
	default:
		return false
	}
}

func (t *Template) checkRanges(vars map[string][]byte, skipSealed bool) error {
	check := func(v intValue, lo, hi int64) error {
		name := v.variable
		if name == "" || skipSealed && t.sealed[name] {
			return nil
		}
		if n, err := asm.ParseScriptNum(vars[name]); err != nil || n < lo || n > hi {
			return fmt.Errorf("%w: %q must be in %d..%d", failure.ErrInvalidVariables, name, lo, hi)
		}
		return nil
	}
	for _, in := range t.inputs {
		if err := check(in.leadSeconds, 1, math.MaxUint32); err != nil {
			return err
		}
	}
	locks := []*intValue{t.locktime}
	for _, in := range t.inputs {
		locks = append(locks, in.sequence)
	}
	for _, l := range locks {
		if l != nil {
			if err := check(*l, 0, math.MaxUint32); err != nil {
				return err
			}
		}
	}
	if t.fee != nil {
		var minFee int64
		if t.fee.exact {
			minFee = 1
		}
		return check(t.fee.max, minFee, asm.MaxScriptNum)
	}
	return nil
}

func (i *Instance) intValue(v intValue) int64 {
	if v.variable == "" {
		return v.literal
	}
	n, _ := asm.ParseScriptNum(i.vars[v.variable])
	return n
}
