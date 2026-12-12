// Package navbuild validates explicit server navigation source exports. It does
// not infer walkable surfaces from physics colliders, entity schemas, or a
// client's navigation mesh. Geometry generation stays in navmesh-go.
package navbuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/demiurgos-hub/golem-engine/golem/geometry"
	"github.com/demiurgos-hub/navmesh-go/artifact"
	"github.com/demiurgos-hub/navmesh-go/bake"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

// Source is the same resolved source/configuration document accepted by
// navmesh-bake. Explicit mesh instances retain stable identities for rebuilding.
type Source struct {
	Generator string `json:",omitempty"`
	Scene     geom.Scene
	Config    bake.Config
	Geometry  *geometry.Reference `json:",omitempty"`
}

// Decode reads at most 256 MiB and rejects unknown fields or trailing values.
// Geometry/settings validation happens before callers schedule expensive work.
func Decode(reader io.Reader) (Source, error) {
	return DecodeWithGeometry(reader, nil)
}

// DecodeFile reads a source and hash-verifies binary sidecars inside its folder.
func DecodeFile(path string) (Source, error) {
	file, err := os.Open(path)
	if err != nil {
		return Source{}, err
	}
	defer file.Close()
	return DecodeWithGeometry(file, geometry.FileResolver(filepath.Dir(path)))
}

// DecodeWithGeometry resolves compact mesh/heightfield assets before ordinary
// navigation validation without retaining expanded placements or discarded
// geometry hashes. Existing inline sources do not need a resolver.
func DecodeWithGeometry(reader io.Reader, resolve geometry.Resolver) (Source, error) {
	return decodeSource(reader, resolve, false)
}

// DecodeLargeTerrain opts into a separate compact terrain budget of 50M
// samples and 100M potential triangles. Mesh and artifact limits still apply.
func DecodeLargeTerrain(reader io.Reader, resolve geometry.Resolver) (Source, error) {
	return decodeSource(reader, resolve, true)
}

func decodeSource(reader io.Reader, resolve geometry.Resolver, largeTerrain bool) (Source, error) {
	var source Source
	if reader == nil {
		return source, errors.New("navbuild: nil source reader")
	}
	data, err := io.ReadAll(io.LimitReader(reader, (256<<20)+1))
	if err != nil {
		return source, err
	}
	if len(data) > 256<<20 {
		return source, errors.New("navbuild: source exceeds 256 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&source); err != nil {
		return Source{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Source{}, errors.New("navbuild: trailing source data")
	}
	// Keep terrain in the bounded binary codec. An inline field would bypass
	// both the default geometry limits and the opt-in compact terrain limits.
	for _, asset := range source.Scene.Assets {
		if asset.Heightfield != nil {
			return Source{}, errors.New("navbuild: heightfields require a geometry sidecar")
		}
	}
	if source.Geometry != nil {
		if source.Generator != "Golem Scribe navigation source v2" || len(source.Scene.Assets) != 0 {
			return Source{}, errors.New("navbuild: external geometry requires v2 without inline assets")
		}
		var assets []geometry.Asset
		if largeTerrain {
			assets, err = geometry.ReadNavigation(*source.Geometry, resolve)
		} else {
			assets, err = geometry.Read(*source.Geometry, resolve, geometry.DefaultLimits())
		}
		if err != nil {
			return Source{}, err
		}
		for _, asset := range assets {
			if h := asset.Heightfield; h != nil {
				diagonal := geom.DiagonalBC
				if asset.Kind == geometry.NavigationHeightfieldAD {
					diagonal = geom.DiagonalAD
				}
				source.Scene.Assets = append(source.Scene.Assets, geom.Asset{ID: asset.ID, Heightfield: &geom.Heightfield{
					Resolution: h.Resolution, Size: h.Size, Samples: h.Samples, Surface: h.Surface, Area: h.Area, Diagonal: diagonal}})
				continue
			}
			value := geom.Asset{ID: asset.ID, Vertices: make([]geom.Vec3, len(asset.Vertices)), Triangles: make([]geom.Triangle, len(asset.Triangles))}
			for i, v := range asset.Vertices {
				value.Vertices[i] = geom.Vec3{X: v.X, Y: v.Y, Z: v.Z}
			}
			for i, t := range asset.Triangles {
				value.Triangles[i] = geom.Triangle{Indices: t.Indices, Area: t.Area}
			}
			source.Scene.Assets = append(source.Scene.Assets, value)
		}
	}
	if err := source.Config.Validate(); err != nil {
		return Source{}, err
	}
	if err := source.Scene.Validate(source.Config.Settings.Origin, source.Config.Strict); err != nil {
		return Source{}, err
	}
	return source, nil
}

// Build runs all pure-Go baking stages from an explicit source document.
func (source Source) Build(ctx context.Context) (*bake.Result, error) {
	return bake.Build(ctx, source.Scene, source.Config)
}

// BakeFile validates source, bakes privately, then atomically replaces the
// artifact path. A failed bake preserves the previous artifact.
func BakeFile(ctx context.Context, input, output string) (*bake.Result, error) {
	source, err := DecodeFile(input)
	if err != nil {
		return nil, err
	}
	result, err := source.Build(ctx)
	if err != nil {
		return nil, err
	}
	encoded, err := artifact.Encode(result.Bundle)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return nil, err
	}
	temp, err := os.CreateTemp(filepath.Dir(output), ".golem-navigation-*")
	if err != nil {
		return nil, err
	}
	name := temp.Name()
	defer os.Remove(name)
	_, err = temp.Write(encoded)
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(name, output); err != nil {
		return nil, err
	}
	return result, nil
}
