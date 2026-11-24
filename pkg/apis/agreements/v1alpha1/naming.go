package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
)

// ContentHashPrefix starts every content hash.
const ContentHashPrefix = "sha256:"

// acceptanceNameHashLength is how many hexadecimal characters of the subject
// and accepter hash an acceptance name carries.
const acceptanceNameHashLength = 10

// ContentHash returns SHA-256 over data exactly as given, with no
// normalization, written as sha256:<hex>. It is the value of a revision's
// status.contentHash and of an acceptance's documentRevisionRef.contentHash.
func ContentHash(data string) string {
	sum := sha256.Sum256([]byte(data))
	return ContentHashPrefix + hex.EncodeToString(sum[:])
}

// AcceptanceName returns the only name the server accepts for a
// DocumentAcceptance: the revision name, a dash, and the first 10
// hexadecimal characters of SHA-256 over
// "<subject apiGroup>/<subject kind>/<subject name>/<accepter name>".
//
// Because the name is fixed by the revision, subject, and accepter, a second
// acceptance for the same three always fails with AlreadyExists.
func AcceptanceName(revisionName string, subject SubjectReference, accepterName string) string {
	key := subject.APIGroup + "/" + subject.Kind + "/" + subject.Name + "/" + accepterName
	sum := sha256.Sum256([]byte(key))
	return revisionName + "-" + hex.EncodeToString(sum[:])[:acceptanceNameHashLength]
}
