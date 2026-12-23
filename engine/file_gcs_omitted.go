//go:build no_drivers || no_gcs

package engine

import (
	"context"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
)

var errNoGCS = errDriverOmitted("gcs")

func newGCSTransport(context.Context, *models.Connection, googleAuth, string) (fileTransport, error) {
	return nil, errNoGCS
}

// TestGCSConnection reports that this build has no Cloud Storage client.
func TestGCSConnection(context.Context, string, identity.TokenSource, identity.TokenRequest) error {
	return errNoGCS
}
