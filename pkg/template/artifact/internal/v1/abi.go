// Package v1 implements the historical artifact definition and canonical identity.
package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/jcs"
)

// Field is a named, typed value: a constructor input, a struct field or a covenant input.
type Field struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Struct struct {
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`
}

// WitnessItem is a stack item a leaf's spender provides; Injected signatures are added by someone
// else.
type WitnessItem struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Encoding string `json:"encoding"`
	Injected bool   `json:"injected,omitempty"`
}

type Leaf struct {
	Name    string        `json:"name"`
	Witness []WitnessItem `json:"witness"`
	Asm     []string      `json:"asm"`
}

// Covenant is the emulator script a function runs, with its inputs in declaration order.
type Covenant struct {
	Inputs []Field  `json:"inputs"`
	Asm    []string `json:"asm"`
}

// Function is a spending path of a contract: its tapscript leaves and, optionally, a covenant.
type Function struct {
	Name   string    `json:"name"`
	Arkade *Covenant `json:"arkade,omitempty"` // nil for a plain tapscript path
	Leaves []Leaf    `json:"leaves"`
}

// Definition is a contract as a compiler emits it, without metadata.
type Definition struct {
	ContractName      string
	ConstructorInputs []Field
	Structs           []Struct
	Functions         []Function
}

// Artifact is a parsed contract definition and its content id.
type Artifact struct {
	ID         string
	Definition Definition
	Contracts  map[string]string
}

const (
	maxArray = 1024
	// bounds the flattened constructor and the walk that builds it
	maxConstructor      = 1024
	maxConstructorBytes = 1 << 20
)

var (
	encodings = []string{"schnorr-64", "raw", "raw-20", "raw-32", "scriptnum"}
	metadata  = []string{
		"formatVersion", "source", "compiler", "updatedAt", "fingerprint", "codeHash",
		"contracts",
	}
	builtins = map[string][]Field{
		"AssetId":      {{"txid", "bytes32"}, {"gidx", "int"}},
		"Outpoint":     {{"txid", "bytes32"}, {"vout", "int"}},
		"ECPoint":      {{"x", "int"}, {"y", "int"}},
		"ScriptPubKey": {{"program", "bytes"}, {"version", "int"}},
	}

	// ArrayType matches a bounded array type such as bytes32[4].
	ArrayType = regexp.MustCompile(`^([a-z0-9]+)\[([1-9][0-9]*)\]$`)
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
	return &Artifact{ID: hex.EncodeToString(id[:]), Definition: *d, Contracts: contracts}, nil
}

// ParseDefinition parses a decoded definition object.
func ParseDefinition(v any) (*Definition, error) {
	m, err := object(
		failure.ErrInvalidArtifact,
		v,
		"definition",
		[]string{"contractName", "constructorInputs", "functions"},
		"structs",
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
	functions, structs := map[string]bool{}, d.structNames()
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

// Canonical is the form the id commits to: structs always present, arkade and injected only when
// set.
func (d *Definition) Canonical() map[string]any {
	fields := func(fs []Field) []any {
		out := []any{}
		for _, f := range fs {
			out = append(out, map[string]any{"name": f.Name, "type": f.Type})
		}
		return out
	}
	strList := func(ss []string) []any {
		out := []any{}
		for _, s := range ss {
			out = append(out, s)
		}
		return out
	}
	structs := []any{}
	for _, s := range d.Structs {
		structs = append(structs, map[string]any{"name": s.Name, "fields": fields(s.Fields)})
	}
	funcs := []any{}
	for _, f := range d.Functions {
		fm := map[string]any{"name": f.Name}
		if f.Arkade != nil {
			fm["arkade"] = map[string]any{
				"inputs": fields(f.Arkade.Inputs), "asm": strList(f.Arkade.Asm),
			}
		}
		leaves := []any{}
		for _, l := range f.Leaves {
			ws := []any{}
			for _, w := range l.Witness {
				wm := map[string]any{"name": w.Name, "type": w.Type, "encoding": w.Encoding}
				if w.Injected {
					wm["injected"] = true
				}
				ws = append(ws, wm)
			}
			leaves = append(
				leaves, map[string]any{"name": l.Name, "asm": strList(l.Asm), "witness": ws},
			)
		}
		fm["leaves"] = leaves
		funcs = append(funcs, fm)
	}
	return map[string]any{
		"contractName": d.ContractName, "constructorInputs": fields(d.ConstructorInputs),
		"structs":   structs,
		"functions": funcs,
	}
}

// FlatConstructor lists the scalar constructor fields: arrays as name.0, structs as name.field.
func (d *Definition) FlatConstructor() ([]Field, error) { return d.Flatten(d.ConstructorInputs) }

// Arguments lists what an instantiation supplies: the flat constructor, then the witness program
// of each contract a covenant instantiates, a bytes32 named as its placeholder without the outer
// brackets.
func (d *Definition) Arguments() ([]Field, error) {
	out, err := d.FlatConstructor()
	if err != nil {
		return nil, err
	}
	for _, f := range d.Functions {
		if f.Arkade == nil {
			continue
		}
		for _, tok := range f.Arkade.Asm {
			m := asm.ChildProgram.FindStringSubmatch(tok)
			if m != nil && !slices.Contains(out, Field{m[1], "bytes32"}) {
				out = append(out, Field{m[1], "bytes32"})
			}
		}
	}
	return out, nil
}

// Flatten lists the scalars of fields in place: arrays by index, structs in field order.
func (d *Definition) Flatten(fields []Field) ([]Field, error) {
	var out []Field
	steps, size := 0, 0
	var walk func(name, typ string) error
	walk = func(name, typ string) error {
		if steps++; steps > maxConstructor || len(out) >= maxConstructor {
			return invalid("constructor flattens to more than %d fields", maxConstructor)
		}
		elements := 1
		m := ArrayType.FindStringSubmatch(typ)
		if m != nil {
			elements, _ = strconv.Atoi(m[2])
			if elements > maxArray || !slices.Contains(asm.ScalarTypes, m[1]) {
				return invalid("unsupported type %q", typ)
			}
		}
		if len(name) > (maxConstructorBytes-size)/elements {
			return invalid("constructor names flatten to more than %d bytes", maxConstructorBytes)
		}
		size += elements * len(name)
		if slices.Contains(asm.ScalarTypes, typ) {
			out = append(out, Field{name, typ})
			return nil
		}
		if m != nil {
			if len(out)+elements > maxConstructor {
				return invalid("constructor flattens to more than %d fields", maxConstructor)
			}
			for i := range elements {
				out = append(out, Field{name + "." + strconv.Itoa(i), m[1]})
			}
			return nil
		}
		fs, ok := builtins[typ]
		if i := slices.IndexFunc(d.Structs, func(s Struct) bool { return s.Name == typ }); i >= 0 {
			fs, ok = d.Structs[i].Fields, true
		}
		if !ok {
			return invalid("unsupported type %q", typ)
		}
		for _, f := range fs {
			if err := walk(name+"."+f.Name, f.Type); err != nil {
				return err
			}
		}
		return nil
	}
	for _, f := range fields {
		if err := walk(f.Name, f.Type); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (d *Definition) FindFunction(name string) *Function {
	i := slices.IndexFunc(d.Functions, func(f Function) bool { return f.Name == name })
	if i < 0 {
		return nil
	}
	return &d.Functions[i]
}

func (f *Function) FindLeaf(name string) *Leaf {
	i := slices.IndexFunc(f.Leaves, func(l Leaf) bool { return l.Name == name })
	if i < 0 {
		return nil
	}
	return &f.Leaves[i]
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
		parts := strings.Split(p[1], ":")
		switch {
		case asm.ServiceKey(p[1]) == asm.OperatorKey,
			asm.ServiceKey(p[1]) == asm.BatchCosignerKey:
		case asm.ServiceKey(p[1]) == asm.OperatorExitDelay:
			if covenant {
				return invalid("%q outside a leaf", tok)
			}
		case (parts[0] == asm.EmulatorKey || parts[0] == asm.OperatorKey) && len(parts) == 2:
			if !d.hasCovenant(parts[1]) {
				return invalid("%q names no function with arkade", tok)
			}
		case parts[0] == "TWEAK" && len(parts) == 3:
			if names[parts[1]] != "pubkey" || !d.hasCovenant(parts[2]) {
				return invalid("bad tweak %q", tok)
			}
		case len(parts) == 1:
			if _, ok := names[p[1]]; !ok {
				return invalid("unknown placeholder %q", tok)
			}
		default:
			return invalid("unsupported placeholder %q", tok)
		}
	}
	return nil
}

func (d *Definition) structNames() map[string]bool {
	names := map[string]bool{}
	for n := range builtins {
		names[n] = true
	}
	for _, s := range d.Structs {
		names[s.Name] = true
	}
	return names
}

// hasCovenant reports whether function fn exists and runs a covenant.
func (d *Definition) hasCovenant(fn string) bool {
	return slices.ContainsFunc(
		d.Functions, func(f Function) bool { return f.Name == fn && f.Arkade != nil },
	)
}

// a field can only use a struct declared before it
func parseStructs(v any) ([]Struct, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, invalid("structs is not an array")
	}
	declared := map[string]bool{}
	for n := range builtins {
		declared[n] = true
	}
	var out []Struct
	for _, e := range list {
		m, err := object(failure.ErrInvalidArtifact, e, "struct", []string{"name", "fields"})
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
	m, err := object(
		failure.ErrInvalidArtifact,
		v,
		"function",
		[]string{"name", "leaves"},
		"arkade",
	)
	if err != nil {
		return nil, err
	}
	f := &Function{}
	if f.Name, err = name(m["name"], "function name"); err != nil {
		return nil, err
	}
	if raw, ok := m["arkade"]; ok {
		am, err := object(failure.ErrInvalidArtifact, raw, "arkade", []string{"inputs", "asm"})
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
		if c.Asm, err = strs(am["asm"], "asm"); err != nil {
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
	m, err := object(failure.ErrInvalidArtifact, v, "leaf", []string{"name", "asm", "witness"})
	if err != nil {
		return nil, err
	}
	l := &Leaf{}
	if l.Name, err = name(m["name"], "leaf name"); err != nil {
		return nil, err
	}
	if l.Asm, err = strs(m["asm"], "asm"); err != nil {
		return nil, err
	}
	ws, ok := m["witness"].([]any)
	if !ok {
		return nil, invalid("witness is not an array")
	}
	items := map[string]bool{}
	for _, w := range ws {
		wm, err := object(
			failure.ErrInvalidArtifact,
			w,
			"witness item",
			[]string{"name", "type", "encoding"},
			"injected",
		)
		if err != nil {
			return nil, err
		}
		it := WitnessItem{}
		if it.Name, err = name(wm["name"], "witness name"); err != nil {
			return nil, err
		}
		if it.Type, _ = wm["type"].(string); it.Type != "signature" &&
			!slices.Contains(asm.ScalarTypes, it.Type) {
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

// validType reports whether t is a scalar, a bounded array of scalars or a declared struct.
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

func object(
	sentinel error, v any, what string, required []string, optional ...string,
) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not an object", sentinel, what)
	}
	for _, k := range required {
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("%w: %s misses %q", sentinel, what, k)
		}
	}
	for k := range m {
		if !slices.Contains(required, k) && !slices.Contains(optional, k) {
			return nil, fmt.Errorf("%w: %s has unknown field %q", sentinel, what, k)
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

func strs(v any, what string) ([]string, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, invalid("%s is not an array", what)
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, invalid("%s holds a non-string", what)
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
		m, err := object(failure.ErrInvalidArtifact, e, what, []string{"name", "type"})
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
