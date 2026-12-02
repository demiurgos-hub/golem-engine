package codegen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// writeGoWorldCatalogLoader emits a LoadXxxData(path string) helper for a
// catalog world type. It reads the YAML as a node tree, so numbers keep their
// written text, and converts each entry with the generated
// golemCatalogDecode<Type> decoder, which rejects unknown and duplicate
// fields and values of the wrong kind, then appends it to the list or stores
// it under its key (a later entry replaces an earlier one with the same key).
func writeGoWorldCatalogLoader(b *strings.Builder, wt schema.WorldTypeData) {
	w := func(f string, a ...any) { fmt.Fprintf(b, f+"\n", a...) }
	collection := wt.Catalog.Collection

	w("")
	w("// Load%s reads the catalog YAML at path and returns a %s ready to store in the world.Store.", wt.DataName, wt.DataName)
	w("// Entries must be mappings of the declared fields; an unknown field or a value")
	w("// of the wrong type is an error naming the entry and field.")
	w("func Load%s(path string) (*%s, error) {", wt.DataName, wt.DataName)
	w("\traw, err := os.ReadFile(path)")
	w("\tif err != nil { return nil, err }")
	w("\t_rows, err := golemCatalogReadRows(raw, path)")
	w("\tif err != nil { return nil, err }")
	w("\td := &%s{}", wt.DataName)
	if collection.IsMap {
		w("\td.Items = make(map[%s]%s, len(_rows))", collection.MapKeyGoType, collection.ElemGoType)
	}
	w("\tfor _i, _row := range _rows {")
	w("\t\t_elem, err := golemCatalogDecode%s(_row, fmt.Sprintf(\"%%s: entry %%d\", path, _i+1))", collection.ElemGoType)
	w("\t\tif err != nil { return nil, err }")
	if collection.IsMap {
		w("\t\td.Items[_elem.%s] = _elem", wt.Catalog.Key.GoName)
	} else {
		w("\t\td.Items = append(d.Items, _elem)")
	}
	w("\t}")
	w("\treturn d, nil")
	w("}")
}

// writeGoCatalogDecoders emits one golemCatalogDecode<Type> decoder for every
// custom type a catalog of proto reaches, plus the shared golemCatalogRead
// converters. The two prefixes differ at a letter, so no type name can make a
// decoder collide with a converter.
func writeGoCatalogDecoders(b *strings.Builder, proto schema.ProtoTemplateData) error {
	types := make(map[string]schema.CustomTypeData, len(proto.CustomTypes))
	for _, ct := range proto.CustomTypes {
		types[ct.Name] = ct
	}
	reached := map[string]bool{}
	var reach func(string)
	reach = func(name string) {
		if reached[name] {
			return
		}
		reached[name] = true
		for _, f := range types[name].Fields {
			switch {
			case f.IsCustom:
				reach(f.ProtoType)
			case f.ElemIsCustom:
				reach(f.ElemProtoType)
			}
		}
	}
	for _, wt := range proto.WorldTypes {
		if wt.Source != nil && wt.Source.Format == "catalog" {
			if _, ok := types[wt.Source.Type]; !ok {
				return fmt.Errorf("world %q: catalog source references unknown custom type %q", wt.Name, wt.Source.Type)
			}
			reach(wt.Source.Type)
		}
	}
	names := make([]string, 0, len(reached))
	for name := range reached {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		writeGoCatalogTypeDecoder(b, types[name])
	}
	b.WriteString(goCatalogScalarHelpers)
	return nil
}

// writeGoCatalogTypeDecoder emits golemCatalogDecode<Type>(n *yaml.Node, at
// string), which converts one YAML mapping. A null value of a known field
// leaves it at its zero value.
func writeGoCatalogTypeDecoder(b *strings.Builder, ct schema.CustomTypeData) {
	w := func(f string, a ...any) { fmt.Fprintf(b, f+"\n", a...) }
	w("")
	w("// golemCatalogDecode%s converts one YAML mapping to a %s; at names it in errors.", ct.Name, ct.Name)
	w("func golemCatalogDecode%s(n *yaml.Node, at string) (%s, error) {", ct.Name, ct.Name)
	w("\tvar m %s", ct.Name)
	w("\tn = golemCatalogReadNode(n)")
	w("\tif n.Kind != yaml.MappingNode { return m, fmt.Errorf(\"%%s: want a mapping of %s fields, got %%s\", at, golemCatalogReadKind(n)) }", ct.Name)
	w("\tseen := make(map[string]bool, len(n.Content)/2)")
	w("\tfor _i := 0; _i+1 < len(n.Content); _i += 2 {")
	w("\t\t_k, _v := golemCatalogReadNode(n.Content[_i]).Value, n.Content[_i+1]")
	w("\t\t_at := at + \".\" + _k")
	w("\t\tif seen[_k] { return m, fmt.Errorf(\"%%s: field given twice\", _at) }")
	w("\t\tseen[_k] = true")
	w("\t\tswitch _k {")
	for _, f := range ct.Fields {
		w("\t\tcase %q:", f.SnakeName)
		w("\t\t\tif golemCatalogReadNull(_v) { continue }")
		switch {
		case f.IsRepeated:
			w("\t\t\t_list := golemCatalogReadNode(_v)")
			w("\t\t\tif _list.Kind != yaml.SequenceNode { return m, fmt.Errorf(\"%%s: want a list, got %%s\", _at, golemCatalogReadKind(_list)) }")
			w("\t\t\tfor _j, _e := range _list.Content {")
			w("\t\t\t\t_eat := fmt.Sprintf(\"%%s[%%d]\", _at, _j)")
			if f.ElemIsCustom {
				w("\t\t\t\t_x, err := golemCatalogDecode%s(_e, _eat)", f.ElemProtoType)
				w("\t\t\t\tif err != nil { return m, err }")
				w("\t\t\t\tm.%s = append(m.%s, _x)", f.GoName, f.GoName)
			} else {
				call, conv := goCatalogScalar(f.ElemProtoType)
				w("\t\t\t\t_x, err := %s", fmt.Sprintf(call, "_e", "_eat"))
				w("\t\t\t\tif err != nil { return m, err }")
				w("\t\t\t\tm.%s = append(m.%s, %s)", f.GoName, f.GoName, fmt.Sprintf(conv, "_x"))
			}
			w("\t\t\t}")
		case f.IsCustom:
			w("\t\t\t_x, err := golemCatalogDecode%s(_v, _at)", f.ProtoType)
			w("\t\t\tif err != nil { return m, err }")
			w("\t\t\tm.%s = _x", f.GoName)
		default:
			call, conv := goCatalogScalar(f.ProtoType)
			w("\t\t\t_x, err := %s", fmt.Sprintf(call, "_v", "_at"))
			w("\t\t\tif err != nil { return m, err }")
			w("\t\t\tm.%s = %s", f.GoName, fmt.Sprintf(conv, "_x"))
		}
	}
	w("\t\tdefault:")
	w("\t\t\treturn m, fmt.Errorf(\"%%s: %s has no field %%q\", _at, _k)", ct.Name)
	w("\t\t}")
	w("\t}")
	w("\treturn m, nil")
	w("}")
}

// goCatalogScalar returns the converter call format (node, location) and the
// conversion format applied to its result for a scalar proto type. Bytes
// never reach here: schema.ResolveCatalog rejects them.
func goCatalogScalar(protoType string) (call, conv string) {
	switch protoType {
	case "string":
		return "golemCatalogReadString(%s, %s)", "%s"
	case "bool":
		return "golemCatalogReadBool(%s, %s)", "%s"
	case "double":
		return "golemCatalogReadFloat(%s, 64, %s)", "%s"
	case "float":
		return "golemCatalogReadFloat(%s, 32, %s)", "float32(%s)"
	case "int32", "sint32":
		return "golemCatalogReadInt(%s, 32, %s)", "int32(%s)"
	case "int64", "sint64":
		return "golemCatalogReadInt(%s, 64, %s)", "%s"
	case "uint32":
		return "golemCatalogReadUint(%s, 32, %s)", "uint32(%s)"
	case "uint64":
		return "golemCatalogReadUint(%s, 64, %s)", "%s"
	default:
		panic("catalog field of unsupported type " + protoType)
	}
}

// goCatalogScalarHelpers convert YAML nodes strictly. Numbers may be written
// as YAML numbers or as numeric strings; an integer field takes the exact
// value of its text (9007199254740993.0 is 9007199254740993, 1.5 is an
// error) and must fit its type, and a float field must fit its type (1e100
// is too large for float, while .inf is accepted). schema.NormalizeCatalogKey
// follows the same rules for bake-time key checks.
const goCatalogScalarHelpers = `
// golemCatalogReadRows returns the entries of a catalog document: the items
// of its top-level list, or none for an empty document.
func golemCatalogReadRows(raw []byte, path string) ([]*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	root := golemCatalogReadNode(doc.Content[0])
	if golemCatalogReadNull(root) {
		return nil, nil
	}
	if root.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s: want a list of entries, got %s", path, golemCatalogReadKind(root))
	}
	return root.Content, nil
}

// golemCatalogReadNode follows YAML aliases to the node they name.
func golemCatalogReadNode(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

func golemCatalogReadNull(n *yaml.Node) bool {
	n = golemCatalogReadNode(n)
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

// golemCatalogReadKind describes a YAML node for catalog errors.
func golemCatalogReadKind(n *yaml.Node) string {
	n = golemCatalogReadNode(n)
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str":
			return "a string"
		case "!!int", "!!float":
			return "a number"
		case "!!bool":
			return "a boolean"
		case "!!null":
			return "null"
		}
		return n.ShortTag()
	}
	return "an unsupported YAML node"
}

func golemCatalogReadString(n *yaml.Node, at string) (string, error) {
	n = golemCatalogReadNode(n)
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" {
		return n.Value, nil
	}
	return "", fmt.Errorf("%s: want a string, got %s", at, golemCatalogReadKind(n))
}

func golemCatalogReadBool(n *yaml.Node, at string) (bool, error) {
	n = golemCatalogReadNode(n)
	var b bool
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!bool" && n.Decode(&b) == nil {
		return b, nil
	}
	return false, fmt.Errorf("%s: want a boolean, got %s", at, golemCatalogReadKind(n))
}

// golemCatalogReadInteger returns the exact integer a YAML number or numeric
// string spells.
func golemCatalogReadInteger(n *yaml.Node, at string) (*big.Int, error) {
	n = golemCatalogReadNode(n)
	if n.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("%s: want an integer, got %s", at, golemCatalogReadKind(n))
	}
	switch n.ShortTag() {
	case "!!int":
		var i int64
		if n.Decode(&i) == nil {
			return big.NewInt(i), nil
		}
		var u uint64
		if n.Decode(&u) == nil {
			return new(big.Int).SetUint64(u), nil
		}
		return nil, fmt.Errorf("%s: %s is out of range", at, n.Value)
	case "!!float", "!!str":
		text := strings.TrimSpace(n.Value)
		if !golemCatalogDecimal(text) {
			return nil, fmt.Errorf("%s: want an integer, got %q", at, n.Value)
		}
		r, ok := new(big.Rat).SetString(text)
		if !ok || !r.IsInt() {
			return nil, fmt.Errorf("%s: want a whole number, got %s", at, n.Value)
		}
		return r.Num(), nil
	}
	return nil, fmt.Errorf("%s: want an integer, got %s", at, golemCatalogReadKind(n))
}

// golemCatalogDecimal reports whether s is a plain decimal number with an
// optional fraction and exponent.
func golemCatalogDecimal(s string) bool {
	digits, i := 0, 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		digits++
	}
	if i < len(s) && s[i] == '.' {
		for i++; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
			digits++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		start := i
		for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		}
		if i == start {
			return false
		}
	}
	return i == len(s)
}

func golemCatalogReadInt(n *yaml.Node, bits int, at string) (int64, error) {
	v, err := golemCatalogReadInteger(n, at)
	if err != nil {
		return 0, err
	}
	limit := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	if v.Cmp(limit) >= 0 || v.Cmp(new(big.Int).Neg(limit)) < 0 {
		return 0, fmt.Errorf("%s: %s is out of range", at, v)
	}
	return v.Int64(), nil
}

func golemCatalogReadUint(n *yaml.Node, bits int, at string) (uint64, error) {
	v, err := golemCatalogReadInteger(n, at)
	if err != nil {
		return 0, err
	}
	if v.Sign() < 0 {
		return 0, fmt.Errorf("%s: %s is negative", at, v)
	}
	if v.Cmp(new(big.Int).Lsh(big.NewInt(1), uint(bits))) >= 0 {
		return 0, fmt.Errorf("%s: %s is out of range", at, v)
	}
	return v.Uint64(), nil
}

func golemCatalogReadFloat(n *yaml.Node, bits int, at string) (float64, error) {
	n = golemCatalogReadNode(n)
	var f float64
	switch {
	case n.Kind == yaml.ScalarNode && (n.ShortTag() == "!!float" || n.ShortTag() == "!!int"):
		if err := n.Decode(&f); err != nil {
			return 0, fmt.Errorf("%s: want a number: %w", at, err)
		}
	case n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str":
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(n.Value), bits); err != nil {
			return 0, fmt.Errorf("%s: want a number: %w", at, err)
		}
	default:
		return 0, fmt.Errorf("%s: want a number, got %s", at, golemCatalogReadKind(n))
	}
	if bits == 32 && !math.IsInf(f, 0) && math.IsInf(float64(float32(f)), 0) {
		return 0, fmt.Errorf("%s: %s is out of range", at, n.Value)
	}
	return f, nil
}
`
