package codegen

import (
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/pulumi/pulumi/pkg/v3/codegen/hcl2/model"
	"github.com/pulumi/pulumi/pkg/v3/codegen/pcl"
	"github.com/pulumi/pulumi/pkg/v3/codegen/schema"
	"github.com/zclconf/go-cty/cty"
)

// programGen generates one namespace: the main program or a component.
type programGen struct {
	*registry
	program    *pcl.Program
	diags      *hcl.Diagnostics
	files      map[string][]byte
	components map[string]*componentInfo // by folder

	component *componentInfo // nil for the main program
	taken     scope
	vars      map[any]variable
	lines     []string
	indent    int
}

type variable struct {
	code, typ string
	ranged    bool
}

type componentInfo struct {
	ns, name, token string
	inputs          map[string]string
	outputs         map[string]string
	inputTypes      map[string]schema.Type
}

// value is a generated expression: its code, what's between the angle brackets of its `Output<..>`,
// and whether it names a place, which has to be cloned rather than moved out of.
type value struct {
	code, typ string
	place     bool
}

func (v value) own() string {
	if v.place {
		return v.code + ".clone()"
	}
	return v.code
}

func (v value) any() string {
	if v.typ == anyType {
		return v.own()
	}
	return v.code + ".any()"
}

func (v value) as(typ string) string {
	switch {
	case v.typ == typ:
		return v.own()
	case typ == anyType:
		return v.any()
	}
	return v.code + ".cast()"
}

// GenerateProgram translates PCL to Blood.
func GenerateProgram(program *pcl.Program) (map[string][]byte, hcl.Diagnostics, error) {
	var diags hcl.Diagnostics
	g := &programGen{
		registry: newRegistry(), program: program, diags: &diags, files: map[string][]byte{},
		components: map[string]*componentInfo{},
	}
	// Names depend on everything in a package, so partly loaded ones won't do.
	refs := program.PackageReferences()
	for _, c := range program.CollectComponents() {
		if c.Program != nil {
			refs = append(refs, c.Program.PackageReferences()...)
		}
	}
	for _, ref := range refs {
		if _, err := g.reference(ref); err != nil {
			return nil, nil, err
		}
	}
	names := scope{}
	for _, c := range program.CollectComponents() {
		if c.Program == nil {
			continue
		}
		g.declare(c, names)
	}
	for _, c := range program.CollectComponents() {
		if c.Program == nil {
			continue
		}
		info := g.components[c.DirPath()]
		child := &programGen{
			registry: g.registry, program: c.Program, diags: &diags, files: g.files, components: g.components, component: info,
		}
		child.generate()
	}
	g.generate()
	return g.files, diags, nil
}

func (g *programGen) declare(c *pcl.Component, names scope) {
	if g.components[c.DirPath()] != nil {
		return
	}
	base := filepath.Base(c.DirPath())
	name := pascal(base)
	info := &componentInfo{
		ns: "app." + names.take(snake(base), "_"), name: name, token: "components:index:" + name,
		inputs: map[string]string{}, outputs: map[string]string{}, inputTypes: map[string]schema.Type{},
	}
	in, out := scope{}, scope{"res": true}
	for _, v := range c.Program.ConfigVariables() {
		info.inputs[v.LogicalName()] = in.take(snake(v.LogicalName()), "_")
		info.inputTypes[v.LogicalName()] = fromModel(v.Type())
	}
	for _, v := range c.Program.OutputVariables() {
		info.outputs[v.LogicalName()] = out.take(snake(v.LogicalName()), "_")
	}
	g.components[c.DirPath()] = info
}

func (g *programGen) line(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	g.lines = append(g.lines, strings.Repeat("    ", g.indent)+s)
}

func (g *programGen) problem(node hclsyntax.Node, format string, args ...any) {
	var r *hcl.Range
	if node != nil {
		rng := node.Range()
		r = &rng
	}
	*g.diags = append(*g.diags, &hcl.Diagnostic{
		Severity: hcl.DiagError, Summary: fmt.Sprintf(format, args...), Detail: fmt.Sprintf(format, args...), Subject: r,
	})
}

func (g *programGen) generate() {
	g.taken = scope{"args": true, "name": true, "options": true, "out": true, "component": true, "inputs": true}
	g.vars = map[any]variable{}
	g.indent = 1
	nodes := pcl.Linearize(g.program)
	outputs := scope{}
	for _, n := range nodes {
		switch n := n.(type) {
		case *pcl.OutputVariable:
			if g.component != nil {
				g.vars[n] = variable{code: outputs.take(snake(n.LogicalName()), "_")}
			}
		case *pcl.PulumiBlock:
		default:
			g.vars[n] = variable{code: g.taken.take(snake(n.Name()), "_"), typ: anyType}
		}
	}

	if g.component != nil {
		g.componentStart()
	}
	for _, n := range nodes {
		g.node(n)
	}
	if g.component != nil {
		g.componentEnd()
		return
	}

	body := strings.Join(g.lines, "\n")
	if body != "" {
		body = "\n" + body + "\n"
	}
	g.files["main.blood"] = []byte(`namespace app

fn program() needs { pulumi.Engine } fails { pulumi.Error } {` + body + `}

pub fn main() -> u8 {
    provide { std.sys.Host, std.tasks.PoolTasks } {
        let settings = pulumi.settings()
        provide { pulumi.Live(settings) } { pulumi.run({ => try program() }) }
    }
}
`)
}

func (g *programGen) componentStart() {
	c := g.component
	g.line("let inputs: Vec<pulumi.Entry> = []")
	for _, v := range g.program.ConfigVariables() {
		in := c.inputs[v.LogicalName()]
		if optionalConfig(v) {
			g.line("pulumi.put_opt(mut inputs, %s, args.%s)", text(v.LogicalName()), in)
		} else {
			g.line("pulumi.put(mut inputs, %s, args.%s)", text(v.LogicalName()), in)
		}
	}
	g.line("let component = pulumi.component(%s, name, move inputs, move options)?", text(c.token))
}

func (g *programGen) componentEnd() {
	c := g.component
	outs := g.program.OutputVariables()
	var b strings.Builder
	fmt.Fprintf(&b, "namespace %s\n\npub struct Args {", c.ns)
	config := g.program.ConfigVariables()
	for _, v := range config {
		b.WriteString("\n")
		doc(&b, "    ", v.Description, "")
		t := g.typeName(c.inputTypes[v.LogicalName()])
		if optionalConfig(v) {
			fmt.Fprintf(&b, "    %s: Option<pulumi.Output<%s>> = .None,", c.inputs[v.LogicalName()], t)
		} else {
			fmt.Fprintf(&b, "    %s: pulumi.Output<%s>,", c.inputs[v.LogicalName()], t)
		}
	}
	if len(config) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "}\n\npub struct %s {\n    res: pulumi.Resource,\n", c.name)
	for _, o := range outs {
		fmt.Fprintf(&b, "    %s: pulumi.Output<pulumi.Any>,\n", c.outputs[o.LogicalName()])
	}
	fmt.Fprintf(&b, "}\n\n/// A reference to pass as an argument.\npub fn %s.out(x: %s) -> pulumi.Output<pulumi.Any> {\n    pulumi.reference(x.res, [", c.name, c.name)
	for i, o := range outs {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "(%s, x.%s.clone())", text(o.LogicalName()), c.outputs[o.LogicalName()])
	}
	fmt.Fprintf(&b, "])\n}\n\npub fn new(name: str, move args: Args, move options: pulumi.ResourceOptions) -> %s\n    needs { pulumi.Engine } fails { pulumi.Error } {\n", c.name)
	g.line("let out = %s {", c.name)
	for _, o := range outs {
		g.line("    %s: out_%s,", c.outputs[o.LogicalName()], c.outputs[o.LogicalName()])
	}
	g.line("    res: move component,")
	g.line("}")
	var pairs []string
	for _, o := range outs {
		pairs = append(pairs, fmt.Sprintf("(%s, out.%s.clone())", text(o.LogicalName()), c.outputs[o.LogicalName()]))
	}
	g.line("out.res.finish([%s])?", strings.Join(pairs, ", "))
	g.line("move out")
	b.WriteString(strings.Join(g.lines, "\n"))
	b.WriteString("\n}\n")
	file := strings.ReplaceAll(strings.TrimPrefix(c.ns, "app."), ".", "/")
	g.files["components/"+file+".blood"] = []byte(b.String())
}

func optionalConfig(v *pcl.ConfigVariable) bool { return v.Nullable || v.DefaultValue != nil }

// fromModel gives the schema type closest to a PCL type, so there's one way to convert values.
func fromModel(t model.Type) schema.Type {
	t = plainType(t)
	switch t := t.(type) {
	case *model.ListType:
		return &schema.ArrayType{ElementType: fromModel(t.ElementType)}
	case *model.SetType:
		return &schema.ArrayType{ElementType: fromModel(t.ElementType)}
	case *model.MapType:
		return &schema.MapType{ElementType: fromModel(t.ElementType)}
	}
	switch t {
	case model.BoolType:
		return schema.BoolType
	case model.IntType:
		return schema.IntType
	case model.NumberType:
		return schema.NumberType
	case model.StringType:
		return schema.StringType
	}
	return schema.AnyType
}

// plainType removes outputs, optionality and constness.
func plainType(t model.Type) model.Type {
	t = model.ResolveOutputs(t)
	if u, ok := t.(*model.UnionType); ok {
		var rest []model.Type
		for _, e := range u.ElementTypes {
			if e != model.NoneType {
				rest = append(rest, e)
			}
		}
		if len(rest) == 1 {
			t = rest[0]
		}
	}
	if c, ok := t.(*model.ConstType); ok {
		t = c.Type
	}
	return t
}

func (g *programGen) node(n pcl.Node) {
	switch n := n.(type) {
	case *pcl.ConfigVariable:
		g.config(n)
	case *pcl.LocalVariable:
		v := g.expr(n.Definition.Value, nil)
		g.bind(n, v)
	case *pcl.OutputVariable:
		v := g.expr(n.Value, fromModel(n.Type()))
		if g.component != nil {
			g.line("let out_%s: pulumi.Output<pulumi.Any> = %s", g.component.outputs[n.LogicalName()], v.any())
		} else {
			g.line("pulumi.export(%s, %s)", text(n.LogicalName()), v.code)
		}
	case *pcl.Resource:
		g.resource(n, n.Options, func(name string, options string) (string, string) { return g.construct(n, name, options) }, n.LogicalName())
	case *pcl.ReadResource:
		g.resource(n, n.Options, func(name string, options string) (string, string) { return g.read(n, name, options) }, n.LogicalName())
	case *pcl.Component:
		g.resource(n, n.Options, func(name string, options string) (string, string) { return g.instantiate(n, name, options) }, n.LogicalName())
	case *pcl.PulumiBlock:
		if n.RequiredVersion != nil {
			g.line("pulumi.require_pulumi_version(%s)?", g.expr(n.RequiredVersion, nil).code)
		}
	case *pcl.Hook:
		g.hook(n)
	default:
		g.problem(n.SyntaxNode(), "Blood programs don't support %T", n)
	}
}

func (g *programGen) bind(n pcl.Node, v value) {
	v0 := g.vars[n]
	v0.typ = v.typ
	g.vars[n] = v0
	g.line("let %s: pulumi.Output<%s> = %s", v0.code, v.typ, v.own())
}

func (g *programGen) config(n *pcl.ConfigVariable) {
	st := fromModel(n.Type())
	typ := g.typeName(st)
	v := g.vars[n]
	v.typ = typ
	g.vars[n] = v

	var fallback value
	if n.DefaultValue != nil {
		fallback = g.expr(n.DefaultValue, st)
	}
	if g.component != nil {
		in := g.component.inputs[n.LogicalName()]
		switch {
		case n.DefaultValue != nil:
			g.line("let %s: pulumi.Output<%s> = args.%s ?? %s", v.code, typ, in, fallback.as(typ))
		case n.Nullable:
			g.line("let %s: pulumi.Output<%s> = args.%s ?? pulumi.null().cast()", v.code, typ, in)
		default:
			g.line("let %s: pulumi.Output<%s> = args.%s", v.code, typ, in)
		}
		return
	}

	kind := "object"
	switch typ {
	case "str":
		kind = "string"
	case "bool":
		kind = "bool"
	case "i64", "f64":
		kind = "number"
	case anyType:
		if plainType(n.Type()) == model.DynamicType {
			kind = "any"
		}
	}
	call := ""
	switch {
	case n.DefaultValue != nil:
		call = fmt.Sprintf("pulumi.config_or(%s, %q, %s)?", text(n.LogicalName()), kind, fallback.code)
	case n.Nullable:
		call = fmt.Sprintf("pulumi.config_or(%s, %q, pulumi.null())?", text(n.LogicalName()), kind)
	case n.Secret:
		call = fmt.Sprintf("pulumi.config_secret(%s, %q)?", text(n.LogicalName()), kind)
	default:
		call = fmt.Sprintf("pulumi.config(%s, %q)?", text(n.LogicalName()), kind)
	}
	if n.Secret && (n.DefaultValue != nil || n.Nullable) {
		call += ".secret()"
	}
	if typ != anyType {
		call += ".cast()"
	}
	g.line("let %s: pulumi.Output<%s> = %s", v.code, typ, call)
}

// resource writes a declaration that can be repeated with the `range` option.
func (g *programGen) resource(n pcl.Node, o *pcl.ResourceOptions, build func(name, options string) (string, string), logical string) {
	v := g.vars[n]
	name := text(logical)
	if g.component != nil {
		name = `"$name-` + strings.Trim(text(logical), `"`) + `"`
	}
	if o == nil || o.Range == nil {
		code, typ := build(name, g.options(o))
		v.typ = typ
		g.vars[n] = v
		g.line("let %s = %s", v.code, code)
		return
	}

	over := g.expr(o.Range, nil)
	source := g.taken.take(v.code+"_range", "")
	list := g.taken.take(v.code+"_list", "")
	item := g.taken.take("item", "")
	g.line("let %s = %s", source, over.own())
	rt := plainType(o.Range.Type())
	_, isMap := rt.(*model.MapType)
	_, isObject := rt.(*model.ObjectType)
	keyed := isMap || isObject
	if keyed {
		g.line("let %s: Vec<(pulumi.Output<pulumi.Any>, pulumi.Output<pulumi.Any>)> = []", list)
	} else {
		g.line("let %s: Vec<pulumi.Output<pulumi.Any>> = []", list)
	}
	g.line("for %s in %s.each() {", item, source)
	g.indent++
	old, had := g.vars["range"]
	g.vars["range"] = variable{code: item}
	one := name
	if rt != model.BoolType {
		one = fmt.Sprintf(`"%s-${pulumi.key_text(%s.key)}"`, strings.Trim(name, `"`), item)
	}
	code, typ := build(one, g.options(o))
	g.line("let one = %s", code)
	out := value{code: "one.out()", typ: typ}
	if keyed {
		g.line("%s.push((%s.key.clone(), %s))", list, item, out.any())
	} else {
		g.line("%s.push(%s)", list, out.any())
	}
	if had {
		g.vars["range"] = old
	} else {
		delete(g.vars, "range")
	}
	g.indent--
	g.line("}")
	gather := "gather"
	if keyed {
		gather = "gather_map"
	}
	result := fmt.Sprintf("pulumi.%s(%s, move %s)", gather, source, list)
	if rt == model.BoolType {
		result += ".at(0)"
	}
	g.line("let %s: pulumi.Output<pulumi.Any> = %s", v.code, result)
	v.typ, v.ranged = anyType, true
	g.vars[n] = v
}

func (g *programGen) resourceNames(r *schema.Resource) *resourceNames {
	if r == nil || r.PackageReference == nil || r.PackageReference.Name() == "pulumi" {
		return nil
	}
	n, err := g.reference(r.PackageReference)
	if err != nil {
		return nil
	}
	if rn, ok := n.resources[r.Token]; ok {
		return rn
	}
	if r = g.findResource(r.Token); r != nil {
		return n.resources[r.Token]
	}
	return nil
}

func (g *programGen) construct(n *pcl.Resource, name, options string) (string, string) {
	token, _ := n.GetToken()
	if r := g.findResource(token); n.Schema == nil && r != nil {
		n.Schema = r
	}
	rn := g.resourceNames(n.Schema)
	if rn == nil {
		switch token {
		case "pulumi:pulumi:StackReference", "pulumi:index:StackReference":
			return fmt.Sprintf("pulumi.StackReference.new(%s, %s, %s)?", name,
				g.literal(n.Inputs, []*schema.Property{{Name: "name", Type: schema.StringType}}, map[string]string{"name": "name"}, map[string]bool{"name": true}), options), "pulumi.StackReference"
		case "pulumi:index:Stash":
			return fmt.Sprintf("pulumi.Stash.new(%s, %s, %s)?", name,
				g.literal(n.Inputs, nil, map[string]string{"input": "input"}, nil), options), "pulumi.Stash"
		}
		return fmt.Sprintf("pulumi.Custom.new(%s, %s, %s, %s)?", text(token), name, g.entries(n.Inputs), options), "pulumi.Custom"
	}
	fields, opt := rn.inputs, map[string]bool{}
	for _, p := range n.Schema.InputProperties {
		opt[p.Name] = !givenByCaller(p)
	}
	return fmt.Sprintf("%s.%s.new(%s, %s, %s)?", rn.ns, rn.name, name,
		g.literal(n.Inputs, n.Schema.InputProperties, fields, opt), options), rn.ns + "." + rn.name
}

func (g *programGen) read(n *pcl.ReadResource, name, options string) (string, string) {
	rn := g.resourceNames(n.Schema)
	if rn == nil {
		g.problem(n.SyntaxNode(), "can't read a resource without a schema")
		return "", anyType
	}
	id := "pulumi.text(\"\")"
	var rest []*model.Attribute
	for _, in := range n.Inputs {
		if in.Name == "id" {
			id = g.expr(in.Value, schema.StringType).as("str")
		} else {
			rest = append(rest, in)
		}
	}
	var props []*schema.Property
	opt := map[string]bool{}
	if n.Schema.StateInputs != nil {
		props = n.Schema.StateInputs.Properties
		for _, p := range props {
			opt[p.Name] = true
		}
	}
	return fmt.Sprintf("%s.%s.get(%s, %s, %s, %s)?", rn.ns, rn.name, name, id,
		g.literal(rest, props, rn.stateFields, opt), options), rn.ns + "." + rn.name
}

func (g *programGen) instantiate(n *pcl.Component, name, options string) (string, string) {
	if n.Program == nil {
		return fmt.Sprintf("pulumi.Custom.component(%s, %s, %s, %s)?", text(n.Token), name, g.entries(n.Inputs), options), "pulumi.Custom"
	}
	c := g.components[n.DirPath()]
	opt := map[string]bool{}
	var props []*schema.Property
	for _, v := range n.Program.ConfigVariables() {
		opt[v.LogicalName()] = optionalConfig(v)
		props = append(props, &schema.Property{Name: v.LogicalName(), Type: c.inputTypes[v.LogicalName()]})
	}
	return fmt.Sprintf("%s.new(%s, %s, %s)?", c.ns, name, g.literal(n.Inputs, props, c.inputs, opt), options), c.ns + "." + c.name
}

// literal writes an arguments struct.
func (g *programGen) literal(attrs []*model.Attribute, props []*schema.Property, fields map[string]string, opt map[string]bool) string {
	var items []field
	for _, a := range attrs {
		items = append(items, field{a.Name, a.Value})
	}
	return "." + g.fieldsOf(items, props, fields, opt)
}

type field struct {
	name  string
	value model.Expression
}

func (g *programGen) fieldsOf(items []field, props []*schema.Property, fields map[string]string, opt map[string]bool) string {
	types := map[string]schema.Type{}
	for _, p := range props {
		types[p.Name] = p.Type
	}
	var parts []string
	for _, it := range items {
		f, ok := fields[it.name]
		if !ok {
			g.problem(it.value.SyntaxNode(), "there's no property %q", it.name)
			continue
		}
		t := types[it.name]
		typ := anyType
		if t != nil {
			typ = g.typeName(t)
		}
		code := g.expr(it.value, t).as(typ)
		if opt[it.name] {
			code = ".Some(" + code + ")"
		}
		parts = append(parts, f+": "+code)
	}
	return braces(parts, g.indent)
}

// braces puts short lists on one line and long ones on several.
func braces(parts []string, indent int) string {
	if len(parts) == 0 {
		return "{}"
	}
	one := "{ " + strings.Join(parts, ", ") + " }"
	if len(one) < 80 && !strings.Contains(one, "\n") {
		return one
	}
	return "{\n" + nested(parts, indent) + "}"
}

func nested(parts []string, indent int) string {
	pad := strings.Repeat("    ", indent)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(pad + "    " + strings.ReplaceAll(p, "\n", "\n    ") + ",\n")
	}
	return b.String() + pad
}

func brackets(parts []string, indent int) string {
	one := "[" + strings.Join(parts, ", ") + "]"
	if len(one) < 90 && !strings.Contains(one, "\n") {
		return one
	}
	return "[\n" + nested(parts, indent) + "]"
}

func (g *programGen) entries(attrs []*model.Attribute) string {
	var parts []string
	for _, a := range attrs {
		parts = append(parts, fmt.Sprintf("(%s, %s)", text(a.Name), g.expr(a.Value, nil).any()))
	}
	return brackets(parts, g.indent)
}

// ---- options ----

func (g *programGen) options(o *pcl.ResourceOptions) string {
	var parts []string
	add := func(name, code string) { parts = append(parts, name+": "+code) }
	parent := ""
	if o != nil && o.Parent != nil {
		parent = g.resourceRef(o.Parent)
	} else if g.component != nil {
		parent = "component.clone()"
	}
	if parent != "" {
		add("parent", ".Some("+parent+")")
	}
	if o == nil {
		return "." + braces(parts, g.indent)
	}
	if o.Provider != nil {
		add("provider", ".Some("+g.resourceRef(o.Provider)+")")
	}
	if o.Providers != nil {
		var refs []string
		switch e := unconvert(o.Providers).(type) {
		case *model.TupleConsExpression:
			for _, x := range e.Expressions {
				refs = append(refs, g.resourceRef(x))
			}
		case *model.ObjectConsExpression:
			for _, x := range e.Items {
				refs = append(refs, g.resourceRef(x.Value))
			}
		default:
			g.problem(e.SyntaxNode(), "`providers` must be a list or an object")
		}
		add("providers", "["+strings.Join(refs, ", ")+"]")
	}
	if o.DependsOn != nil {
		add("depends_on", g.outputs(o.DependsOn))
	}
	flag := func(name string, e model.Expression) {
		if e == nil {
			return
		}
		if b, ok := boolean(e); ok {
			add(name, fmt.Sprintf(".Some(%v)", b))
		} else {
			add(name, "pulumi.known_flag("+g.expr(e, nil).code+")")
		}
	}
	flag("protect", o.Protect)
	flag("retain_on_delete", o.RetainOnDelete)
	flag("delete_before_replace", o.DeleteBeforeReplace)
	paths := func(name string, e model.Expression) {
		if e == nil {
			return
		}
		t, ok := unconvert(e).(*model.TupleConsExpression)
		if !ok {
			g.problem(e.SyntaxNode(), "`%s` must be a list", name)
			return
		}
		var ps []string
		for _, x := range t.Expressions {
			ps = append(ps, propertyPath(x))
		}
		add(name, texts(ps))
	}
	paths("ignore_changes", o.IgnoreChanges)
	paths("hide_diffs", o.HideDiffs)
	paths("replace_on_changes", o.ReplaceOnChanges)
	paths("additional_secret_outputs", o.AdditionalSecretOutputs)
	if o.Aliases != nil {
		add("aliases", g.aliases(o.Aliases))
	}
	str := func(name string, e model.Expression) {
		if e != nil {
			add(name, g.known(e))
		}
	}
	if o.CustomTimeouts != nil {
		if obj, ok := unconvert(o.CustomTimeouts).(*model.ObjectConsExpression); ok {
			var ts []string
			for _, it := range obj.Items {
				ts = append(ts, literalText(it.Key)+": "+g.known(it.Value))
			}
			add("timeouts", ".Some(.{ "+strings.Join(ts, ", ")+" })")
		} else {
			g.problem(o.CustomTimeouts.SyntaxNode(), "`customTimeouts` must be an object")
		}
	}
	str("import_id", o.ImportID)
	str("version", o.Version)
	str("plugin_download_url", o.PluginDownloadURL)
	if o.DeletedWith != nil {
		add("deleted_with", ".Some("+g.expr(o.DeletedWith, nil).any()+")")
	}
	if o.ReplaceWith != nil {
		add("replace_with", g.outputs(o.ReplaceWith))
	}
	if o.ReplacementTrigger != nil {
		add("replacement_trigger", ".Some("+g.expr(o.ReplacementTrigger, nil).any()+")")
	}
	if o.EnvVarMappings != nil {
		if obj, ok := unconvert(o.EnvVarMappings).(*model.ObjectConsExpression); ok {
			var ms []string
			for _, it := range obj.Items {
				ms = append(ms, "("+text(literalText(it.Key))+", "+g.known(it.Value)+")")
			}
			add("env_var_mappings", "["+strings.Join(ms, ", ")+"]")
		} else {
			g.problem(o.EnvVarMappings.SyntaxNode(), "`envVarMappings` must be an object")
		}
	}
	if o.Hooks != nil {
		add("hooks", g.hooks(o.Hooks))
	}
	return "." + braces(parts, g.indent)
}

// known is code for a string that's needed right away.
func (g *programGen) known(e model.Expression) string {
	if s, ok := constantText(e); ok {
		return text(s)
	}
	return "pulumi.known_text(" + g.expr(e, nil).code + ")"
}

// outputs is code for a `Vec<pulumi.Output<pulumi.Any>>`.
func (g *programGen) outputs(e model.Expression) string {
	if t, ok := unconvert(e).(*model.TupleConsExpression); ok {
		var parts []string
		for _, x := range t.Expressions {
			parts = append(parts, g.expr(x, nil).any())
		}
		return brackets(parts, g.indent)
	}
	return "[" + g.expr(e, nil).any() + "]"
}

func (g *programGen) aliases(e model.Expression) string {
	t, ok := unconvert(e).(*model.TupleConsExpression)
	if !ok {
		g.problem(e.SyntaxNode(), "`aliases` must be a list")
		return "[]"
	}
	var out []string
	for _, x := range t.Expressions {
		obj, ok := unconvert(x).(*model.ObjectConsExpression)
		if !ok {
			out = append(out, ".{ urn: "+g.known(x)+" }")
			continue
		}
		var parts []string
		for _, it := range obj.Items {
			switch k := literalText(it.Key); k {
			case "noParent":
				b, _ := boolean(it.Value)
				parts = append(parts, fmt.Sprintf("no_parent: %v", b))
			case "parent":
				if plainType(it.Value.Type()) == model.StringType {
					parts = append(parts, "parent_urn: "+g.known(it.Value))
				} else {
					parts = append(parts, "parent_urn: "+strings.TrimSuffix(g.resourceRef(it.Value), ".clone()")+".urn.clone()")
				}
			case "parentUrn":
				parts = append(parts, "parent_urn: "+g.known(it.Value))
			case "type":
				parts = append(parts, "r#type: "+g.known(it.Value))
			default:
				parts = append(parts, snake(k)+": "+g.known(it.Value))
			}
		}
		out = append(out, ".{ "+strings.Join(parts, ", ")+" }")
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// resourceRef is code for the `pulumi.Resource` that an expression names.
func (g *programGen) resourceRef(e model.Expression) string {
	if t, ok := unconvert(e).(*model.ScopeTraversalExpression); ok && len(t.Traversal) == 1 {
		if v, ok := g.vars[t.Parts[0]]; ok && !v.ranged {
			return v.code + ".res.clone()"
		}
	}
	return "pulumi.resource_of(" + g.expr(e, nil).code + ")"
}

func propertyPath(e model.Expression) string {
	e = unconvert(e)
	t, ok := e.(*model.ScopeTraversalExpression)
	if !ok {
		s, _ := constantText(e)
		return s
	}
	var b strings.Builder
	for i, step := range t.Traversal {
		switch s := step.(type) {
		case hcl.TraverseRoot:
			if s.Name != "_" || len(t.Traversal) == 1 {
				b.WriteString(s.Name)
			}
		case hcl.TraverseAttr:
			if i > 0 && b.Len() > 0 {
				b.WriteString(".")
			}
			b.WriteString(s.Name)
		case hcl.TraverseIndex:
			if s.Key.Type() == cty.String {
				b.WriteString(`["` + strings.ReplaceAll(s.Key.AsString(), `"`, `\"`) + `"]`)
			} else {
				b.WriteString("[" + s.Key.AsBigFloat().Text('f', 0) + "]")
			}
		case hcl.TraverseSplat:
			b.WriteString("[*]")
		}
	}
	return b.String()
}

// ---- hooks ----

func (g *programGen) hook(n *pcl.Hook) {
	kind := "Hook.resource"
	if n.Kind == pcl.HookKindError {
		kind = "Hook.error"
	}
	old, had := g.vars["args"]
	g.vars["args"] = variable{code: "args"}
	command := "[" + g.expr(n.Command, nil).any() + "]"
	if t, ok := unconvert(n.Command).(*model.TupleConsExpression); ok {
		var parts []string
		for _, x := range t.Expressions {
			parts = append(parts, g.expr(x, nil).any())
		}
		command = brackets(parts, g.indent)
	}
	if had {
		g.vars["args"] = old
	} else {
		delete(g.vars, "args")
	}
	flag := func(e model.Expression) bool {
		if e == nil {
			return false
		}
		b, _ := boolean(e)
		return b
	}
	g.line("let %s = pulumi.%s(%s, %s, .{ on_dry_run: %v, ignore_errors: %v })?", g.vars[n].code, kind, text(n.LogicalName()), command,
		flag(n.OnDryRun), flag(n.IgnoreErrors))
}

func (g *programGen) hooks(e model.Expression) string {
	obj, ok := unconvert(e).(*model.ObjectConsExpression)
	if !ok {
		g.problem(e.SyntaxNode(), "`hooks` must be an object")
		return "[]"
	}
	var out []string
	for _, it := range obj.Items {
		list, ok := unconvert(it.Value).(*model.TupleConsExpression)
		if !ok {
			g.problem(it.Value.SyntaxNode(), "hooks must be a list")
			continue
		}
		var names []string
		for _, x := range list.Expressions {
			if t, ok := unconvert(x).(*model.ScopeTraversalExpression); ok {
				if v, ok := g.vars[t.Parts[0]]; ok {
					names = append(names, v.code+".clone()")
				}
			}
		}
		out = append(out, fmt.Sprintf("(.%s, [%s])", pascal(literalText(it.Key)), strings.Join(names, ", ")))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// ---- expressions ----

// unconvert removes conversions the binder added. [programGen.expr] converts by the type it's asked for.
func unconvert(e model.Expression) model.Expression {
	for {
		c, ok := e.(*model.FunctionCallExpression)
		if !ok || c.Name != pcl.IntrinsicConvert {
			return e
		}
		e = c.Args[0]
	}
}

func boolean(e model.Expression) (bool, bool) {
	if l, ok := unconvert(e).(*model.LiteralValueExpression); ok && l.Value.Type() == cty.Bool && !l.Value.IsNull() {
		return l.Value.True(), true
	}
	return false, false
}

func constantText(e model.Expression) (string, bool) {
	switch e := unconvert(e).(type) {
	case *model.LiteralValueExpression:
		if e.Value.Type() == cty.String && !e.Value.IsNull() {
			return e.Value.AsString(), true
		}
	case *model.TemplateExpression:
		s := ""
		for _, p := range e.Parts {
			t, ok := constantText(p)
			if !ok {
				return "", false
			}
			s += t
		}
		return s, true
	case *model.ScopeTraversalExpression:
	}
	return "", false
}

func literalText(e model.Expression) string {
	if s, ok := constantText(e); ok {
		return s
	}
	if t, ok := unconvert(e).(*model.ScopeTraversalExpression); ok {
		return t.RootName
	}
	return ""
}

// expr generates an expression. `want` is the type it's needed as, or nil if that isn't known.
func (g *programGen) expr(e model.Expression, want schema.Type) value {
	e = unconvert(e)
	if want != nil {
		want = unwrap(want)
	}
	v := g.bare(e, want)
	return convert(v, plainType(e.Type()), want)
}

func convert(v value, from model.Type, want schema.Type) value {
	if en, ok := want.(*schema.EnumType); ok {
		want = en.ElementType
	}
	known := func(ts ...model.Type) bool {
		for _, t := range ts {
			if from == t {
				return true
			}
		}
		return false
	}
	isText := known(model.StringType, model.IDType)
	if en, ok := from.(*model.EnumType); ok {
		isText = plainType(en.Type) == model.StringType
	}
	isNumber := known(model.IntType, model.NumberType)
	switch want {
	case schema.StringType:
		if known(model.BoolType) || isNumber {
			return value{code: "pulumi.to_text(" + v.code + ")", typ: "str"}
		}
	case schema.BoolType:
		if isText {
			return value{code: "pulumi.to_boolean(" + v.code + ")", typ: "bool"}
		}
	case schema.IntType:
		if isText {
			return value{code: "pulumi.to_integer(" + v.code + ")", typ: "i64"}
		}
	case schema.NumberType:
		if isText {
			return value{code: "pulumi.to_number(" + v.code + ")", typ: "f64"}
		}
	}
	return v
}

func (g *programGen) bare(e model.Expression, want schema.Type) value {
	switch e := e.(type) {
	case *model.LiteralValueExpression:
		return literal(e.Value, want)
	case *model.TemplateExpression:
		return g.template(e)
	case *model.TemplateJoinExpression:
		return value{code: `pulumi.join(pulumi.text(""), ` + g.expr(e.Tuple, nil).code + ")", typ: "str"}
	case *model.ScopeTraversalExpression:
		return g.traversal(e)
	case *model.RelativeTraversalExpression:
		src := g.expr(e.Source, nil)
		return steps(src, e.Traversal)
	case *model.IndexExpression:
		return value{code: g.expr(e.Collection, nil).code + ".index(" + g.expr(e.Key, nil).code + ")", typ: anyType}
	case *model.TupleConsExpression:
		return g.tuple(e, want)
	case *model.ObjectConsExpression:
		return g.object(e, want)
	case *model.ConditionalExpression:
		a, b := g.expr(e.TrueResult, want), g.expr(e.FalseResult, want)
		return value{code: fmt.Sprintf("pulumi.choose(%s, %s, %s)", g.expr(e.Condition, nil).code, a.code, b.code), typ: anyType}
	case *model.BinaryOpExpression:
		return g.binary(e)
	case *model.UnaryOpExpression:
		fn := "not"
		if e.Operation == hclsyntax.OpNegate {
			fn = "neg"
		}
		return value{code: "pulumi." + fn + "(" + g.expr(e.Operand, nil).code + ")", typ: anyType}
	case *model.ForExpression:
		return g.loop(e)
	case *model.SplatExpression:
		return g.splat(e)
	case *model.FunctionCallExpression:
		return g.function(e)
	}
	g.problem(e.SyntaxNode(), "Blood programs don't support this expression (%T)", e)
	return value{code: "pulumi.null()", typ: anyType}
}

func literal(v cty.Value, want schema.Type) value {
	switch {
	case v.IsNull():
		return value{code: "pulumi.null()", typ: anyType}
	case v.Type() == cty.Bool:
		return value{code: fmt.Sprintf("pulumi.boolean(%v)", v.True()), typ: "bool"}
	case v.Type() == cty.String:
		return value{code: "pulumi.text(" + text(v.AsString()) + ")", typ: "str"}
	case v.Type() == cty.Number:
		f := v.AsBigFloat()
		if i, acc := f.Int64(); acc == big.Exact && f.IsInt() && want != schema.NumberType {
			return value{code: fmt.Sprintf("pulumi.integer(%d)", i), typ: "i64"}
		}
		n, _ := f.Float64()
		return value{code: "pulumi.number(" + float(n) + ")", typ: "f64"}
	}
	return value{code: "pulumi.null()", typ: anyType}
}

func (g *programGen) template(e *model.TemplateExpression) value {
	if s, ok := constantText(e); ok {
		return value{code: "pulumi.text(" + text(s) + ")", typ: "str"}
	}
	if len(e.Parts) == 1 {
		return g.expr(e.Parts[0], nil)
	}
	var parts []string
	for _, p := range e.Parts {
		parts = append(parts, g.expr(p, nil).any())
	}
	return value{code: "pulumi.interpolate(" + brackets(parts, g.indent) + ")", typ: "str"}
}

func step(code string, key cty.Value) string {
	if key.Type() == cty.String {
		return code + ".get(" + text(key.AsString()) + ")"
	}
	return code + ".at(" + key.AsBigFloat().Text('f', 0) + ")"
}

func steps(v value, path hcl.Traversal) value {
	for _, s := range path {
		switch s := s.(type) {
		case hcl.TraverseAttr:
			v = value{code: step(v.code, cty.StringVal(s.Name)), typ: anyType}
		case hcl.TraverseIndex:
			v = value{code: step(v.code, s.Key), typ: anyType}
		}
	}
	return v
}

func stepName(s hcl.Traverser) (string, bool) {
	switch s := s.(type) {
	case hcl.TraverseAttr:
		return s.Name, true
	case hcl.TraverseIndex:
		if s.Key.Type() == cty.String {
			return s.Key.AsString(), true
		}
	}
	return "", false
}

func (g *programGen) traversal(e *model.ScopeTraversalExpression) value {
	rest := e.Traversal[1:]
	if v, ok := g.vars[e.RootName]; ok && (e.RootName == "range" || e.RootName == "error" || e.RootName == "args") {
		if e.RootName == "error" {
			return steps(value{code: v.code, typ: "str", place: true}, rest)
		}
		if len(rest) > 0 {
			name, _ := stepName(rest[0])
			if e.RootName == "args" {
				return steps(value{code: "pulumi.hook_argument(" + text(name) + ")", typ: anyType}, rest[1:])
			}
			return steps(value{code: v.code + "." + name, typ: anyType, place: true}, rest[1:])
		}
	}

	root := e.Parts[0]
	v, ok := g.vars[root]
	if !ok {
		g.problem(e.SyntaxNode(), "can't refer to %q before it's declared", e.RootName)
		return value{code: "pulumi.null()", typ: anyType}
	}
	whole := value{code: v.code, typ: v.typ, place: true}
	if v.ranged {
		return steps(whole, rest)
	}

	var res *schema.Resource
	switch n := root.(type) {
	case *pcl.Resource:
		res = n.Schema
	case *pcl.ReadResource:
		res = n.Schema
	case *pcl.Component:
		if len(rest) > 0 && n.Program != nil {
			name, _ := stepName(rest[0])
			if f, ok := g.components[n.DirPath()].outputs[name]; ok {
				return steps(value{code: v.code + "." + f, typ: anyType, place: true}, rest[1:])
			}
		}
		return steps(value{code: v.code + ".out()", typ: anyType}, rest)
	default:
		return steps(whole, rest)
	}
	if len(rest) == 0 {
		return value{code: v.code + ".out()", typ: v.typ}
	}
	name, _ := stepName(rest[0])
	rn := g.resourceNames(res)
	if rn == nil && strings.HasPrefix(v.typ, "pulumi.") && v.typ != "pulumi.Custom" {
		fields := map[string]string{"id": "str", "urn": "str", "name": "str", "outputs": anyType, "input": anyType, "output": anyType}
		if t, ok := fields[name]; ok {
			return steps(value{code: v.code + "." + name, typ: t, place: true}, rest[1:])
		}
	}
	if rn != nil {
		for _, p := range res.Properties {
			if p.Name == name {
				return steps(value{code: v.code + "." + rn.outputs[name], typ: g.typeName(p.Type), place: true}, rest[1:])
			}
		}
	}
	if name == "id" || name == "urn" {
		return steps(value{code: v.code + "." + name, typ: "str", place: true}, rest[1:])
	}
	return steps(value{code: v.code + ".out()", typ: v.typ}, rest)
}

func (g *programGen) tuple(e *model.TupleConsExpression, want schema.Type) value {
	var elem schema.Type
	typ := anyType
	if u, ok := want.(*schema.UnionType); ok {
		want = only[*schema.ArrayType](u)
	}
	if a, ok := want.(*schema.ArrayType); ok {
		elem = a.ElementType
		typ = g.typeName(elem)
	}
	var parts []string
	for _, x := range e.Expressions {
		parts = append(parts, g.expr(x, elem).as(typ))
	}
	if len(parts) == 0 {
		return value{code: "pulumi.empty_list()", typ: anyType}
	}
	if typ == anyType {
		return value{code: "pulumi.array(" + brackets(parts, g.indent) + ")", typ: "Vec<pulumi.Any>"}
	}
	return value{code: "pulumi.list<" + typ + ">(" + brackets(parts, g.indent) + ")", typ: "Vec<" + typ + ">"}
}

// only is the one member of a union with type T, or nil.
func only[T schema.Type](u *schema.UnionType) schema.Type {
	var found schema.Type
	for _, t := range u.ElementTypes {
		if x, ok := unwrap(t).(T); ok {
			if found != nil {
				return nil
			}
			found = x
		}
	}
	return found
}

func (g *programGen) object(e *model.ObjectConsExpression, want schema.Type) value {
	if u, ok := want.(*schema.UnionType); ok {
		if want = only[*schema.ObjectType](u); want == nil {
			want = only[*schema.MapType](u)
		}
	}
	// A struct, if the type and every key are known.
	if o, ok := want.(*schema.ObjectType); ok {
		if typ := g.typeName(o); typ != anyType {
			n, _ := g.reference(o.PackageReference)
			tn := n.types[o.Token]
			opt := map[string]bool{}
			missing := map[string]bool{}
			for _, p := range o.Properties {
				opt[p.Name] = !givenByCaller(p)
				missing[p.Name] = givenByCaller(p)
			}
			var items []field
			known := true
			for _, it := range e.Items {
				k := literalText(it.Key)
				if tn.fields[k] == "" {
					known = false
				}
				delete(missing, k)
				items = append(items, field{k, it.Value})
			}
			for _, m := range missing {
				known = known && !m
			}
			if known {
				return value{code: typ + " " + g.fieldsOf(items, o.Properties, tn.fields, opt) + ".out()", typ: typ}
			}
		}
	}

	elem := map[string]schema.Type{}
	var all schema.Type
	typ := anyType
	switch t := want.(type) {
	case *schema.ObjectType:
		for _, p := range t.Properties {
			elem[p.Name] = p.Type
		}
	case *schema.MapType:
		all = t.ElementType
		typ = g.typeName(all)
	}
	var parts []string
	for _, it := range e.Items {
		t := all
		if s, ok := constantText(it.Key); ok {
			if t == nil {
				t = elem[s]
			}
			parts = append(parts, "("+text(s)+", "+g.expr(it.Value, t).as(typ)+")")
			continue
		}
		return g.computed(e, all)
	}
	if len(parts) == 0 {
		return value{code: "pulumi.empty_object()", typ: anyType}
	}
	if typ != anyType {
		return value{code: "pulumi.map<" + typ + ">(" + brackets(parts, g.indent) + ")", typ: "Map<str, " + typ + ">"}
	}
	return value{code: "pulumi.object(" + brackets(parts, g.indent) + ")", typ: anyType}
}

func (g *programGen) computed(e *model.ObjectConsExpression, all schema.Type) value {
	var parts []string
	for _, it := range e.Items {
		parts = append(parts, "("+g.expr(it.Key, nil).any()+", "+g.expr(it.Value, all).any()+")")
	}
	return value{code: "pulumi.collect(" + brackets(parts, g.indent) + ")", typ: anyType}
}

func (g *programGen) binary(e *model.BinaryOpExpression) value {
	fn := map[*hclsyntax.Operation]string{
		hclsyntax.OpAdd: "add", hclsyntax.OpSubtract: "sub", hclsyntax.OpMultiply: "mul", hclsyntax.OpDivide: "div",
		hclsyntax.OpModulo: "rem", hclsyntax.OpEqual: "eq", hclsyntax.OpNotEqual: "ne", hclsyntax.OpGreaterThan: "gt",
		hclsyntax.OpGreaterThanOrEqual: "ge", hclsyntax.OpLessThan: "lt", hclsyntax.OpLessThanOrEqual: "le",
		hclsyntax.OpLogicalAnd: "and", hclsyntax.OpLogicalOr: "or",
	}[e.Operation]
	return value{code: fmt.Sprintf("pulumi.%s(%s, %s)", fn, g.expr(e.LeftOperand, nil).code, g.expr(e.RightOperand, nil).code), typ: anyType}
}

// loop writes a `for` statement before the current statement, and gives the list or object it built.
func (g *programGen) loop(e *model.ForExpression) value {
	return g.collect(e.Collection, "each", e.Key != nil, func(item string) (string, string, string) {
		if e.KeyVariable != nil {
			g.vars[e.KeyVariable] = variable{code: item + ".key", typ: anyType}
		}
		if e.ValueVariable != nil {
			g.vars[e.ValueVariable] = variable{code: item + ".value", typ: anyType}
		}
		cond := ""
		if e.Condition != nil {
			cond = g.expr(e.Condition, nil).code
		}
		key := ""
		if e.Key != nil {
			key = g.expr(e.Key, nil).any()
		}
		return cond, key, g.expr(e.Value, nil).any()
	})
}

func (g *programGen) splat(e *model.SplatExpression) value {
	return g.collect(e.Source, "each_splat", false, func(item string) (string, string, string) {
		g.vars[e.Item] = variable{code: item + ".value", typ: anyType}
		g.vars[&e.Item.Variable] = g.vars[e.Item]
		return "", "", g.expr(e.Each, nil).any()
	})
}

func (g *programGen) collect(over model.Expression, each string, keyed bool, body func(item string) (cond, key, val string)) value {
	src := g.expr(over, nil)
	source, list, item := g.taken.take("source", ""), g.taken.take("built", ""), g.taken.take("item", "")
	g.line("let %s = %s", source, src.own())
	if keyed {
		g.line("let %s: Vec<(pulumi.Output<pulumi.Any>, pulumi.Output<pulumi.Any>)> = []", list)
	} else {
		g.line("let %s: Vec<pulumi.Output<pulumi.Any>> = []", list)
	}
	g.line("for %s in %s.%s() {", item, source, each)
	g.indent++
	cond, key, val := body(item)
	push := fmt.Sprintf("%s.push(%s)", list, val)
	gather := "gather"
	if keyed {
		push = fmt.Sprintf("%s.push((%s, %s))", list, key, val)
		gather = "gather_map"
	}
	if cond != "" {
		push = fmt.Sprintf("if %s.truthy() { %s }", cond, push)
	}
	g.line("%s", push)
	g.indent--
	g.line("}")
	return value{code: fmt.Sprintf("pulumi.%s(%s, move %s)", gather, source, list), typ: anyType}
}

// ---- functions ----

var simpleFunctions = map[string]struct{ code, typ string }{
	"element": {"element", anyType}, "entries": {"entries", anyType}, "fileArchive": {"file_archive", anyType},
	"remoteArchive": {"remote_archive", anyType}, "assetArchive": {"asset_archive", anyType}, "fileAsset": {"file_asset", anyType},
	"stringAsset": {"string_asset", anyType}, "remoteAsset": {"remote_asset", anyType}, "join": {"join", "str"},
	"length": {"length", "f64"}, "readFile": {"read_file", "str"}, "filebase64": {"file_base64", "str"},
	"filebase64sha256": {"file_base64_sha256", "str"}, "sha1": {"sha1", "str"}, "split": {"split", "Vec<str>"},
	"toBase64": {"to_base64", "str"}, "fromBase64": {"from_base64", "str"}, "toJSON": {"to_json", "str"},
	"singleOrNone": {"single_or_none", anyType},
}

var fallible = set("readFile", "filebase64", "filebase64sha256", "singleOrNone")

func (g *programGen) args(es []model.Expression) string {
	var out []string
	for _, e := range es {
		out = append(out, g.expr(e, nil).code)
	}
	return strings.Join(out, ", ")
}

func (g *programGen) function(e *model.FunctionCallExpression) value {
	if f, ok := simpleFunctions[e.Name]; ok {
		q := ""
		if fallible[e.Name] {
			q = "?"
		}
		return value{code: "pulumi." + f.code + "(" + g.args(e.Args) + ")" + q, typ: f.typ}
	}
	switch e.Name {
	case "project", "stack", "organization", "cwd":
		return value{code: "pulumi.text(pulumi." + e.Name + "())", typ: "str"}
	case "rootDirectory":
		return value{code: "pulumi.text(pulumi.root_directory())", typ: "str"}
	case "secret", "unsecret":
		v := g.expr(e.Args[0], nil)
		return value{code: v.code + "." + e.Name + "()", typ: v.typ}
	case "lookup":
		if len(e.Args) == 2 {
			return value{code: "pulumi.lookup_or(" + g.args(e.Args) + ", pulumi.null())", typ: anyType}
		}
		return value{code: "pulumi.lookup_or(" + g.args(e.Args) + ")", typ: anyType}
	case "range":
		if len(e.Args) == 1 {
			return value{code: "pulumi.range(pulumi.integer(0), " + g.args(e.Args) + ")", typ: anyType}
		}
		return value{code: "pulumi.range(" + g.args(e.Args) + ")", typ: anyType}
	case "min", "max":
		if e.ExpandFinal {
			return value{code: "pulumi." + e.Name + "(" + g.expanded(e.Args) + ")", typ: anyType}
		}
		var parts []string
		for _, a := range e.Args {
			parts = append(parts, g.expr(a, nil).any())
		}
		return value{code: "pulumi." + e.Name + "(pulumi.array(" + brackets(parts, g.indent) + "))", typ: anyType}
	case "notImplemented":
		s, _ := constantText(e.Args[0])
		if _, hook := g.vars["args"]; hook {
			return value{code: "pulumi.hook_failure(" + text(s) + ")", typ: anyType}
		}
		return value{code: "pulumi.not_implemented(" + text(s) + ")?", typ: anyType}
	case "getOutput":
		return value{code: "pulumi.stack_output(" + g.resourceRef(e.Args[0]) + ", " + g.expr(e.Args[1], nil).code + ")", typ: anyType}
	case "pulumiResourceName":
		return value{code: "pulumi.text(" + g.resourceRef(e.Args[0]) + ".name)", typ: "str"}
	case "pulumiResourceType":
		return value{code: "pulumi.text(" + g.resourceRef(e.Args[0]) + ".r#type)", typ: "str"}
	case "try":
		code := ""
		for i, a := range e.Args {
			if i > 0 {
				code += " ?? "
			}
			base, path, ok := g.path(a)
			if !ok || i == len(e.Args)-1 && !ok {
				code += g.expr(a, nil).any()
				break
			}
			code += base + ".follow(" + path + ")"
			if i == len(e.Args)-1 {
				code += " ?? pulumi.not_implemented(\"every argument of try failed\")?"
			}
		}
		return value{code: "(" + code + ")", typ: anyType}
	case "can":
		base, path, ok := g.path(e.Args[0])
		if !ok {
			return value{code: "pulumi.boolean(true)", typ: "bool"}
		}
		return value{code: "pulumi.can(" + base + ", " + path + ")", typ: "bool"}
	case "recover":
		return g.recover(e)
	case "resourceExists":
		return g.exists(e)
	case pcl.Invoke:
		return g.invoke(e)
	case pcl.Call:
		return g.call(e)
	}
	g.problem(e.SyntaxNode(), "Blood programs don't support the function %q", e.Name)
	return value{code: "pulumi.null()", typ: anyType}
}

// expanded joins fixed arguments with a final `list...`.
func (g *programGen) expanded(es []model.Expression) string {
	last := g.expr(es[len(es)-1], nil).code
	if len(es) == 1 {
		return last
	}
	var parts []string
	for _, a := range es[:len(es)-1] {
		parts = append(parts, g.expr(a, nil).any())
	}
	return "pulumi.concat(pulumi.array(" + brackets(parts, g.indent) + "), " + last + ")"
}

// path splits a lookup such as `a.b[0]` into the value it starts from and its steps.
func (g *programGen) path(e model.Expression) (base, path string, ok bool) {
	e = unconvert(e)
	var steps []string
	add := func(t hcl.Traversal) {
		for _, s := range t {
			switch s := s.(type) {
			case hcl.TraverseAttr:
				steps = append(steps, "pulumi.text("+text(s.Name)+").any()")
			case hcl.TraverseIndex:
				steps = append(steps, literal(s.Key, nil).any())
			}
		}
	}
	switch e := e.(type) {
	case *model.ScopeTraversalExpression:
		if len(e.Traversal) < 2 {
			return "", "", false
		}
		v, known := g.vars[e.Parts[0]]
		if !known {
			return "", "", false
		}
		base = v.code
		switch e.Parts[0].(type) {
		case *pcl.Resource, *pcl.ReadResource, *pcl.Component:
			if !v.ranged {
				base += ".out()"
			}
		}
		add(e.Traversal[1:])
	case *model.RelativeTraversalExpression:
		if b, p, ok := g.path(e.Source); ok {
			base = b
			steps = append(steps, strings.TrimSuffix(strings.TrimPrefix(p, "["), "]"))
		} else {
			base = g.expr(e.Source, nil).code
		}
		add(e.Traversal)
	case *model.IndexExpression:
		if b, p, ok := g.path(e.Collection); ok {
			base = b
			steps = append(steps, strings.TrimSuffix(strings.TrimPrefix(p, "["), "]"))
		} else {
			base = g.expr(e.Collection, nil).code
		}
		steps = append(steps, g.expr(e.Key, nil).any())
	default:
		return "", "", false
	}
	return base, "[" + strings.Join(steps, ", ") + "]", true
}

func (g *programGen) recover(e *model.FunctionCallExpression) value {
	v := g.expr(e.Args[0], nil)
	var param any
	body := e.Args[1]
	if f, ok := unconvert(body).(*model.AnonymousFunctionExpression); ok {
		param = f.Parameters[0]
		body = f.Body
	}
	name := g.taken.take("error", "")
	old, had := g.vars["error"]
	g.vars["error"] = variable{code: name, typ: "str"}
	if param != nil {
		g.vars[param] = g.vars["error"]
	}
	other := g.expr(body, nil)
	if had {
		g.vars["error"] = old
	} else {
		delete(g.vars, "error")
	}
	return value{code: fmt.Sprintf("(try { %s } catch { e => { let %s = pulumi.text(e.text())\n%s%s } })", v.any(), name,
		strings.Repeat("    ", g.indent+1), other.any()), typ: anyType}
}

func (g *programGen) exists(e *model.FunctionCallExpression) value {
	token, _ := constantText(e.Args[0])
	entries := "[]"
	if len(e.Args) > 2 {
		entries = "pulumi.args_of(" + g.expr(e.Args[2], nil).code + ")"
	}
	return value{code: fmt.Sprintf("pulumi.resource_exists(%s, %s, %s, %s.package())?", text(token), g.expr(e.Args[1], schema.StringType).any(),
		entries, PackageName(strings.SplitN(token, ":", 2)[0])), typ: anyType}
}

// findResource finds a resource whose schema the binder didn't attach, as when a program pins its version.
func (g *programGen) findResource(token string) *schema.Resource {
	n, ok := g.packages[strings.SplitN(token, ":", 2)[0]]
	if !ok {
		return nil
	}
	canonical := func(token string) string {
		return n.pkg.TokenToModule(token) + ":" + tokenName(token)
	}
	for _, r := range n.pkg.Resources {
		if canonical(r.Token) == canonical(token) {
			return r
		}
	}
	return nil
}

func (g *programGen) findFunction(token string) (*schema.Function, *functionNames, *names) {
	pkg := strings.SplitN(token, ":", 2)[0]
	n, ok := g.packages[pkg]
	if !ok {
		return nil, nil, nil
	}
	for _, f := range n.pkg.Functions {
		if f.Token == token || n.pkg.CanonicalizeToken(f.Token) == n.pkg.CanonicalizeToken(token) {
			return f, n.functions[f.Token], n
		}
	}
	return nil, nil, n
}

func (g *programGen) invokeOptions(e model.Expression) string {
	obj, ok := unconvert(e).(*model.ObjectConsExpression)
	if !ok {
		g.problem(e.SyntaxNode(), "invoke options must be an object")
		return ".{}"
	}
	var parts []string
	for _, it := range obj.Items {
		switch k := literalText(it.Key); k {
		case "provider", "parent":
			parts = append(parts, k+": .Some("+g.resourceRef(it.Value)+")")
		case "version":
			parts = append(parts, "version: "+g.known(it.Value))
		case "pluginDownloadUrl", "pluginDownloadURL":
			parts = append(parts, "plugin_download_url: "+g.known(it.Value))
		case "dependsOn":
			parts = append(parts, "depends_on: "+g.outputs(it.Value))
		default:
			g.problem(it.Key.SyntaxNode(), "unknown invoke option %q", k)
		}
	}
	return "." + braces(parts, g.indent)
}

func (g *programGen) argsOf(e model.Expression, props []*schema.Property, fields map[string]string) (string, bool) {
	obj, ok := unconvert(e).(*model.ObjectConsExpression)
	if !ok {
		return "", false
	}
	opt := map[string]bool{}
	missing := map[string]bool{}
	for _, p := range props {
		opt[p.Name] = !givenByCaller(p)
		if givenByCaller(p) {
			missing[p.Name] = true
		}
	}
	var items []field
	for _, it := range obj.Items {
		k := literalText(it.Key)
		if fields[k] == "" {
			return "", false
		}
		delete(missing, k)
		items = append(items, field{k, it.Value})
	}
	if len(missing) > 0 {
		return "", false
	}
	return "." + g.fieldsOf(items, props, fields, opt), true
}

func (g *programGen) invoke(e *model.FunctionCallExpression) value {
	token, _ := constantText(e.Args[0])
	f, fn, n := g.findFunction(token)
	options := ".{}"
	if len(e.Args) > 2 {
		options = g.invokeOptions(e.Args[2])
	}
	if g.component != nil && !strings.Contains(options, "parent:") {
		options = strings.Replace(options, ".{", ".{ parent: .Some(component.clone()),", 1)
		options = strings.Replace(options, ",}", " }", 1)
	}
	if f != nil {
		props := functionInputs(f)
		typ := g.resultType(f, fn)
		if len(props) == 0 {
			return value{code: fmt.Sprintf("%s.%s(%s)?", fn.ns, fn.name, options), typ: typ}
		}
		var arg model.Expression = &model.ObjectConsExpression{}
		if len(e.Args) > 1 {
			arg = e.Args[1]
		}
		if a, ok := g.argsOf(arg, props, fn.inputs); ok {
			return value{code: fmt.Sprintf("%s.%s(%s, %s)?", fn.ns, fn.name, a, options), typ: typ}
		}
	}
	pkg := "pulumi.Package {}"
	if n != nil && n.root != "pulumi_pulumi" {
		pkg = n.root + ".package()"
	}
	args := "[]"
	if len(e.Args) > 1 {
		args = "pulumi.args_of(" + g.expr(e.Args[1], nil).code + ")"
	}
	return value{code: fmt.Sprintf("pulumi.invoke(%s, %s, %s, %s)?", text(token), args, pkg, options), typ: anyType}
}

func (g *programGen) resultType(f *schema.Function, fn *functionNames) string {
	if o := resultObject(f); o != nil {
		if t := g.typeName(o); t != anyType {
			return t
		}
		return fn.ns + "." + fn.result
	}
	if f.ReturnType != nil {
		return g.typeName(f.ReturnType)
	}
	return anyType
}

func (g *programGen) call(e *model.FunctionCallExpression) value {
	t, ok := unconvert(e.Args[0]).(*model.ScopeTraversalExpression)
	method, _ := constantText(e.Args[1])
	if ok && len(t.Traversal) == 1 {
		if r, ok := t.Parts[0].(*pcl.Resource); ok {
			if rn := g.resourceNames(r.Schema); rn != nil && rn.methods[method] != nil {
				fn := rn.methods[method]
				for _, m := range r.Schema.Methods {
					if m.Name != method {
						continue
					}
					v := g.vars[r].code
					props := functionInputs(m.Function)
					typ := g.resultType(m.Function, fn)
					if len(props) == 0 {
						return value{code: fmt.Sprintf("%s.%s()?", v, fn.name), typ: typ}
					}
					if a, ok := g.argsOf(e.Args[2], props, fn.inputs); ok {
						return value{code: fmt.Sprintf("%s.%s(%s)?", v, fn.name, a), typ: typ}
					}
				}
			}
		}
	}
	g.problem(e.SyntaxNode(), "can't call method %q here", method)
	return value{code: "pulumi.null()", typ: anyType}
}
