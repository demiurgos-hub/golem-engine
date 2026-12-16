module example.com/golem-threlte

go 1.26.0

require github.com/demiurgos-hub/golem-engine v0.3.0

require (
	github.com/alitto/pond/v2 v2.7.1 // indirect
	github.com/coder/websocket v1.8.14 // indirect
	github.com/demiurgos-hub/golem-engine/golem/collision v0.4.0 // indirect
	github.com/demiurgos-hub/golem-engine/golem/geometry v0.1.0 // indirect
	github.com/demiurgos-hub/golem-engine/golem/nav v0.4.0 // indirect
	github.com/demiurgos-hub/golem-engine/golem/physics3d v0.1.0 // indirect
	github.com/demiurgos-hub/quic-go v0.66.0-golem.1.0.20261216122526-484b4e0aaf3c // indirect
	github.com/demiurgos-hub/webtransport-go v0.14.0-golem.1 // indirect
	github.com/dunglas/httpsfv v1.1.1 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
)

replace github.com/demiurgos-hub/golem-engine => ../..

replace github.com/demiurgos-hub/golem-engine/golem/collision => ../../golem/collision

replace github.com/demiurgos-hub/golem-engine/golem/nav => ../../golem/nav

replace github.com/demiurgos-hub/golem-engine/golem/geometry => ../../golem/geometry

replace github.com/demiurgos-hub/golem-engine/golem/physics3d => ../../golem/physics3d
