package v1

import (
	"fmt"
	"math"
	"slices"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/contract"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/arkade-os/executor/pkg/template/internal/version/v1/schema"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	locktimeThreshold = 500_000_000 // nLockTime below is a height, at or above a timestamp
	seqDisabled       = 1 << 31
	seqSeconds        = 1 << 22
	seqMask           = 0xffff
)

// arkd derives the locktime and the sequences of a virtual spend itself.
func (c *compiler) locks() error {
	spec := func(v *schema.IntOrVar, what string) (*intValue, error) {
		if v == nil {
			return nil, nil
		}
		if c.t.typ == model.Virtual || c.t.typ == model.Proof && what == "locktime" {
			return nil, fmt.Errorf("%w: %s in a %s template", failure.ErrUnsupported, what, c.t.typ)
		}
		n, err := c.intValue(*v)
		return &n, err
	}
	var err error
	if c.t.locktime, err = spec(c.doc.Locktime, "locktime"); err != nil {
		return err
	}
	for _, s := range c.doc.Inputs {
		slot, _ := c.inputIndex(s.Name, "sequence")
		if c.t.inputs[slot].sequence, err = spec(s.Sequence, "sequence"); err != nil {
			return err
		}
	}
	return nil
}

// leafLocks reads <x> OP_CHECKLOCKTIMEVERIFY and <x> OP_CHECKSEQUENCEVERIFY from a leaf script,
// keeping the highest of each.
func leafLocks(script []byte) (cltv, csv *uint32) {
	tok := txscript.MakeScriptTokenizer(0, script)
	var prevOp byte
	var prev []byte
	for tok.Next() {
		op := tok.Opcode()
		if op == txscript.OP_CHECKLOCKTIMEVERIFY || op == txscript.OP_CHECKSEQUENCEVERIFY {
			n, ok := pushedNum(prevOp, prev)
			dst := &cltv
			if op == txscript.OP_CHECKSEQUENCEVERIFY {
				dst = &csv
			}
			if ok && (*dst == nil || n > **dst) {
				*dst = &n
			}
		}
		prevOp, prev = op, tok.Data()
	}
	return cltv, csv
}

func pushedNum(op byte, data []byte) (uint32, bool) {
	if op >= txscript.OP_1 && op <= txscript.OP_16 {
		return uint32(op - txscript.OP_1 + 1), true
	}
	n, err := arkade.MakeScriptNum(data, true, 5)
	if err != nil || n < 0 || n > math.MaxUint32 {
		return 0, false
	}
	return uint32(n), true
}

// resolveLocks sets the transaction's nLockTime and every input's nSequence: a stated value, or
// the one the spent leaf asks for.
func (i *Instance) resolveLocks(csvs []*uint32) error {
	t := i.tmpl
	for _, lt := range i.locktimes {
		if lt != nil {
			i.locktime = max(i.locktime, uint32(*lt))
		}
	}
	if t.locktime != nil {
		n := uint32(i.intValue(*t.locktime))
		if n < i.locktime || i.locktime > 0 &&
			(n >= locktimeThreshold) != (i.locktime >= locktimeThreshold) {
			return fmt.Errorf(
				"%w: locktime %d is not accepted by the spent leaves",
				failure.ErrIneligible,
				n,
			)
		}
		i.locktime = n
	}
	for slot, in := range t.inputs {
		seq := uint32(wire.MaxTxInSequenceNum)
		if i.locktime > 0 {
			seq--
		}
		csv := csvs[slot]
		if csv != nil && t.typ != model.Virtual {
			seq = *csv
		}
		if in.sequence != nil {
			seq = uint32(i.intValue(*in.sequence))
			if csv != nil && !acceptsCSV(seq, *csv) {
				return fmt.Errorf(
					"%w: input %q: sequence %d is not accepted by its leaf",
					failure.ErrIneligible,
					in.name,
					seq,
				)
			}
		}
		i.sequences = append(i.sequences, seq)
	}
	return nil
}

// Locktime is the absolute locktime of slot's spend leaf, which arkd compares with its chain tip.
func (i *Instance) Locktime(slot int) (arklib.AbsoluteLocktime, bool) {
	slot = i.firstCoin(slot)
	if lt := i.locktimes[slot]; lt != nil {
		return *lt, true
	}
	return 0, false
}

func (i *Instance) TxLocktime() uint32 { return i.locktime }

func (i *Instance) Sequence(slot int) uint32 {
	slot = i.firstCoin(slot)
	if slot < 0 || slot >= len(i.sequences) {
		return wire.MaxTxInSequenceNum
	}
	return i.sequences[slot]
}

func isCLTV(tok string) bool { return tok == "OP_CHECKLOCKTIMEVERIFY" || tok == "OP_NOP2" }

// The emulator accepts only ark-lib closures on a leaf naming its key, and arkd builds a locktime
// only from a CLTV multisig.
func checkClosure(in input, ct *contract.Contract, typ model.Type) error {
	l := in.leaf
	emulated := slices.ContainsFunc(l.Asm, func(tok string) bool {
		kind := asm.TokenReference(tok).Kind
		return kind == asm.TweakedService || kind == asm.TweakedField
	})
	cltv := typ != model.Onchain && slices.ContainsFunc(l.Asm, isCLTV)
	if !emulated && !cltv {
		return nil
	}
	c, err := script.DecodeClosure(in.proof(ct).Script)
	_, isLock := c.(*script.CLTVMultisigClosure)
	switch {
	case cltv && !isLock:
		return fmt.Errorf(
			"%w: input %q: leaf %q is not a CLTV multisig closure", failure.ErrUnsupported, in.name,
			l.Name,
		)
	case err != nil:
		return fmt.Errorf(
			"%w: input %q: leaf %q is not a closure", failure.ErrUnsupported, in.name, l.Name,
		)
	}
	return nil
}

func sameDomain(lts []*arklib.AbsoluteLocktime) bool {
	var first *arklib.AbsoluteLocktime
	for _, lt := range lts {
		if lt == nil {
			continue
		}
		if first != nil && first.IsSeconds() != lt.IsSeconds() {
			return false
		}
		first = lt
	}
	return true
}

// acceptsCSV reports whether nSequence seq satisfies <req> OP_CHECKSEQUENCEVERIFY (BIP 112).
func acceptsCSV(seq, req uint32) bool {
	if req&seqDisabled != 0 {
		return true
	}
	return seq&seqDisabled == 0 && seq&seqSeconds == req&seqSeconds && seq&seqMask >= req&seqMask
}
