package engine

import (
	"fmt"
	"maps"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
)

// googleAuth is how one call to a Google API authenticates, for every
// connection type that talks to Google (BigQuery, Cloud Storage): the
// connection's settings, plus, for auth_method "oidc", the deployment's
// token source and the request that says whose work the token is for.
type googleAuth struct {
	settings string
	tokens   identity.TokenSource
	request  identity.TokenRequest
}

// bigQueryRequest is what every BigQuery call of a node takes: its config,
// with the IDs its jobs are labelled by, and how it authenticates.
func (r *Runner) bigQueryRequest(node models.Node) (map[string]any, googleAuth, error) {
	config := make(map[string]any, len(node.Config)+2)
	maps.Copy(config, node.Config)
	config["node_id"] = node.ID
	if r.run != nil {
		config["run_id"] = r.run.ID
	}
	auth, err := r.bigQuerySettings(node.Config, node.ID)
	return config, auth, err
}

// bigQuerySettings resolves the BigQuery connection a node names, in the
// run's workspace, and returns its settings for the backend to authenticate
// with. It is called at the moment the node talks to BigQuery, on the
// machine that runs it, and the result goes straight to the backend: the key
// never sits in node.Config, where it could reach a log, a persisted record
// or a work order (ADR-042 section 1; the pattern #760 uses for remote pages).
//
// A node with no conn_id has no stored settings, and the backend uses the
// machine's own identity where that is allowed.
func (r *Runner) bigQuerySettings(config map[string]any, nodeID string) (googleAuth, error) {
	connID, _ := config["conn_id"].(string)
	if connID == "" {
		return googleAuth{}, nil
	}
	if r.connResolver == nil {
		return googleAuth{}, fmt.Errorf("BigQuery connection %q cannot be resolved: this runner has no connection resolver", connID)
	}
	conn, err := r.connResolver.ResolveConnectionScoped(connID, r.credScope(nodeID))
	if err != nil {
		return googleAuth{}, err
	}
	if conn.Type != models.ConnTypeBigQuery {
		return googleAuth{}, fmt.Errorf("connection %q is type %q, not bigquery", connID, conn.Type)
	}
	return r.googleAuthFor(conn, models.Node{ID: nodeID}), nil
}

// googleAuthFor is how a node authenticates to Google (BigQuery, Cloud
// Storage) with conn: its settings, the deployment's token source, and a
// token request naming the run's workspace, the connection's immutable ID,
// the run and the node.
func (r *Runner) googleAuthFor(conn *models.Connection, node models.Node) googleAuth {
	auth := googleAuth{
		settings: conn.Extra,
		request: identity.TokenRequest{
			WorkspaceID: r.workspaceID(),
			SubjectKind: "connection",
			// The immutable ID, never the slug: a customer's trust
			// configuration matches the token's subject exactly (Azure
			// allows no wildcards), so a rename must not change it.
			SubjectID: conn.ID,
			NodeID:    node.ID,
		},
	}
	if r.connResolver != nil {
		auth.tokens = r.connResolver.TokenSource()
	}
	if r.run != nil {
		auth.request.RunID = r.run.ID
	}
	return auth
}
