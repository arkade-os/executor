// Package v1 implements the historical artifact definition and canonical identity.
package v1

import (
	"regexp"
	"slices"
	"strconv"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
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

const (
	maxArray = 1024
	// bounds the flattened constructor and the walk that builds it
	maxConstructor      = 1024
	maxConstructorBytes = 1 << 20
)

var (
	builtins = map[string][]Field{
		"AssetId":      {{"txid", "bytes32"}, {"gidx", "int"}},
		"Outpoint":     {{"txid", "bytes32"}, {"vout", "int"}},
		"ECPoint":      {{"x", "int"}, {"y", "int"}},
		"ScriptPubKey": {{"program", "bytes"}, {"version", "int"}},
	}

	// ArrayType matches a bounded array type such as bytes32[4].
	ArrayType = regexp.MustCompile(`^([a-z0-9]+)\[([1-9][0-9]*)\]$`)
)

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

// hasCovenant reports whether function fn exists and runs a covenant.
func (d *Definition) hasCovenant(fn string) bool {
	return slices.ContainsFunc(
		d.Functions, func(f Function) bool { return f.Name == fn && f.Arkade != nil },
	)
}
