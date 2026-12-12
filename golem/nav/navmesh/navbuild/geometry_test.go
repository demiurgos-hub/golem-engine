package navbuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/demiurgos-hub/golem-engine/golem/geometry"
	"github.com/demiurgos-hub/navmesh-go/bake"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

func TestCompactTerrainSourceBakesWithoutExpandedJSON(t *testing.T) {
	asset := geometry.Asset{ID: "terrain", Kind: geometry.NavigationHeightfieldAD, Heightfield: &geometry.Heightfield{Resolution: 3, Size: [3]float32{8, 2, 8}, Samples: make([]float32, 9), Surface: []byte{15}, Area: 1}}
	var payload bytes.Buffer
	if err := geometry.Encode(&payload, []geometry.Asset{asset}, geometry.DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(payload.Bytes())
	source := Source{Generator: "Golem Scribe navigation source v2", Geometry: &geometry.Reference{Path: "terrain.golemgeo", SHA256: hex.EncodeToString(hash[:])}, Config: bake.DefaultConfig("compact", geom.Bounds{Min: geom.Vec3{X: -4, Y: -1, Z: -4}, Max: geom.Vec3{X: 4, Y: 3, Z: 4}}), Scene: geom.Scene{Instances: []geom.Instance{{ID: "tile", AssetID: "terrain", Revision: 1, Transform: geom.Translation(geom.Vec3{X: -4, Z: -4})}}}}
	directory := t.TempDir()
	data, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "source.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "terrain.golemgeo"), payload.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeFile(filepath.Join(directory, "source.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Scene.Assets) != 1 || decoded.Scene.Assets[0].Heightfield.Diagonal != geom.DiagonalAD || len(decoded.Scene.Assets[0].Triangles) != 0 {
		t.Fatal("terrain topology changed")
	}
	large, err := DecodeLargeTerrain(bytes.NewReader(data), geometry.FileResolver(directory))
	if err != nil || len(large.Scene.Assets) != 1 || large.Scene.Assets[0].Heightfield.Diagonal != geom.DiagonalAD {
		t.Fatalf("opt-in compact decoder: %v", err)
	}
	inline := decoded
	inline.Geometry = nil
	raw, err := json.Marshal(inline)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(bytes.NewReader(raw)); err == nil {
		t.Fatal("inline terrain bypassed sidecar budgets")
	}
	if _, err = decoded.Build(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = Decode(bytes.NewReader(data)); err == nil {
		t.Fatal("unresolved sidecar accepted")
	}
	if err = os.WriteFile(filepath.Join(directory, "terrain.golemgeo"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeFile(filepath.Join(directory, "source.json")); err == nil {
		t.Fatal("corrupt sidecar accepted")
	}
}

func TestActualScribeVersion2TerrainFixture(t *testing.T) {
	source, err := DecodeFile("../../../../golem-unity/Tests/Fixtures/navigation-source-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(source.Scene.Assets) != 1 || len(source.Scene.Assets[0].Heightfield.Samples) != 9 || source.Scene.Assets[0].Heightfield.Diagonal != geom.DiagonalBC || source.Scene.Assets[0].Heightfield.Surface[0] != 13 {
		t.Fatal("C# terrain geometry differs")
	}
	result, err := source.Build(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = result.Bundle.Validate(); err != nil {
		t.Fatal(err)
	}
}
