// Package zoo serves the canonical /v1/zoo/* unified API for the Model Zoo,
// Training Data, Research Runs, Open Network Social Commons, Shared Memory
// Banks, Federated Learning (ZIP-0410 / ZIP-0423), and live On-Chain AI Work
// (Zoo L1 200200, Hanzo L1 36963, and Quasar consensus).
//
// It is embedded in-process with zero duplicated databases and zero idle
// background loops, composing over apps/research, apps/ai, and cached public
// chain state reads.
package zoo
