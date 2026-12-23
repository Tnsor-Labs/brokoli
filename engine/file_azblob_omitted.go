//go:build no_drivers || no_azblob

package engine

import (
	"context"

	"github.com/Tnsor-Labs/brokoli/models"
)

var errNoAzureBlob = errDriverOmitted("azure_blob")

func newAzureBlobTransport(*models.Connection, string) (fileTransport, error) {
	return nil, errNoAzureBlob
}

// TestAzureBlobConnection reports that this build has no Azure client.
func TestAzureBlobConnection(context.Context, map[string]interface{}) error {
	return errNoAzureBlob
}
