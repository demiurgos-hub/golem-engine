package navmesh

import (
	"fmt"

	"github.com/demiurgos-hub/golem-engine/golem/nav/surface"
	"github.com/demiurgos-hub/navmesh-go/artifact"
	"github.com/demiurgos-hub/navmesh-go/bake"
	"github.com/demiurgos-hub/navmesh-go/dynamic"
	"github.com/demiurgos-hub/navmesh-go/geom"
)

// Placement is the navigation of one placed object, in world space: what
// objecttemplate.Template.PlaceNavigation returns. Changes adds or replaces its
// elements and Removal removes them. Give its elements revision zero, so the
// world assigns their revisions; an explicit revision that does not advance is
// refused when a replacement changes the element.
type Placement interface {
	Changes() dynamic.Changes
	Removal() dynamic.Changes
}

// AssetSource supplies the navigation assets placements refer to. An
// objecttemplate.Catalog is one.
type AssetSource interface {
	NavigationAssets() []geom.Asset
}

// Source is the geometry a navigation world starts from: shared assets and the
// placements that use them. It is not safe for concurrent use.
type Source struct{ scene geom.Scene }

// NewSource returns a source holding every asset of assets and no placement.
func NewSource(assets AssetSource) *Source {
	s := &Source{}
	if assets != nil {
		s.scene.Assets = assets.NavigationAssets()
	}
	return s
}

// Add appends one placement's elements. A nil placement adds nothing.
func (s *Source) Add(p Placement) {
	if p == nil {
		return
	}
	ch := p.Changes()
	s.scene.Assets = append(s.scene.Assets, ch.Assets...)
	// The appended copies belong to the source, so starting their revisions
	// here leaves the caller's placement as it was.
	from := len(s.scene.Instances)
	s.scene.Instances = append(s.scene.Instances, ch.Instances...)
	for i := from; i < len(s.scene.Instances); i++ {
		if s.scene.Instances[i].Revision == 0 {
			s.scene.Instances[i].Revision = 1
		}
	}
	from = len(s.scene.Volumes)
	s.scene.Volumes = append(s.scene.Volumes, ch.Volumes...)
	for i := from; i < len(s.scene.Volumes); i++ {
		if s.scene.Volumes[i].Revision == 0 {
			s.scene.Volumes[i].Revision = 1
		}
	}
	from = len(s.scene.Links)
	s.scene.Links = append(s.scene.Links, ch.Links...)
	for i := from; i < len(s.scene.Links); i++ {
		if s.scene.Links[i].Revision == 0 {
			s.scene.Links[i].Revision = 1
		}
	}
}

// KeepPlacedAssets drops the assets no added placement uses. A world that never
// places an object after it opens needs no others, and the smaller source is
// quicker to fingerprint; a world that does must keep the assets its later
// placements refer to.
func (s *Source) KeepPlacedAssets() {
	used := make(map[string]bool, len(s.scene.Instances))
	for _, instance := range s.scene.Instances {
		used[instance.AssetID] = true
	}
	var assets []geom.Asset
	for _, asset := range s.scene.Assets {
		if used[asset.ID] {
			assets = append(assets, asset)
		}
	}
	s.scene.Assets = assets
}

// Profile is the clearance one navigation world is baked for.
type Profile struct {
	ID surface.ProfileID
	// Radius and Height are the agent's size, MaxClimb the tallest step it
	// takes, all in world units; MaxSlope is in degrees.
	Radius, Height, MaxSlope, MaxClimb float64
}

// WorldConfig is what a navigation world bakes: its identity, its profile, the
// region it covers and its Recast settings. Worlds with the same configuration
// and source share a cached bake.
//
// The bake is strict, partitions by layers, marks every area walkable with flag
// one and computes clearance in binary32, as Unity Scribe exports profiles and
// cell sizes.
type WorldConfig struct {
	ID      string
	Profile Profile
	// Min and Max bound the baked region.
	Min, Max surface.Vec3
	// CellSize and CellHeight are the voxel dimensions; TileSize is a tile's
	// width in cells.
	CellSize, CellHeight                                               float64
	TileSize                                                           int32
	MinRegionArea, MergeRegionArea, MaxEdgeLength                      int32
	MaxSimplificationError, DetailSampleDistance, DetailSampleMaxError float64
	// MaxTiles and MaxTrianglesPerTile bound a bake; zero selects 65536 tiles
	// and 1<<20 triangles.
	MaxTiles, MaxTrianglesPerTile int
}

// DefaultWorldConfig covers min to max with a human-sized profile on 0.2-unit
// cells and 64-cell tiles.
func DefaultWorldConfig(id string, min, max surface.Vec3) WorldConfig {
	return WorldConfig{
		ID: id, Profile: Profile{ID: "human", Radius: .4, Height: 1.8, MaxSlope: 45, MaxClimb: .4}, Min: min, Max: max,
		CellSize: .2, CellHeight: .1, TileSize: 64, MergeRegionArea: 400, MaxEdgeLength: 60,
		MaxSimplificationError: 1.3, DetailSampleDistance: 1.2, DetailSampleMaxError: .1,
	}
}

// Validate reports whether a world can be baked with these settings, which Open
// checks too.
func (c WorldConfig) Validate() error {
	_, err := c.bake()
	return err
}

func (c WorldConfig) bake() (bake.Config, error) {
	config := bake.Config{
		WorldID:  c.ID,
		Revision: 1,
		Profile:  geom.Profile{ID: string(c.Profile.ID), Radius: c.Profile.Radius, Height: c.Profile.Height, MaxSlope: c.Profile.MaxSlope, MaxClimb: c.Profile.MaxClimb},
		Settings: artifact.Settings{
			Bounds:   geom.Bounds{Min: geom.Vec3{X: c.Min.X, Y: c.Min.Y, Z: c.Min.Z}, Max: geom.Vec3{X: c.Max.X, Y: c.Max.Y, Z: c.Max.Z}},
			CellSize: c.CellSize, CellHeight: c.CellHeight, TileSize: c.TileSize, Partition: "layers",
			MinRegionArea: c.MinRegionArea, MergeRegionArea: c.MergeRegionArea, MaxEdgeLength: c.MaxEdgeLength,
			MaxSimplificationError: c.MaxSimplificationError, DetailSampleDistance: c.DetailSampleDistance, DetailSampleMaxError: c.DetailSampleMaxError,
			ClearancePrecision: artifact.ClearanceBinary32,
		},
		Strict:              true,
		MaxTiles:            c.MaxTiles,
		MaxTrianglesPerTile: c.MaxTrianglesPerTile,
	}
	if config.MaxTiles == 0 {
		config.MaxTiles = 65536
	}
	if config.MaxTrianglesPerTile == 0 {
		config.MaxTrianglesPerTile = 1 << 20
	}
	for i := range config.AreaFlags {
		config.AreaFlags[i] = 1
	}
	if err := config.Validate(); err != nil {
		return bake.Config{}, fmt.Errorf("nav/navmesh: world configuration: %w", err)
	}
	return config, nil
}
