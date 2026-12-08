package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// NewID returns a prefixed, random identifier such as "run_9f2c...".
func NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is unrecoverable in practice; fall back to a
		// monotonically-unique-enough value rather than panicking mid-run.
		return fmt.Sprintf("%s_%d", prefix, nowNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// StableStringify marshals with sorted map keys. Go's encoding/json already
// sorts map keys, so this exists mainly to give call sites a named intent and
// a single place to change the canonicalisation.
func StableStringify(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}
