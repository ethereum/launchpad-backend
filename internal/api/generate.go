// Package api serves the beaconcha.in-compatible HTTP API described in
// openapi.yaml at the repository root.
package api

//go:generate go tool oapi-codegen -config oapi-codegen.yaml ../../openapi.yaml
