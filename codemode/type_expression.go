package codemode

import "strings"

// typeExpressionKind distinguishes the shapes Rust's TypeExpression prints: a
// bare atom, a union joined with " | ", or an intersection joined with " & ".
type typeExpressionKind int

const (
	typeExpressionAtom typeExpressionKind = iota
	typeExpressionUnion
	typeExpressionIntersection
)

// typeExpression mirrors Rust's TypeExpression
// (code-mode-protocol/src/json_schema_types/type_expression.rs). Object bodies,
// literals and other delimited types stay opaque atoms, so only unions and
// intersections need the parentheses their nesting requires.
type typeExpression struct {
	kind       typeExpressionKind
	atom       string
	annotation string
	terms      []typeExpression
}

func typeAtom(source string) typeExpression {
	return typeExpression{kind: typeExpressionAtom, atom: source}
}

func typeAnnotatedAtom(source string, annotation string) typeExpression {
	return typeExpression{kind: typeExpressionAtom, atom: source, annotation: annotation}
}

func typeUnknown() typeExpression {
	return typeAtom("unknown")
}

func (e typeExpression) isUnknown() bool {
	return e.kind == typeExpressionAtom && e.atom == "unknown"
}

// typeUnion collapses a single-term union to its term, as Rust's
// TypeExpression::union does.
func typeUnion(terms []typeExpression) typeExpression {
	if len(terms) == 1 {
		return terms[0]
	}
	return typeExpression{kind: typeExpressionUnion, terms: terms}
}

// typeIntersection collapses a single-term intersection to its term.
func typeIntersection(terms []typeExpression) typeExpression {
	if len(terms) == 1 {
		return terms[0]
	}
	return typeExpression{kind: typeExpressionIntersection, terms: terms}
}

// String prints the expression the way TypeScript needs it: a union nested in
// an intersection is parenthesized, and everything else prints flat.
func (e typeExpression) String() string {
	switch e.kind {
	case typeExpressionUnion, typeExpressionIntersection:
		operator := " | "
		if e.kind == typeExpressionIntersection {
			operator = " & "
		}
		var builder strings.Builder
		for index, term := range e.terms {
			if index > 0 {
				builder.WriteString(operator)
			}
			if e.kind == typeExpressionIntersection && term.kind == typeExpressionUnion {
				builder.WriteString("(")
				builder.WriteString(term.String())
				builder.WriteString(")")
				continue
			}
			builder.WriteString(term.String())
		}
		return builder.String()
	default:
		if e.annotation != "" {
			return e.atom + " /* " + e.annotation + " */"
		}
		return e.atom
	}
}

// includes reports whether the expression already carries want. A typed union
// branch can repeat its base with a constraint, and only the plain base is
// redundant because dropping the annotation would lose the limit.
func (e typeExpression) includes(other typeExpression) bool {
	if e.kind == typeExpressionAtom && e.annotation != "" &&
		other.kind == typeExpressionAtom && other.annotation == "" && e.atom == other.atom {
		return true
	}
	return e.equal(other)
}

// equal compares two expressions structurally, like Rust's PartialEq derive.
func (e typeExpression) equal(other typeExpression) bool {
	if e.kind != other.kind || e.atom != other.atom || e.annotation != other.annotation || len(e.terms) != len(other.terms) {
		return false
	}
	for index := range e.terms {
		if !e.terms[index].equal(other.terms[index]) {
			return false
		}
	}
	return true
}

// renderedLen reports the UTF-8 byte length String writes.
func (e typeExpression) renderedLen() int {
	switch e.kind {
	case typeExpressionAtom:
		if e.annotation != "" {
			return len(e.atom) + len(e.annotation) + 7
		}
		return len(e.atom)
	default:
		length := 0
		for index, term := range e.terms {
			if index > 0 {
				length += 3
			}
			if e.kind == typeExpressionIntersection && term.kind == typeExpressionUnion {
				length += 2
			}
			length += term.renderedLen()
		}
		return length
	}
}
