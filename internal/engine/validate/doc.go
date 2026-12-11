// Package validate runs the engine's input-validation rules. Each
// rule is a named Go function with a fixed signature; the rule
// vocabulary mirrors go-playground/validator so client codegen can
// reproduce the same predicate set against the same inputs.
//
// **invariant:** every rule function is total — it returns either a
// nil error (the value passes) or a non-nil error (the value fails).
// It must not panic on a nil value or a value of an unexpected
// concrete type; the engine forwards arbitrary map values and a panic
// here would crash the GraphQL resolver. When a rule cannot interpret
// a value (wrong concrete type), the contract is to return an error
// describing the type mismatch — not to skip.
package validate
