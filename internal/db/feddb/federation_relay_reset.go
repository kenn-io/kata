package feddb

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// RelayRequestedEpoch returns the requested namespace, never an authorization grant.
func RelayRequestedEpoch(ctx context.Context) int64 {
	epoch, _ := ctx.Value(db.RelayRequestedEpochKey{}).(int64)
	return epoch
}

// RelayUpstreamEarlierEpoch identifies an earlier event or artifact namespace
// of this relay's upstream link.
func RelayUpstreamEarlierEpoch(grant db.FederationEnrollment, stream string, epoch int64) bool {
	return grant.ID == 0 && (stream == db.RelayStreamEvent || stream == db.RelayStreamArtifact) && epoch > 0 && epoch < grant.RelayResetEpoch
}
