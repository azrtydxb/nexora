package zone

// MapViewErrorForTest exposes the constraint-to-error mapping to the external tests, which drive
// the database constraints with raw SQL.
func MapViewErrorForTest(err error) error { return mapViewError(err) }
