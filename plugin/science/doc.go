// Command science is the Unified Hanzo Science composition layer's plugin binary.
// The host (cmd/cloud) starts it and routes /v1/science to it; it serves the app
// through cloud.Listen and links only that app's own graph.
package main
