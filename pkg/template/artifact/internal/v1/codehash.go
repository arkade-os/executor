package v1

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
)

// hashedDefinition serializes as the compiler's ContractJson: same field order, same omitted
// fields.
type hashedDefinition struct {
	FormatVersion     int        `json:"formatVersion"`
	ContractName      string     `json:"contractName"`
	Structs           []Struct   `json:"structs,omitempty"`
	ConstructorInputs []Field    `json:"constructorInputs"`
	Functions         []Function `json:"functions"`
}

type renamer struct {
	structs []Struct
	types   map[string]string
	paths   map[string]string
	groups  map[string]string
	pins    map[string]string
}

const hashedFormatVersion = 1

var (
	identifier  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	codeHashPin = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	literal     = regexp.MustCompile(`^[!-;=?-~]*$`)
	serviceKeys = []string{
		asm.OperatorKey, asm.BatchCosignerKey, asm.SealingKey, asm.EmulatorKey,
		asm.OperatorExitDelay,
	}
)

// CodeHash is the compiler's name-free codeHash of d: the SHA-256 of a copy of d whose identifiers
// are renamed by position, in which each child contract is named by its codeHash in contracts. It
// follows https://github.com/arkade-os/compiler/blob/v0.2.0/docs/artifact.md#verifying-artifacts,
// extended to the placeholders the compiler no longer emits: a former key name hashes as the key
// it stands for and `<EMULATOR_KEY:f>` keeps its key. It fails on a definition whose renaming
// would not be one-to-one.
func CodeHash(d Definition, contracts map[string]string) (string, error) {
	if err := d.checkHashedNames(); err != nil {
		return "", err
	}
	r, err := d.newRenamer(contracts)
	if err != nil {
		return "", err
	}
	h, err := r.definition(d)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(h); err != nil {
		return "", invalid("%v", err)
	}
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (d *Definition) checkHashedNames() error {
	for _, f := range d.ConstructorInputs {
		if !identifier.MatchString(f.Name) || asm.ServiceKey(f.Name) != f.Name ||
			slices.Contains(serviceKeys, f.Name) {
			return invalid("constructor input %q cannot be renamed", f.Name)
		}
	}
	for _, s := range d.Structs {
		if _, builtin := builtins[s.Name]; builtin || !identifier.MatchString(s.Name) ||
			slices.Contains(asm.ScalarTypes, s.Name) {
			return invalid("struct %q cannot be renamed", s.Name)
		}
		for _, f := range s.Fields {
			if !identifier.MatchString(f.Name) {
				return invalid("struct field %q cannot be renamed", f.Name)
			}
		}
	}
	for _, f := range d.Functions {
		if !identifier.MatchString(f.Name) {
			return invalid("function %q cannot be renamed", f.Name)
		}
	}
	return nil
}

// usedStructs follows the compiler, which names a struct by its position in this list: the structs
// the constructor, covenant inputs and witness items use, each after the structs its fields use,
// in order of first use.
func (d *Definition) usedStructs() []Struct {
	var used []Struct
	var visit func(typ string)
	visit = func(typ string) {
		i := slices.IndexFunc(d.Structs, func(s Struct) bool { return s.Name == typ })
		if i < 0 || slices.ContainsFunc(used, func(s Struct) bool { return s.Name == typ }) {
			return
		}
		for _, f := range d.Structs[i].Fields {
			visit(f.Type)
		}
		used = append(used, d.Structs[i])
	}
	for _, f := range d.ConstructorInputs {
		visit(f.Type)
	}
	for _, f := range d.Functions {
		if f.Arkade != nil {
			for _, in := range f.Arkade.Inputs {
				visit(in.Type)
			}
		}
		for _, l := range f.Leaves {
			for _, w := range l.Witness {
				visit(w.Type)
			}
		}
	}
	return used
}

func (d *Definition) newRenamer(pins map[string]string) (*renamer, error) {
	r := &renamer{
		structs: d.usedStructs(), types: map[string]string{}, paths: map[string]string{},
		groups: map[string]string{}, pins: pins,
	}
	for k, s := range r.structs {
		r.types[s.Name] = position(k)
	}
	renamed := Definition{ConstructorInputs: r.renameFields(d.ConstructorInputs)}
	for _, s := range r.structs {
		renamed.Structs = append(
			renamed.Structs, Struct{Name: r.types[s.Name], Fields: r.renameFields(s.Fields)},
		)
	}
	old, err := d.FlatConstructor()
	if err != nil {
		return nil, err
	}
	flat, err := renamed.FlatConstructor()
	if err != nil {
		return nil, err
	}
	if len(old) != len(flat) {
		return nil, invalid("constructor does not rename one-to-one")
	}
	for i := range old {
		r.paths[old[i].Name] = flat[i].Name
	}
	for g, f := range d.Functions {
		r.groups[f.Name] = position(g)
	}
	return r, nil
}

func (r *renamer) definition(d Definition) (*hashedDefinition, error) {
	h := &hashedDefinition{
		FormatVersion: hashedFormatVersion, ConstructorInputs: r.renameFields(d.ConstructorInputs),
		Functions: make([]Function, 0, len(d.Functions)),
	}
	for _, s := range r.structs {
		h.Structs = append(
			h.Structs, Struct{Name: r.types[s.Name], Fields: r.renameFields(s.Fields)},
		)
	}
	for g, f := range d.Functions {
		hf := Function{Name: position(g), Leaves: make([]Leaf, 0, len(f.Leaves))}
		if f.Arkade != nil {
			tokens, err := r.asm(f.Arkade.Asm)
			if err != nil {
				return nil, err
			}
			hf.Arkade = &Covenant{Inputs: r.renameFields(f.Arkade.Inputs), Asm: tokens}
		}
		for l, leaf := range f.Leaves {
			tokens, err := r.asm(leaf.Asm)
			if err != nil {
				return nil, err
			}
			hl := Leaf{
				Name: position(l), Asm: tokens, Witness: make([]WitnessItem, 0, len(leaf.Witness)),
			}
			for i, w := range leaf.Witness {
				hl.Witness = append(hl.Witness, WitnessItem{
					Name: position(i), Type: r.retype(w.Type), Encoding: w.Encoding,
					Injected: w.Injected,
				})
			}
			hf.Leaves = append(hf.Leaves, hl)
		}
		h.Functions = append(h.Functions, hf)
	}
	return h, nil
}

func (r *renamer) renameFields(fs []Field) []Field {
	out := make([]Field, 0, len(fs))
	for i, f := range fs {
		out = append(out, Field{position(i), r.retype(f.Type)})
	}
	return out
}

func (r *renamer) retype(typ string) string {
	if renamed, ok := r.types[typ]; ok {
		return renamed
	}
	return typ
}

func (r *renamer) asm(tokens []string) ([]string, error) {
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		renamed, err := r.token(tok)
		if err != nil {
			return nil, err
		}
		out = append(out, renamed)
	}
	return out, nil
}

func (r *renamer) token(tok string) (string, error) {
	if child := asm.ChildProgram.FindStringSubmatch(tok); child != nil {
		return r.child(child[1])
	}
	p := asm.Placeholder.FindStringSubmatch(tok)
	if p == nil {
		return tok, nil
	}
	switch key := asm.ServiceKey(p[1]); key {
	case asm.OperatorKey, asm.BatchCosignerKey, asm.OperatorExitDelay:
		return "<" + key + ">", nil
	}
	parts := strings.Split(p[1], ":")
	switch {
	case len(parts) == 2 && (parts[0] == asm.OperatorKey || parts[0] == asm.EmulatorKey):
		if g, ok := r.groups[parts[1]]; ok {
			return "<" + parts[0] + ":" + g + ">", nil
		}
	case len(parts) == 3 && parts[0] == "TWEAK":
		path, isPath := r.paths[parts[1]]
		g, isGroup := r.groups[parts[2]]
		if isPath && isGroup {
			return "<TWEAK:" + path + ":" + g + ">", nil
		}
	case len(parts) == 1:
		if path, ok := r.paths[p[1]]; ok {
			return "<" + path + ">", nil
		}
	}
	return "", invalid("cannot rename %q", tok)
}

func (r *renamer) child(program string) (string, error) {
	name, args, _ := strings.Cut(strings.TrimPrefix(program, "CONTRACT:"), "(")
	pin := r.pins[name]
	if !codeHashPin.MatchString(pin) {
		return "", invalid("contract %q has no valid codeHash in contracts", name)
	}
	var renamed []string
	for arg := range strings.SplitSeq(strings.TrimSuffix(args, ")"), ",") {
		if literal.MatchString(arg) {
			renamed = append(renamed, arg)
			continue
		}
		p := asm.Placeholder.FindStringSubmatch(arg)
		if p == nil {
			return "", invalid("cannot rename argument %q of %q", arg, program)
		}
		path, ok := r.paths[p[1]]
		if !ok {
			return "", invalid("cannot rename argument %q of %q", arg, program)
		}
		renamed = append(renamed, "<"+path+">")
	}
	return "<CONTRACT:" + pin + "(" + strings.Join(renamed, ",") + ")>", nil
}

func position(i int) string { return "$" + strconv.Itoa(i) }
