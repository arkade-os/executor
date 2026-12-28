package v1

import (
	"fmt"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
)

func (i *Instance) resolve(b byteTemplate, d *draft, slot int) ([]byte, error) {
	out := []byte{}
	for _, p := range b {
		switch {
		case p.name != "":
			v, err := i.lookup(p.name)
			if err != nil {
				return nil, err
			}
			out = append(out, v.Raw...)
		case p.program != "":
			o := i.tmpl.outputs[i.tmpl.output(p.program)]
			ct, err := i.contractOf(o.locking.contract, d, o.from, false)
			if err != nil {
				return nil, fmt.Errorf("output %q: %w", o.name, err)
			}
			out = append(out, ct.PkScript[2:]...)
		case p.expr != nil:
			r, err := d.eval(p.expr, d.index(slot), i.lookup)
			if err != nil {
				return nil, err
			}
			out = append(out, r...)
		default:
			out = append(out, p.hex...)
		}
	}
	return out, nil
}

func (i *Instance) lookup(n string) (asm.Value, error) {
	typ, ok := i.tmpl.variables[n]
	if !ok {
		return asm.Value{}, fmt.Errorf("%w: unknown name %q", failure.ErrInvalidTemplate, n)
	}
	return asm.Value{Type: typ, Raw: i.vars[n]}, nil
}
