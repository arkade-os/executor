package schema

import (
	"encoding/json"
	"fmt"

	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/jcs"
)

// Normalize drops what equals its default, so documents differing only in spelling share an id.
// Empty collections and an inline definition are already canonical through the field tags.
func (t *Template) Normalize() {
	def := "offchain"
	if t.Type == "onchain" {
		def = "onchain"
	}
	for i := range t.Inputs {
		if t.Inputs[i].Type == def {
			t.Inputs[i].Type = ""
		}
	}
	for i := range t.Outputs {
		if t.Outputs[i].Type == def {
			t.Outputs[i].Type = ""
		}
	}
	if t.Packets != nil && t.Packets.Unmatched == "drop" {
		t.Packets.Unmatched = ""
	}
	if d := t.Delegation; d != nil {
		for n, tr := range d.Trigger {
			if tr.Decode == "tlv" {
				tr.Decode = ""
				d.Trigger[n] = tr
			}
		}
		for n, s := range d.Schedule {
			if s.Immediate != nil {
				delete(d.Schedule, n)
			}
		}
		if len(d.Schedule) == 0 && len(d.Sealed) == 0 && len(d.Trigger) == 0 {
			t.Delegation = nil
		}
	}
}

func (t *Template) SpendCanonical() ([]byte, error) {
	spend := *t
	spend.Delegation = nil
	return spend.Canonical()
}

// Canonical is the RFC 8785 serialization of the document; its hash is the template id.
func (t *Template) Canonical() ([]byte, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	v, err := jcs.Decode(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	b, err = jcs.Canonical(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidTemplate, err)
	}
	return b, nil
}

func (b Binding) MarshalJSON() ([]byte, error) {
	switch {
	case b.Int != nil:
		return json.Marshal(*b.Int)
	case b.Bool != nil:
		return json.Marshal(*b.Bool)
	case b.Str != nil:
		return json.Marshal(*b.Str)
	case b.Program != nil:
		return json.Marshal(map[string]string{"program": *b.Program})
	}
	return nil, fmt.Errorf("empty binding")
}

func (iv IntOrVar) MarshalJSON() ([]byte, error) {
	if iv.Int != nil {
		return json.Marshal(*iv.Int)
	}
	return json.Marshal("<" + iv.Var + ">")
}

func (l Locking) MarshalJSON() ([]byte, error) {
	switch {
	case l.Script != nil:
		return json.Marshal(*l.Script.Str)
	case l.Contract != nil:
		return json.Marshal(map[string]*Construction{"contract": l.Contract})
	}
	return json.Marshal(map[string]string{"from": l.From})
}

func (v Value) MarshalJSON() ([]byte, error) {
	if v.List {
		return json.Marshal(v.Draws)
	}
	return json.Marshal(v.Draws[0])
}

func (s Sealed) MarshalJSON() ([]byte, error) {
	if s.Scheme == "" {
		return json.Marshal(s.Name)
	}
	return json.Marshal(map[string]string{"name": s.Name, "scheme": s.Scheme})
}

func (c Control) MarshalJSON() ([]byte, error) {
	if c.Issue != "" {
		return json.Marshal(map[string]string{"issue": c.Issue})
	}
	return json.Marshal(c.Asset)
}

func (r DefinitionRef) MarshalJSON() ([]byte, error) {
	if r.Def == nil {
		return json.Marshal(map[string]string{"artifact": r.Artifact})
	}
	return json.Marshal(r.Def.Canonical())
}
