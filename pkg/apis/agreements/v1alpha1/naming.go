package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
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

// RevisionName returns the only name the server accepts for a
// DocumentRevision: the document name, a dash, and the version with each dot
// replaced by a dash. Version v2.0.0 of document terms-of-service is
// terms-of-service-v2-0-0.
//
// The version pattern allows only v<major>.<minor>.<patch> with no leading
// zeros, so the suffix is always a valid DNS label fragment and maps back to
// exactly one version. Because the name is fixed by the document and
// version, a second revision of the same version always fails with
// AlreadyExists, however many publishes race.
func RevisionName(document string, version DocumentVersion) string {
	return document + "-" + strings.ReplaceAll(string(version), ".", "-")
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
