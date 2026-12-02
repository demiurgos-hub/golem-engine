package schema

import (
	"fmt"
	"math"
	"math/big"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ValidateCatalogKeys checks the catalog file at path the way the generated
// loader reads its key: every entry is a mapping with keyField, each key is a
// value of keyType (a scalar proto type) and no two keys are equal once
// normalized, so 1 and '1' collide for an integer key, and 0.0 and '-0'
// for a float key, as they do as Go map keys (NaN keys never collide, as in
// a Go map). An empty keyField checks only that the file is a list of
// mappings, which the loader requires of every entry.
func ValidateCatalogKeys(path, keyField, keyType string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading catalog file: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing catalog file: %w", err)
	}
	if len(doc.Content) == 0 {
		return nil
	}
	root := catalogNode(doc.Content[0])
	if root.Kind == yaml.ScalarNode && root.ShortTag() == "!!null" {
		return nil
	}
	if root.Kind != yaml.SequenceNode {
		return fmt.Errorf("want a list of entries")
	}
	for i, entry := range root.Content {
		if catalogNode(entry).Kind != yaml.MappingNode {
			return fmt.Errorf("entry %d is not a mapping", i+1)
		}
	}
	if keyField == "" {
		return nil
	}
	seen := make(map[string]int, len(root.Content))
	for i, entry := range root.Content {
		entry = catalogNode(entry)
		var value *yaml.Node
		for j := 0; j+1 < len(entry.Content); j += 2 {
			if catalogNode(entry.Content[j]).Value == keyField {
				value = entry.Content[j+1]
			}
		}
		if value == nil {
			return fmt.Errorf("entry %d is missing key field %q", i+1, keyField)
		}
		key, err := NormalizeCatalogKey(value, keyType)
		if err != nil {
			return fmt.Errorf("entry %d: key field %q: %w", i+1, keyField, err)
		}
		if key == "NaN" {
			continue // never equal to another key, as in a Go map
		}
		if prev, exists := seen[key]; exists {
			return fmt.Errorf("duplicate key %s at entries %d and %d (field %q)", key, prev, i+1, keyField)
		}
		seen[key] = i + 1
	}
	return nil
}

// NormalizeCatalogKey returns the canonical text of a catalog key node of
// the scalar proto type keyType, applying the generated loader's conversion
// rules: strings must be YAML strings, booleans YAML booleans, integers the
// exact whole value of a YAML number or numeric string within range, and
// floats a number within range.
func NormalizeCatalogKey(n *yaml.Node, keyType string) (string, error) {
	n = catalogNode(n)
	if n.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("want a %s, got a %s", keyType, catalogNodeKind(n))
	}
	switch keyType {
	case "string":
		if n.ShortTag() != "!!str" {
			return "", fmt.Errorf("want a string, got %s", n.ShortTag())
		}
		return strconv.Quote(n.Value), nil
	case "bool":
		var b bool
		if n.ShortTag() != "!!bool" || n.Decode(&b) != nil {
			return "", fmt.Errorf("want a boolean, got %q", n.Value)
		}
		return strconv.FormatBool(b), nil
	case "int32", "sint32", "int64", "sint64", "uint32", "uint64":
		v, err := catalogInteger(n)
		if err != nil {
			return "", err
		}
		bits := 64
		if strings.HasSuffix(keyType, "32") {
			bits = 32
		}
		if strings.HasPrefix(keyType, "uint") {
			if v.Sign() < 0 || v.Cmp(new(big.Int).Lsh(big.NewInt(1), uint(bits))) >= 0 {
				return "", fmt.Errorf("%s is out of range for %s", v, keyType)
			}
		} else {
			limit := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
			if v.Cmp(limit) >= 0 || v.Cmp(new(big.Int).Neg(limit)) < 0 {
				return "", fmt.Errorf("%s is out of range for %s", v, keyType)
			}
		}
		return v.String(), nil
	case "float", "double":
		bits := 64
		if keyType == "float" {
			bits = 32
		}
		var f float64
		switch n.ShortTag() {
		case "!!float", "!!int":
			if err := n.Decode(&f); err != nil {
				return "", fmt.Errorf("want a number: %w", err)
			}
		case "!!str":
			var err error
			if f, err = strconv.ParseFloat(strings.TrimSpace(n.Value), bits); err != nil {
				return "", fmt.Errorf("want a number: %w", err)
			}
		default:
			return "", fmt.Errorf("want a number, got %q", n.Value)
		}
		if bits == 32 {
			if !math.IsInf(f, 0) && math.IsInf(float64(float32(f)), 0) {
				return "", fmt.Errorf("%s is out of range for float", n.Value)
			}
			f = float64(float32(f))
		}
		if f == 0 {
			f = 0 // -0 and 0 are one Go map key
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	}
	return "", fmt.Errorf("unsupported catalog key type %q", keyType)
}

// catalogInteger returns the exact integer a YAML number or numeric string
// spells, like the generated golemCatalogReadInteger.
func catalogInteger(n *yaml.Node) (*big.Int, error) {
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
		return nil, fmt.Errorf("%s is out of range", n.Value)
	case "!!float", "!!str":
		text := strings.TrimSpace(n.Value)
		if !catalogDecimal(text) {
			return nil, fmt.Errorf("want an integer, got %q", n.Value)
		}
		r, ok := new(big.Rat).SetString(text)
		if !ok || !r.IsInt() {
			return nil, fmt.Errorf("want a whole number, got %s", n.Value)
		}
		return r.Num(), nil
	}
	return nil, fmt.Errorf("want an integer, got %q", n.Value)
}

// catalogDecimal reports whether s is a plain decimal number with an
// optional fraction and exponent.
func catalogDecimal(s string) bool {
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

func catalogNode(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

func catalogNodeKind(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "mapping"
	case yaml.SequenceNode:
		return "list"
	}
	return "value"
}
