package codegen

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/demiurgos-hub/golem-engine/schema"
)

// legacyOutputHashes renders every codec and per-entity template for pd and
// hashes the full text, comments included.
func legacyOutputHashes(t *testing.T, pd schema.ProtoTemplateData, dimensions int, got map[string]string) {
	t.Helper()
	hash := func(s string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ReplaceAll(s, "\r\n", "\n"))))
	}
	root := t.TempDir()
	for _, language := range []string{"go", "js", "cs"} {
		out := filepath.Join(root, language)
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		switch language {
		case "go":
			err = generateGoProto(out, "github.com/demiurgos-hub/golem-engine/golem", "generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
		case "js":
			err = generateJSProto(out, "golem-engine", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
		case "cs":
			err = generateCSharpProto(out, "GolemEngine.Unity", "Generated", pd.Entities, pd.Commands, pd.WorldTypes, pd.Events, pd)
		}
		if err != nil {
			t.Fatal(err)
		}
		files, err := os.ReadDir(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			data, err := os.ReadFile(filepath.Join(out, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			got[fmt.Sprintf("%d/%s/%s", dimensions, language, file.Name())] = hash(string(data))
		}
	}
	render := func(name string, data any) string {
		tmpl, err := loadEmbeddedTemplate("templates/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := tmpl.Execute(&b, data); err != nil {
			t.Fatal(err)
		}
		return hash(b.String())
	}
	got[fmt.Sprintf("%d/proto/entities.proto.tmpl", dimensions)] = render("proto/entities.proto.tmpl", pd)
	for _, entity := range pd.Entities {
		entity.GoPackage, entity.GolemImport = "generated", "github.com/demiurgos-hub/golem-engine/golem"
		for _, name := range []string{"go_server/server.go.tmpl", "go_client/client.go.tmpl", "js/client.ts.tmpl", "csharp/client.cs.tmpl"} {
			got[fmt.Sprintf("%d/%s/%s", dimensions, entity.Name, name)] = render(name, entity)
		}
	}
	// The fingerprint is left out: vars holding custom types (list<Item> here)
	// now record their layout; TestFingerprintUnchangedWithoutCustomTypeVars
	// pins it for schemas without them.
}

// TestOutputWithoutSingleCustomVarsUnchanged pins the full generated text,
// comments included, of the resolution fixture without single custom-type
// vars, captured from what golem-bake wrote before such vars existed
// (5aa07e5): a project that does not use them must see no change from that
// feature. Regenerate it (GOLEM_UPDATE_LEGACY_OUTPUT=1) only for a change
// meant for such projects too, and say so in the changelog; so far the
// snapshot_reuse fixes (copied bytes getters, SnapshotRecordEpoch) and the
// renamed private bytes helpers of entities with bytes vars, the
// default-element marker of delta lists of custom elements, the
// ServerTick message of entities.proto, the constructor body that no var
// name can shadow, the C# codec aliases of message types and the Go server
// entity's BindDirtyHandle with the setters that report through it and
// the scalar stream encoder.
func TestOutputWithoutSingleCustomVarsUnchanged(t *testing.T) {
	got := map[string]string{}
	for _, dimensions := range []int{2, 3} {
		legacyOutputHashes(t, buildResolutionFixture(dimensions, false), dimensions, got)
	}
	path := filepath.Join("testdata", "legacy-output.json")
	if os.Getenv("GOLEM_UPDATE_LEGACY_OUTPUT") == "1" {
		out, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(path, append(out, 10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("entries: got %d, want %d", len(got), len(want))
	}
	for name, h := range got {
		if h != want[name] {
			t.Errorf("generated text changed for %s", name)
		}
	}
}
