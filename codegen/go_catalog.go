package codegen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// writeGoWorldCatalogLoader emits a LoadXxxData(path string) helper for a
// catalog world type. It reads a YAML sequence and converts each entry with
// the generated golemCatalogDecode<Type> decoder, which rejects unknown fields and
// values of the wrong type, then appends it to the list or stores it under
// its key (a later entry replaces an earlier one with the same key).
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
	w("\tvar _rows []any")
	w("\tif err := yaml.Unmarshal(raw, &_rows); err != nil { return nil, fmt.Errorf(\"%%s: %%w\", path, err) }")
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

// writeGoCatalogDecoders emits one golemCatalogDecode<Type> decoder for every custom
// type a catalog of proto reaches, plus the shared scalar converters.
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

// writeGoCatalogTypeDecoder emits golemCatalogDecode<Type>(v any, at string), which
// converts one YAML mapping. A null field value leaves the field at its zero
// value.
func writeGoCatalogTypeDecoder(b *strings.Builder, ct schema.CustomTypeData) {
	w := func(f string, a ...any) { fmt.Fprintf(b, f+"\n", a...) }
	w("")
	w("// golemCatalogDecode%s converts one YAML mapping to a %s; at names it in errors.", ct.Name, ct.Name)
	w("func golemCatalogDecode%s(v any, at string) (%s, error) {", ct.Name, ct.Name)
	w("\tvar m %s", ct.Name)
	w("\t_row, ok := v.(map[string]any)")
	w("\tif !ok { return m, fmt.Errorf(\"%%s: want a mapping of %s fields, got %%s\", at, golemCatalogReadKind(v)) }", ct.Name)
	w("\tfor _, _k := range slices.Sorted(maps.Keys(_row)) {")
	w("\t\t_v, _at := _row[_k], at+\".\"+_k")
	w("\t\tif _v == nil { continue }")
	w("\t\tswitch _k {")
	for _, f := range ct.Fields {
		w("\t\tcase %q:", f.SnakeName)
		switch {
		case f.IsRepeated:
			w("\t\t\t_list, ok := _v.([]any)")
			w("\t\t\tif !ok { return m, fmt.Errorf(\"%%s: want a list, got %%s\", _at, golemCatalogReadKind(_v)) }")
			w("\t\t\tfor _j, _e := range _list {")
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

// goCatalogScalar returns the converter call format (value, location) and the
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

// goCatalogScalarHelpers convert YAML-decoded values strictly. Numbers may be
// written as YAML numbers or as numeric strings; integers must be whole and
// fit their type.
const goCatalogScalarHelpers = `
// golemCatalogReadKind describes a YAML-decoded value for catalog errors.
func golemCatalogReadKind(v any) string {
	switch v.(type) {
	case map[string]any:
		return "a mapping"
	case []any:
		return "a list"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case int, int64, uint64, float64:
		return "a number"
	}
	return fmt.Sprintf("%T", v)
}

func golemCatalogReadString(v any, at string) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil
	}
	return "", fmt.Errorf("%s: want a string, got %s", at, golemCatalogReadKind(v))
}

func golemCatalogReadBool(v any, at string) (bool, error) {
	if b, ok := v.(bool); ok {
		return b, nil
	}
	return false, fmt.Errorf("%s: want a boolean, got %s", at, golemCatalogReadKind(v))
}

func golemCatalogReadInt(v any, bits int, at string) (int64, error) {
	var n int64
	switch t := v.(type) {
	case int:
		n = int64(t)
	case int64:
		n = t
	case uint64:
		if t > 1<<63-1 {
			return 0, fmt.Errorf("%s: %d is out of range", at, t)
		}
		n = int64(t)
	case float64:
		if t != float64(int64(t)) || t < -9223372036854775808.0 || t >= 9223372036854775808.0 {
			return 0, fmt.Errorf("%s: want a whole number, got %v", at, t)
		}
		n = int64(t)
	case string:
		p, err := strconv.ParseInt(t, 10, bits)
		if err != nil {
			return 0, fmt.Errorf("%s: want an integer: %w", at, err)
		}
		return p, nil
	default:
		return 0, fmt.Errorf("%s: want an integer, got %s", at, golemCatalogReadKind(v))
	}
	if bits < 64 && (n < -1<<(bits-1) || n >= 1<<(bits-1)) {
		return 0, fmt.Errorf("%s: %d is out of range", at, n)
	}
	return n, nil
}

func golemCatalogReadUint(v any, bits int, at string) (uint64, error) {
	var n uint64
	switch t := v.(type) {
	case int:
		if t < 0 {
			return 0, fmt.Errorf("%s: %d is negative", at, t)
		}
		n = uint64(t)
	case int64:
		if t < 0 {
			return 0, fmt.Errorf("%s: %d is negative", at, t)
		}
		n = uint64(t)
	case uint64:
		n = t
	case float64:
		if t < 0 || t >= 18446744073709551616.0 || t != float64(uint64(t)) {
			return 0, fmt.Errorf("%s: want a whole non-negative number, got %v", at, t)
		}
		n = uint64(t)
	case string:
		p, err := strconv.ParseUint(t, 10, bits)
		if err != nil {
			return 0, fmt.Errorf("%s: want an unsigned integer: %w", at, err)
		}
		return p, nil
	default:
		return 0, fmt.Errorf("%s: want an unsigned integer, got %s", at, golemCatalogReadKind(v))
	}
	if bits < 64 && n >= 1<<bits {
		return 0, fmt.Errorf("%s: %d is out of range", at, n)
	}
	return n, nil
}

func golemCatalogReadFloat(v any, bits int, at string) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case int:
		return float64(t), nil
	case int64:
		return float64(t), nil
	case uint64:
		return float64(t), nil
	case string:
		p, err := strconv.ParseFloat(t, bits)
		if err != nil {
			return 0, fmt.Errorf("%s: want a number: %w", at, err)
		}
		return p, nil
	}
	return 0, fmt.Errorf("%s: want a number, got %s", at, golemCatalogReadKind(v))
}
`
