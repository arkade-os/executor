package v1

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/contract"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/arkade-os/executor/pkg/template/packets"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
)

var serviceKeys = map[string]func(model.TriggerKeys) *btcec.PublicKey{
	asm.SealingKey:  func(k model.TriggerKeys) *btcec.PublicKey { return k.Sealing },
	asm.OperatorKey: func(k model.TriggerKeys) *btcec.PublicKey { return k.Operator },
	asm.EmulatorKey: func(k model.TriggerKeys) *btcec.PublicKey { return k.Emulator },
}

type valueOf func(name string) (asm.Value, bool, error)

// Match returns a capture per output of tx that may be the input's coin, with the variables the
// rule captures in hex; the caller checks that the template locks it. given holds the variables
// given at stream registration; decrypt opens a sealed variable that a requirement reads, which
// stands for its plaintext. A requirement naming a variable another rule captures is not checked
// here: it holds only once a group is complete.
func (tr *Trigger) Match(
	tx *psbt.Packet, keys model.TriggerKeys, given map[string][]byte,
	decrypt func([]byte) ([]byte, error),
) ([]model.Capture, error) {
	body, ok := packets.Find(tx.UnsignedTx, tr.packet)
	if !ok {
		return nil, fmt.Errorf("%w: no packet %d", failure.ErrNoMatch, tr.packet)
	}
	if !tr.records {
		fields := map[string][]byte{"raw": body}
		if !tr.raw {
			var err error
			if fields, err = decodeTLV(body); err != nil {
				return nil, fmt.Errorf("%w: %v", failure.ErrNoMatch, err)
			}
		}
		return tr.match(tx, fields, keys, given, decrypt)
	}
	records, err := decodeRecords(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrNoMatch, err)
	}
	var out []model.Capture
	err = fmt.Errorf("%w: no record", failure.ErrNoMatch)
	for _, fields := range records {
		c, e := tr.match(tx, fields, keys, given, decrypt)
		if e != nil {
			err = e
			continue
		}
		out = append(out, c...)
	}
	if len(out) == 0 {
		return nil, err
	}
	return out, nil
}

func (tr *Trigger) match(
	tx *psbt.Packet, fields map[string][]byte, keys model.TriggerKeys, given map[string][]byte,
	decrypt func([]byte) ([]byte, error),
) ([]model.Capture, error) {
	vars := map[string][]byte{}
	var tree string
	for _, c := range tr.captures {
		if c.source == outputTaptree {
			tree = c.variable
			continue
		}
		got, err := tr.captured(c, fields)
		if err == nil {
			err = asm.CanonicalBytes(c.typ, got)
			if tr.tmpl.sealed[c.variable] {
				err = nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", failure.ErrNoMatch, c.variable, err)
		}
		vars[c.variable] = got
	}
	known := map[string][]byte{}
	maps.Copy(known, given)
	maps.Copy(known, vars)
	value := func(name string) (asm.Value, bool, error) {
		raw, ok := known[name]
		if !ok {
			return asm.Value{}, false, nil
		}
		if tr.tmpl.sealed[name] {
			if decrypt == nil {
				return asm.Value{}, false, errors.New("no decryption for a sealed variable")
			}
			p, err := decrypt(raw)
			if err != nil {
				return asm.Value{}, false, fmt.Errorf("sealed %q: %v", name, err)
			}
			raw = p
		}
		return asm.Value{Type: tr.tmpl.variables[name], Raw: raw}, true, nil
	}
	for _, r := range tr.require {
		if err := r.check(tr, fields, keys, value); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", failure.ErrNoMatch, r.source, err)
		}
	}
	var group string
	if tr.group != "" {
		g, ok := fields[tr.group]
		if !ok {
			return nil, fmt.Errorf("%w: no %s", failure.ErrNoMatch, tr.group)
		}
		group = hex.EncodeToString(g)
	}
	var out []model.Capture
	for i, o := range tx.UnsignedTx.TxOut {
		if o.Value < tr.minValue {
			continue
		}
		v := map[string]string{}
		for n, raw := range vars {
			v[n] = hex.EncodeToString(raw)
		}
		if tree != "" {
			if i >= len(tx.Outputs) {
				continue
			}
			raw := tx.Outputs[i].TaprootTapTree
			if len(raw) == 0 {
				continue
			}
			if s, err := contract.TaptreeScript(raw); err != nil || !bytes.Equal(s, o.PkScript) {
				continue
			}
			v[tree] = hex.EncodeToString(raw)
		}
		if k := slices.IndexFunc(out, func(c model.Capture) bool {
			return tr.all && bytes.Equal(tx.UnsignedTx.TxOut[c.Output].PkScript, o.PkScript)
		}); k >= 0 {
			out[k].Outputs = append(out[k].Outputs, i)
			continue
		}
		out = append(out, model.Capture{Output: i, Outputs: []int{i}, Group: group, Variables: v})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no candidate output", failure.ErrNoMatch)
	}
	return out, nil
}

func (tr *Trigger) captured(c captureRule, fields map[string][]byte) ([]byte, error) {
	if c.expr == nil {
		got, ok := fields[c.source]
		if !ok {
			return nil, fmt.Errorf("no %s", c.source)
		}
		return got, nil
	}
	return evalFree(c.expr, func(n string) (asm.Value, error) {
		if raw, ok := fields[n]; ok {
			return asm.Value{Type: "bytes", Raw: raw}, nil
		}
		return asm.Value{}, fmt.Errorf("no %s", n)
	})
}

func (r requirement) check(
	tr *Trigger, fields map[string][]byte, keys model.TriggerKeys, value valueOf,
) error {
	got, present := fields[r.source]
	if !present {
		return errors.New("absent")
	}
	var want []byte
	switch {
	case r.key != "":
		pk := serviceKeys[r.key](keys)
		if pk == nil {
			return fmt.Errorf("no %s", r.key)
		}
		want = pk.SerializeCompressed()
	case r.lit != nil:
		want = r.lit
	case r.variable != "":
		v, ok, err := value(r.variable)
		if err != nil || !ok {
			return err
		}
		want = v.Raw
	default:
		vals := map[string]asm.Value{}
		for _, tok := range r.expr {
			if !strings.HasPrefix(tok, "<") {
				continue
			}
			if n := tok[1 : len(tok)-1]; tr.isSource(n) {
				raw, ok := fields[n]
				if !ok {
					return fmt.Errorf("no %s", n)
				}
				vals[n] = asm.Value{Type: "bytes", Raw: raw}
				continue
			}
			v, ok, err := value(tokenName(tok))
			if err != nil || !ok {
				return err
			}
			vals[tokenName(tok)] = v
		}
		res, err := evalFree(r.expr, func(n string) (asm.Value, error) { return vals[n], nil })
		if err != nil {
			return err
		}
		want, got = []byte{1}, res
	}
	if !bytes.Equal(want, got) {
		return errors.New("differs")
	}
	return nil
}

func evalFree(tokens []string, lookup asm.Lookup) ([]byte, error) {
	d := newDraft(model.Virtual, []*model.Source{{}})
	d.contextFree = true
	return d.eval(tokens, 0, lookup)
}

func decodeRecords(body []byte) ([]map[string][]byte, error) {
	var out []map[string][]byte
	for len(body) > 0 {
		if len(body) < 2 {
			return nil, errors.New("truncated record length")
		}
		n := int(binary.BigEndian.Uint16(body[:2]))
		if len(body) < 2+n {
			return nil, fmt.Errorf("record wants %d bytes, %d left", n, len(body)-2)
		}
		fields, err := decodeTLV(body[2 : 2+n])
		if err != nil {
			return nil, err
		}
		out = append(out, fields)
		body = body[2+n:]
	}
	return out, nil
}

func decodeTLV(body []byte) (map[string][]byte, error) {
	out := map[string][]byte{}
	for len(body) > 0 {
		if len(body) < 3 {
			return nil, errors.New("truncated record header")
		}
		n := int(binary.BigEndian.Uint16(body[1:3]))
		if len(body) < 3+n {
			return nil, fmt.Errorf("record %d wants %d bytes, %d left", body[0], n, len(body)-3)
		}
		out["tlv:"+strconv.Itoa(int(body[0]))] = body[3 : 3+n]
		body = body[3+n:]
	}
	return out, nil
}
