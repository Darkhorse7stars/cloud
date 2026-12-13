// Command edge is the Hanzo Edge control plane plugin binary (/v1/edge).
// The host (cmd/cloud) starts it and routes /v1/edge to it; it serves the
// app through cloud.Listen and links only that app's own graph.
package main
