package schema

import (
	"fmt"
	"go/token"
	"log"
	"slices"
	"strings"
)

// goPredeclaredTypes are Go's predeclared identifiers: types, constants, nil
// and the built-in functions. A generated type of the same name would shadow
// one the generated code uses (len, append, make and others in every codec).
var goPredeclaredTypes = []string{
	"any", "bool", "byte", "comparable", "complex64", "complex128", "error",
	"float32", "float64", "int", "int8", "int16", "int32", "int64", "rune",
	"string", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
	"true", "false", "iota", "nil",
	"append", "cap", "clear", "close", "complex", "copy", "delete", "imag",
	"len", "make", "max", "min", "new", "panic", "print", "println", "real",
	"recover",
}

// payloadParamNames are the names of the generated parameters and the
// packages the bodies of generated command senders and event broadcasters
// use besides the parameters named after the fields: a field with one of
// these names (in its camelCase form) would redeclare or shadow it. Locals in
// those bodies start with an underscore, which no field name produces.
var payloadParamNames = map[string][]string{
	"command": {"client", "entityID"},
	"event":   {"sessionID", "entityID", "golem", "errors"},
}

// validPayloadFieldName rejects a command or event field whose Go parameter
// name would not compile: a Go keyword or a name in payloadParamNames.
func validPayloadFieldName(kind, owner string, field PayloadFieldInfo) error {
	if token.IsKeyword(field.FieldName) {
		return fmt.Errorf("%s %q: field %q becomes the Go parameter %s, which is a Go keyword", kind, owner, field.SnakeName, field.FieldName)
	}
	if slices.Contains(payloadParamNames[kind], field.FieldName) {
		return fmt.Errorf("%s %q: field %q becomes the Go parameter %s, which the generated %s sender already uses", kind, owner, field.SnakeName, field.FieldName, kind)
	}
	return nil
}

// validCustomTypeName rejects names that are not Go identifiers, Go keywords
// or predeclared names, or scalar type names: the generated Go type would not
// compile or would shadow a type the generated code uses.
func validCustomTypeName(name string) error {
	switch {
	case !token.IsIdentifier(name):
		return fmt.Errorf("custom type %q: the name must be an identifier", name)
	case slices.Contains(goPredeclaredTypes, name):
		return fmt.Errorf("custom type %q: the name is a built-in Go type, value or function", name)
	}
	if _, scalar := LookupScalar(name); scalar {
		return fmt.Errorf("custom type %q: the name is a scalar type", name)
	}
	return nil
}

// LoadCustomTypes reads all .yaml files from the types directory and returns
// the resolved custom types sorted by name. Returns an empty slice (not an
// error) if the directory does not exist, so custom types are optional.
func LoadCustomTypes(typesDir string) ([]CustomTypeData, error) {
	seen := make(map[string]string)
	var files []TypeSchemaFile
	_, err := visitYAMLDirectory[TypeSchemaFile](typesDir, "types", true, func(filename string, tf TypeSchemaFile) error {
		name := strings.TrimSpace(tf.Type)
		if name == "" {
			return fmt.Errorf("%s: type schema must set a non-empty type name", filename)
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("duplicate custom type %q in %s and %s", name, prev, filename)
		}
		seen[name] = filename
		tf.Type = name
		files = append(files, tf)
		return nil
	})
	if err != nil || len(files) == 0 {
		return nil, err
	}
	return ResolveCustomTypes(files)
}

// BuildCustomTypeData resolves one custom type on its own, so its fields may
// only be scalars and lists of scalars; use ResolveCustomTypes for types that
// reference each other. An invalid definition ends the process, like the
// other Build helpers.
func BuildCustomTypeData(tf TypeSchemaFile) CustomTypeData {
	types, err := ResolveCustomTypes([]TypeSchemaFile{tf})
	if err != nil {
		log.Fatal(err)
	}
	return types[0]
}

// ResolveCustomTypes resolves a set of custom type declarations together, so
// a field may name another custom type of the set. A field type is a scalar,
// a custom type name, or list<scalar> / list<custom type>. Each field needs a
// unique non-zero tag, which is its proto field number. It rejects
// unknown types, dict fields, lists of lists and types that contain
// themselves, directly or through other types. The result is sorted by name.
func ResolveCustomTypes(files []TypeSchemaFile) ([]CustomTypeData, error) {
	decls := make(map[string]TypeSchemaFile, len(files))
	for _, tf := range files {
		if err := validCustomTypeName(tf.Type); err != nil {
			return nil, err
		}
		if _, ok := decls[tf.Type]; ok {
			return nil, fmt.Errorf("duplicate custom type %q", tf.Type)
		}
		decls[tf.Type] = tf
	}

	// Validate tags and field types, and collect the types each type uses.
	deps := make(map[string][]string, len(files))
	for _, tf := range files {
		seenTags := make(map[int]string, len(tf.Fields))
		for _, k := range SortedKeys(tf.Fields) {
			def := tf.Fields[k]
			if def.Tag == 0 {
				return nil, fmt.Errorf("custom type %q: field %q: tag is required", tf.Type, k)
			}
			if def.Tag >= 19000 && def.Tag <= 19999 {
				// Reserved by protobuf; delta lists mark an all-default element
				// with field 19000 (codegen emitGoDeltaCustomElemMarshal).
				return nil, fmt.Errorf("custom type %q: field %q: tags 19000 to 19999 are reserved", tf.Type, k)
			}
			if prev, ok := seenTags[def.Tag]; ok {
				return nil, fmt.Errorf("custom type %q: fields %q and %q share tag %d", tf.Type, prev, k, def.Tag)
			}
			seenTags[def.Tag] = k
			elem, _, err := customFieldElement(tf.Type, k, def.Type)
			if err != nil {
				return nil, err
			}
			if _, scalar := LookupScalar(elem); scalar {
				continue
			}
			if _, ok := decls[elem]; !ok {
				return nil, fmt.Errorf("custom type %q: field %q: unknown type %q (not a scalar or custom type)", tf.Type, k, def.Type)
			}
			if !slices.Contains(deps[tf.Type], elem) {
				deps[tf.Type] = append(deps[tf.Type], elem)
			}
		}
	}

	// Resolve the types a type uses before the type itself, so nested
	// defaults are known; meeting a type again while resolving it is a cycle.
	resolved := make(map[string]CustomTypeData, len(files))
	var visiting []string
	var visit func(name string) error
	visit = func(name string) error {
		if _, ok := resolved[name]; ok {
			return nil
		}
		if i := slices.Index(visiting, name); i >= 0 {
			return fmt.Errorf("custom type %q contains itself: %s", name, strings.Join(append(slices.Clone(visiting[i:]), name), " -> "))
		}
		visiting = append(visiting, name)
		for _, dep := range deps[name] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visiting = visiting[:len(visiting)-1]
		resolved[name] = buildCustomType(decls[name], resolved)
		return nil
	}
	names := make([]string, 0, len(decls))
	for name := range decls {
		names = append(names, name)
	}
	slices.Sort(names)
	types := make([]CustomTypeData, 0, len(names))
	for _, name := range names {
		if err := visit(name); err != nil {
			return nil, err
		}
		types = append(types, resolved[name])
	}
	return types, nil
}

// customFieldElement returns the scalar or custom type name a field holds and
// whether the field is a list. Dict fields and lists of lists are rejected.
func customFieldElement(typeName, field, raw string) (string, bool, error) {
	list, dict, _, elem, ok := ParseCollectionType(strings.TrimSpace(raw))
	switch {
	case !ok:
		return strings.TrimSpace(raw), false, nil
	case dict:
		return "", false, fmt.Errorf("custom type %q: field %q: dict fields are not supported in custom types; use a list of a custom type", typeName, field)
	case strings.HasPrefix(elem, "list<") || strings.HasPrefix(elem, "dict<"):
		return "", false, fmt.Errorf("custom type %q: field %q: nested collections are not supported; use a list of a custom type", typeName, field)
	default:
		return elem, list, nil
	}
}

// buildCustomType resolves the fields of a validated declaration whose
// referenced custom types are already in resolved.
func buildCustomType(tf TypeSchemaFile, resolved map[string]CustomTypeData) CustomTypeData {
	ct := CustomTypeData{Name: tf.Type}
	keys := SortedKeys(tf.Fields)
	slices.SortFunc(keys, func(a, b string) int { return tf.Fields[a].Tag - tf.Fields[b].Tag })
	for _, k := range keys {
		def := tf.Fields[k]
		f := CustomFieldInfo{SnakeName: k, GoName: SnakeToPascal(k), FieldName: SnakeToCamel(k), ProtoTag: def.Tag}
		elem, list, _ := customFieldElement(tf.Type, k, def.Type)
		scalar, isScalar := LookupScalar(elem)
		goType, tsType, csType := elem, elem, elem
		tsDefault, csDefault := "", "new "+elem+"()"
		if isScalar {
			goType, tsType, csType = scalar.GoType, scalar.TSType, scalar.CSType
			tsDefault, csDefault = scalar.TSDefault, scalar.CSDefault
		} else {
			tsDefault = resolved[elem].TSDefault()
		}
		if list {
			c := &CollectionInfo{IsRepeated: true, ElemProtoType: elem, ElemGoType: goType, ElemTSType: tsType, ElemCSType: csType}
			if !isScalar {
				nested := resolved[elem]
				c.CustomType = &nested
			}
			completeCollection(c)
			f.Collection, f.IsRepeated, f.ElemProtoType, f.ElemIsCustom = c, true, elem, !isScalar
			f.GoType, f.TSType, f.CSType, f.TSDefault, f.CSDefault = c.GoType, c.TSType, c.CSType, c.TSDefault, c.CSDefault
		} else {
			f.ProtoType, f.IsCustom = elem, !isScalar
			if !isScalar {
				nested := resolved[elem]
				f.Custom = &nested
			}
			f.GoType, f.TSType, f.CSType, f.TSDefault, f.CSDefault = goType, tsType, csType, tsDefault, csDefault
		}
		ct.Fields = append(ct.Fields, f)
	}
	return ct
}
