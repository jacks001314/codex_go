package parity

import (
	"encoding/json"
	"fmt"
	"os"
)

// Alignment control-plane manifests.
//
// baseline.json, commits.json, domains.json and contracts/manifest.json are the
// four ledgers the alignment gate reads. Their record shapes live here rather
// than in a _test.go file because the certification blockers recorded in
// baseline.json are derived from these manifests instead of being maintained by
// hand; see alignment_blockers.go.

type alignmentBaseline struct {
	SchemaVersion int    `json:"schemaVersion"`
	FrozenAt      string `json:"frozenAt"`
	Plan          string `json:"plan"`
	Verified      struct {
		RustCommit     string `json:"rustCommit"`
		ParityManifest string `json:"parityManifest"`
	} `json:"verified"`
	Target struct {
		RustCommit    string `json:"rustCommit"`
		RustBranch    string `json:"rustBranch"`
		GoStartCommit string `json:"goStartCommit"`
	} `json:"target"`
	Requirements struct {
		MinimumSQLiteVersion                string   `json:"minimumSQLiteVersion"`
		ZeroExceptions                      bool     `json:"zeroExceptions"`
		RequiredPlatforms                   []string `json:"requiredPlatforms"`
		RequiredConsecutiveDifferentialRuns int      `json:"requiredConsecutiveDifferentialRuns"`
		RequiredConsecutiveSDKRuns          int      `json:"requiredConsecutiveSDKRuns"`
	} `json:"requirements"`
	CertificationBlockers []string `json:"certificationBlockers"`
	CertificationReady    bool     `json:"certificationReady"`
}

type alignmentCommitLedger struct {
	SchemaVersion     int               `json:"schemaVersion"`
	RustFromExclusive string            `json:"rustFromExclusive"`
	RustToInclusive   string            `json:"rustToInclusive"`
	Commits           []alignmentCommit `json:"commits"`
}

type alignmentCommit struct {
	SHA      string   `json:"sha"`
	Subject  string   `json:"subject"`
	Kind     string   `json:"kind"`
	Domains  []string `json:"domains"`
	Status   string   `json:"status"`
	Evidence []string `json:"evidence"`
}

type alignmentDomainManifest struct {
	SchemaVersion    int               `json:"schemaVersion"`
	TargetRustCommit string            `json:"targetRustCommit"`
	Domains          []alignmentDomain `json:"domains"`
}

type alignmentDomain struct {
	ID         string   `json:"id"`
	Severity   string   `json:"severity"`
	Phase      string   `json:"phase"`
	Owner      string   `json:"owner"`
	Status     string   `json:"status"`
	Acceptance string   `json:"acceptance"`
	Evidence   []string `json:"evidence"`
}

type alignmentContractManifest struct {
	SchemaVersion    int                 `json:"schemaVersion"`
	TargetRustCommit string              `json:"targetRustCommit"`
	Contracts        []alignmentContract `json:"contracts"`
}

type alignmentContract struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	RustPaths []string `json:"rustPaths"`
	GoPaths   []string `json:"goPaths"`
	Phase     string   `json:"phase"`
	Status    string   `json:"status"`
	Verifier  string   `json:"verifier"`
	Residual  string   `json:"residual"`
}

// loadAlignmentManifest decodes one alignment manifest. It is the non-test
// counterpart of the readAlignmentJSON helper the gate tests use, so tooling
// outside a *testing.T can read the same ledgers.
func loadAlignmentManifest[T any](path string) (T, error) {
	var value T
	data, err := os.ReadFile(path)
	if err != nil {
		return value, fmt.Errorf("read alignment manifest %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return value, fmt.Errorf("decode alignment manifest %s: %w", path, err)
	}
	return value, nil
}
