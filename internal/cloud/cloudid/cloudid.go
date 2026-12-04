// SPDX-License-Identifier: Apache-2.0

// Package cloudid bounds a short identifier a cloud returned, such as an
// error code or an API service name, before an operator-facing sentence
// names it.
package cloudid

// MaxLength is the longest identifier a sentence names.
const MaxLength = 64

// Show returns id when it is 1 to MaxLength characters of letters, digits,
// '.', '_' and '-', and fallback otherwise: a value of any other form may be
// the cloud's prose rather than an identifier.
func Show(id, fallback string) string {
	if id == "" || len(id) > MaxLength {
		return fallback
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return fallback
		}
	}
	return id
}
