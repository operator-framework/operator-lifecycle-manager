package install

import (
	"bytes"
	"encoding/pem"
	"errors"
)

// parseCAPEMs returns the PEM encodings of the certificates in a CA bundle,
// in order.
func parseCAPEMs(bundle []byte) [][]byte {
	var blocks [][]byte
	rest := bundle
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			return blocks
		}
		blocks = append(blocks, pem.EncodeToMemory(block))
		rest = remaining
	}
}

// HasMultipleCAPEMs returns whether the CA bundle contains more than one CA.
// While the rollout that serves a rotated CA is in flight, OLM appends the
// new CA to the bundle so that pods serving certificates signed by either CA
// remain trusted.
func HasMultipleCAPEMs(bundle []byte) bool {
	return len(parseCAPEMs(bundle)) > 1
}

// CurrentCAPEM returns the PEM encoding of the current CA in the bundle.
// Rotated CAs are appended, so the current CA is the last certificate; any
// preceding CAs belong to rollouts that have not yet been completed.
func CurrentCAPEM(bundle []byte) ([]byte, error) {
	blocks := parseCAPEMs(bundle)
	if len(blocks) == 0 {
		return nil, errors.New("CA bundle contains no certificates")
	}
	return blocks[len(blocks)-1], nil
}

// appendCAPEM returns bundle with caPEM appended as the current CA. If caPEM
// is already the current CA, the bundle is returned unchanged.
func appendCAPEM(bundle, caPEM []byte) []byte {
	if current, err := CurrentCAPEM(bundle); err == nil && bytes.Equal(current, caPEM) {
		return bundle
	}
	combined := make([]byte, 0, len(bundle)+len(caPEM))
	combined = append(combined, bundle...)
	combined = append(combined, caPEM...)
	return combined
}
