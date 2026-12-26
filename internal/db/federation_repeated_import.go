package db

import (
	"errors"
)

// ErrFederationPushAwaitsPull reports a push the hub accepted that this home
// cannot acknowledge yet. The hub did not store some of the home's adoption
// snapshots, and the home has no other history of those issues until a pull
// brings the hub's. The next sync cycle pulls and then repeats the push.
var ErrFederationPushAwaitsPull = errors.New("federation push waits for the hub's history of issues it already held")
