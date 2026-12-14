package synapse

import _ "embed"

// OpenAPI is the API reference, api/openapi.yaml, served at GET /v1/openapi.yaml.
//
//go:embed api/openapi.yaml
var OpenAPI []byte
