package v1

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/contract"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/arkade-os/executor/pkg/template/internal/version/v1/schema"
	"github.com/btcsuite/btcd/psbt/v2"
)

type input struct {
	function         *artifact.Function
	leaf             *artifact.Leaf
	name             string
	onchain          bool
	leadSeconds      intValue
	minConfirmations int
	contract         construction
	arguments        []argument
	witness          map[string]byteTemplate
	sequence         *intValue
	// arkd accepts a leaf naming its key tweaked by a covenant only when the emulator packet runs
	// that covenant or the input reveals its hash
	unspentCovenants []string
}

type argument struct {
	field artifact.Field
	value byteTemplate
}

func (c *compiler) input(s *schema.Input) error {
	if slices.ContainsFunc(c.t.inputs, func(o input) bool { return o.name == s.Name }) {
		return bad("duplicate input %q", s.Name)
	}
	in := input{name: s.Name}
	var err error
	if in.onchain, err = c.slotType(s.Type); err != nil {
		return err
	}
	ct, err := c.construction(&s.Contract)
	if err != nil {
		return err
	}
	in.contract = *ct
	if err := c.spend(&in, &s.Spend); err != nil {
		return err
	}
	c.t.inputs = append(c.t.inputs, in)
	return nil
}

func (c *compiler) spend(in *input, s *schema.Spend) error {
	f := in.contract.def.FindFunction(s.Function)
	if f == nil {
		return bad("unknown function %q", s.Function)
	}
	l := f.FindLeaf(s.Leaf)
	if l == nil {
		return bad("unknown leaf %q", s.Leaf)
	}
	if slices.ContainsFunc(l.Asm, isCLTV) && c.t.typ == model.Proof && in.onchain {
		return fmt.Errorf(
			"%w: leaf %q needs a locktime, which arkd's commitment transaction does not set",
			failure.ErrUnsupported, l.Name,
		)
	}
	in.function, in.leaf = f, l
	in.unspentCovenants = unspentCovenants(in.contract.def, f.Name)
	if n := len(in.unspentCovenants); n > maxArkadeTweaks {
		return fmt.Errorf(
			"%w: %d covenants tweak arkd's key besides %q, a spend reveals at most %d",
			failure.ErrUnsupported, n, f.Name, maxArkadeTweaks,
		)
	}
	var want []artifact.Field
	if f.Arkade != nil {
		var err error
		if want, err = in.contract.def.Flatten(f.Arkade.Inputs); err != nil {
			return err
		}
	}
	if len(s.Arguments) != len(want) {
		return bad("function %q takes %d arguments, got %d", f.Name, len(want), len(s.Arguments))
	}
	for i, a := range s.Arguments {
		b, err := c.bind(a, want[i].Type)
		if err != nil {
			return err
		}
		in.arguments = append(in.arguments, argument{field: want[i], value: b})
	}
	in.witness = map[string]byteTemplate{}
	for _, w := range l.Witness {
		if w.Type == "signature" {
			if !w.Injected {
				return bad("leaf %q needs signature %q, which nobody injects", l.Name, w.Name)
			}
			continue
		}
		raw, ok := s.Witness[w.Name]
		if !ok {
			return bad("witness item %q is not bound", w.Name)
		}
		var err error
		if in.witness[w.Name], err = c.bind(raw, w.Type); err != nil {
			return err
		}
	}
	if len(s.Witness) != len(in.witness) {
		return bad("spend binds witness items that are signatures or absent from leaf %q", l.Name)
	}
	return nil
}

func (in input) proof(ct *contract.Contract) *psbt.TaprootTapLeafScript {
	return ct.Proofs[[2]string{in.function.Name, in.leaf.Name}]
}

func checkSourceScript(in input, s *model.Source, ct *contract.Contract) error {
	if !bytes.Equal(pkScript(s), ct.PkScript) {
		return fmt.Errorf(
			"%w: input %q: source script differs from the contract", failure.ErrIneligible, in.name,
		)
	}
	return nil
}
