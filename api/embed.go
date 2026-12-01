// Package api embeds the OpenAPI contract, served at /openapi.yaml and /docs (D14).
package api

import _ "embed"

//go:embed openapi.yaml
var Spec []byte
