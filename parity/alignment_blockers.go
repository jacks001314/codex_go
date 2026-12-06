package parity

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Certification blocker derivation.
//
// baseline.json's certificationBlockers used to be hand-written prose that no
// gate read, so it drifted silently from the ledgers it described: it still
// claimed "59 equivalent, 6 partial" once commits.json held 60 and 5, and it
// kept a prefix-only SHA caveat for four commits whose 40-hex digests had long
// since resolved into real ancestors of upstream main. Rebuilding the lines from
// the manifests on every run turns that kind of ageing into a gate failure.

const (
	alignmentStatusComplete            = "complete"
	alignmentStatusEquivalent          = "equivalent"
	alignmentStatusNotApplicable       = "not_applicable"
	alignmentStatusPartial             = "partial"
	alignmentStatusBlockedPrecondition = "blocked_precondition"
)

// alignmentPendingStatuses are the non-terminal statuses that are neither
// partial nor blocked; they are reported individually so a commit parked in one
// of them cannot hide behind the aggregate counts.
var alignmentPendingStatuses = []string{"implementation_pending", "audit_pending", "regression_pending"}

// alignmentUpstreamNumberPattern captures the pull-request number a Rust commit
// subject ends with, e.g. "Bound rollout trace capture (#61896)".
var alignmentUpstreamNumberPattern = regexp.MustCompile(`\(#([0-9]+)\)`)

// alignmentStatusIsClosed reports whether a status needs no further work.
func alignmentStatusIsClosed(status string) bool {
	switch status {
	case alignmentStatusComplete, alignmentStatusEquivalent, alignmentStatusNotApplicable:
		return true
	}
	return false
}

// alignmentCommitStatusCounts counts each status across the ledger.
func alignmentCommitStatusCounts(commits []alignmentCommit) map[string]int {
	counts := make(map[string]int, 8)
	for _, commit := range commits {
		counts[commit.Status]++
	}
	return counts
}

// alignmentCommitReference renders "short-sha (#upstream)" for a ledger entry.
// The SHA is shortened the way the ledger writes it, and a subject without a
// pull-request number degrades to the bare SHA.
func alignmentCommitReference(commit alignmentCommit) string {
	sha := commit.SHA
	if len(sha) > 10 {
		sha = sha[:10]
	}
	reference := "#" + sha
	if match := alignmentUpstreamNumberPattern.FindStringSubmatch(commit.Subject); match != nil {
		reference += " (#" + match[1] + ")"
	}
	return reference
}

// alignmentCommitReferencesWithStatus returns the references of every ledger
// entry carrying status, ordered by reference so the derived text is stable.
func alignmentCommitReferencesWithStatus(commits []alignmentCommit, status string) []string {
	references := make([]string, 0, len(commits))
	for _, commit := range commits {
		if commit.Status == status {
			references = append(references, alignmentCommitReference(commit))
		}
	}
	sort.Strings(references)
	return references
}

// alignmentOpenDomainIDs returns the ids of domains that are not closed.
func alignmentOpenDomainIDs(domains []alignmentDomain) []string {
	ids := make([]string, 0, len(domains))
	for _, domain := range domains {
		if !alignmentStatusIsClosed(domain.Status) {
			ids = append(ids, domain.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// alignmentOpenContractIDs returns the ids of contracts that are not complete.
// A contract has no equivalent state: it is either certified by its verifier or
// it is open.
func alignmentOpenContractIDs(contracts []alignmentContract) []string {
	ids := make([]string, 0, len(contracts))
	for _, contract := range contracts {
		if contract.Status != alignmentStatusComplete {
			ids = append(ids, contract.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// deriveCertificationBlockers rebuilds baseline.json's certificationBlockers
// from the ledgers. The order is fixed - commit coverage, pending commits,
// partial commits, blocked commits, open domains, open contracts - so the
// recorded text and the derived text are directly comparable.
func deriveCertificationBlockers(
	ledger alignmentCommitLedger,
	domains alignmentDomainManifest,
	contracts alignmentContractManifest,
) []string {
	counts := alignmentCommitStatusCounts(ledger.Commits)
	blockers := make([]string, 0, 8)

	closed := counts[alignmentStatusComplete] + counts[alignmentStatusEquivalent] + counts[alignmentStatusNotApplicable]
	if closed != len(ledger.Commits) {
		blockers = append(blockers, fmt.Sprintf(
			"parity/commits.json accounts for %d commits in %s..%s: %d complete, %d equivalent, %d not_applicable, %d partial, %d blocked_precondition; certification needs every commit complete with evidence",
			len(ledger.Commits), ledger.RustFromExclusive, ledger.RustToInclusive,
			counts[alignmentStatusComplete], counts[alignmentStatusEquivalent], counts[alignmentStatusNotApplicable],
			counts[alignmentStatusPartial], counts[alignmentStatusBlockedPrecondition],
		))
	}
	for _, status := range alignmentPendingStatuses {
		if references := alignmentCommitReferencesWithStatus(ledger.Commits, status); len(references) > 0 {
			blockers = append(blockers, fmt.Sprintf(
				"%d commits are still %s: %s",
				len(references), status, strings.Join(references, ", "),
			))
		}
	}
	if partial := alignmentCommitReferencesWithStatus(ledger.Commits, alignmentStatusPartial); len(partial) > 0 {
		blockers = append(blockers, fmt.Sprintf(
			"%d commits are partial and keep the candidate open: %s; each entry's evidence records the residual it was judged against",
			len(partial), strings.Join(partial, ", "),
		))
	}
	if blocked := alignmentCommitReferencesWithStatus(ledger.Commits, alignmentStatusBlockedPrecondition); len(blocked) > 0 {
		blockers = append(blockers, fmt.Sprintf(
			"%d commits are blocked on a precondition and keep the candidate open: %s",
			len(blocked), strings.Join(blocked, ", "),
		))
	}
	if openDomains := alignmentOpenDomainIDs(domains.Domains); len(openDomains) > 0 {
		blockers = append(blockers, fmt.Sprintf(
			"%d domains remain open in parity/domains.json: %s",
			len(openDomains), strings.Join(openDomains, ", "),
		))
	}
	if openContracts := alignmentOpenContractIDs(contracts.Contracts); len(openContracts) > 0 {
		blockers = append(blockers, fmt.Sprintf(
			"%d contracts remain open in parity/contracts/manifest.json: %s",
			len(openContracts), strings.Join(openContracts, ", "),
		))
	}
	return blockers
}
