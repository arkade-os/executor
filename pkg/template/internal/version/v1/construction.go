package v1

import (
	"errors"
	"fmt"

	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/contract"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/version/v1/schema"
)

type construction struct {
	def     *artifact.Definition
	args    map[string]byteTemplate
	taptree string
}

func (c *compiler) construction(s *schema.Construction) (*construction, error) {
	def, err := c.definition(s.Definition)
	if err != nil {
		return nil, err
	}
	c.t.requiredKeys |= keysRequired(def)
	flat, err := def.Arguments()
	if err != nil {
		return nil, err
	}
	ct := &construction{def: def, args: map[string]byteTemplate{}}
	if s.Taptree != "" {
		name := s.Taptree[1 : len(s.Taptree)-1]
		if c.t.variables[name] != "bytes" {
			return nil, bad("taptree must name a bytes variable, got %q", s.Taptree)
		}
		ct.taptree = name
	}
	for _, f := range flat {
		raw, ok := s.Arguments[f.Name]
		if !ok {
			return nil, bad("missing argument %q", f.Name)
		}
		if raw.Program != nil {
			if f.Type != "bytes32" {
				return nil, bad("output program %q cannot fill a %s field", *raw.Program, f.Type)
			}
			ct.args[f.Name] = byteTemplate{{program: *raw.Program}}
			continue
		}
		if ct.args[f.Name], err = c.scriptBind(raw, f.Type); err != nil {
			return nil, err
		}
	}
	if len(s.Arguments) != len(flat) {
		return nil, bad("contract %q has arguments outside its constructor", def.ContractName)
	}
	return ct, nil
}

func (c *compiler) definition(ref schema.DefinitionRef) (*artifact.Definition, error) {
	if d := ref.Def; d != nil {
		return d, nil
	}
	id := ref.Artifact
	if def, ok := c.definitions[id]; ok {
		return def, nil
	}
	a := c.artifacts[id]
	if a == nil {
		return nil, bad("artifact %s not provided", id)
	}
	if a.Version() != artifact.Version1 {
		return nil, fmt.Errorf("%w: artifact profile %q", failure.ErrUnsupported, a.Version())
	}
	if a.ID() != id {
		return nil, bad("artifact %s resolves to a document with id %s", id, a.ID())
	}
	def := a.Definition()
	c.definitions[id] = &def
	c.t.artifacts = append(c.t.artifacts, id)
	return &def, nil
}

func (i *Instance) contractOf(
	c *construction, d *draft, slot int, watch bool,
) (*contract.Contract, error) {
	flat, err := c.def.Arguments()
	if err != nil {
		return nil, err
	}
	args := map[string]asm.Value{}
	for _, f := range flat {
		raw, err := i.resolve(c.args[f.Name], d, slot)
		if err == nil {
			if err = asm.CanonicalBytes(f.Type, raw); err != nil {
				sentinel := failure.ErrIneligible
				if watch {
					sentinel = failure.ErrInvalidVariables
				}
				err = fmt.Errorf("%w: %v", sentinel, err)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("argument %q: %w", f.Name, err)
		}
		args[f.Name] = asm.Value{Type: f.Type, Raw: raw}
	}
	var taptree []byte
	if c.taptree != "" {
		taptree = append([]byte{}, i.vars[c.taptree]...)
	}
	ct, err := contract.Build(c.def, args, i.keys, taptree)
	return ct, contractErr(err)
}

func contractErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, contract.ErrNoBatchCosigner):
		return fmt.Errorf("%w: %v", failure.ErrUnsupported, err)
	case errors.Is(err, contract.ErrBadTree):
		return fmt.Errorf("%w: %v", failure.ErrIneligible, err)
	case errors.Is(err, contract.ErrBadLeaf):
		return fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	return err
}
