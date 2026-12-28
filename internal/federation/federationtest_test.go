package federation_test

import "go.kenn.io/kata/internal/federation/federationtest"

// These names keep the fixtures shared with storetest short in this package.
type (
	fakeCredentialStore = federationtest.FakeCredentialStore
	relayMatrixNode     = federationtest.RelayMatrixNode
)

var (
	enrollRelayMatrixReplica = federationtest.EnrollRelayMatrixReplica
	newFakeCredentialStore   = federationtest.NewFakeCredentialStore
	newRecoveryRoot          = federationtest.NewRecoveryRoot
	newRelayClaimChain       = federationtest.NewRelayClaimChain
	newRelayMatrixNode       = federationtest.NewRelayMatrixNode
	openRelayMatrixStore     = federationtest.OpenRelayMatrixStore
	relayClaimAction         = federationtest.RelayClaimAction
	syncRelayMatrixNode      = federationtest.SyncRelayMatrixNode
)
