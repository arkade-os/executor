package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/jcs"
)

type Artifact struct {
	ID         string
	Canonical  []byte
	Definition Definition
	Contracts  map[string]string
}

var (
	encodings = []string{"schnorr-64", "raw", "raw-20", "raw-32", "scriptnum"}
	metadata  = []string{
		"formatVersion", "source", "compiler", "updatedAt", "fingerprint", "codeHash",
		"contracts",
	}
)

// Parse parses a compiler artifact, dropping its metadata, and derives its id.
func Parse(doc []byte) (*Artifact, error) {
	v, err := jcs.Decode(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidArtifact, err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: not an object", failure.ErrInvalidArtifact)
	}
	contracts := pins(m["contracts"])
	for _, k := range metadata {
		delete(m, k)
	}
	d, err := ParseDefinition(m)
	if err != nil {
		return nil, err
	}
	b, err := jcs.Canonical(d.Canonical())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", failure.ErrInvalidArtifact, err)
	}
	id := sha256.Sum256(b)
	return &Artifact{
		ID: hex.EncodeToString(id[:]), Canonical: b, Definition: *d, Contracts: contracts,
	}, nil
}

func ParseDefinition(v any) (*Definition, error) {
	m, err := object(
		v, "definition", []string{"contractName", "constructorInputs", "functions"}, "structs",
	)
	if err != nil {
		return nil, err
	}
	d := &Definition{}
	if d.ContractName, err = name(m["contractName"], "contractName"); err != nil {
		return nil, err
	}
	if d.ConstructorInputs, err = parseFields(
		m["constructorInputs"], "constructor input",
	); err != nil {
		return nil, err
	}
	if raw, ok := m["structs"]; ok {
		if d.Structs, err = parseStructs(raw); err != nil {
			return nil, err
		}
	}
	flat, err := d.FlatConstructor()
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, f := range flat {
		if _, dup := names[f.Name]; dup {
			return nil, invalid("duplicate constructor field %q", f.Name)
		}
		if asm.ServiceKey(f.Name) == asm.OperatorExitDelay {
			return nil, invalid("constructor field %q is reserved", f.Name)
		}
		names[f.Name] = f.Type
	}

	list, ok := m["functions"].([]any)
	if !ok || len(list) == 0 {
		return nil, invalid("functions must be a non-empty array")
	}
	functions, structs := map[string]bool{}, structNames(d.Structs)
	for _, e := range list {
		f, err := parseFunction(e, structs)
		if err != nil {
			return nil, err
		}
		if functions[f.Name] {
			return nil, invalid("duplicate function %q", f.Name)
		}
		functions[f.Name] = true
		d.Functions = append(d.Functions, *f)
	}
	for _, f := range d.Functions {
		if f.Arkade != nil {
			if err := d.checkAsm(f.Arkade.Asm, names, true); err != nil {
				return nil, err
			}
		}
		for _, l := range f.Leaves {
			if err := d.checkAsm(l.Asm, names, false); err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}

// covenant inputs reach the VM on the stack and are never placeholders
func (d *Definition) checkAsm(tokens []string, names map[string]string, covenant bool) error {
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "OP_") {
			if _, err := asm.Opcode(tok); err != nil {
				return invalid("%v", err)
			}
			continue
		}
		if asm.DecimalTok.MatchString(tok) {
			if _, err := asm.ParseDecimal(tok); err != nil {
				return invalid("%v", err)
			}
			continue
		}
		if asm.HexTok.MatchString(tok) {
			continue
		}
		if child := asm.ChildProgram.FindStringSubmatch(tok); child != nil {
			if _, field := names[child[1]]; field || !covenant {
				return invalid("unsupported child program %q", tok)
			}
			continue
		}
		p := asm.Placeholder.FindStringSubmatch(tok)
		if p == nil {
			return invalid("unsupported token %q", tok)
		}
		switch ref := asm.ParseReference(p[1]); ref.Kind {
		case asm.ServiceValue:
			if ref.Service == asm.OperatorExitDelay && covenant {
				return invalid("%q outside a leaf", tok)
			}
		case asm.TweakedService:
			if !d.hasCovenant(ref.Function) {
				return invalid("%q names no function with arkade", tok)
			}
		case asm.TweakedField:
			if names[ref.Field] != "pubkey" || !d.hasCovenant(ref.Function) {
				return invalid("bad tweak %q", tok)
			}
		case asm.ConstructorField:
			if _, ok := names[ref.Field]; !ok {
				return invalid("unknown placeholder %q", tok)
			}
		default:
			return invalid("unsupported placeholder %q", tok)
		}
	}
	return nil
}

func structNames(structs []Struct) map[string]bool {
	names := map[string]bool{}
	for n := range builtins {
		names[n] = true
	}
	for _, s := range structs {
		names[s.Name] = true
	}
	return names
}

func parseStructs(v any) ([]Struct, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, invalid("structs is not an array")
	}
	declared := structNames(nil)
	var out []Struct
	for _, e := range list {
		m, err := object(e, "struct", []string{"name", "fields"})
		if err != nil {
			return nil, err
		}
		s := Struct{}
		if s.Name, err = name(m["name"], "struct name"); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(out, func(o Struct) bool { return o.Name == s.Name }) {
			return nil, invalid("duplicate struct %q", s.Name)
		}
		if s.Fields, err = parseFields(m["fields"], "struct field"); err != nil {
			return nil, err
		}
		for _, f := range s.Fields {
			if !validType(f.Type, declared) {
				return nil, invalid("unsupported type %q", f.Type)
			}
		}
		declared[s.Name] = true
		out = append(out, s)
	}
	return out, nil
}

func parseFunction(v any, structs map[string]bool) (*Function, error) {
	m, err := object(v, "function", []string{"name", "leaves"}, "arkade")
	if err != nil {
		return nil, err
	}
	f := &Function{}
	if f.Name, err = name(m["name"], "function name"); err != nil {
		return nil, err
	}
	if raw, ok := m["arkade"]; ok {
		am, err := object(raw, "arkade", []string{"inputs", "asm"})
		if err != nil {
			return nil, err
		}
		c := &Covenant{}
		if c.Inputs, err = parseFields(am["inputs"], "arkade input"); err != nil {
			return nil, err
		}
		for _, in := range c.Inputs {
			if !validType(in.Type, structs) {
				return nil, invalid("unsupported arkade input type %q", in.Type)
			}
		}
		if c.Asm, err = parseAsm(am["asm"]); err != nil {
			return nil, err
		}
		f.Arkade = c
	}
	list, ok := m["leaves"].([]any)
	if !ok || len(list) == 0 {
		return nil, invalid("function %q needs leaves", f.Name)
	}
	leaves := map[string]bool{}
	for _, e := range list {
		l, err := parseLeaf(e)
		if err != nil {
			return nil, err
		}
		if leaves[l.Name] {
			return nil, invalid("duplicate leaf %q", l.Name)
		}
		leaves[l.Name] = true
		f.Leaves = append(f.Leaves, *l)
	}
	return f, nil
}

func parseLeaf(v any) (*Leaf, error) {
	m, err := object(v, "leaf", []string{"name", "asm", "witness"})
	if err != nil {
		return nil, err
	}
	l := &Leaf{}
	if l.Name, err = name(m["name"], "leaf name"); err != nil {
		return nil, err
	}
	if l.Asm, err = parseAsm(m["asm"]); err != nil {
		return nil, err
	}
	ws, ok := m["witness"].([]any)
	if !ok {
		return nil, invalid("witness is not an array")
	}
	items := map[string]bool{}
	for _, w := range ws {
		wm, err := object(w, "witness item", []string{"name", "type", "encoding"}, "injected")
		if err != nil {
			return nil, err
		}
		it := WitnessItem{}
		if it.Name, err = name(wm["name"], "witness name"); err != nil {
			return nil, err
		}
		if it.Type, _ = wm["type"].(string); !slices.Contains(asm.ScalarTypes, it.Type) {
			return nil, invalid("unsupported witness type %v", wm["type"])
		}
		if it.Encoding, _ = wm["encoding"].(string); !slices.Contains(encodings, it.Encoding) {
			return nil, invalid("unsupported witness encoding %v", wm["encoding"])
		}
		if raw, ok := wm["injected"]; ok {
			if it.Injected, ok = raw.(bool); !ok {
				return nil, invalid("injected is not a boolean")
			}
		}
		if items[it.Name] {
			return nil, invalid("duplicate witness item %q", it.Name)
		}
		items[it.Name] = true
		l.Witness = append(l.Witness, it)
	}
	return l, nil
}

func validType(t string, structs map[string]bool) bool {
	if m := ArrayType.FindStringSubmatch(t); m != nil {
		n, _ := strconv.Atoi(m[2])
		return n <= maxArray && slices.Contains(asm.ScalarTypes, m[1])
	}
	return slices.Contains(asm.ScalarTypes, t) || structs[t]
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", failure.ErrInvalidArtifact, fmt.Sprintf(format, args...))
}

func object(v any, what string, required []string, optional ...string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, invalid("%s is not an object", what)
	}
	for _, k := range required {
		if _, ok := m[k]; !ok {
			return nil, invalid("%s misses %q", what, k)
		}
	}
	for k := range m {
		if !slices.Contains(required, k) && !slices.Contains(optional, k) {
			return nil, invalid("%s has unknown field %q", what, k)
		}
	}
	return m, nil
}

func name(v any, what string) (string, error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", invalid("%s must be a non-empty string", what)
	}
	return s, nil
}

func pins(v any) map[string]string {
	m, _ := v.(map[string]any)
	out := map[string]string{}
	for name, pin := range m {
		if s, ok := pin.(string); ok {
			out[name] = s
		}
	}
	return out
}

func parseAsm(v any) ([]string, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, invalid("asm is not an array")
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, invalid("asm holds a non-string")
		}
		out = append(out, s)
	}
	return out, nil
}

func parseFields(v any, what string) ([]Field, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, invalid("%ss is not an array", what)
	}
	out := make([]Field, 0, len(list))
	names := map[string]bool{}
	for _, e := range list {
		m, err := object(e, what, []string{"name", "type"})
		if err != nil {
			return nil, err
		}
		n, err := name(m["name"], what+" name")
		if err != nil {
			return nil, err
		}
		t, err := name(m["type"], what+" type")
		if err != nil {
			return nil, err
		}
		if names[n] {
			return nil, invalid("duplicate %s %q", what, n)
		}
		names[n] = true
		out = append(out, Field{n, t})
	}
	return out, nil
}
