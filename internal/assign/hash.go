// Package assign is the deterministic assignment library: hash-based
// bucketing, mutually exclusive layers, a universal-control holdout and a
// versioned config that SDK instances refresh over pub/sub.
package assign

import (
	"github.com/cespare/xxhash/v2"
)

// Buckets is the size of the bucket space every hash is reduced into.
// 10_000 buckets give 0.01% allocation granularity.
const Buckets = 10_000

// Bucket maps (salt, unit) to a bucket in [0, Buckets).
//
// xxhash64 is fast, well distributed and has no cryptographic pretensions,
// which is all bucketing needs. The salt is prefixed so that every layer and
// every experiment sees an independent permutation of the same units: the
// bucket a unit lands in for layer A says nothing about its bucket in layer B.
func Bucket(salt, unit string) int {
	var d xxhash.Digest // on the stack: no allocation per call
	d.Reset()
	_, _ = d.WriteString(salt)
	_, _ = d.WriteString(":")
	_, _ = d.WriteString(unit)
	return int(d.Sum64() % Buckets)
}

// armBucket is Bucket(layerSalt+"/"+expSalt, unit) without building the
// joined salt: the hashed bytes are identical, so arms do not change.
func armBucket(layerSalt, expSalt, unit string) int {
	var d xxhash.Digest
	d.Reset()
	_, _ = d.WriteString(layerSalt)
	_, _ = d.WriteString("/")
	_, _ = d.WriteString(expSalt)
	_, _ = d.WriteString(":")
	_, _ = d.WriteString(unit)
	return int(d.Sum64() % Buckets)
}
