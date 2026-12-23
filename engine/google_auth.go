package engine

import "github.com/Tnsor-Labs/brokoli/pkg/identity"

// googleAuth is how one call to a Google API authenticates, for every
// connection type that talks to Google (BigQuery, Cloud Storage): the
// connection's settings, plus, for auth_method "oidc", the deployment's
// token source and the request that says whose work the token is for.
type googleAuth struct {
	settings string
	tokens   identity.TokenSource
	request  identity.TokenRequest
}
