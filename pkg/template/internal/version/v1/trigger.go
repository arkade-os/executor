package v1

import (
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
)

type Trigger struct {
	tmpl     *Template
	input    int
	packet   uint8
	raw      bool // the body is one source, else tlv fields
	records  bool // the body is length-prefixed records of tlv fields, each matched on its own
	minValue int64
	require  []requirement // sorted by source
	captures []captureRule // sorted by variable
	group    string        // a source, "" with a single rule
	all      bool          // all_outputs: candidates sharing a script are one match
	ttl      time.Duration
}

// requirement is what one source must hold; exactly one of key, lit, variable and expr is set.
type requirement struct {
	source   string
	key      string
	lit      []byte
	variable string
	expr     []string
}

type captureRule struct {
	variable, typ string
	source        string   // a source or output:taptree; "" with expr
	expr          []string // over the rule's sources only
}

const outputTaptree = "output:taptree"

func (t *Template) Triggers() []*Trigger { return slices.Clone(t.triggers) }
func (tr *Trigger) Input() int           { return tr.input }
func (tr *Trigger) TTL() time.Duration   { return tr.ttl }

func (tr *Trigger) Captured() []string {
	out := make([]string, len(tr.captures))
	for i, c := range tr.captures {
		out[i] = c.variable
	}
	return out
}

func (c *compiler) triggers() error {
	if c.doc.Delegation == nil || len(c.doc.Delegation.Trigger) == 0 {
		return nil
	}
	rules := c.doc.Delegation.Trigger
	if !c.t.ContextFree() {
		return bad("a trigger template is watched: its contract arguments must be context-free")
	}
	captured := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		for v := range rules[name].Capture {
			if captured[v] {
				return bad("variable %q is captured twice", v)
			}
			captured[v] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		s := rules[name]
		slot, err := c.inputIndex(name, "trigger")
		if err != nil {
			return err
		}
		if c.t.inputs[slot].onchain {
			return bad("trigger of %q: a triggered input is offchain", name)
		}
		tr := &Trigger{
			tmpl: c.t, input: slot, packet: uint8(s.Packet), raw: s.Decode == "raw",
			records: s.Decode == "records", all: s.AllOutputs,
			minValue: s.MinValue, group: s.Group, ttl: time.Duration(s.ExpiresAfter) * time.Second,
		}
		if tr.group != "" && !tr.isSource(tr.group) {
			return bad("trigger of %q: group %q does not fit the rule", name, tr.group)
		}
		fixed := false
		for _, src := range slices.Sorted(maps.Keys(s.Require)) {
			r, err := c.requirement(tr, src, s.Require[src])
			if err != nil {
				return fmt.Errorf("trigger of %q: %w", name, err)
			}
			fixed = fixed || r.key != "" || r.lit != nil ||
				r.variable != "" && !captured[r.variable]
			tr.require = append(tr.require, r)
		}
		if !fixed {
			return bad("trigger of %q: no requirement is fixed before a transaction arrives", name)
		}
		for _, v := range slices.Sorted(maps.Keys(s.Capture)) {
			cp, err := c.capture(tr, v, s.Capture[v])
			if err != nil {
				return fmt.Errorf("trigger of %q: %w", name, err)
			}
			tr.captures = append(tr.captures, cp)
		}
		c.t.triggers = append(c.t.triggers, tr)
	}
	slices.SortFunc(c.t.triggers, func(a, b *Trigger) int { return a.input - b.input })
	return nil
}

func (c *compiler) requirement(tr *Trigger, src, value string) (requirement, error) {
	if !tr.isSource(src) {
		return requirement{}, bad("source %q does not fit the rule", src)
	}
	r := requirement{source: src}
	m := asm.Placeholder.FindStringSubmatch(value)
	switch {
	case asm.HexTok.MatchString(value):
		r.lit, _ = hex.DecodeString(value[2:])
	case m != nil && serviceKeys[asm.ServiceKey(m[1])] != nil:
		r.key = asm.ServiceKey(m[1])
	case m != nil:
		if _, ok := c.t.variables[m[1]]; !ok {
			return r, bad("require %q names undeclared variable %q", src, m[1])
		}
		r.variable = m[1]
	default:
		expr, err := c.triggerExpr(tr, value, true)
		if err != nil {
			return r, fmt.Errorf("require %q: %w", src, err)
		}
		r.expr = expr
	}
	return r, nil
}

func (c *compiler) capture(tr *Trigger, v, value string) (captureRule, error) {
	typ, ok := c.t.variables[v]
	if !ok {
		return captureRule{}, bad("captures undeclared variable %q", v)
	}
	cp := captureRule{variable: v, typ: typ}
	switch {
	case value == outputTaptree:
		if typ != "bytes" {
			return cp, bad("captures a taptree into %s variable %q", typ, v)
		}
		cp.source = value
	case tr.isSource(value):
		cp.source = value
	default:
		expr, err := c.triggerExpr(tr, value, false)
		if err != nil {
			return cp, fmt.Errorf("capture of %q: %w", v, err)
		}
		cp.expr = expr
	}
	return cp, nil
}

func (c *compiler) triggerExpr(tr *Trigger, value string, variables bool) ([]string, error) {
	body, ok := strings.CutPrefix(value, "$(")
	body, closed := strings.CutSuffix(body, ")")
	expr, valid := expressionTokens(body)
	if !ok || !closed || !valid {
		return nil, bad("%q is not a literal, a key, a variable, a source or an expression", value)
	}
	for _, tok := range expr {
		if !strings.HasPrefix(tok, "<") {
			continue
		}
		if !strings.HasSuffix(tok, ">") {
			return nil, bad("bad placeholder %q", tok)
		}
		if tr.isSource(tok[1 : len(tok)-1]) {
			continue
		}
		if !variables {
			return nil, bad("a capture expression names no variable: %s", tok)
		}
		if _, ok := c.t.variables[tokenName(tok)]; !ok {
			return nil, bad("undeclared name %q", tokenName(tok))
		}
	}
	if err := c.checkExpression(expr); err != nil {
		return nil, err
	}
	if !asm.ContextFree(expr) {
		return nil, bad("trigger expression %q is not context-free", value)
	}
	return expr, nil
}

func (tr *Trigger) isSource(src string) bool {
	if tr.raw {
		return src == "raw"
	}
	n, ok := strings.CutPrefix(src, "tlv:")
	i, err := strconv.Atoi(n)
	return ok && err == nil && i >= 0 && i <= math.MaxUint8 && strconv.Itoa(i) == n
}
