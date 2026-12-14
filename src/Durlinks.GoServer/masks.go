package main

import "strings"

// Masked secret convention (D1, 2026-12-09 cleanup): there is exactly one
// masking strategy in the whole codebase — full mask. A stored secret is
// never shown back with a surviving tail: maskAPIKey used to leak the last
// 4 characters, and a key of 4 characters or fewer leaked in full. The
// boolean HasApiKey / HasPassword fields say "a secret is configured";
// the masked value itself carries no information about the secret.
//
// The same "********" value doubles as the keep-unchanged sentinel: when
// the frontend sends the masked value (or an empty value) back on save,
// the stored secret is kept. The check is full-value equality, never a
// prefix match — a real new secret starting with "****" must be storable.
const maskedSecretValue = "********"

// maskSecret returns "" for an empty secret and the full mask otherwise.
func maskSecret(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return maskedSecretValue
}

// isMaskedValue reports whether s is exactly the mask sentinel, i.e. the
// caller is echoing back a masked value that means "keep the stored secret".
func isMaskedValue(s string) bool {
	return strings.TrimSpace(s) == maskedSecretValue
}
