package surface

// RouteQuery is a Query that can also repair a route and test reachability, so
// a caller that plans and follows routes itself needs no type assertions. The
// navmesh adapter's queries implement it.
type RouteQuery interface {
	Query
	CorridorQuery
	ReachabilityQuery
}
