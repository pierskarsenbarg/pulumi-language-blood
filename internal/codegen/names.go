// Package codegen generates Blood SDKs from Pulumi schemas and Blood programs from PCL.
package codegen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"

	"github.com/pulumi/pulumi/pkg/v3/codegen/schema"
)

// Words that can't be used as identifiers, and names the standard prelude or the generated code relies on.
var keywords = set(
	"namespace", "priv", "fn", "struct", "enum", "const", "test", "requires", "ensures", "view", "mut", "move", "let",
	"if", "else", "match", "loop", "for", "recur", "continue", "while", "return", "break", "region", "self", "true",
	"false", "assert", "fail", "try", "provide", "scope", "fork", "all", "race", "quote", "dyn", "buf", "simd", "is",
	"as", "in", "where", "from", "needs", "fails", "catch", "extern", "service", "layer", "bundle", "default", "trait",
	"impl", "type", "linear", "defer", "copy", "errdefer", "shareable", "pub", "prop", "std", "app", "str", "bool",
	"char", "u8", "u16", "u32", "u64", "i8", "i16", "i32", "i64", "f32", "f64", "dbg", "panic", "unsafe", "and", "or",
	"not", "any",
)

var preludeTypes = set(
	"Option", "Result", "Some", "None", "Ok", "Err", "Vec", "Map", "Set", "Box", "Self", "Show", "Eq", "Ord", "Hash",
	"Copy", "Clone", "Ordering", "Default", "Iterator", "Shared", "Any", "Fn", "Portable", "Shareable", "Drop", "Linear", "String", "Bool", "Int", "Float", "Void",
)

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func isWord(r rune) bool { return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) }

// words splits a name at punctuation and at changes of case, so "fooBar_bazURL" is foo, Bar, baz, URL.
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = nil
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if !isWord(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if !unicode.IsUpper(prev) || nextLower {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func snake(s string) string {
	out := strings.ToLower(strings.Join(words(s), "_"))
	if out == "" {
		return "value"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "n" + out
	}
	if keywords[out] || out == "pulumi" || strings.HasPrefix(out, "pulumi_") {
		out += "_"
	}
	return out
}

func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if !isWord(r) {
			up = true
			continue
		}
		if up {
			r = unicode.ToUpper(r)
			up = false
		}
		b.WriteRune(r)
	}
	out := b.String()
	if out == "" {
		out = "Value"
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "N" + out
	}
	if preludeTypes[out] {
		out += "_"
	}
	return out
}

// shorten keeps a name well inside the 128 bytes that Blood allows. A hash of the whole name keeps it distinct, and the
// same in every version of a package.
func shorten(name string) string {
	const limit = 120
	if len(name) <= limit {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return strings.ToValidUTF8(name[:limit-8], "") + hex.EncodeToString(sum[:4])
}

// scope hands out names that aren't taken yet.
type scope map[string]bool

func (s scope) take(name, suffix string) string {
	name = shorten(name)
	if s[name] {
		name += suffix
	}
	base := name
	for i := 2; s[name]; i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	s[name] = true
	return name
}

// PackageName is the Blood package, and root namespace, of a Pulumi package's SDK.
func PackageName(name string) string {
	return "pulumi_" + strings.TrimSuffix(snake(name), "_")
}

type resourceNames struct {
	ns, name, args, state string
	inputs, outputs       map[string]string
	stateFields           map[string]string
	methods               map[string]*functionNames
}

type functionNames struct {
	ns, name, args, result string
	inputs, outputs        map[string]string
}

type typeNames struct {
	ns, name string
	fields   map[string]string
}

// names maps everything in a package to its name in Blood. The SDK and program generators share it.
type names struct {
	pkg       *schema.Package
	root      string
	modules   map[string]string
	resources map[string]*resourceNames
	functions map[string]*functionNames
	types     map[string]*typeNames
}

func fieldNames(props []*schema.Property, reserved ...string) map[string]string {
	s := scope(set(reserved...))
	out := map[string]string{}
	for _, p := range props {
		out[p.Name] = s.take(snake(p.Name), "_")
	}
	return out
}

func tokenName(token string) string { return token[strings.LastIndex(token, ":")+1:] }

func newNames(pkg *schema.Package) *names {
	n := &names{
		pkg: pkg, root: PackageName(pkg.Name), modules: map[string]string{}, resources: map[string]*resourceNames{},
		functions: map[string]*functionNames{}, types: map[string]*typeNames{},
	}

	// A module's namespace must not clash with a function in the module above it, so namespaces go first.
	scopes := map[string]scope{n.root: {"package": true}}
	module := func(token string) string {
		mod := pkg.TokenToModule(token)
		if ns, ok := n.modules[mod]; ok {
			return ns
		}
		ns := n.root
		if mod != "" && mod != "index" {
			for _, part := range strings.FieldsFunc(mod, func(r rune) bool { return r == '/' || r == '.' }) {
				if _, ok := scopes[ns]; !ok {
					scopes[ns] = scope{}
				}
				seg := snake(part)
				scopes[ns][seg] = true
				ns += "." + seg
			}
		}
		if _, ok := scopes[ns]; !ok {
			scopes[ns] = scope{}
		}
		n.modules[mod] = ns
		return ns
	}
	for _, r := range pkg.Resources {
		module(r.Token)
	}
	for _, f := range pkg.Functions {
		module(f.Token)
	}
	for _, t := range pkg.Types {
		if tok := typeToken(t); tok != "" {
			module(tok)
		}
	}

	resource := func(r *schema.Resource, ns, base string) {
		s := scopes[ns]
		rn := &resourceNames{ns: ns, methods: map[string]*functionNames{}}
		rn.name = s.take(base, "Resource")
		rn.args = s.take(rn.name+"Args", "_")
		rn.state = s.take(rn.name+"State", "_")
		rn.inputs = fieldNames(r.InputProperties)
		rn.outputs = fieldNames(r.Properties, "res", "id", "urn")
		if r.StateInputs != nil {
			rn.stateFields = fieldNames(r.StateInputs.Properties)
		}
		ms := scope{"new": true, "get": true, "wrap": true, "out": true}
		for _, m := range r.Methods {
			fn := &functionNames{ns: ns, name: ms.take(snake(m.Name), "_")}
			fn.args = s.take(rn.name+pascal(m.Name)+"Args", "_")
			fn.result = s.take(rn.name+pascal(m.Name)+"Result", "_")
			fn.fields(m.Function)
			rn.methods[m.Name] = fn
		}
		n.resources[r.Token] = rn
	}
	if pkg.Provider != nil {
		resource(pkg.Provider, n.root, "Provider")
	}
	for _, r := range pkg.Resources {
		if !r.IsOverlay && !r.IsProvider {
			resource(r, module(r.Token), pascal(tokenName(r.Token)))
		}
	}
	for _, f := range pkg.Functions {
		if f.IsMethod || f.IsOverlay {
			continue
		}
		ns := module(f.Token)
		s := scopes[ns]
		base := tokenName(f.Token)
		fn := &functionNames{ns: ns, name: s.take(snake(base), "_")}
		fn.args = s.take(pascal(base)+"Args", "Inputs")
		fn.result = s.take(pascal(base)+"Result", "Output")
		fn.fields(f)
		n.functions[f.Token] = fn
	}
	for _, t := range pkg.Types {
		tok := typeToken(t)
		if tok == "" || n.types[tok] != nil {
			continue
		}
		ns := module(tok)
		tn := &typeNames{ns: ns, name: scopes[ns].take(pascal(tokenName(tok)), "Type")}
		if o, ok := t.(*schema.ObjectType); ok {
			tn.fields = fieldNames(o.Properties)
		}
		n.types[tok] = tn
	}
	return n
}

func (fn *functionNames) fields(f *schema.Function) {
	if f.Inputs != nil {
		fn.inputs = fieldNames(functionInputs(f))
	}
	if o := resultObject(f); o != nil {
		fn.outputs = fieldNames(o.Properties)
	}
}

// functionInputs is a function's arguments. A method's receiver isn't one of them.
func functionInputs(f *schema.Function) []*schema.Property {
	if f.Inputs == nil {
		return nil
	}
	var out []*schema.Property
	for _, p := range f.Inputs.Properties {
		if f.IsMethod && p.Name == "__self__" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// resultObject is the object a function returns, or nil if it returns one value or nothing.
func resultObject(f *schema.Function) *schema.ObjectType {
	if f.ReturnType != nil {
		o, _ := unwrap(f.ReturnType).(*schema.ObjectType)
		return o
	}
	return f.Outputs
}

func typeToken(t schema.Type) string {
	switch t := t.(type) {
	case *schema.ObjectType:
		if t.IsInputShape() || t.IsOverlay {
			return ""
		}
		return t.Token
	case *schema.EnumType:
		return t.Token
	}
	return ""
}

// unwrap removes the markers for optional and input types.
func unwrap(t schema.Type) schema.Type {
	for {
		switch x := t.(type) {
		case *schema.OptionalType:
			t = x.ElementType
		case *schema.InputType:
			t = x.ElementType
		default:
			return t
		}
	}
}

func isOptional(t schema.Type) bool {
	_, ok := t.(*schema.OptionalType)
	return ok
}

// registry finds the names of every package a generator refers to.
type registry struct {
	packages map[string]*names
}

func newRegistry() *registry { return &registry{packages: map[string]*names{}} }

func (r *registry) add(pkg *schema.Package) *names {
	key := pkg.Name
	if n, ok := r.packages[key]; ok {
		return n
	}
	n := newNames(pkg)
	r.packages[key] = n
	return n
}

func (r *registry) reference(ref schema.PackageReference) (*names, error) {
	if ref == nil {
		return nil, fmt.Errorf("a type has no package")
	}
	if n, ok := r.packages[ref.Name()]; ok {
		return n, nil
	}
	pkg, err := ref.Definition()
	if err != nil {
		return nil, err
	}
	return r.add(pkg), nil
}

const anyType = "pulumi.Any"

// typeName is what goes between the angle brackets of `Output<..>` for a schema type.
func (r *registry) typeName(t schema.Type) string {
	switch t := unwrap(t).(type) {
	case *schema.ArrayType:
		return "Vec<" + r.typeName(t.ElementType) + ">"
	case *schema.MapType:
		return "Map<str, " + r.typeName(t.ElementType) + ">"
	case *schema.EnumType:
		return r.typeName(t.ElementType)
	case *schema.TokenType:
		if t.UnderlyingType != nil {
			return r.typeName(t.UnderlyingType)
		}
		return "str"
	case *schema.ObjectType:
		if t.PackageReference != nil && t.PackageReference.Name() != "pulumi" {
			if n, err := r.reference(t.PackageReference); err == nil {
				if tn, ok := n.types[t.Token]; ok {
					return tn.ns + "." + tn.name
				}
			}
		}
		return anyType
	case *schema.ResourceType:
		if t.Resource != nil && t.Resource.PackageReference != nil {
			if n, err := r.reference(t.Resource.PackageReference); err == nil {
				if rn, ok := n.resources[t.Resource.Token]; ok {
					return rn.ns + "." + rn.name
				}
			}
		}
		return anyType
	}
	switch unwrap(t) {
	case schema.BoolType:
		return "bool"
	case schema.IntType:
		return "i64"
	case schema.NumberType:
		return "f64"
	case schema.StringType:
		return "str"
	case schema.AssetType:
		return "pulumi.Asset"
	case schema.ArchiveType:
		return "pulumi.Archive"
	}
	return anyType
}

// text writes a Blood string literal.
func text(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '$':
			b.WriteString("$$")
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 32 || r == 127 || (r > 127 && !unicode.IsPrint(r)) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func texts(xs []string) string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = text(x)
	}
	return "[" + strings.Join(out, ", ") + "]"
}
