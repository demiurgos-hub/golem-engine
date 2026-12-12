module github.com/demiurgos-hub/golem-engine/golem/objecttemplate

go 1.27.1

require (
	github.com/demiurgos-hub/golem-engine/golem/collision v0.4.0
	github.com/demiurgos-hub/golem-engine/golem/geometry v0.1.1-0.20261212101738-aa456f5d37d5
	github.com/demiurgos-hub/golem-engine/golem/physics3d v0.1.0
	github.com/demiurgos-hub/golem-engine/golem/physics3d/box3d v0.1.0
	github.com/demiurgos-hub/navmesh-go v0.1.1-0.20261212101602-274b318b88b7
)

require github.com/gataengine/box3d-go v0.0.0-20261019212002-2a00e926a8d9 // indirect

// The Box3D fork preserves upstream's module path. Go does not inherit the
// backend dependency's replacement, so tests that use box3d select it here.
replace github.com/gataengine/box3d-go => github.com/demiurgos-hub/box3d-go v0.0.0-20261202101725-276bc9fd7eb4
