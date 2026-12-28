package fence

import "regexp"

var incarnation = regexp.MustCompile(`^fhv[A-Z2-7]{12}$`)

// IsServiceIncarnation identifies names allocated for a single veth lifetime.
func IsServiceIncarnation(name string) bool { return incarnation.MatchString(name) }
