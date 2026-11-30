package connection

import (
	"encoding/json"
	"fmt"

	"synapse/internal/platform/secrets"
)

// OpenSecret decrypts the connection's secret into dst (e.g. *WebhookInSecret).
// It returns false when the connection has no secret.
func OpenSecret(sealer *secrets.Sealer, c Connection, dst any) (bool, error) {
	if c.SealedSecret == nil {
		return false, nil
	}
	plain, err := sealer.Open(c.SealedSecret, c.ID[:])
	if err != nil {
		return false, fmt.Errorf("connection %s: %w", c.ID, err)
	}
	if err := json.Unmarshal(plain, dst); err != nil {
		return false, fmt.Errorf("connection %s: decode secret: %w", c.ID, err)
	}
	return true, nil
}
