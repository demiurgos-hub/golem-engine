package schema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNormalizeCatalogKey(t *testing.T) {
	for _, tc := range []struct {
		yaml, keyType, want, err string
	}{
		{"1", "int32", "1", ""},
		{"'1'", "int32", "1", ""},
		{"1.0", "int32", "1", ""},
		{"1e3", "uint64", "1000", ""},
		{"9007199254740993.0", "uint64", "9007199254740993", ""},
		{"1.5", "int32", "", "want a whole number"},
		{"2147483648", "int32", "", "out of range"},
		{"-1", "uint32", "", "out of range"},
		{"{invalid: value}", "string", "", "want a string, got a mapping"},
		{"[1]", "int32", "", "got a list"},
		{"abc", "string", `"abc"`, ""},
		{"1", "string", "", "want a string"},
		{"true", "bool", "true", ""},
		{"1e100", "float", "", "out of range"},
		{"'0.5'", "float", "0.5", ""},
	} {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(tc.yaml), &doc); err != nil {
			t.Fatal(err)
		}
		got, err := NormalizeCatalogKey(doc.Content[0], tc.keyType)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s as %s: %q, %v, want error %q", tc.yaml, tc.keyType, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s as %s: %q, %v, want %q", tc.yaml, tc.keyType, got, err, tc.want)
		}
	}
}

func TestValidateCatalogKeys(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "catalog.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if err := ValidateCatalogKeys(write("- id: 1\n- id: '1'\n"), "id", "int32"); err == nil || !strings.Contains(err.Error(), "duplicate key 1") {
		t.Fatalf("1 and '1' as int32 keys: %v", err)
	}
	if err := ValidateCatalogKeys(write("- id: 1\n- id: '1'\n"), "id", "string"); err == nil || !strings.Contains(err.Error(), "want a string") {
		t.Fatalf("number as a string key: %v", err)
	}
	if err := ValidateCatalogKeys(write("- key: {invalid: value}\n"), "key", "string"); err == nil || !strings.Contains(err.Error(), "got a mapping") {
		t.Fatalf("mapping key: %v", err)
	}
	if err := ValidateCatalogKeys(write("- id: 1\n- id: 2\n"), "id", "int32"); err != nil {
		t.Fatalf("distinct keys: %v", err)
	}
	if err := ValidateCatalogFile(write("- key: {invalid: value}\n- key: {invalid: value}\n"), "key"); err == nil || !strings.Contains(err.Error(), "must be a scalar") {
		t.Fatalf("legacy check with a mapping key: %v", err)
	}
	// The loader requires every entry to be a mapping, keyed or not.
	for _, body := range []string{"- 5\n", "- id: 1\n- \n", "- [1]\n"} {
		if err := ValidateCatalogKeys(write(body), "", "int32"); err == nil || !strings.Contains(err.Error(), "is not a mapping") {
			t.Errorf("unkeyed %q: %v", body, err)
		}
	}
	// -0 and 0 are one Go map key; NaN keys never equal one another.
	for _, body := range []string{"- id: 0.0\n- id: '-0'\n", "- id: -0.0\n- id: 0\n"} {
		if err := ValidateCatalogKeys(write(body), "id", "double"); err == nil || !strings.Contains(err.Error(), "duplicate key 0") {
			t.Errorf("signed zero %q: %v", body, err)
		}
	}
	if err := ValidateCatalogKeys(write("- id: .nan\n- id: .nan\n"), "id", "float"); err != nil {
		t.Errorf("NaN keys: %v", err)
	}
}
